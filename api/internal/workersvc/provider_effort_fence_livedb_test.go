package workersvc

import (
	"context"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5115 D5/R1: the effort-gated final-delivery fence of the claim finishers, against a real Postgres.
// An effort-bearing provider claim takes the claimant's worker row under FOR SHARE NOWAIT (or reuses a FOR
// UPDATE it already holds) and refuses delivery when the registration no longer advertises
// provider_model_effort_v1; an effort-less claim keeps its path exactly. Statements are counted with a pgx
// QueryTracer on the pool the Service runs on (the claimStmtTracer technique), so every assertion is an exact
// count, never a timing. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres (run via
// ./e2e/run-store-it.sh).

// effortStmtTracer records the sqlc name of every named statement the pool runs, in order.
type effortStmtTracer struct {
	mu    sync.Mutex
	names []string
}

func (c *effortStmtTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if rest, ok := strings.CutPrefix(data.SQL, "-- name: "); ok {
		name, _, _ := strings.Cut(rest, " ")
		c.mu.Lock()
		c.names = append(c.names, name)
		c.mu.Unlock()
	}
	return ctx
}

func (c *effortStmtTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

func (c *effortStmtTracer) reset() {
	c.mu.Lock()
	c.names = nil
	c.mu.Unlock()
}

func (c *effortStmtTracer) count(name string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	n := 0
	for _, got := range c.names {
		if got == name {
			n++
		}
	}
	return n
}

// distinct is the sorted set of statement names seen since the last reset.
func (c *effortStmtTracer) distinct() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	seen := map[string]bool{}
	for _, n := range c.names {
		seen[n] = true
	}
	out := make([]string, 0, len(seen))
	for n := range seen {
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

const (
	// effortFenceMap is a Claude model map with one per-model effort; plainFenceMap is the same map without it.
	effortFenceMap = `{"opus":{"model":"corp-opus","effort":"high"},"sonnet":{"model":"corp-sonnet"},"haiku":{"model":"corp-haiku"}}`
	plainFenceMap  = pvDefaultMap
)

var (
	effortFenceCaps = []string{capability.RecoveryArchiveV1, capability.CredentialSwitchV1, capability.ClaudeProviderV1, capability.ProviderModelEffortV1}
	plainFenceCaps  = []string{capability.RecoveryArchiveV1, capability.CredentialSwitchV1, capability.ClaudeProviderV1}
)

// newEffortFix is a provider fixture whose Service runs on a traced pool and whose worker advertises
// provider_model_effort_v1.
func newEffortFix(t *testing.T) (*pcFix, *effortStmtTracer) {
	t.Helper()
	pf := newPCFix(t)
	tr := &effortStmtTracer{}
	pool, err := store.OpenPool(pf.env.ctx, os.Getenv("UZI_TEST_DATABASE_URL"), store.WithQueryTracer(tr))
	if err != nil {
		t.Fatalf("open traced pool: %v", err)
	}
	t.Cleanup(pool.Close)
	svc := New(store.New(pool), pf.env.box, testParams())
	svc.SetVault(pf.env.vlt)
	svc.SetTxBeginner(pool)
	svc.SetBackground(func(fn func()) { fn() })
	svc.p.ProviderAllowedBaseURLs = []string{pvBase}
	pf.svc = svc
	pf.setCaps(effortFenceCaps...)
	return pf, tr
}

// setCaps is what a (re-)registration does to the claimant's advertised capabilities.
func (pf *pcFix) setCaps(caps ...string) {
	pf.env.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, pf.workerID, caps)
}

// pinMap pins a queued provider-bound run to a new revision of its provider carrying rawMap.
func (pf *pcFix) pinMap(t *testing.T, runID uuid.UUID, rawMap string) {
	t.Helper()
	var next int32
	if err := pf.env.pool.QueryRow(pf.env.ctx, `SELECT COALESCE(max(revision), 0) + 1 FROM model_provider_revisions WHERE provider_id = $1`, pf.provider).Scan(&next); err != nil {
		t.Fatal(err)
	}
	if err := pf.env.q.InsertModelProviderRevision(pf.env.ctx, store.InsertModelProviderRevisionParams{
		ProviderID: pf.provider, Revision: next, Protocol: "anthropic_messages", BaseUrl: pvBase, AuthStyle: "bearer", ModelMap: []byte(rawMap),
	}); err != nil {
		t.Fatalf("insert revision %d: %v", next, err)
	}
	pf.env.exec(`UPDATE runs SET model_provider_revision = $2 WHERE id = $1`, runID, next)
}

func (pf *pcFix) runWithMap(t *testing.T, rawMap string) uuid.UUID {
	t.Helper()
	id := pf.run(t)
	pf.pinMap(t, id, rawMap)
	return id
}

func (pf *pcFix) chatWithMap(t *testing.T, rawMap string) uuid.UUID {
	t.Helper()
	id := pf.chat(t)
	pf.pinMap(t, id, rawMap)
	return id
}

// wantRequeued: the claim delivered nothing and the run is back at queued with no failure or hold.
func (pf *pcFix) wantRequeued(t *testing.T, id uuid.UUID, what string) {
	t.Helper()
	r := mustRun(t, pf.env, id)
	if r.Status != "queued" || r.HoldReason.Valid || r.FailureReason.Valid {
		t.Fatalf("%s: run %s status=%s hold=%v failure=%v, want queued with neither", what, id, r.Status, r.HoldReason, r.FailureReason)
	}
	pf.wantNoVendorWrites(t, r)
}

// wantStillClaimed: a finish that returned an error leaves the claimed row exactly as ClaimRun made it.
func (pf *pcFix) wantStillClaimed(t *testing.T, id uuid.UUID, what string) {
	t.Helper()
	if r := mustRun(t, pf.env, id); r.Status != "claimed" || r.HoldReason.Valid || r.FailureReason.Valid {
		t.Fatalf("%s: run %s status=%s hold=%v failure=%v, want claimed and untouched", what, id, r.Status, r.HoldReason, r.FailureReason)
	}
}

// holdWorkerRow takes the worker row in the given row-lock mode on its own session and returns the release.
func (pf *pcFix) holdWorkerRow(t *testing.T, mode string) func() {
	t.Helper()
	holder, err := pf.env.pool.Begin(pf.env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := holder.Exec(pf.env.ctx, `SELECT 1 FROM workers WHERE id = $1 FOR `+mode, pf.workerID); err != nil {
		_ = holder.Rollback(pf.env.ctx)
		t.Fatalf("hold the worker row FOR %s: %v", mode, err)
	}
	return func() { _ = holder.Rollback(pf.env.ctx) }
}

func fastFinishRetries(t *testing.T) {
	t.Helper()
	old := finishRunClaimRetryDelay
	finishRunClaimRetryDelay = time.Millisecond
	t.Cleanup(func() { finishRunClaimRetryDelay = old })
}

// A registration change that drops provider_model_effort_v1 between assembly and the finish decision is seen
// by the finisher: nothing is delivered and the claim settles transiently (run: requeued through the exact
// requeue; chat: through recoverClaimAssembly). The controls pin that the refusal is the effort fence and
// nothing else: the same claim delivers when the registration is unchanged, and an effort-less claim delivers
// despite the same change.
func TestProviderEffortFenceLateRegistrationChangeLiveDB(t *testing.T) {
	downgrade := func(pf *pcFix) *claimTestHooks {
		return &claimTestHooks{
			afterAssembly:     func(context.Context, store.Run, *ClaimPayload, error) { pf.setCaps(plainFenceCaps...) },
			afterChatAssembly: func(context.Context, store.Run) { pf.setCaps(plainFenceCaps...) },
		}
	}
	t.Run("issue run: refused at finish, requeued, no payload", func(t *testing.T) {
		pf, tr := newEffortFix(t)
		id := pf.runWithMap(t, effortFenceMap)
		pf.svc.claimHooks = downgrade(pf)
		p, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
		if err != nil || p != nil {
			t.Fatalf("Claim = (%v, %v), want no payload and no error", p != nil, err)
		}
		pf.wantRequeued(t, id, "effort-bearing run after the registration dropped the capability")
		if got := tr.count("LockWorkerForShareNoWait"); got != 1 {
			t.Fatalf("LockWorkerForShareNoWait executions = %d, want 1", got)
		}
	})
	t.Run("issue run: control, registration unchanged, delivers the effort", func(t *testing.T) {
		pf, _ := newEffortFix(t)
		pf.runWithMap(t, effortFenceMap)
		p, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
		if err != nil || p == nil || p.Secrets.Provider == nil || p.Secrets.Provider.ModelMap["opus"].Effort != "high" {
			t.Fatalf("Claim = (%+v, %v), want the effort-bearing binding delivered", p, err)
		}
	})
	t.Run("issue run: control, effort-less run delivers despite the same change", func(t *testing.T) {
		pf, tr := newEffortFix(t)
		pf.runWithMap(t, plainFenceMap)
		pf.svc.claimHooks = downgrade(pf)
		p, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
		if err != nil || p == nil || p.Secrets.Provider == nil {
			t.Fatalf("Claim = (%+v, %v), want delivered", p, err)
		}
		if got := tr.count("LockWorkerForShareNoWait"); got != 0 {
			t.Fatalf("LockWorkerForShareNoWait executions = %d, want 0 for an effort-less claim", got)
		}
	})
	t.Run("chat: refused at finish, requeued, no payload", func(t *testing.T) {
		pf, tr := newEffortFix(t)
		id := pf.chatWithMap(t, effortFenceMap)
		pf.svc.claimHooks = downgrade(pf)
		c, err := pf.svc.ClaimChat(pf.env.ctx, pf.worker(t))
		if err != nil || c != nil {
			t.Fatalf("ClaimChat = (%v, %v), want no payload and no error", c != nil, err)
		}
		pf.wantRequeued(t, id, "effort-bearing chat after the registration dropped the capability")
		if got := tr.count("LockWorkerForShareNoWait"); got != 1 {
			t.Fatalf("LockWorkerForShareNoWait executions = %d, want 1", got)
		}
	})
	t.Run("chat: control, registration unchanged, delivers the effort", func(t *testing.T) {
		pf, _ := newEffortFix(t)
		pf.chatWithMap(t, effortFenceMap)
		c, err := pf.svc.ClaimChat(pf.env.ctx, pf.worker(t))
		if err != nil || c == nil || c.Secrets.Provider == nil || c.Secrets.Provider.ModelMap["opus"].Effort != "high" {
			t.Fatalf("ClaimChat = (%+v, %v), want the effort-bearing binding delivered", c, err)
		}
	})
	t.Run("chat: control, effort-less chat delivers despite the same change", func(t *testing.T) {
		pf, tr := newEffortFix(t)
		pf.chatWithMap(t, plainFenceMap)
		pf.svc.claimHooks = downgrade(pf)
		c, err := pf.svc.ClaimChat(pf.env.ctx, pf.worker(t))
		if err != nil || c == nil || c.Secrets.Provider == nil {
			t.Fatalf("ClaimChat = (%+v, %v), want delivered", c, err)
		}
		if got := tr.count("LockWorkerForShareNoWait"); got != 0 {
			t.Fatalf("LockWorkerForShareNoWait executions = %d, want 0 for an effort-less chat", got)
		}
	})
}

// effortLessClaimStatements is the distinct set of named statements one effort-less, non-enrolled provider
// issue claim runs end to end (Service.Claim: the claim transaction, assembly and the finisher). It was recorded
// by running an effort-less claim through the same traced fixture on the tree before the effort fence existed
// (the commit that precedes the fence, exported to a scratch directory), and the fenced tree produces the
// identical set. The fence must add nothing to it for an effort-less claim.
var effortLessClaimStatements = []string{
	"ClaimRun", "GetActivePublicationResume", "GetLatestMemoryParkRelease", "GetModelProviderRevisionForOwner",
	"GetProviderBindingKeyByID", "GetRepoToolProfile", "GetRunClaimContext", "GetRunOwnedByWorkerForUpdate",
	"GetSemanticPlanning", "GetUserAttributionEnabled", "GetUserDefaultEffort", "GetUserHarnessModelDefaults",
	"GetUserPlanningClaude", "GetUserSecretCiphertextByID", "GetUserUsageReserve", "GetWorkerByID",
	"GetWorkerForUpdate", "HasQueuedRunForUser", "LatestBoundPrDescriptionVersionForRun", "ListClaimAgentTemplates",
	"ListRunEnvEffectiveForRun", "ListRunEnvEffectiveKeysForRun", "ListRunEnvRedactForRun", "ListRunEnvRedactKeysForRun",
	"ListRunSkillAllocations", "LockProviderBindingKeyForShareNowait", "LockProviderBindingRevisionForKeyShareNowait",
	"LockUserVaultStateForKeyShareNowait", "OptInRunFences", "RunHasGuardedInventoryHold",
}

// The effort-less claim runs zero LockWorkerForShareNoWait and no statement the pre-fence tree did not run; the
// effort-bearing claim adds exactly one LockWorkerForShareNoWait and nothing else.
func TestProviderEffortFenceAddsNoStatementToAnEffortLessClaimLiveDB(t *testing.T) {
	pf, tr := newEffortFix(t)
	pf.runWithMap(t, plainFenceMap)
	tr.reset()
	if p, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil); err != nil || p == nil {
		t.Fatalf("effort-less Claim = (%v, %v), want delivered", p != nil, err)
	}
	got := tr.distinct()
	t.Logf("effort-less claim statements: %q", got)
	if !slices.Equal(got, effortLessClaimStatements) {
		t.Fatalf("effort-less claim statement set = %q\nwant (recorded before the fence) %q", got, effortLessClaimStatements)
	}
	if tr.count("LockWorkerForShareNoWait") != 0 {
		t.Fatalf("an effort-less claim ran LockWorkerForShareNoWait")
	}

	pf2, tr2 := newEffortFix(t)
	pf2.runWithMap(t, effortFenceMap)
	tr2.reset()
	if p, err := pf2.svc.Claim(pf2.env.ctx, pf2.worker(t), nil); err != nil || p == nil {
		t.Fatalf("effort-bearing Claim = (%v, %v), want delivered", p != nil, err)
	}
	want := append(slices.Clone(effortLessClaimStatements), "LockWorkerForShareNoWait")
	sort.Strings(want)
	if got := tr2.distinct(); !slices.Equal(got, want) {
		t.Fatalf("effort-bearing claim statement set = %q, want the effort-less set plus LockWorkerForShareNoWait %q", got, want)
	}
	if n := tr2.count("LockWorkerForShareNoWait"); n != 1 {
		t.Fatalf("an effort-bearing claim ran LockWorkerForShareNoWait %d times, want 1", n)
	}
}

// Contention. The worker row lock is NOWAIT: a held conflicting lock is 55P03, which stays inside the finishers'
// bounded whole-transaction retry (finishRunClaimAttempts), delivers no payload and leaves the claim as ClaimRun
// made it (the sweeper's to requeue). FOR SHARE does not conflict with a FOR KEY SHARE holder. And an
// effort-less claim never asks for the row, so a holder of any mode cannot block it.
func TestProviderEffortFenceContentionLiveDB(t *testing.T) {
	fastFinishRetries(t)

	// holdAfterAssembly returns hooks that take the row lock once assembly finished, i.e. while only the
	// finisher is left to run, and the release func.
	holdAfter := func(pf *pcFix, mode string) (*claimTestHooks, func()) {
		var release func()
		hold := func() {
			if release == nil {
				release = pf.holdWorkerRow(t, mode)
			}
		}
		return &claimTestHooks{
			afterAssembly:     func(context.Context, store.Run, *ClaimPayload, error) { hold() },
			afterChatAssembly: func(context.Context, store.Run) { hold() },
		}, func() {
			if release != nil {
				release()
			}
		}
	}

	for _, lane := range []string{"issue run", "chat"} {
		claim := func(pf *pcFix) (delivered bool, err error) {
			if lane == "chat" {
				c, err := pf.svc.ClaimChat(pf.env.ctx, pf.worker(t))
				return c != nil, err
			}
			p, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
			return p != nil, err
		}
		seed := func(pf *pcFix, rawMap string) uuid.UUID {
			if lane == "chat" {
				return pf.chatWithMap(t, rawMap)
			}
			return pf.runWithMap(t, rawMap)
		}
		t.Run(lane+": effort-bearing, worker row held FOR NO KEY UPDATE", func(t *testing.T) {
			pf, tr := newEffortFix(t)
			id := seed(pf, effortFenceMap)
			hooks, release := holdAfter(pf, "NO KEY UPDATE")
			defer release()
			pf.svc.claimHooks = hooks
			delivered, err := claim(pf)
			if delivered || !isLockNotAvailable(err) {
				t.Fatalf("claim = (delivered=%v, %v), want (nothing, 55P03)", delivered, err)
			}
			if got := tr.count("LockWorkerForShareNoWait"); got != finishRunClaimAttempts {
				t.Fatalf("LockWorkerForShareNoWait attempts = %d, want %d (the bounded retry)", got, finishRunClaimAttempts)
			}
			pf.wantStillClaimed(t, id, "a contended effort-bearing finish")
		})
		t.Run(lane+": effort-bearing, worker row held FOR KEY SHARE does not block", func(t *testing.T) {
			pf, tr := newEffortFix(t)
			seed(pf, effortFenceMap)
			hooks, release := holdAfter(pf, "KEY SHARE")
			defer release()
			pf.svc.claimHooks = hooks
			delivered, err := claim(pf)
			if err != nil || !delivered {
				t.Fatalf("claim = (delivered=%v, %v), want delivered", delivered, err)
			}
			if got := tr.count("LockWorkerForShareNoWait"); got != 1 {
				t.Fatalf("LockWorkerForShareNoWait executions = %d, want 1", got)
			}
		})
		t.Run(lane+": effort-less, worker row held FOR UPDATE still delivers", func(t *testing.T) {
			pf, tr := newEffortFix(t)
			seed(pf, plainFenceMap)
			hooks, release := holdAfter(pf, "UPDATE")
			defer release()
			pf.svc.claimHooks = hooks
			delivered, err := claim(pf)
			if err != nil || !delivered {
				t.Fatalf("claim = (delivered=%v, %v), want delivered although the worker row is held FOR UPDATE", delivered, err)
			}
			if got := tr.count("LockWorkerForShareNoWait"); got != 0 {
				t.Fatalf("LockWorkerForShareNoWait executions = %d, want 0", got)
			}
		})
	}
}

// FOR SHARE is what makes the fence real: while an effort-bearing finish holds the worker row, a registration's
// UPDATE of protocol_capabilities waits (a lock_timeout here), so a registration change cannot slip between the
// capability read and the commit. An effort-less finish holds nothing, so the same UPDATE goes through.
func TestProviderEffortFenceBlocksRegistrationUntilCommitLiveDB(t *testing.T) {
	writeCaps := func(pf *pcFix) error {
		tx, err := pf.env.pool.Begin(pf.env.ctx)
		if err != nil {
			return err
		}
		defer func() { _ = tx.Rollback(pf.env.ctx) }()
		if _, err := tx.Exec(pf.env.ctx, `SET LOCAL lock_timeout = '300ms'`); err != nil {
			return err
		}
		if _, err := tx.Exec(pf.env.ctx, `UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, pf.workerID, plainFenceCaps); err != nil {
			return err
		}
		return tx.Commit(pf.env.ctx)
	}
	for _, tc := range []struct {
		name    string
		rawMap  string
		blocked bool
	}{{"effort-bearing", effortFenceMap, true}, {"effort-less", plainFenceMap, false}} {
		t.Run(tc.name, func(t *testing.T) {
			pf, _ := newEffortFix(t)
			pf.runWithMap(t, tc.rawMap)
			var writeErr error
			wrote := false
			pf.svc.claimHooks = &claimTestHooks{beforeFinishCommit: func(context.Context) error {
				wrote = true
				writeErr = writeCaps(pf)
				return nil
			}}
			p, err := pf.svc.Claim(pf.env.ctx, pf.worker(t), nil)
			if err != nil || p == nil {
				t.Fatalf("Claim = (%v, %v), want delivered", p != nil, err)
			}
			if !wrote {
				t.Fatal("the beforeFinishCommit seam never ran")
			}
			if tc.blocked != isLockNotAvailable(writeErr) || (!tc.blocked && writeErr != nil) {
				t.Fatalf("registration UPDATE during the %s finish: err = %v, want blocked=%v", tc.name, writeErr, tc.blocked)
			}
		})
	}
}
