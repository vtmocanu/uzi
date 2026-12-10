package workersvc

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// eval_operator_trial_claim_livedb_test.go is issue #4900's eval trial claim of an organization-funded
// (operator_key) candidate, exercised on Claude and Codex against a real Postgres, through the actual claim path (Claim, assembly,
// finisher, checkEvalProviderClaim). The oracles: the statement trace of the sealed-key read (one read per
// open), the settlements the finisher hands the eval trial settler, and a loopback gateway stub that counts
// the requests a worker could make with the delivered key (the test emulates the worker: a delivered payload
// makes exactly one request, no payload makes none). Skipped unless UZI_TEST_DATABASE_URL points at a
// throwaway Postgres; run via ./e2e/run-store-it.sh.

// evalFenceMarker is the trace marker of the definition-row fence, taken by the eval trial check and again by
// the finisher's final provider decision.
const evalFenceMarker = "-- name: LockOperatorBindingDefinitionForShareNowait"

// gatewayHit is one request the gateway stub received.
type gatewayHit struct{ authorization, apiKey string }

// evalGateway is a loopback stand-in for the organization's model gateway.
type evalGateway struct {
	srv  *httptest.Server
	base string // the stub URL as the allowlist and the revision carry it
	mu   sync.Mutex
	hits []gatewayHit
}

func newEvalGateway(t *testing.T) *evalGateway {
	t.Helper()
	g := &evalGateway{}
	g.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.mu.Lock()
		g.hits = append(g.hits, gatewayHit{authorization: r.Header.Get("Authorization"), apiKey: r.Header.Get("x-api-key")})
		g.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(g.srv.Close)
	base, err := providers.NormalizeBaseURL(g.srv.URL, true)
	if err != nil {
		t.Fatalf("normalize the gateway stub URL: %v", err)
	}
	g.base = base
	return g
}

func (g *evalGateway) requests() []gatewayHit {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]gatewayHit(nil), g.hits...)
}

// workerSends emulates the claiming worker: a delivered provider binding makes exactly one request to the
// gateway with the delivered key; no payload makes none.
func (g *evalGateway) workerSends(t *testing.T, payload *ClaimPayload) {
	t.Helper()
	if payload == nil || payload.Secrets.Provider == nil {
		return
	}
	b := payload.Secrets.Provider
	if b.BaseURL != g.base {
		t.Fatalf("delivered base URL = %q, want the gateway stub %q", b.BaseURL, g.base)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.srv.URL+"/v1/messages", strings.NewReader("{}"))
	if err != nil {
		t.Fatal(err)
	}
	if b.AuthStyle == "bearer" {
		req.Header.Set("Authorization", "Bearer "+b.Credential)
	} else {
		req.Header.Set("x-api-key", b.Credential)
	}
	resp, err := g.srv.Client().Do(req)
	if err != nil {
		t.Fatalf("worker request to the gateway stub: %v", err)
	}
	if err := resp.Body.Close(); err != nil {
		t.Errorf("close the stub response: %v", err)
	}
}

// wantRequests asserts how many requests the gateway received and, for a received one, that the key it
// carried is the organization key. Failure messages never print a key.
func (g *evalGateway) wantRequests(t *testing.T, n int, key string) {
	t.Helper()
	hits := g.requests()
	if len(hits) != n {
		t.Fatalf("gateway requests = %d, want %d", len(hits), n)
	}
	for _, h := range hits {
		if h.authorization != "Bearer "+key || h.apiKey != "" {
			t.Fatalf("a gateway request carried a key other than the organization key (authorization matches %t, x-api-key set %t)",
				h.authorization == "Bearer "+key, h.apiKey != "")
		}
	}
}

// evalSettlement is one call of the eval trial settler.
type evalSettlement struct{ status, reason string }

// opEvalClaim is an eval-trial claim fixture: a worker advertising claude_provider_v1 and eval_trial_v1, an
// organization-funded definition whose revision points at the gateway stub (the one allowlisted destination,
// the loopback flag set on this test's service only), the owner granted by name with all-users off, a decoy
// personal secret that shares the custody row's id, one admitted trial frozen at the custody row, and a
// statement trace on the service.
type opEvalClaim struct {
	*pcFix
	d       *opDef
	gw      *evalGateway
	trial   store.EvalTrial
	trace   *queryTrace
	settled []evalSettlement
}

