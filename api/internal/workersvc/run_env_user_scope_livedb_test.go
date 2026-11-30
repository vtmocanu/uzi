package workersvc

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/runenv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/vault"
)

// PRD #4416 M4: user-scope delivery through the real claim path. The user scope is the rows with no
// repo (repo_id IS NULL) of the run owner; a repo variable of the same name wins, and the
// run_env_v2 capability gates every claim, placement and health read that would deliver one.
// Skipped unless UZI_TEST_DATABASE_URL is set; run via ./e2e/run-store-it.sh.

func (fx *reFix) sealUser(t *testing.T, varID uuid.UUID, rev int32, name string, secret bool, value string) store.InsertRunEnvVarParams {
	t.Helper()
	kind, err := runenv.AADFor(runenv.AADVersion2, fx.userID, runenv.ScopeUser, nil, secret, name, varID, rev)
	if err != nil {
		t.Fatal(err)
	}
	m, err := fx.env.vlt.Seal(fx.env.ctx, fx.userID, kind, []byte(value), vault.SealForUse)
	if err != nil {
		t.Fatal(err)
	}
	//nolint:gosec // G115: fixture values are a few bytes.
	valueBytes := int32(len(value))
	return store.InsertRunEnvVarParams{
		VarID: varID, UserID: fx.userID, Name: name, Secret: secret,
		Ciphertext: m.Ciphertext, SealedWith: m.SealedWith, ValueBytes: valueBytes, Rev: rev, AadVersion: runenv.AADVersion2,
	}
}

// putUser creates a user-scope variable (rev 1) and returns its var id.
func (fx *reFix) putUser(t *testing.T, name string, secret bool, value string) uuid.UUID {
	t.Helper()
	varID := uuid.New()
	if _, err := fx.env.q.InsertRunEnvVar(fx.env.ctx, fx.sealUser(t, varID, 1, name, secret, value)); err != nil {
		t.Fatalf("insert user %s: %v", name, err)
	}
	return varID
}

// rotateUser writes the next version of a live user-scope secret, retiring the previous one.
func (fx *reFix) rotateUser(t *testing.T, name, value string) {
	t.Helper()
	var varID uuid.UUID
	var rev int32
	if err := fx.env.pool.QueryRow(fx.env.ctx, `SELECT var_id, rev FROM run_env_vars
	    WHERE user_id=$1 AND repo_id IS NULL AND name=$2 AND retired_at IS NULL AND pending_delete_at IS NULL`,
		fx.userID, name).Scan(&varID, &rev); err != nil {
		t.Fatal(err)
	}
	fx.env.exec(`UPDATE run_env_vars SET retired_at = now() WHERE var_id=$1 AND rev=$2`, varID, rev)
	if _, err := fx.env.q.InsertRunEnvVar(fx.env.ctx, fx.sealUser(t, varID, rev+1, name, true, value)); err != nil {
		t.Fatal(err)
	}
}

// setRunEnvCaps replaces the fixture worker's run_env capabilities (and nothing else it reports).
func (fx *reFix) setRunEnvCaps(caps ...string) {
	fx.env.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, fx.workerID,
		append([]string{capability.CredentialSwitchV1}, caps...))
}

