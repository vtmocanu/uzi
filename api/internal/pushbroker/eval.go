package pushbroker

import (
	"bytes"
	"context"
	"errors"
	"regexp"
	"strings"
	"sync/atomic"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp"
	"github.com/go-git/go-git/v5/plumbing/protocol/packp/capability"
	"github.com/go-git/go-git/v5/plumbing/storer"
	"github.com/go-git/go-git/v5/plumbing/transport"
	"github.com/google/uuid"
	"github.com/vtmocanu/uzi/api/internal/evalartifact"
)

const evalRefPrefix = "refs/heads/uzi/eval/"

var evalRefPattern = regexp.MustCompile(`^` + evalRefPrefix + `([0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12})/[0-9a-f]{32}$`)

func validEvalRef(ref string) bool {
	parts := evalRefPattern.FindStringSubmatch(ref)
	return parts != nil && parts[1] != uuid.Nil.String()
}

// EvalCreateOptions binds a server-selected repository and ref to one frozen artifact.
type EvalCreateOptions struct {
	CloneURL, Username, PAT      string
	Ref, TargetBranch            string // Ref is full; TargetBranch is short.
	BaseSHA, TreeSHA, NeutralSHA string
	Patch, Pack                  []byte
	CIConfigPaths                []string
}

// PreparedEvalCreate is an opaque, single-use authorization for the exact prepared pack.
type PreparedEvalCreate struct {
	remote      ListRefsOptions
	ref, target plumbing.ReferenceName
	tip, live   plumbing.Hash
	pack        []byte
	sent        *atomic.Bool
}

func (p *PreparedEvalCreate) Ref() string           { return p.ref.String() }
func (p *PreparedEvalCreate) Tip() string           { return p.tip.String() }
func (p *PreparedEvalCreate) LiveTargetTip() string { return p.live.String() }

type EvalCreateOutcome uint8

const (
	EvalCreateUnknown EvalCreateOutcome = iota
	EvalCreateAcknowledged
	EvalCreateAmbiguousSameTip
	EvalCreateForeignTip
	EvalCreateRefused
	EvalCreatePreSend               // Receive discovery failed before sending an update.
	EvalCreatePreexistingSameTip    // Receive discovery found the intended tip before any update.
	EvalCreatePreexistingForeignTip // Receive discovery found a foreign tip before any update.
)

var (
	ErrEvalCreateUnknown = errors.New("pushbroker: eval create outcome unknown")
	ErrEvalCreateRefused = errors.New("pushbroker: eval create refused")
	ErrEvalTargetMoved   = errors.New("pushbroker: eval target moved after preparation")
	ErrEvalDeleteUnknown = errors.New("pushbroker: eval deletion not confirmed")
	ErrEvalForeignTip    = errors.New("pushbroker: eval ref has a different tip")
)

// ErrEvalSnapshotRead marks unavailable or incomplete snapshots for the eval
// CI-config guard.
var ErrEvalSnapshotRead = errors.New("pushbroker: eval snapshot read failed")

func validEvalEndpoint(url string) bool {
	ep, err := transport.NewEndpoint(url)
	if err != nil || ep.User != "" || ep.Password != "" {
		return false
	}
	return ep.Protocol == "https" || ep.Protocol == "http"
}