func newOpEvalClaim(t *testing.T) *opEvalClaim {
	t.Helper()
	return newOpEvalClaimFor(t, harnessClaude)
}

func newOpEvalClaimFor(t *testing.T, engine string) *opEvalClaim {
	t.Helper()
	pf := newPCFix(t)
	enableEvalClaim(pf)
	// An organization-funded trial is claimable only by a worker that accepts a reclaim (issue #4900).
	pf.env.exec(`UPDATE workers SET protocol_capabilities = array_append(protocol_capabilities, $2) WHERE id = $1`,
		pf.workerID, capability.EvalTrialReclaimV1)
	d := newOpDefFor(t, pf.env, pf.userID, engine)
	model, decoyKind := "haiku", "anthropic_compatible_key"
	if engine == harnessCodex {
		model, decoyKind = "default", "openai_compatible_key"
		addOrganizationEvalCaps(pf)
	}
	gw := newEvalGateway(t)
	pf.env.exec(`UPDATE model_provider_revisions SET base_url = $2 WHERE provider_id = $1 AND revision = 1`, d.op, gw.base)
	pf.svc.p.ProviderAllowedBaseURLs = []string{gw.base}
	pf.svc.p.ProviderAllowLoopback = true
	f := &opEvalClaim{pcFix: pf, d: d, gw: gw}
	// The decoy is the fallback a wrong code path would find: the owner's own provider key, filed
	// under the SAME id as the organization custody row and for the same definition.
	pf.env.exec(`INSERT INTO user_secrets (id, user_id, kind, label, is_default, auto_eligible, ciphertext, sealed_with, provider_id, provider_scope_id)
	    VALUES ($1, $2, $5, $3, false, false, decode('01','hex'), 'master', $4, '00000000-0000-0000-0000-000000000000'::uuid)`,
		d.custody, pf.userID, "decoy-"+uuid.NewString(), d.op, decoyKind)
	d.grant()
	f.trial = admitEvalCandidateForClaim(t, pf.cdFix, store.CreateEvalCandidateParams{
		Label: "a", Harness: engine, Model: model, Effort: "medium", Trials: 1,
		ProviderID: pgconv.UUID(d.op), ProviderRevision: pgtype.Int4{Int32: 1, Valid: true},
		ProviderKeyMode: pgconv.TextOrNull(providerKeyModeOperator), ProviderKeySecretID: pgconv.UUID(d.custody),
		ProviderKeyRev: pgtype.Int8{Int64: d.custRev, Valid: true},
	})
	f.trace = traceService(t, pf.env, pf.svc, false, nil)
	pf.svc.SetEvalTrialSettler(f.settle)
	return f
}

// settle records the settlement and applies it the way the other eval claim tests' stub does.
func (f *opEvalClaim) settle(ctx context.Context, tx pgx.Tx, _ store.Worker, _ store.Eval, trial store.EvalTrial, run store.Run, status, reason string) error {
	f.settled = append(f.settled, evalSettlement{status: status, reason: reason})
	if _, err := tx.Exec(ctx, `UPDATE runs SET status = 'failed', failure_reason = $2,
	    finished_at = now(), claim_released_at = now() WHERE id = $1`, run.ID, reason); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `UPDATE eval_trials SET status = $2, finished_at = now(),
	    usage_finalized_at = now(), usage_snapshot = '{}', cost_status = 'unreported' WHERE id = $1`, trial.ID, status)
	return err
}

func (f *opEvalClaim) runID() uuid.UUID { return uuid.UUID(f.trial.RunID.Bytes) }

// claim is the worker's poll followed by the worker's request, if a payload came back.
func (f *opEvalClaim) claim(t *testing.T) (*ClaimPayload, error) {
	t.Helper()
	payload, err := f.svc.Claim(f.env.ctx, f.worker(t), nil)
	f.gw.workerSends(t, payload)
	return payload, err
}

