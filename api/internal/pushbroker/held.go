package pushbroker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/config"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/google/uuid"
)

// Held-work publication (issue #2545). A failed run's commits after its last checkpoint (WIP
// included) are published as one pack to refs/uzi-held/<run-id>/<generation> by a create-only
// push. The work is split in two so the caller can commit a "may have invoked" marker between
// them:
//
//   - PrepareHeldPack is READ-ONLY toward the forge: it budgets the worker's pack, fetches the
//     bases, applies the pack in the request's disk scratch and proves the declared tip is
//     present. Nothing is sent.
//   - SendHeldCreate sends ONE receive-pack command, Old = zero hash (the remote's
//     compare-and-swap refuses an existing ref), then reads the ref back.
//
// No path here is forced, and a held ref is never moved: an existing ref is refused.

// maxHeldPrepareDuration bounds PrepareHeldPack: the pack budget scan, the base fetch and the
// apply. maxHeldSendDuration bounds SendHeldCreate: the push and the read-back. Each
// sits inside the step-A service budget its caller derives.
const (
	maxHeldPrepareDuration = 60 * time.Second
	maxHeldSendDuration    = 60 * time.Second
)

// MaxHeldPrepareDuration and MaxHeldSendDuration export the per-call ceilings for the caller's
// deadline arithmetic (the step-A service budget must cover both plus the database work).
const (
	MaxHeldPrepareDuration = maxHeldPrepareDuration
	MaxHeldSendDuration    = maxHeldSendDuration
)

// HeldPackOptions carries a held-work publication. Like Options, every field except the pack and
// tip is server-derived by the caller (workersvc): the worker names only the pack and the tip.
type HeldPackOptions struct {
	CloneURL string
	Username string
	PAT      string
	// RunID and Generation name the target ref, HeldRef(RunID, Generation).
	RunID      uuid.UUID
	Generation int64
	// Branch and DefaultBranch are fetched (shallow) as pack bases, with the branch's checkpoint
	// ref, exactly as Publish does: the pack was built against the last published checkpoint or
	// the merge base with the default branch.
	Branch        string // Legacy fallback for the named coordinates.
	WorkBranch    string
	CheckpointKey string
	DefaultBranch string
	// BaseRefs are further full refs to fetch as bases. Each must be a well-formed ref under
	// refs/heads/ or a managed namespace, else ErrInvalidRef.
	BaseRefs []string
	// Tip is the lowercase 40-hex commit the held ref will point at.
	Tip string
	// Pack is the raw (non-thin) packfile the worker shipped.
	Pack []byte
	// CIConfigGuard marks a guarded run (runs.ci_config_guard). When set, PrepareHeldPack
	// refuses with ErrCIConfigGuard if the tip differs from the fetched default branch at any
	// path matching CIConfigPaths. False leaves the preparation unchanged.
	CIConfigGuard bool
	// CIConfigPaths are the protected globs (runs.ci_config_paths), server-derived.
	CIConfigPaths []string
	// OnFetched has the contract of Options.OnFetched: called once, after the base fetch succeeds.
	OnFetched func(FetchReport)
	// Scratch is the disk scratch the preparation runs on. Nil means the process default.
	Scratch *Scratch
}

// PreparedHeldPack is a pack that passed PrepareHeldPack. It holds the credential and the pack
// until SendHeldCreate, and it OWNS the open scratch request the preparation ran on (the
// request's directory, its handles and its charge against the scratch budget) until Close.
// The send never reads that store, so keeping it open only extends the scratch occupancy through
// the send. Every caller of a successful PrepareHeldPack must call Close, after the send or
// when it gives up.
type PreparedHeldPack struct {
	ref    string
	tip    plumbing.Hash
	pack   []byte
	remote *git.Remote
	o      HeldPackOptions
	req    *scratchRequest
}

// Close releases the scratch request the preparation owns: it closes the store and every
// handle and removes the request directory. It is safe to call on a nil pointer, on a zero
// value and more than once.
func (p *PreparedHeldPack) Close() {
	if p == nil || p.req == nil {
		return
	}
	p.req.release()
}

// Ref is the held ref the prepared pack will be created at.
func (p *PreparedHeldPack) Ref() string { return p.ref }

// Tip is the commit the held ref will point at.
func (p *PreparedHeldPack) Tip() string { return p.tip.String() }

