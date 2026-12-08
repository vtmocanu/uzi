package workersvc

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/operatorkey"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// codex_operator_fence_livedb_test.go is PRD #5028 M2 against a real Postgres: a granted recipient's Codex
// organization-funded source freezes mode operator_key with the custody identity, the claim delivers the
// organization key to a worker that advertises codex_provider_operator_v1 and to no other, and an ungranted
// or revoked selection is refused as not_granted (M1 read it as provider_missing). The fixtures below are the
// Codex twins of the Claude organization-funded ones (operator_provider_claim_helpers_livedb_test.go,
// operator_provider_freeze_grant_livedb_test.go), written beside them so the Claude callers are unchanged.
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via ./e2e/run-store-it.sh.

// codexOperatorModelMap is the model map of the Codex organization-funded fixtures.
const codexOperatorModelMap = `{"default":{"model":"gateway-default"}}`

// codexOperatorFloorCaps is the capability set of a worker from v0.87.0-rc.29 to rc.33: every Codex provider
// capability the claim needs except codex_provider_operator_v1, so a Codex organization key must never reach it.
var codexOperatorFloorCaps = []string{
	capability.RecoveryArchiveV1, capability.CredentialSwitchV1, capability.RepoAgentSourceV1,
	capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3, capability.CodexProviderV1,
}

// seedCodexOperatorDefinition creates an organization-funded Codex definition with one revision (the Codex
// profile at pvBase) and a sealed key, and registers its cleanup (Codex selections cleared first, since a
// selected definition cannot be deleted). The Codex twin of seedOperatorDefinition.
func seedCodexOperatorDefinition(t *testing.T, env codexTestEnv) uuid.UUID {
	t.Helper()
	p, err := env.q.InsertSharedOperatorModelProvider(env.ctx, store.InsertSharedOperatorModelProviderParams{Name: "codex-operator-" + uuid.NewString()[:8], Engine: harnessCodex})
	if err != nil {
		t.Fatalf("insert codex operator definition: %v", err)
	}
	t.Cleanup(func() {
		ctx := context.Background()
		if _, err := env.pool.Exec(ctx, `UPDATE users SET codex_provider_id = NULL, codex_provider_scope_id = NULL WHERE codex_provider_id = $1`, p.ID); err != nil {
			t.Errorf("clear forced Codex selections in cleanup: %v", err)
		}
		if _, err := env.pool.Exec(ctx, `DELETE FROM model_providers WHERE id = $1`, p.ID); err != nil {
			t.Errorf("delete codex operator definition in cleanup: %v", err)
		}
	})
	if err := env.q.InsertModelProviderRevision(env.ctx, store.InsertModelProviderRevisionParams{
		ProviderID: p.ID, Revision: 1, Protocol: "openai_responses", BaseUrl: pvBase, AuthStyle: "bearer", ModelMap: []byte(codexOperatorModelMap),
	}); err != nil {
		t.Fatalf("insert codex operator revision: %v", err)
	}
	sealed, err := operatorkey.Seal(env.box, p.ID, []byte("org-gw-key-"+uuid.NewString()))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := env.q.InsertOperatorProviderKey(env.ctx, store.InsertOperatorProviderKeyParams{ProviderID: p.ID, Ciphertext: sealed, SetBy: uuid.New()}); err != nil {
		t.Fatalf("insert codex operator custody row: %v", err)
	}
	return p.ID
}

// selectCodexSource points the user's Codex source at a shared definition by direct SQL (the select route is
// exercised by the handler tests) and makes Codex the user's default harness. The cleanup clears it first.
func selectCodexSource(t *testing.T, env codexTestEnv, userID, provider uuid.UUID) {
	t.Helper()
	env.exec(`UPDATE users SET codex_provider_id = $2, codex_provider_scope_id = '`+sharedScopeID+`', default_harness = 'codex' WHERE id = $1`, userID, provider)
	t.Cleanup(func() {
		if _, err := env.pool.Exec(context.Background(), `UPDATE users SET codex_provider_id = NULL, codex_provider_scope_id = NULL WHERE id = $1`, userID); err != nil {
			t.Errorf("clear the Codex source in cleanup: %v", err)
		}
	})
}