// otherGrantee is a second user with a named grant on the definition (all-users stays off). A revoke of the
// owner must leave it granted.
func (f *opEvalClaim) otherGrantee(t *testing.T) *opDef {
	t.Helper()
	other := *f.d
	other.userID = f.env.seedUser(t)
	other.grant()
	return &other
}

func (f *opEvalClaim) wantStillGranted(t *testing.T, other *opDef) {
	t.Helper()
	granted, err := f.env.q.GetOperatorBindingGrant(f.env.ctx, store.GetOperatorBindingGrantParams{ProviderID: f.d.op, UserID: other.userID})
	if err != nil || !granted {
		t.Fatalf("the other grantee is granted = %t (%v), want still granted", granted, err)
	}
}

func (f *opEvalClaim) retire() {
	f.env.exec(`UPDATE model_providers SET retired_at = COALESCE(retired_at, now()) WHERE id = $1`, f.d.op)
}

// wantDelivered asserts the claim delivered the trial with the organization binding and no vendor credential.
func (f *opEvalClaim) wantDelivered(t *testing.T, payload *ClaimPayload, err error) {
	t.Helper()
	if err != nil || payload == nil {
		t.Fatalf("Claim = (delivered=%t, %v), want the trial", payload != nil, err)
	}
	if payload.RunID != f.runID().String() || payload.EvalTrial == nil {
		t.Fatalf("Claim delivered run %s (eval trial present %t), want the trial run %s", payload.RunID, payload.EvalTrial != nil, f.runID())
	}
	b := payload.Secrets.Provider
	if b == nil || payload.Secrets.AnthropicOAuthToken != "" || payload.Secrets.Codex != nil {
		t.Fatalf("secrets = (provider binding present %t, vendor token present %t, codex present %t), want the provider binding alone",
			b != nil, payload.Secrets.AnthropicOAuthToken != "", payload.Secrets.Codex != nil)
	}
	if b.KeyMode != providerKeyModeOperator || b.CustodyID != f.d.custody || b.KeyRev != f.d.custRev ||
		b.ProviderID != f.d.op.String() || b.Revision != 1 || b.BaseURL != f.gw.base || b.Credential != f.d.plain {
		t.Fatalf("binding = mode %q provider %s custody %s key_rev %d revision %d base %q (credential matches %t), want the organization binding of %s at %s",
			b.KeyMode, b.ProviderID, b.CustodyID, b.KeyRev, b.Revision, b.BaseURL, b.Credential == f.d.plain, f.d.op, f.gw.base)
	}
	run := mustRun(t, f.env, f.runID())
	if run.Status != "claimed" || len(f.settled) != 0 {
		t.Fatalf("after a delivery the run is %s with %d settlements, want claimed and none", run.Status, len(f.settled))
	}
	f.wantNoVendorWrites(t, run)
}

// wantRefused asserts a refused claim: nothing delivered, nothing sent to the gateway, and the trial settled
// exactly once as failed with reason (or "reason: detail"), the run failed with credential_unavailable and
// not parked, the claim released, and the eval stopped.
func (f *opEvalClaim) wantRefused(t *testing.T, payload *ClaimPayload, err error, reason string) {
	t.Helper()
	if err != nil || payload != nil {
		t.Fatalf("Claim = (delivered=%t, %v), want no delivery and no error", payload != nil, err)
	}
	f.gw.wantRequests(t, 0, f.d.plain)
	if len(f.settled) != 1 || f.settled[0].status != "failed" {
		t.Fatalf("settlements = %+v, want exactly one failed", f.settled)
	}
	got := f.settled[0].reason
	if got != reason && !strings.HasPrefix(got, reason+":") {
		t.Fatalf("settled reason = %q, want %q", got, reason)
	}
	run := mustRun(t, f.env, f.runID())
	if run.Status != "failed" || run.HoldReason.Valid || run.FailOrigin.String != "credential_unavailable" ||
		run.FailureReason.String != got || !run.ClaimReleasedAt.Valid {
		t.Fatalf("refused run: status=%s hold=%v origin=%q reason=%q released=%t, want failed, not parked, credential_unavailable with the settled reason, released",
			run.Status, run.HoldReason, run.FailOrigin.String, run.FailureReason.String, run.ClaimReleasedAt.Valid)
	}
	trial, terr := f.env.q.GetEvalTrialByRun(f.env.ctx, f.trial.RunID)
	eval, eerr := f.env.q.GetEvalForOwner(f.env.ctx, store.GetEvalForOwnerParams{ID: f.trial.EvalID, OwnerUserID: f.userID})
	if terr != nil || eerr != nil || trial.Status != "failed" || eval.Status != "failed" {
		t.Fatalf("trial = %q (%v), eval = %q (%v), want both failed", trial.Status, terr, eval.Status, eerr)
	}
	f.wantNoVendorWrites(t, run)
}