// placementAdmits reports whether fn_placement_admitting_workers lists the fixture worker for the run.
func (fx *reFix) placementAdmits(t *testing.T, runID uuid.UUID) bool {
	t.Helper()
	var n int
	if err := fx.env.pool.QueryRow(fx.env.ctx, `SELECT count(*) FROM runs r
 CROSS JOIN LATERAL fn_placement_admitting_workers(r, 'gpt-5', now(), now()-interval '2 minutes', interval '1 hour', false, ARRAY['gpt-5']::text[]) p
 WHERE r.id=$1 AND p.worker_id=$2`, runID, fx.workerID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n > 0
}

func (fx *reFix) healthMissing(t *testing.T, runID uuid.UUID) bool {
	t.Helper()
	missing, err := fx.env.q.RunEnvWorkerMissingForRun(fx.env.ctx, store.RunEnvWorkerMissingForRunParams{RunID: runID, UserID: fx.userID})
	if err != nil {
		t.Fatal(err)
	}
	return missing
}

// A v2 worker receives the user scope, a repo variable of the same name wins, and the receipts name
// the scope each delivered version came from.
func TestRunEnvUserScopeDeliveryAndPrecedenceLiveDB(t *testing.T) {
	fx := newREFix(t, true)
	fx.setRunEnvCaps(capability.RunEnvV1, capability.RunEnvV2)
	runID := fx.queuedRun(t, "issue")
	fx.putUser(t, "SHARED", false, "user-value")
	userOnly := fx.putUser(t, "ONLY_USER", true, envSecretValue("user"))
	fx.put(t, "SHARED", false, "repo-value")
	fx.put(t, "ONLY_REPO", false, "repo-only")

	p := fx.claim(t)
	if p == nil {
		t.Fatal("claim idle, want a payload")
	}
	got := runEnvByName(p)
	if len(p.Secrets.RunEnv) != 3 {
		t.Fatalf("run_env = %s, want SHARED (repo), ONLY_USER and ONLY_REPO", envShape(p.Secrets.RunEnv))
	}
	if got["SHARED"].Value != "repo-value" || got["SHARED"].Scope != runenv.ScopeRepo {
		t.Fatalf("SHARED = %s, want the repo value", envShape([]ClaimRunEnvVar{got["SHARED"]}))
	}
	if v := got["ONLY_USER"]; v.Scope != runenv.ScopeUser || v.Value != envSecretValue("user") || !v.Secret || v.VarID != userOnly.String() {
		t.Fatalf("ONLY_USER = %s", envShape([]ClaimRunEnvVar{v}))
	}
	if got["ONLY_REPO"].Scope != runenv.ScopeRepo {
		t.Fatalf("ONLY_REPO = %s", envShape([]ClaimRunEnvVar{got["ONLY_REPO"]}))
	}
	if len(p.Secrets.RunEnvRedact) != 0 {
		t.Fatalf("redact = %s, want none: the shadowed user SHARED was never delivered", redactShape(p.Secrets.RunEnvRedact))
	}
	receipts := fx.receipts(t, runID)
	scopes := map[string]string{}
	for _, r := range receipts {
		if _, dup := scopes[r.name]; dup {
			t.Fatalf("duplicate receipt for %q (a shadowed value was receipted): %v", r.name, receipts)
		}
		scopes[r.name] = r.scope
	}
	if len(receipts) != 3 || len(scopes) != 3 || scopes["SHARED"] != runenv.ScopeRepo || scopes["ONLY_USER"] != runenv.ScopeUser || scopes["ONLY_REPO"] != runenv.ScopeRepo {
		t.Fatalf("receipt scopes = %v", scopes)
	}
}

// Disabling a repo variable suppresses that name for the repo's runs: the user value is not
// delivered in its place.
func TestRunEnvUserScopeDisabledRepoVariableSuppressesLiveDB(t *testing.T) {
	fx := newREFix(t, true)
	fx.setRunEnvCaps(capability.RunEnvV1, capability.RunEnvV2)
	runID := fx.queuedRun(t, "issue")
	fx.putUser(t, "SHARED", false, "user-value")
	fx.put(t, "SHARED", false, "repo-value")
	if p := fx.claim(t); p == nil || runEnvByName(p)["SHARED"].Value != "repo-value" {
		t.Fatalf("first claim = %s", payloadShape(p))
	}
	fx.env.exec(`UPDATE run_env_vars SET disabled_at=now() WHERE user_id=$1 AND repo_id=$2 AND name='SHARED'`, fx.userID, fx.repoID)
	fx.requeue(runID)
	p := fx.claim(t)
	if p == nil {
		t.Fatal("second claim idle")
	}
	if len(p.Secrets.RunEnv) != 0 {
		t.Fatalf("run_env = %s, want nothing: the disabled repo SHARED still shadows the user one", envShape(p.Secrets.RunEnv))
	}
}

// One side deleted between claims: the next claim reflects it. Deleting the repo variable lets the
// user value through; deleting the user one while the repo one exists changes nothing.
func TestRunEnvUserScopeOneSideDeletedBetweenClaimsLiveDB(t *testing.T) {
	fx := newREFix(t, true)
	fx.setRunEnvCaps(capability.RunEnvV1, capability.RunEnvV2)
	runID := fx.queuedRun(t, "issue")
	fx.putUser(t, "SHARED", false, "user-value")
	fx.put(t, "SHARED", false, "repo-value")
	if p := fx.claim(t); p == nil || runEnvByName(p)["SHARED"].Scope != runenv.ScopeRepo {
		t.Fatalf("first claim = %s", payloadShape(p))
	}
	fx.env.exec(`DELETE FROM run_env_vars WHERE user_id=$1 AND repo_id=$2 AND name='SHARED'`, fx.userID, fx.repoID)
	fx.requeue(runID)
	p := fx.claim(t)
	if p == nil {
		t.Fatal("second claim idle")
	}
	if v := runEnvByName(p)["SHARED"]; len(p.Secrets.RunEnv) != 1 || v.Scope != runenv.ScopeUser || v.Value != "user-value" {
		t.Fatalf("after the repo delete run_env = %s, want the user value", envShape(p.Secrets.RunEnv))
	}
	fx.put(t, "SHARED", false, "repo-again")
	fx.env.exec(`DELETE FROM run_env_vars WHERE user_id=$1 AND repo_id IS NULL AND name='SHARED'`, fx.userID)
	fx.requeue(runID)
	p = fx.claim(t)
	if p == nil {
		t.Fatal("third claim idle")
	}
	if v := runEnvByName(p)["SHARED"]; len(p.Secrets.RunEnv) != 1 || v.Scope != runenv.ScopeRepo || v.Value != "repo-again" {
		t.Fatalf("after the user delete run_env = %s, want the repo value", envShape(p.Secrets.RunEnv))
	}
}

// A user secret delivered earlier and then shadowed by a new repo variable is no longer injected,
// and arrives in run_env_redact at the next claim so its value is still masked.
func TestRunEnvUserScopeShadowedSecretIsRedactedLiveDB(t *testing.T) {
	fx := newREFix(t, true)
	fx.setRunEnvCaps(capability.RunEnvV1, capability.RunEnvV2)
	runID := fx.queuedRun(t, "issue")
	userVar := fx.putUser(t, "TOKEN", true, envSecretValue("user"))
	if p := fx.claim(t); p == nil || runEnvByName(p)["TOKEN"].Scope != runenv.ScopeUser {
		t.Fatalf("first claim = %s", payloadShape(p))
	}
	fx.put(t, "TOKEN", true, envSecretValue("repo"))
	fx.requeue(runID)
	p := fx.claim(t)
	if p == nil {
		t.Fatal("second claim idle")
	}
	if v := runEnvByName(p)["TOKEN"]; len(p.Secrets.RunEnv) != 1 || v.Scope != runenv.ScopeRepo || v.Value != envSecretValue("repo") {
		t.Fatalf("run_env = %s, want the repo TOKEN", envShape(p.Secrets.RunEnv))
	}
	if len(p.Secrets.RunEnvRedact) != 1 || p.Secrets.RunEnvRedact[0].Value != envSecretValue("user") ||
		p.Secrets.RunEnvRedact[0].VarID != userVar.String() || p.Secrets.RunEnvRedact[0].Scope != runenv.ScopeUser {
		t.Fatalf("redact = %s, want the shadowed user value", redactShape(p.Secrets.RunEnvRedact))
	}
}

// A user-scope rotation between assembly and finish requeues the claim with nothing delivered.
func TestRunEnvUserScopeRotationRacingClaimRequeuesLiveDB(t *testing.T) {
	fx := newREFix(t, true)
	fx.setRunEnvCaps(capability.RunEnvV1, capability.RunEnvV2)
	runID := fx.queuedRun(t, "issue")
	fx.putUser(t, "ROT_KEY", true, envSecretValue("a"))
	fx.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
		if err != nil || p == nil {
			t.Fatalf("assembly = (%v, %v), want a payload", p != nil, err)
		}
		fx.rotateUser(t, "ROT_KEY", envSecretValue("b"))
	}}
	if p := fx.claim(t); p != nil {
		t.Fatalf("claim delivered %s, want a requeued claim", envShape(p.Secrets.RunEnv))
	}
	if r := mustRun(t, fx.env, runID); r.Status != "queued" || r.FailOrigin.Valid {
		t.Fatalf("status=%s fail=%v, want queued", r.Status, r.FailOrigin)
	}
	if rs := fx.receipts(t, runID); len(rs) != 0 {
		t.Fatalf("receipts = %+v, want none", rs)
	}
	fx.svc.claimHooks = nil
	fx.requeue(runID)
	p := fx.claim(t)
	if p == nil || runEnvByName(p)["ROT_KEY"].Rev != 2 {
		t.Fatalf("next claim = %s, want rev 2", payloadShape(p))
	}
}