// PrepareEvalCreate performs only reads. Both protected-path comparisons are
// mandatory, and a later send rechecks live-target identity before invoking CAS.
func PrepareEvalCreate(ctx context.Context, o EvalCreateOptions) (*PreparedEvalCreate, error) {
	ctx, cancel := context.WithTimeout(WithoutRedirects(ctx), maxCreateRefDuration)
	defer cancel()
	target := plumbing.ReferenceName("refs/heads/" + o.TargetBranch)
	ref := plumbing.ReferenceName(o.Ref)
	if !validEvalEndpoint(o.CloneURL) || !validEvalRef(o.Ref) || !validRefUnder(target.String(), "refs/heads/") ||
		strings.HasPrefix(target.String(), evalRefPrefix) || !evalObjectID(o.BaseSHA) || !evalObjectID(o.TreeSHA) || !evalObjectID(o.NeutralSHA) {
		return nil, ErrInvalidRef
	}
	if len(o.Patch) > evalartifact.MaxPatchBytes || len(o.Pack) > evalartifact.MaxPackBytes {
		return nil, evalartifact.ErrTooLarge
	}
	pack := bytes.Clone(o.Pack)
	globs := append([]string{".github/workflows", ".github/workflows/**"}, o.CIConfigPaths...)
	match, _, err := newCIConfigMatcher(globs)
	if err != nil {
		return nil, ErrCIConfigGuard
	}
	remote := ListRefsOptions{CloneURL: o.CloneURL, Username: o.Username, PAT: o.PAT}
	auth := authFor(Options{Username: o.Username, PAT: o.PAT})
	var discovery evalUploadTransport
	tips, err := evalAdvertisedRefs(ctx, o.CloneURL, auth, &discovery)
	if err != nil {
		return nil, err
	}
	if _, exists := tips[o.Ref]; exists {
		return nil, ErrRefExists
	}
	if tips[target.String()].IsZero() {
		return nil, errors.Join(ErrCIConfigGuard, ErrSourceMissing)
	}
	base, live := plumbing.NewHash(o.BaseSHA), tips[target.String()]
	baseObjects, err := fetchEvalSnapshot(ctx, o.CloneURL, auth, base)
	if err != nil {
		return nil, errors.Join(ErrCIConfigGuard, ErrEvalSnapshotRead, &safeReportError{text: "pushbroker: eval pinned snapshot fetch failed", cause: err})
	}
	baseCommit, err := object.GetCommit(baseObjects, base)
	if err != nil {
		return nil, errors.Join(ErrCIConfigGuard, ErrEvalSnapshotRead, ErrSourceMissing)
	}
	candidate, err := evalartifact.VerifyPublication(ctx, evalartifact.Publication{
		BaseSHA: o.BaseSHA, TreeSHA: o.TreeSHA, NeutralSHA: o.NeutralSHA, Patch: o.Patch, Pack: pack, PAT: o.PAT,
	}, baseObjects)
	if err != nil {
		return nil, err
	}
	tree := plumbing.NewHash(o.TreeSHA)
	combined := evalObjectFallback{EncodedObjectStorer: candidate, secondary: baseObjects}
	if err := ciConfigTreeGuard(ctx, combined, tree, baseCommit.TreeHash, match); err != nil {
		return nil, err
	}
	if live != base {
		liveObjects, err := fetchEvalSnapshot(ctx, o.CloneURL, auth, live)
		if err != nil {
			return nil, errors.Join(ErrCIConfigGuard, ErrEvalSnapshotRead, &safeReportError{text: "pushbroker: eval live snapshot fetch failed", cause: err})
		}
		liveCommit, err := object.GetCommit(liveObjects, live)
		if err != nil {
			return nil, errors.Join(ErrCIConfigGuard, ErrEvalSnapshotRead, ErrSourceMissing)
		}
		if err := ciConfigTreeGuard(ctx, evalObjectFallback{EncodedObjectStorer: combined, secondary: liveObjects}, tree, liveCommit.TreeHash, match); err != nil {
			return nil, err
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return &PreparedEvalCreate{remote: remote, ref: ref, target: target, tip: plumbing.NewHash(o.NeutralSHA),
		live: live, pack: pack, sent: new(atomic.Bool)}, nil
}

func evalObjectID(sha string) bool { return isObjectID(sha) && !plumbing.NewHash(sha).IsZero() }

// ReadEvalTip reads only the exact reserved ref, with bounded discovery.
func ReadEvalTip(ctx context.Context, o ListRefsOptions, ref string) (string, bool, error) {
	if !validEvalRef(ref) {
		return "", false, ErrInvalidRef
	}
	tips, err := readEvalRefs(ctx, o)
	if err != nil {
		return "", false, err
	}
	id, present := tips[ref]
	if !present {
		return "", false, nil
	}
	if id.IsZero() {
		return "", false, ErrInvalidRef
	}
	return id.String(), true, nil
}

type EvalDraftTips struct {
	Source, Target string
}

// ReadEvalDraftTips observes the reserved source and live target in one bounded
// ref advertisement, so the final source check does not precede a second read.
func ReadEvalDraftTips(ctx context.Context, o ListRefsOptions, source, target string) (EvalDraftTips, error) {
	if !validEvalRef(source) || !validRefUnder(target, "refs/heads/") || strings.HasPrefix(target, evalRefPrefix) {
		return EvalDraftTips{}, ErrInvalidRef
	}
	tips, err := readEvalRefs(ctx, o)
	if err != nil {
		return EvalDraftTips{}, err
	}
	return EvalDraftTips{Source: tips[source].String(), Target: tips[target].String()}, nil
}

func readEvalRefs(ctx context.Context, o ListRefsOptions) (map[string]plumbing.Hash, error) {
	if !validEvalEndpoint(o.CloneURL) {
		return nil, ErrInvalidRef
	}
	ctx, cancel := context.WithTimeout(WithoutRedirects(ctx), 5*time.Second)
	defer cancel()
	return evalAdvertisedRefs(ctx, o.CloneURL, authFor(Options{Username: o.Username, PAT: o.PAT}), nil)
}

// SendEvalCreate invokes at most one zero-old-tip CAS. Readback at the same tip
// after an unacknowledged command is distinguishable from a confirmed create.
func SendEvalCreate(ctx context.Context, p *PreparedEvalCreate) (EvalCreateOutcome, error) {
	if p == nil || p.sent == nil || !p.sent.CompareAndSwap(false, true) {
		return EvalCreateUnknown, ErrInvalidRef
	}
	ctx, cancel := context.WithTimeout(WithoutRedirects(ctx), maxCreateRefDuration)
	defer cancel()
	sendCtx, stopSend := context.WithTimeout(ctx, 20*time.Second)
	defer stopSend()
	raw := &rawReport{ref: p.Ref()}
	sess, adv, err := openPrereqReceive(sendCtx, p.remote.CloneURL,
		authFor(Options{Username: p.remote.Username, PAT: p.remote.PAT}), raw)
	if err != nil {
		return EvalCreatePreSend, &safeReportError{text: "pushbroker: eval receive discovery failed", cause: err}
	}
	if current, exists := adv.References[p.Ref()]; exists {
		err := sess.Close()
		if current == p.tip {
			return EvalCreatePreexistingSameTip, err
		}
		return EvalCreatePreexistingForeignTip, errors.Join(ErrEvalForeignTip, err)
	}
	if adv.References[p.target.String()] != p.live {
		return EvalCreateRefused, errors.Join(ErrEvalTargetMoved, sess.Close())
	}
	if !adv.Capabilities.Supports(capability.ReportStatus) {
		return EvalCreateRefused, errors.Join(ErrEvalCreateRefused, sess.Close())
	}
	res, pushErr := receiveObservedPack(sendCtx, sess, createRefRequest(adv.Capabilities, p.ref, p.tip, p.pack), raw)
	pushErr = errors.Join(pushErr, sess.Close())
	stopSend()
	tip, present, readErr := ReadEvalTip(ctx, p.remote, p.Ref())
	switch {
	case readErr != nil:
		return EvalCreateUnknown, errors.Join(ErrEvalCreateUnknown, pushErr, readErr)
	case present && tip != p.Tip():
		return EvalCreateForeignTip, ErrEvalForeignTip
	case present && res.success && pushErr == nil:
		return EvalCreateAcknowledged, nil
	case present:
		return EvalCreateAmbiguousSameTip, nil
	case res.rejected:
		return EvalCreateRefused, errors.Join(ErrEvalCreateRefused, pushErr)
	default:
		return EvalCreateUnknown, errors.Join(ErrEvalCreateUnknown, pushErr)
	}
}

// DeleteEvalRef issues one compare-and-swap against persisted ownership evidence.
// It succeeds on confirmed absence and preserves a foreign tip.
func DeleteEvalRef(ctx context.Context, o DeleteOptions) error {
	if !validEvalRef(o.Ref) || !validEvalEndpoint(o.CloneURL) || !evalObjectID(o.ExpectedOldTip) {
		return ErrInvalidRef
	}
	ctx, cancel := context.WithTimeout(WithoutRedirects(ctx), maxDeleteDuration)
	defer cancel()
	remote := ListRefsOptions{CloneURL: o.CloneURL, Username: o.Username, PAT: o.PAT}
	tip, present, err := ReadEvalTip(ctx, remote, o.Ref)
	if err != nil || !present {
		return err
	}
	if tip != o.ExpectedOldTip {
		return ErrEvalForeignTip
	}
	sendCtx, stopSend := context.WithTimeout(ctx, 15*time.Second)
	defer stopSend()
	raw := &rawReport{ref: o.Ref}
	sess, adv, err := openPrereqReceive(sendCtx, o.CloneURL, authFor(Options{Username: o.Username, PAT: o.PAT}), raw)
	if err != nil {
		return &safeReportError{text: "pushbroker: eval delete discovery failed", cause: err}
	}
	old := plumbing.NewHash(o.ExpectedOldTip)
	var pushErr error
	if adv.References[o.Ref] == old {
		req := packp.NewReferenceUpdateRequestFromCapabilities(adv.Capabilities)
		req.Commands = []*packp.Command{{Name: plumbing.ReferenceName(o.Ref), Old: old, New: plumbing.ZeroHash}}
		_, pushErr = receiveObservedPack(sendCtx, sess, req, raw)
	}
	pushErr = errors.Join(pushErr, sess.Close())
	stopSend()
	tip, present, err = ReadEvalTip(ctx, remote, o.Ref)
	switch {
	case err != nil:
		return errors.Join(ErrEvalDeleteUnknown, pushErr, err)
	case !present:
		return nil
	case tip != o.ExpectedOldTip:
		return ErrEvalForeignTip
	default:
		return errors.Join(ErrEvalDeleteUnknown, pushErr)
	}
}

// evalAdvertisedRefs consumes only a successfully decoded advertisement. An
// empty-remote error is insufficient evidence for custody reconciliation.
func evalAdvertisedRefs(ctx context.Context, url string, auth transport.AuthMethod, upload *evalUploadTransport) (_ map[string]plumbing.Hash, err error) {
	defer func() {
		if err != nil {
			err = &safeReportError{text: "pushbroker: eval upload discovery failed", cause: upload.failure(err)}
		}
	}()
	sess, err := openBoundedUpload(ctx, url, auth, upload.wrap)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, sess.Close()) }()
	adv, err := sess.AdvertisedReferencesContext(ctx)
	if err != nil {
		return nil, err
	}
	return adv.References, ctx.Err()
}

type evalObjectFallback struct {
	storer.EncodedObjectStorer
	secondary storer.EncodedObjectStorer
}

func (s evalObjectFallback) EncodedObject(kind plumbing.ObjectType, id plumbing.Hash) (plumbing.EncodedObject, error) {
	o, err := s.EncodedObjectStorer.EncodedObject(kind, id)
	if errors.Is(err, plumbing.ErrObjectNotFound) {
		return s.secondary.EncodedObject(kind, id)
	}
	return o, err
}