// HeldCreateOutcome is what SendHeldCreate can prove about a create.
type HeldCreateOutcome uint8

const (
	// HeldCreateUnknown is the zero value and the default: the create may or may not have landed.
	// It is returned for every result that is not proven, including a deadline that expires while
	// the forge goes on to apply the push. It is never terminal on an absent ref.
	HeldCreateUnknown HeldCreateOutcome = iota
	// HeldCreateCreated means the ref was read back at the tip.
	HeldCreateCreated
	// HeldCreateRefused means a received, complete report carried an explicit "ng" for our
	// command, and the read-back found no ref of ours. Nothing was created.
	HeldCreateRefused
)

func (o HeldCreateOutcome) String() string {
	switch o {
	case HeldCreateCreated:
		return "created"
	case HeldCreateRefused:
		return "refused"
	default:
		return "unknown"
	}
}

// ErrHeldCreateRefused wraps the remote's explicit refusal of a held create. The text after the
// sentinel is the remote's own, untrusted, and must be scrubbed and bounded by the caller.
var ErrHeldCreateRefused = errors.New("pushbroker: held create refused by the remote")

// PrepareHeldPack validates the worker's pack for a held create and proves, read-only, that it
// is applicable: the pack is within the inflation budget, the bases are fetched, the pack
// applies on them in the request's disk scratch and the declared tip is a commit present
// afterwards. The returned pack owns that scratch until its Close. It sends
// nothing and never creates the ref. Bad inputs return ErrInvalidRef (or ErrTipMissing /
// ErrPackInvalid / ErrPackTooLarge) before any network I/O where possible. The request's disk
// scratch adds ErrScratchExhausted (ErrScratchDegraded is the same refusal while boot accounting
// is degraded), ErrScratchRequestBudget and ErrFetchedPackTooLarge, which the caller answers as
// busy; ErrScratchRefusalUnreported, a budget or out-of-space refusal go-git swallowed (it wraps
// the refusal, so errors.Is still matches that class); and ErrScratchIO, a disk error that is
// joined with the error the call would otherwise have returned, so a caller tests ErrScratchIO
// before any definitive sentinel (ErrCIConfigGuard, ErrPackInvalid, ErrTipMissing).
func PrepareHeldPack(ctx context.Context, o HeldPackOptions) (prepared *PreparedHeldPack, err error) {
	ctx, cancel := context.WithTimeout(ctx, maxHeldPrepareDuration)
	defer cancel()

	if o.RunID == uuid.Nil || o.Generation < 1 || !isObjectID(o.Tip) || plumbing.NewHash(o.Tip).IsZero() {
		return nil, ErrInvalidRef
	}
	ref := HeldRef(o.RunID, o.Generation)
	if !validRefUnder(ref, HeldRefPrefix) {
		return nil, ErrInvalidRef
	}
	fp, err := prepareFetchedPack(ctx, packPrep{
		CloneURL: o.CloneURL, Username: o.Username, PAT: o.PAT,
		Branch: o.Branch, WorkBranch: o.WorkBranch, CheckpointKey: o.CheckpointKey, DefaultBranch: o.DefaultBranch,
		BaseRefs: o.BaseRefs, Tip: o.Tip, Pack: o.Pack,
		CIConfigGuard: o.CIConfigGuard, CIConfigPaths: o.CIConfigPaths, OnFetched: o.OnFetched,
		Scratch: o.Scratch,
	})
	if err != nil {
		return nil, err
	}
	// The request is open from here: it is released on every refusal below unless it was handed
	// to the prepared pack, and the latch check (declared last, so it runs first) clears the
	// hand-off when it converts the outcome, which releases the request and returns no result.
	handedOff := false
	defer func() {
		if !handedOff {
			fp.req.release()
		}
	}()
	// Defence in depth for code added after prepareFetchedPack's own latch check; currently redundant with it, as nothing touches the scratch in between.
	defer func() {
		if out, replaced := fp.req.settle(err); replaced {
			prepared, err, handedOff = nil, out, false
		}
	}()
	// The send needs only the URL, so it gets a fresh remote rather than one that pins the
	// store holding every fetched base object.
	sendRemote, err := newOriginRemote(o.CloneURL)
	if err != nil {
		return nil, err
	}
	handedOff = true
	return &PreparedHeldPack{ref: ref, tip: plumbing.NewHash(o.Tip), pack: o.Pack, remote: sendRemote, o: o, req: fp.req}, nil
}

