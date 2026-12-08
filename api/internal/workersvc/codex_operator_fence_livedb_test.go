package workersvc

import (
	"errors"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func TestCodexOperatorFreezeAndClaimRefusedLiveDB(t *testing.T) {
	t.Run("namedGrant", func(t *testing.T) { testCodexOperatorFreezeAndClaim(t, false) })
	t.Run("allUsers", func(t *testing.T) { testCodexOperatorFreezeAndClaim(t, true) })
}

func testCodexOperatorFreezeAndClaim(t *testing.T, allUsers bool) {
	t.Helper()
	f := newOpClaim(t)
	if allUsers {
		f.env.exec(`UPDATE model_providers SET operator_all_users=true WHERE id=$1`, f.d.op)
	} else {
		f.d.grant()
	}
	f.env.exec(`DELETE FROM model_provider_revisions WHERE provider_id = $1`, f.d.op)
	f.env.exec(`UPDATE model_providers SET engine = 'codex' WHERE id = $1`, f.d.op)
	f.env.exec(`INSERT INTO model_provider_revisions (provider_id, revision, engine, protocol, base_url, auth_style, model_map)
		VALUES ($1, 1, 'codex', 'openai_responses', $2, 'bearer', '{"default":{"model":"gateway-default"}}')`, f.d.op, pvBase)
	f.env.exec(`UPDATE users SET codex_provider_id = $2, codex_provider_scope_id = '`+sharedScopeID+`', default_harness='codex' WHERE id = $1`, f.userID, f.d.op)
	t.Cleanup(func() {
		if _, err := f.env.pool.Exec(f.env.ctx, `UPDATE users SET codex_provider_id = NULL, codex_provider_scope_id = NULL WHERE id = $1`, f.userID); err != nil {
			t.Errorf("clear forced Codex selection: %v", err)
		}
	})

	vendor := f.env.seedStaticAPIKey(t, f.userID, "native-control-"+f.userID.String(), "inert-native-control")
	f.env.exec(`UPDATE user_secrets SET is_default=true WHERE id=$1`, vendor)
	_, err := f.svc.CreateTaskRun(f.env.ctx, f.userID, f.repoID, "staging fence", "main", false, false, false, false, nil)
	var unusable *ProviderSourceUnusableError
	if !errors.As(err, &unusable) || unusable.Reason != SourceUnusableProviderMissing {
		t.Errorf("public admission = %v, want provider_missing with a native credential available", err)
	}

	trace := traceService(t, f.env, f.svc, false, nil)
	tx, err := f.svc.txBeginner.Begin(f.env.ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(f.env.ctx) }()
	_, err = f.svc.freezeProviderSource(f.env.ctx, tx, store.New(tx), f.userID, harnessCodex)
	if !errors.As(err, &unusable) || unusable.Reason != SourceUnusableProviderMissing || unusable.ProviderID != f.d.op {
		t.Errorf("freeze of staged Codex operator source = %v, want provider_missing", err)
	}
	if err := tx.Rollback(f.env.ctx); err != nil {
		t.Fatal(err)
	}

	lock := trace.named("-- name: LockSelectedProviderForFreeze :one")
	if len(lock) != 1 || lock[0].tag != "SELECT 0" {
		t.Errorf("freeze lock trace = %+v, want one SELECT 0", lock)
	}
	if reads := trace.named("-- name: GetUserProviderSource :one"); len(reads) != 1 {
		t.Errorf("freeze source reads = %d, want one before the lock", len(reads))
	}

	f.env.exec(`UPDATE workers SET protocol_capabilities = protocol_capabilities || $2 WHERE id = $1`, f.workerID,
		[]string{capability.CodexProviderV1, capability.CodexHarnessV1, capability.CodexRuntimeV2, capability.CodexRuntimeV3})
	runID := f.issue(t)
	f.env.exec(`UPDATE runs SET harness = 'codex' WHERE id = $1`, runID)

	// PRD #5028 D4, the worker floor: a Codex operator_key run is claimable only by a worker advertising
	// codex_provider_operator_v1. The worker above carries every other Codex provider capability (the
	// rc.29 to rc.33 shape), so the claim returns nothing: the run stays queued (not parked, not stale),
	// and no sealed key is read.
	payload, err := f.claim(t)
	if payload != nil || err != nil {
		t.Errorf("claim on a worker without codex_provider_operator_v1 = delivered %t, error %v, want nothing claimed", payload != nil, err)
	}
	if r := mustRun(t, f.env, runID); r.Status != "queued" || r.HoldReason.Valid || r.ClaimGeneration != 0 {
		t.Errorf("run after the refused claim: status=%s hold=%v claim_generation=%d, want queued, no hold, generation 0", r.Status, r.HoldReason, r.ClaimGeneration)
	}
	if n := sinkReads(trace); n != 0 {
		t.Errorf("claim on a worker without codex_provider_operator_v1 read %d sealed keys, want zero", n)
	}

	// With the capability the claim reaches the M1 frozenOperatorKey fence (operator mode is Claude only
	// until M2 opens the Codex recipient path) and parks the run stale.
	f.env.exec(`UPDATE workers SET protocol_capabilities = protocol_capabilities || $2 WHERE id = $1`, f.workerID,
		[]string{capability.CodexProviderOperatorV1})
	payload, err = f.claim(t)
	if payload != nil || err != nil {
		t.Errorf("claim = delivered %t, error %v, want no delivered claim", payload != nil, err)
	}
	f.wantParked(t, runID, "provider_binding_stale")
	wantNoFallback(t, trace)
	f.wantNoVendorWrites(t, mustRun(t, f.env, runID))
	if n := sinkReads(trace); n != 0 {
		t.Errorf("staged Codex operator claim read %d sealed keys, want zero", n)
	}
}