// newCodexOpClaim is the Codex twin of newOpClaim: a claim fixture whose owner selected a Codex
// organization-funded definition the owner is NOT yet granted, on a worker with the Codex provider set and
// without codex_provider_operator_v1, plus a native credential that a vendor fallback could use and a
// statement trace on the service.
func newCodexOpClaim(t *testing.T) *opClaim {
	t.Helper()
	pf := newPCFix(t)
	d := &opDef{t: t, env: pf.env, userID: pf.userID, op: seedCodexOperatorDefinition(t, pf.env)}
	d.replaceKey()
	selectCodexSource(t, pf.env, pf.userID, d.op)
	pf.env.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, pf.workerID, codexOperatorFloorCaps)
	vendor := pf.env.seedStaticAPIKey(t, pf.userID, "native-control-"+pf.userID.String(), "inert-native-control")
	pf.env.exec(`UPDATE user_secrets SET is_default=true WHERE id=$1`, vendor)
	f := &opClaim{pcFix: pf, d: d}
	f.trace = traceService(t, pf.env, pf.svc, false, nil)
	return f
}

// withOperatorCapability advertises codex_provider_operator_v1 on the fixture's worker.
func (f *opClaim) withOperatorCapability() {
	f.env.exec(`UPDATE workers SET protocol_capabilities = protocol_capabilities || $2 WHERE id = $1`, f.workerID,
		[]string{capability.CodexProviderOperatorV1})
}

// codexTask creates a dispatched Codex task run through the real creation path (the freeze).
func (f *opClaim) codexTask(t *testing.T) store.Run {
	t.Helper()
	created, err := f.svc.CreateTaskRun(f.env.ctx, f.userID, f.repoID, "codex organization task", "main", false, false, false, false, nil)
	if err != nil {
		t.Fatalf("CreateTaskRun on a granted Codex organization source: %v", err)
	}
	dispatched, err := f.svc.DispatchTaskRun(f.env.ctx, f.userID, created.ID)
	if err != nil || !dispatched.DispatchedAt.Valid {
		t.Fatalf("DispatchTaskRun: dispatched=%t err=%v", dispatched.DispatchedAt.Valid, err)
	}
	return mustRun(t, f.env, created.ID)
}

// wantCodexOperatorBound asserts the five binding columns of an organization-funded Codex run: the mode, the
// definition and revision, the custody row id (a tagged identity) and its key_rev, and no vendor credential.
func (f *opClaim) wantCodexOperatorBound(t *testing.T, run store.Run) {
	t.Helper()
	if !run.ModelProviderID.Valid || uuid.UUID(run.ModelProviderID.Bytes) != f.d.op ||
		!run.ModelProviderRevision.Valid || run.ModelProviderRevision.Int32 != 1 ||
		!run.ModelProviderKeyMode.Valid || run.ModelProviderKeyMode.String != providerKeyModeOperator ||
		!run.ModelProviderKeySecretID.Valid || uuid.UUID(run.ModelProviderKeySecretID.Bytes) != f.d.custody ||
		!run.ModelProviderKeyRev.Valid || run.ModelProviderKeyRev.Int64 != f.d.custRev {
		t.Fatalf("binding = %+v, want operator_key provider %s rev 1 custody %s key_rev %d", bindingOfRun(run), f.d.op, f.d.custody, f.d.custRev)
	}
	if run.Harness != harnessCodex || run.AnthropicSecretID.Valid || run.CodexSecretID.Valid || run.CredentialOverrideSecretID.Valid {
		t.Fatalf("an operator-bound Codex run must be codex with no vendor credential: harness=%q", run.Harness)
	}
}

// wantCodexOrgBinding asserts a delivered organization-funded Codex claim: a provider object carrying the
// organization key, no vendor token and no Codex account. Failure messages name only non-secret fields.
func wantCodexOrgBinding(t *testing.T, payload *ClaimPayload, d *opDef) {
	t.Helper()
	b := payload.Secrets.Provider
	if b == nil || payload.Secrets.AnthropicOAuthToken != "" || payload.Secrets.Codex != nil {
		t.Fatalf("secrets = (binding present %t, anthropic token present %t, codex account present %t), want a provider binding only",
			b != nil, payload.Secrets.AnthropicOAuthToken != "", payload.Secrets.Codex != nil)
	}
	if b.ProviderID != d.op.String() || b.Revision != 1 || b.Engine != harnessCodex || b.Protocol != "openai_responses" ||
		b.BaseURL != pvBase || b.AuthStyle != "bearer" || b.Credential != d.plain || b.ModelMap["default"].Model != "gateway-default" {
		t.Fatalf("binding = provider %s revision %d engine %q protocol %q base %q auth %q (credential matches %t), want the Codex organization key of %s",
			b.ProviderID, b.Revision, b.Engine, b.Protocol, b.BaseURL, b.AuthStyle, b.Credential == d.plain, d.op)
	}
}