// The owner's first user-scope variable, added after admission for a worker that reports only
// run_env_v1, never reaches that worker: caught at assembly when it lands before, and at finish
// (classified stale by the key comparison) when it lands after.
func TestRunEnvUserScopeFirstVariableForV1WorkerRequeuesLiveDB(t *testing.T) {
	t.Run("before assembly", func(t *testing.T) {
		fx := newREFix(t, true)
		runID := fx.queuedRun(t, "issue")
		var assemblyErr error
		fx.svc.claimHooks = &claimTestHooks{
			beforeAssembly: func(context.Context, store.Run) { fx.putUser(t, "FIRST_USER_VAR", false, "x") },
			afterAssembly:  func(_ context.Context, _ store.Run, _ *ClaimPayload, err error) { assemblyErr = err },
		}
		if p := fx.claim(t); p != nil {
			t.Fatalf("delivered %s", envShape(p.Secrets.RunEnv))
		}
		if !errors.Is(assemblyErr, errRunEnvCapabilityMissing) {
			t.Fatalf("assembly error = %v, want errRunEnvCapabilityMissing", assemblyErr)
		}
		if r := mustRun(t, fx.env, runID); r.Status != "queued" || r.FailOrigin.Valid {
			t.Fatalf("status=%s fail=%v, want queued", r.Status, r.FailOrigin)
		}
		if rs := fx.receipts(t, runID); len(rs) != 0 {
			t.Fatalf("receipts = %+v", rs)
		}
	})
	// The set changed after assembly, so the finish recompute classifies it errRunEnvStale (the key
	// comparison runs before the user-scope/v2 rule); the hook re-runs that recompute to assert it.
	t.Run("after assembly is classified stale", func(t *testing.T) {
		fx := newREFix(t, true)
		runID := fx.queuedRun(t, "issue")
		var decision error
		fx.svc.claimHooks = &claimTestHooks{afterAssembly: func(ctx context.Context, run store.Run, p *ClaimPayload, err error) {
			if err != nil || p == nil || p.runEnv == nil {
				t.Fatalf("assembly = (%v, %v)", p != nil, err)
			}
			fx.putUser(t, "FIRST_USER_VAR", false, "x")
			var cerr error
			decision, cerr = checkRunEnv(ctx, fx.env.q, run, p.runEnv, p.runEnv.epoch)
			if cerr != nil {
				t.Fatal(cerr)
			}
		}}
		if p := fx.claim(t); p != nil {
			t.Fatalf("delivered %s", envShape(p.Secrets.RunEnv))
		}
		if !errors.Is(decision, errRunEnvStale) {
			t.Fatalf("finish decision = %v, want errRunEnvStale", decision)
		}
		if r := mustRun(t, fx.env, runID); r.Status != "queued" {
			t.Fatalf("status=%s, want queued", r.Status)
		}
		if rs := fx.receipts(t, runID); len(rs) != 0 {
			t.Fatalf("receipts = %+v", rs)
		}
	})
}