// wantContained asserts the claim never reached for the decoy or the vendor resolver: none of the per-user
// key or vendor statements ran, and no statement over the personal secrets received the custody id.
func (f *opEvalClaim) wantContained(t *testing.T) {
	t.Helper()
	wantNoFallback(t, f.trace)
	for _, name := range []string{"GetSecretEnablement", "GetDefaultUserSecretMeta", "GetUserSecretCiphertextByID"} {
		if f.trace.anyMentions("-- name: " + name + " ") {
			t.Fatalf("an organization-funded eval claim ran the personal-secret statement %s", name)
		}
	}
	if f.trace.argsMention("user_secrets", f.d.custody) {
		t.Fatal("a statement over the personal secrets received the custody id as an argument")
	}
}

// sinkOpens is how many sealed-key reads returned a row, so how many opens were attempted. A read that
// matched nothing (a rotated key) is a sink read with no open.
func sinkOpens(trace *queryTrace) int {
	n := 0
	for _, r := range trace.named(opSinkMarker) {
		if r.err == nil && r.tag == "SELECT 1" {
			n++
		}
	}
	return n
}

func TestEvalOperatorTrialClaimLiveDB(t *testing.T) {
	testEvalOperatorTrialClaim(t, harnessClaude)
}

func TestCodexOrganizationEvalTrialFencesLiveDB(t *testing.T) {
	testEvalOperatorTrialClaim(t, harnessCodex)
}