// freezeOnTracedTx runs freezeProviderSource for the engine on a transaction of a test-owned pool that records
// every statement, and rolls the transaction back.
func freezeOnTracedTx(t *testing.T, env codexTestEnv, svc *Service, userID uuid.UUID, engine Harness) (providerSource, *queryTrace, error) {
	t.Helper()
	trace := &queryTrace{}
	cfg, err := pgxpool.ParseConfig(os.Getenv("UZI_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.Tracer = trace
	pool, err := pgxpool.NewWithConfig(env.ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	tx, err := pool.Begin(env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(env.ctx) }()
	src, err := svc.freezeProviderSource(env.ctx, tx, store.New(tx), userID, engine)
	return src, trace, err
}

// wantFreezeLockTookTheRow asserts the freeze lock ran once and found the selected row: it reads by the
// selection's identity, so a grant decision (or its absence) never makes it miss the definition.
func wantFreezeLockTookTheRow(t *testing.T, trace *queryTrace) {
	t.Helper()
	lock := trace.named("-- name: LockSelectedProviderForFreeze :one")
	if len(lock) != 1 || lock[0].tag != "SELECT 1" {
		t.Fatalf("LockSelectedProviderForFreeze trace = %+v, want exactly one statement that ended SELECT 1", lock)
	}
	if reads := trace.named("-- name: GetUserProviderSource :one"); len(reads) != 2 {
		t.Fatalf("GetUserProviderSource ran %d times, want 2 (the pre-lock read and the in-lock re-read)", len(reads))
	}
	if trace.mentionsOutside("model_provider_operator_keys", "-- name: GetUserProviderSource :one") {
		t.Fatal("the freeze read the organization key custody table outside the selected-source resolver")
	}
	if trace.anyMentions("ciphertext") {
		t.Fatal("the freeze named a ciphertext column")
	}
}

// TestCodexOperatorFreezeAndClaimLiveDB: the positive twin of the M1 fence. For a named grant and for all-users,
// the ungranted control is refused as not_granted (not provider_missing), and once granted the freeze binds
// operator_key through the identity-only lock (which takes the row), the task is created bound to the custody
// identity with no vendor credential, a worker without codex_provider_operator_v1 claims nothing and reads no
// sealed key, and a worker with it is delivered the organization key through exactly one sealed-key read.
func TestCodexOperatorFreezeAndClaimLiveDB(t *testing.T) {
	t.Run("namedGrant", func(t *testing.T) { testCodexOperatorFreezeAndClaim(t, false) })
	t.Run("allUsers", func(t *testing.T) { testCodexOperatorFreezeAndClaim(t, true) })
}

func testCodexOperatorFreezeAndClaim(t *testing.T, allUsers bool) {
	t.Helper()
	f := newCodexOpClaim(t)

	// The ungranted control: the selection is refused as not_granted for the definition, never as a missing one,
	// with no run row and a native credential available to fall back on.
	before := f.env.countRunsForUser(t, f.userID)
	_, err := f.svc.CreateTaskRun(f.env.ctx, f.userID, f.repoID, "ungranted", "main", false, false, false, false, nil)
	var unusable *ProviderSourceUnusableError
	if !isUnusable(err, SourceUnusableNotGranted) || !errors.As(err, &unusable) || unusable.ProviderID != f.d.op {
		t.Fatalf("public admission of an ungranted Codex organization source = %v, want not_granted for %s", err, f.d.op)
	}
	if f.env.countRunsForUser(t, f.userID) != before {
		t.Fatal("a refused creation inserted a run")
	}
	_, deniedTrace, err := freezeOnTracedTx(t, f.env, f.svc, f.userID, HarnessCodex)
	if !isUnusable(err, SourceUnusableNotGranted) {
		t.Fatalf("freeze of an ungranted Codex organization source = %v, want not_granted", err)
	}
	wantFreezeLockTookTheRow(t, deniedTrace)

	if allUsers {
		f.d.setAllUsers(true)
	} else {
		f.d.grant()
	}

	// The freeze of the granted source: the same lock, the same two reads, and a usable organization source.
	src, trace, err := freezeOnTracedTx(t, f.env, f.svc, f.userID, HarnessCodex)
	if err != nil {
		t.Fatalf("freeze of a granted Codex organization source: %v", err)
	}
	if !src.Operator || src.Engine != harnessCodex || src.ProviderID != f.d.op || src.Revision != 1 ||
		src.OperatorKeyID != f.d.custody || src.OperatorKeyRev != f.d.custRev || src.KeySecretID != uuid.Nil || src.KeyRev != 0 {
		t.Fatalf("frozen source = %+v, want the Codex organization source of %s with custody %s key_rev %d and no personal key", src, f.d.op, f.d.custody, f.d.custRev)
	}
	wantFreezeLockTookTheRow(t, trace)

	// Real creation binds the custody identity and no vendor credential, with the native credential present.
	run := f.codexTask(t)
	f.wantCodexOperatorBound(t, run)

	// The D4 worker floor: a worker without codex_provider_operator_v1 is delivered nothing. The run stays queued
	// (not parked, not stale) and no sealed key is read.
	payload, err := f.claim(t)
	if payload != nil || err != nil {
		t.Fatalf("claim on a worker without codex_provider_operator_v1 = delivered %t, error %v, want nothing claimed", payload != nil, err)
	}
	if r := mustRun(t, f.env, run.ID); r.Status != "queued" || r.HoldReason.Valid || r.ClaimGeneration != 0 {
		t.Fatalf("run after the refused claim: status=%s hold=%v claim_generation=%d, want queued, no hold, generation 0", r.Status, r.HoldReason, r.ClaimGeneration)
	}
	if n := sinkReads(f.trace); n != 0 {
		t.Fatalf("claim on a worker without codex_provider_operator_v1 read %d sealed keys, want zero", n)
	}

	// With the capability the claim delivers the organization key, through exactly one sealed-key read, and
	// never touches the per-user-key tables or the vendor credential.
	f.withOperatorCapability()
	payload, err = f.claim(t)
	if err != nil || payload == nil || payload.RunID != run.ID.String() {
		t.Fatalf("claim = (delivered %t, %v), want the organization-funded Codex run", payload != nil, err)
	}
	wantCodexOrgBinding(t, payload, f.d)
	if n := sinkReads(f.trace); n != 1 {
		t.Fatalf("sealed-key reads = %d, want exactly one open", n)
	}
	wantNoFallback(t, f.trace)
	claimed := mustRun(t, f.env, run.ID)
	if claimed.Status != "claimed" {
		t.Fatalf("status = %s, want claimed", claimed.Status)
	}
	f.wantNoVendorWrites(t, claimed)
	if claimed.CodexSecretID.Valid || claimed.CodexAuthMode.Valid || claimed.CodexMaterialRevision.Valid || len(claimed.CodexCapHash) != 0 {
		t.Fatalf("vendor authority on a Codex organization run: secret=%t auth=%t material=%t capability_hash=%t",
			claimed.CodexSecretID.Valid, claimed.CodexAuthMode.Valid, claimed.CodexMaterialRevision.Valid, len(claimed.CodexCapHash) != 0)
	}
	f.wantCodexOperatorBound(t, claimed)
}

// TestCodexOperatorRevokedBeforeClaimParksNotGrantedLiveDB: a Codex organization-funded run frozen while granted
// and revoked before its claim is delivered nothing, even to a capable worker: it parks on provider_not_granted
// and the sealed key is never read.
func TestCodexOperatorRevokedBeforeClaimParksNotGrantedLiveDB(t *testing.T) {
	f := newCodexOpClaim(t)
	f.withOperatorCapability()
	f.d.grant()
	run := f.codexTask(t)
	f.wantCodexOperatorBound(t, run)

	f.d.revoke()
	payload, err := f.claim(t)
	if payload != nil || err != nil {
		t.Fatalf("claim after the revoke = delivered %t, error %v, want an idle claim", payload != nil, err)
	}
	r := f.wantParked(t, run.ID, "provider_not_granted")
	if !r.ClaimReleasedAt.Valid {
		t.Fatal("the park must release the claim")
	}
	if n := sinkReads(f.trace); n != 0 {
		t.Fatalf("sealed-key reads = %d, want zero opens on a denial", n)
	}
	wantNoFallback(t, f.trace)
	f.wantCodexOperatorBound(t, r)
}