// User-only variables: a worker that reports only run_env_v1 cannot claim the run, placement
// excludes it and health reports the missing worker; a v2 worker claims and receives scope "user".
// A repo-only run on the same v1 worker is unaffected.
func TestRunEnvUserScopeV1WorkerGatedClaimPlacementHealthLiveDB(t *testing.T) {
	fx := newREFix(t, true)
	runID := fx.queuedRun(t, "issue")
	fx.putUser(t, "USER_ONLY", false, "user-value")

	if fx.placementAdmits(t, runID) {
		t.Error("placement admits a run_env_v1 worker for a run with a user-scope variable")
	}
	if !fx.healthMissing(t, runID) {
		t.Error("health does not report a missing run_env worker while only a v1 worker is online")
	}
	if p := fx.claim(t); p != nil {
		t.Fatalf("a v1 worker claimed %s", envShape(p.Secrets.RunEnv))
	}
	if r := mustRun(t, fx.env, runID); r.Status != "queued" {
		t.Fatalf("status=%s, want the run left queued", r.Status)
	}

	fx.setRunEnvCaps(capability.RunEnvV1, capability.RunEnvV2)
	if !fx.placementAdmits(t, runID) {
		t.Error("placement excludes a run_env_v2 worker")
	}
	if fx.healthMissing(t, runID) {
		t.Error("health reports a missing run_env worker while a v2 worker is online")
	}
	p := fx.claim(t)
	if p == nil {
		t.Fatal("a v2 worker could not claim")
	}
	if v := runEnvByName(p)["USER_ONLY"]; len(p.Secrets.RunEnv) != 1 || v.Scope != runenv.ScopeUser || v.Value != "user-value" {
		t.Fatalf("run_env = %s, want USER_ONLY with scope user", envShape(p.Secrets.RunEnv))
	}
}