// SendHeldCreate sends the single create command for a prepared pack: Old = zero hash, New = the
// tip, the pack attached, through the raw-report path so a definitive refusal can be told from
// transport loss. It then lists origin and decides ONLY from what it can prove:
//
//   - the ref read back at the tip: HeldCreateCreated, whatever the push reported (this caller is
//     the only sender of the create, so a ref at our exact tip is ours);
//   - a complete report with an explicit ng for our command and no ref of ours on read-back:
//     HeldCreateRefused, with the remote's reason wrapped in ErrHeldCreateRefused;
//   - everything else, including a push that outlives ctx, a lost response, a report without a
//     verdict, a failed read-back and a success report whose ref cannot be seen:
//     HeldCreateUnknown with the cause.
//
// The push and the read-back share one deadline, so a create the forge applies after it expires
// is Unknown here and is found later by listing. The error is nil only for HeldCreateCreated.
func SendHeldCreate(ctx context.Context, p *PreparedHeldPack) (HeldCreateOutcome, error) {
	if p == nil || p.remote == nil {
		return HeldCreateUnknown, ErrInvalidRef
	}
	ctx, cancel := context.WithTimeout(ctx, maxHeldSendDuration)
	defer cancel()

	auth := authFor(Options{Username: p.o.Username, PAT: p.o.PAT})
	refName := plumbing.ReferenceName(p.ref)
	res, pushErr := forwardPack(ctx, p.remote, auth, refName, plumbing.ZeroHash, p.tip, p.pack)
	current, present, listErr := listRefTip(ctx, p.remote, auth, refName)

	switch {
	case listErr == nil && present && current == p.tip:
		return HeldCreateCreated, nil
	case listErr != nil:
		return HeldCreateUnknown, joinHeldCause(pushErr, fmt.Errorf("read-back failed: %w", listErr))
	case res.ng:
		return HeldCreateRefused, fmt.Errorf("%w: %s", ErrHeldCreateRefused, res.reason)
	case pushErr != nil:
		return HeldCreateUnknown, joinHeldCause(pushErr, nil)
	case present:
		return HeldCreateUnknown, errors.New("pushbroker: held create reported success but the ref is at another tip")
	default:
		return HeldCreateUnknown, errors.New("pushbroker: held create reported success but origin does not advertise the ref")
	}
}

func joinHeldCause(pushErr, other error) error {
	if pushErr == nil && other == nil {
		return errors.New("pushbroker: held create outcome unknown")
	}
	return errors.Join(pushErr, other)
}

// packPrep is the preparation input shared by PrepareHeldPack and PrepareTerminalPack. The caller
// has already validated its own target ref and tip shape; the helper validates the base refs,
// budgets and applies the pack on the server-fetched bases and proves the tip is present.
type packPrep struct {
	CloneURL, Username, PAT                          string
	Branch, WorkBranch, CheckpointKey, DefaultBranch string
	BaseRefs                                         []string
	// ExtraBaseRefs are further full refs fetched under their own name. They are validated by the
	// caller, not here (the terminal ref is not a ref any generic path accepts).
	ExtraBaseRefs []string
	Tip           string
	Pack          []byte
	// AllowEmptyPack admits a nil/empty Pack (no objects shipped); the tip must then already be
	// present in the fetched bases.
	AllowEmptyPack bool
	// CheckAdvertisement requires a bounded discovery preflight before the base fetch.
	// Terminal publication uses the same limit as its confirming read-back.
	CheckAdvertisement bool
	CIConfigGuard      bool
	CIConfigPaths      []string
	// OnFetched is called once after the base fetch succeeds (see Options.OnFetched).
	OnFetched func(FetchReport)
	// Scratch is the disk scratch the preparation runs on; nil means the process default.
	Scratch *Scratch
}

// fetchedPack is a prepared request that is still open: the repository on the request's store,
// the declared tip, the refs the base fetch requested and the scratch request that owns the
// store. Whoever receives it must release the request, or hand it on.
type fetchedPack struct {
	repo    *git.Repository
	tip     *object.Commit
	fetched map[string]bool
	req     *scratchRequest
}