func testEvalOperatorTrialClaim(t *testing.T, engine string) {
	t.Helper()
	t.Run("granted", func(t *testing.T) {
		f := newOpEvalClaimFor(t, engine)
		payload, err := f.claim(t)
		f.wantDelivered(t, payload, err)
		if n := sinkReads(f.trace); n != 1 || sinkOpens(f.trace) != 1 {
			t.Fatalf("sealed-key reads = %d (%d matched), want exactly one open", n, sinkOpens(f.trace))
		}
		f.gw.wantRequests(t, 1, f.d.plain)
		f.wantContained(t)
		// Positive control for the argument trace: the custody id reached the sealed-key read, which does
		// not name the personal secrets.
		if !f.trace.argsMention("-- name: GetOperatorProviderKeyForClaim", f.d.custody) {
			t.Fatal("the argument trace did not see the custody id reach the sealed-key read")
		}
		trial, terr := f.env.q.GetEvalTrialByRun(f.env.ctx, f.trial.RunID)
		if terr != nil || trial.Status != "running" || !trial.WallDeadlineAt.Valid {
			t.Fatalf("trial = %q deadline stamped %t (%v), want running and stamped", trial.Status, trial.WallDeadlineAt.Valid, terr)
		}
	})

	t.Run("revoked before the claim", func(t *testing.T) {
		f := newOpEvalClaimFor(t, engine)
		other := f.otherGrantee(t)
		f.d.revoke()
		f.wantStillGranted(t, other)
		payload, err := f.claim(t)
		f.wantRefused(t, payload, err, "provider_not_granted")
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want zero opens on a preliminary denial", n)
		}
		f.wantContained(t)
	})

	// The revoke commits in claimHooks.afterAssembly, which runs with assembleClaim's result: the key is already
	// opened (the hook asserts it holds the known plaintext), so the finisher's final fence is the only check left
	// between the open and the delivery. A revoke at the end of the sealed-key statement would land before
	// operatorkey.Open and prove nothing about that fence. The hook lives on the Service the claim uses (f.svc);
	// the statement trace f.trace was bound to it by newOpEvalClaimFor.
	t.Run("revoked after the open", func(t *testing.T) {
		f := newOpEvalClaimFor(t, engine)
		other := f.otherGrantee(t)
		revoked := 0
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, assembled *ClaimPayload, assemblyErr error) {
			revoked++
			var b *ClaimProviderBinding
			if assembled != nil {
				b = assembled.Secrets.Provider
			}
			if assemblyErr != nil || b == nil || b.KeyMode != providerKeyModeOperator || b.CustodyID != f.d.custody || b.Credential != f.d.plain {
				t.Errorf("assembly before the revoke = (err %v, binding present %t), want the organization binding with its custody id and the opened key", assemblyErr, b != nil)
			}
			f.d.revoke()
		}}
		payload, err := f.claim(t)
		if revoked != 1 {
			t.Fatalf("the afterAssembly hook ran %d times, want once after the key was opened", revoked)
		}
		f.wantStillGranted(t, other)
		f.wantRefused(t, payload, err, "provider_not_granted")
		if n := sinkReads(f.trace); n != 1 || sinkOpens(f.trace) != 1 {
			t.Fatalf("sealed-key reads = %d (%d matched), want the one open assembly made before the revoke", n, sinkOpens(f.trace))
		}
		f.wantContained(t)
	})

	t.Run("key rotated between the identity check and the custody read", func(t *testing.T) {
		f := newOpEvalClaimFor(t, engine)
		rotated := 0
		f.svc.operatorGrantCheckHook = func(context.Context) { rotated++; f.d.replaceKey() }
		payload, err := f.claim(t)
		if rotated != 1 {
			t.Fatalf("the grant-check hook ran %d times, want 1", rotated)
		}
		f.wantRefused(t, payload, err, "provider_binding_stale")
		// The exact custody read ran once and matched nothing: no row came back, so nothing was opened.
		if reads, opens := sinkReads(f.trace), sinkOpens(f.trace); reads != 1 || opens != 0 {
			t.Fatalf("sealed-key reads = %d (%d matched), want one read that matched nothing and no open", reads, opens)
		}
		f.wantContained(t)
	})

	t.Run("key rotated before the claim", func(t *testing.T) {
		f := newOpEvalClaimFor(t, engine)
		f.d.replaceKey()
		payload, err := f.claim(t)
		f.wantRefused(t, payload, err, "provider_binding_stale")
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want zero opens on a stale identity", n)
		}
		f.wantContained(t)
	})

	t.Run("destination removed from the allowlist", func(t *testing.T) {
		f := newOpEvalClaimFor(t, engine)
		f.svc.p.ProviderAllowedBaseURLs = []string{pvBase}
		payload, err := f.claim(t)
		f.wantRefused(t, payload, err, "provider_destination_not_allowed")
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want zero opens on a destination denial", n)
		}
		f.wantContained(t)
	})

	t.Run("retired and granted", func(t *testing.T) {
		f := newOpEvalClaimFor(t, engine)
		f.retire()
		payload, err := f.claim(t)
		f.wantRefused(t, payload, err, EvalConfigurationInvalidated)
		// Retirement is no assembly refusal: the key was opened, and the eval trial check then invalidated the trial.
		if n := sinkReads(f.trace); n != 1 || sinkOpens(f.trace) != 1 {
			t.Fatalf("sealed-key reads = %d (%d matched), want the one open assembly made", n, sinkOpens(f.trace))
		}
		f.wantContained(t)
	})

	t.Run("revoked and retired", func(t *testing.T) {
		f := newOpEvalClaimFor(t, engine)
		other := f.otherGrantee(t)
		f.d.revoke()
		f.retire()
		f.wantStillGranted(t, other)
		payload, err := f.claim(t)
		// A recipient who lost access is told only that: the definition's retirement is not disclosed.
		f.wantRefused(t, payload, err, "provider_not_granted")
		if n := sinkReads(f.trace); n != 0 {
			t.Fatalf("sealed-key reads = %d, want zero opens on a preliminary denial", n)
		}
		f.wantContained(t)
	})

	t.Run("edit held briefly", func(t *testing.T) {
		f := newOpEvalClaimFor(t, engine)
		release := f.d.holdEdit()
		defer release()
		refused := 0
		var hook *opHookTracer
		// The statement hook fires once; re-arming it counts every refused fence attempt, and the edit ends
		// after the second.
		hook = &opHookTracer{prefix: evalFenceMarker, fn: func(err error) {
			if !isLockNotAvailable(err) {
				t.Errorf("a fence attempt under the held edit err = %v, want 55P03", err)
				return
			}
			refused++
			if refused == 2 {
				release()
				return
			}
			hook.fired = false
		}}
		f.trace = traceService(t, f.env, f.svc, false, hook)
		payload, err := f.claim(t)
		f.wantDelivered(t, payload, err)
		f.gw.wantRequests(t, 1, f.d.plain)
		var total, failed int
		for _, r := range f.trace.named(evalFenceMarker) {
			total++
			if r.err != nil {
				failed++
			}
		}
		// Two attempts end at the eval check's fence (55P03, the whole transaction retried); the third takes
		// the fence twice, once for the eval check and once for the finisher's final provider decision.
		if refused != 2 || failed != 2 || total != 4 {
			t.Fatalf("fence attempts = %d (%d refused, hook saw %d), want 4 with the first two refused", total, failed, refused)
		}
		if n := sinkReads(f.trace); n != 1 {
			t.Fatalf("sealed-key reads = %d, want the one assembly made before the retries", n)
		}
		f.wantContained(t)
	})

	t.Run("edit held past the budget", func(t *testing.T) {
		f := newOpEvalClaimFor(t, engine)
		release := f.d.holdEdit()
		defer release()
		defer func(d time.Duration) { finishRunClaimRetryDelay = d }(finishRunClaimRetryDelay)
		finishRunClaimRetryDelay = time.Millisecond
		payload, err := f.claim(t)
		if payload != nil || err != nil {
			t.Fatalf("Claim = (delivered=%t, %v), want no delivery and no error (the claim is released)", payload != nil, err)
		}
		var total, failed int
		for _, r := range f.trace.named(evalFenceMarker) {
			total++
			if r.err != nil {
				failed++
			}
		}
		if total != finishRunClaimAttempts || failed != finishRunClaimAttempts {
			t.Fatalf("fence attempts = %d (%d refused), want %d, all refused", total, failed, finishRunClaimAttempts)
		}
		if n := sinkReads(f.trace); n != 1 {
			t.Fatalf("sealed-key reads = %d, want the one assembly made before the retries", n)
		}
		f.gw.wantRequests(t, 0, f.d.plain)
		// A busy definition is not a configuration change: nothing settled, and the run goes back to the queue
		// at its generation (issue #4900) for a reclaim, with the trial and eval untouched. The full reclaim
		// path is TestEvalOperatorTrialReclaimLiveDB.
		run := mustRun(t, f.env, f.runID())
		trial, terr := f.env.q.GetEvalTrialByRun(f.env.ctx, f.trial.RunID)
		eval, eerr := f.env.q.GetEvalForOwner(f.env.ctx, store.GetEvalForOwnerParams{ID: f.trial.EvalID, OwnerUserID: f.userID})
		if len(f.settled) != 0 || run.Status != "queued" || run.ClaimGeneration != 1 || run.HoldReason.Valid || run.ClaimReleasedAt.Valid ||
			terr != nil || eerr != nil || trial.Status != "running" || eval.Status != "running" {
			t.Fatalf("after exhaustion: %d settlements, run %s generation %d (hold %v, released %t), trial %q (%v), eval %q (%v); want none, queued at 1, running, running",
				len(f.settled), run.Status, run.ClaimGeneration, run.HoldReason, run.ClaimReleasedAt.Valid, trial.Status, terr, eval.Status, eerr)
		}
		f.wantContained(t)
	})
}