func TestRunEnvUserScopeRepoOnlyRunStillClaimableByV1WorkerLiveDB(t *testing.T) {
	fx := newREFix(t, true)
	runID := fx.queuedRun(t, "issue")
	fx.put(t, "REPO_ONLY", false, "repo-value")
	if !fx.placementAdmits(t, runID) || fx.healthMissing(t, runID) {
		t.Error("a run_env_v1 worker must keep placing and serving a repo-only run")
	}
	if p := fx.claim(t); p == nil || runEnvByName(p)["REPO_ONLY"].Scope != runenv.ScopeRepo {
		t.Fatalf("claim = %s", payloadShape(p))
	}
}

// With no capable worker at all, an effective user variable is health-missing and unplaceable; a
// run with nothing to deliver is not, whatever the worker reports.
func TestRunEnvUserScopeNoVariablesNoGateLiveDB(t *testing.T) {
	fx := newREFix(t, false)
	runID := fx.queuedRun(t, "issue")
	fx.putUser(t, "SHADOWED", false, "user-value")
	fx.put(t, "SHADOWED", false, "repo-value")
	fx.env.exec(`UPDATE run_env_vars SET disabled_at=now() WHERE user_id=$1 AND repo_id=$2 AND name='SHADOWED'`, fx.userID, fx.repoID)
	// The disabled repo variable shadows the user one: nothing is delivered, so no capability is needed.
	if !fx.placementAdmits(t, runID) || fx.healthMissing(t, runID) {
		t.Error("a run with nothing to deliver was gated on a run_env capability")
	}
	if p := fx.claim(t); p == nil || len(p.Secrets.RunEnv) != 0 {
		t.Fatalf("claim = %s, want a claim with no run_env", payloadShape(p))
	}

	// Deleting the repo variable un-shadows the user one: now something is effective, and a worker
	// with no run_env capability is health-missing and unplaceable.
	fx.env.exec(`DELETE FROM run_env_vars WHERE user_id=$1 AND repo_id=$2 AND name='SHADOWED'`, fx.userID, fx.repoID)
	if fx.placementAdmits(t, runID) {
		t.Error("placement admits a worker with no run_env capability for an effective user variable")
	}
	if !fx.healthMissing(t, runID) {
		t.Error("health does not report a missing run_env worker for an effective user variable")
	}
}

// Lanes that never receive variables get none even with user variables present.
func TestRunEnvUserScopeExcludedLanesGetNothingLiveDB(t *testing.T) {
	fx := newREFix(t, true)
	fx.setRunEnvCaps(capability.RunEnvV1, capability.RunEnvV2)
	fx.putUser(t, "USER_ONLY", false, "user-value")
	fx.putUser(t, "USER_SECRET", true, envSecretValue("u"))
	wkr := fx.worker(t)
	base := mustRun(t, fx.env, fx.queuedRun(t, "issue"))
	for _, c := range []struct {
		name string
		mod  func(*store.Run)
		want bool
	}{
		{"issue", func(*store.Run) {}, true},
		{"task review", func(r *store.Run) { r.Kind = "task"; r.ReviewTargetRunID = pgtype.UUID{Bytes: uuid.New(), Valid: true} }, false},
		{"isolated", func(r *store.Run) { r.EgressProfileID = pgtype.UUID{Bytes: uuid.New(), Valid: true} }, false},
		{"chat", func(r *store.Run) { r.Kind = "chat" }, false},
		{"judge", func(r *store.Run) { r.Kind = "judge" }, false},
		{"job", func(r *store.Run) { r.Kind = "job" }, false},
		{"cross_check child", func(r *store.Run) { r.Kind = "cross_check" }, false},
	} {
		run := base
		c.mod(&run)
		p := &ClaimPayload{}
		if err := fx.svc.attachRunEnv(fx.env.ctx, wkr, run, p); err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		// Exactly both variables on the issue lane, exactly none on an excluded one.
		wantN := 0
		if c.want {
			wantN = 2
		}
		if len(p.Secrets.RunEnv) != wantN {
			t.Errorf("%s: delivered=%d, want %d", c.name, len(p.Secrets.RunEnv), wantN)
		}
		if (p.runEnv != nil) != c.want {
			t.Errorf("%s: snapshot=%v, want %v", c.name, p.runEnv != nil, c.want)
		}
		if !c.want && len(p.Secrets.RunEnvRedact) != 0 {
			t.Errorf("%s: redact = %s, want none", c.name, redactShape(p.Secrets.RunEnvRedact))
		}
	}
}