// prepareFetchedPack is the read-only core of both preparations: base-ref validation, pack
// budget, base fetch, apply onto the request's store, tip lookup and the ci-config guard. It
// returns the repository and the tip commit so a caller can verify further, and the OPEN scratch
// request that backs them; it releases that request itself on every exit but the hand-off of
// that request: a failure, a failure the I/O latch converts (a success whose latch is set is not
// a success) and a panic. Nothing is sent.
func prepareFetchedPack(ctx context.Context, in packPrep) (fp *fetchedPack, err error) {
	for _, b := range in.BaseRefs {
		if !validRefUnder(b, "refs/heads/") && !validManagedRef(b) {
			return nil, ErrInvalidRef
		}
	}
	havePack := len(in.Pack) != 0
	if !havePack && !in.AllowEmptyPack {
		return nil, ErrPackInvalid
	}
	if havePack {
		if err := scanPackBudget(ctx, in.Pack); err != nil {
			return nil, err
		}
	}

	req, err := scratchFor(in.Scratch).begin()
	if err != nil {
		return nil, err
	}
	// The request is released on every exit except the hand-off at the final return: an error, an
	// outcome the latch converts, and a panic (a caller hook's, say), which unwinds with err still
	// nil and so cannot be told from a success by err alone.
	handed := false
	defer func() {
		if out, replaced := req.settle(err); replaced {
			fp, err = nil, out
		}
		if err != nil || !handed {
			req.release()
		}
	}()
	store := newRequestStore(req)

	repo, err := git.Init(store, nil)
	if err != nil {
		return nil, fmt.Errorf("pushbroker: init: %w", err)
	}
	remote, err := repo.CreateRemote(&config.RemoteConfig{Name: "origin", URLs: []string{in.CloneURL}})
	if err != nil {
		return nil, fmt.Errorf("pushbroker: create remote: %w", err)
	}
	auth := authFor(Options{Username: in.Username, PAT: in.PAT})

	want := map[string]string{}
	addHead := func(b string) {
		if b != "" {
			want["refs/heads/"+b] = "refs/remotes/origin/" + b
		}
	}
	workBranch, checkpointKey := checkpointNames(in.Branch, in.WorkBranch, in.CheckpointKey)
	addHead(workBranch)
	addHead(in.DefaultBranch)
	if checkpointKey != "" {
		want[checkpointRefPrefix+checkpointKey] = checkpointRefPrefix + checkpointKey
	}
	for _, b := range in.BaseRefs {
		if strings.HasPrefix(b, "refs/heads/") {
			want[b] = "refs/remotes/origin/" + strings.TrimPrefix(b, "refs/heads/")
		} else {
			want[b] = b
		}
	}
	for _, b := range in.ExtraBaseRefs {
		want[b] = b
	}
	// Refuse an origin whose discovery already exceeds the confirming read's cap,
	// before the caller can commit an invoke marker. This is point-in-time evidence:
	// a later remote ref change can still make send/read-back ambiguous.
	if in.CheckAdvertisement {
		if _, err := boundedRefTips(ctx, in.CloneURL, auth, nil); err != nil {
			return nil, err
		}
	}
	fetchStarted := time.Now()
	fetched, err := fetchWantedRefs(ctx, remote, auth, store, want)
	if err != nil {
		return nil, err
	}
	reportFetched(in.OnFetched, time.Since(fetchStarted), req.charged())
	if havePack {
		if err := applyWorkerPack(req, store, in.Pack); err != nil {
			return nil, fmt.Errorf("pushbroker: apply pack: %w", err)
		}
	}
	tip := plumbing.NewHash(in.Tip)
	tipCommit, err := object.GetCommit(repo.Storer, tip)
	if err != nil {
		if errors.Is(err, plumbing.ErrObjectNotFound) {
			return nil, ErrTipMissing
		}
		return nil, fmt.Errorf("pushbroker: read declared tip: %w", err)
	}
	if in.CIConfigGuard {
		if err := ciConfigGuard(ctx, repo, tipCommit, in.DefaultBranch, in.CIConfigPaths); err != nil {
			return nil, err
		}
	}
	handed = true
	return &fetchedPack{repo: repo, tip: tipCommit, fetched: fetched, req: req}, nil
}
