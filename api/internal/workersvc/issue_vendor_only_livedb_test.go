package workersvc

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func (fx *overflowFix) useCodexSourceForProviderChoiceTest(t *testing.T) {
	t.Helper()
	id, _ := seedCodexProviderKeyFor(t, fx.env, fx.userID)
	fx.svc.p.ProviderAllowedBaseURLs = []string{pvBase}
	fx.env.exec(`UPDATE users SET codex_provider_id=$2, codex_provider_scope_id=$1 WHERE id=$1`, fx.userID, id)
	t.Cleanup(func() {
		if _, err := fx.env.pool.Exec(context.Background(), `UPDATE users SET codex_provider_id=NULL,codex_provider_scope_id=NULL WHERE id=$1`, fx.userID); err != nil {
			t.Error(err)
		}
	})
}

func TestIssueVendorOnlyAutomaticHarnessLiveDB(t *testing.T) {
	fx := newAutoFix(t, false)
	fx.useCodexSourceForProviderChoiceTest(t)
	fx.claudeWeekly(fx.token, 20, "72 hours")
	fx.codexWeekly(fx.codex, 20, 86400)
	choice := "none"
	run, err := fx.svc.CreateRun(fx.env.ctx, fx.userID, fx.repoID, fx.nextIssue(), "automatic vendor only", nil, nil, false, nil, nil, nil, nil, nil, nil, &choice)
	if err != nil {
		t.Fatal(err)
	}
	got := mustRun(t, fx.env, run.ID)
	if got.ProviderChoice.String != choice || got.ModelProviderID.Valid || got.HarnessDecisionReason.String != "auto_soonest_reset" ||
		got.Harness != "codex" || !got.CodexSecretID.Valid || uuid.UUID(got.CodexSecretID.Bytes) != fx.codex.alias {
		t.Fatalf("unexpected vendor-only automatic result: harness=%q reason=%v vendor=%v provider=%v choice=%v", got.Harness, got.HarnessDecisionReason, got.CodexSecretID, got.ModelProviderID, got.ProviderChoice)
	}
}

func TestIssueVendorOnlyOverflowHarnessLiveDB(t *testing.T) {
	fx := newOverflowFix(t)
	fx.useCodexSourceForProviderChoiceTest(t)
	choice := "none"
	run, err := fx.svc.CreateRun(fx.env.ctx, fx.userID, fx.repoID, fx.nextIssue(), "overflow vendor only", nil, nil, false, nil, nil, nil, nil, nil, nil, &choice)
	if err != nil {
		t.Fatal(err)
	}
	got := mustRun(t, fx.env, run.ID)
	if got.ProviderChoice.String != choice || got.ModelProviderID.Valid || got.HarnessDecisionReason.String != "overflow" ||
		got.Harness != "codex" || !got.CodexSecretID.Valid || uuid.UUID(got.CodexSecretID.Bytes) != fx.codex.alias {
		t.Fatalf("unexpected vendor-only overflow result: harness=%q reason=%v vendor=%v provider=%v choice=%v", got.Harness, got.HarnessDecisionReason, got.CodexSecretID, got.ModelProviderID, got.ProviderChoice)
	}
}

func TestNamedIssueProviderCommitAndAutoReworkLiveDB(t *testing.T) {
	fx := newProvFix(t)
	fx.addProvider(pvDefaultMap, false)
	fx.iid++
	seedEligibleIssue(t, fx.env, fx.repoID, fx.iid)
	named := fx.provider.String()
	var seen bool
	fx.svc.createBeforeCommitHook = func(run store.Run) {
		seen = true
		var count int
		if err := fx.env.pool.QueryRow(fx.env.ctx, `SELECT count(*) FROM runs WHERE id=$1`, run.ID).Scan(&count); err != nil || count != 0 {
			t.Fatalf("uncommitted run count=%d error=%v", count, err)
		}
		var writerLock bool
		err := fx.env.pool.QueryRow(fx.env.ctx, `SELECT pg_try_advisory_xact_lock($1, $2)`,
			store.SecretMutationLockClass, store.SecretMutationLockObjID(fx.userID)).Scan(&writerLock)
		if err != nil || writerLock {
			t.Fatalf("key writer lock acquired=%t error=%v while freeze was in flight", writerLock, err)
		}
		var lockedID uuid.UUID
		err = fx.env.pool.QueryRow(fx.env.ctx, `SELECT id FROM model_providers WHERE id=$1 FOR NO KEY UPDATE NOWAIT`, fx.provider).Scan(&lockedID)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != "55P03" {
			t.Fatalf("definition writer did not conflict with the freeze: %v", err)
		}
		fx.wantBound(run, 1, fx.keyRev())
	}
	src, err := fx.svc.CreateRun(fx.env.ctx, fx.userID, fx.repoID, fx.iid, "named issue", nil, nil, false, nil, nil, nil, nil, nil, nil, &named)
	if err != nil || !seen {
		t.Fatalf("create=%v pre-commit hook=%t", err, seen)
	}
	fx.svc.createBeforeCommitHook = nil
	src = mustRun(t, fx.env, src.ID)
	if src.ProviderChoice.String != "named" {
		t.Fatalf("provenance = %v", src.ProviderChoice)
	}
	other, _ := seedProviderFor(t, fx.env, fx.userID, pvDefaultMap)
	fx.env.exec(`UPDATE users SET claude_provider_id=$2,claude_provider_scope_id=id WHERE id=$1`, fx.userID, other)
	fx.env.exec(`UPDATE runs SET status='completed' WHERE id=$1`, src.ID)
	successor, err := fx.svc.CreateAutoMRReworkRun(fx.env.ctx, fx.userID, fx.repoID, agentIssueBranch(fx.iid), 1, src.ID, "rework", "rework", nil)
	if err != nil {
		t.Fatal(err)
	}
	got := mustRun(t, fx.env, successor.ID)
	if bindingOfRun(got) != bindingOfRun(src) {
		t.Fatalf("successor binding = %+v, want %+v", bindingOfRun(got), bindingOfRun(src))
	}
	fx.env.exec(`UPDATE runs SET status='completed' WHERE id=$1`, got.ID)
	manual, err := fx.svc.CreateManualMRReworkRun(fx.env.ctx, fx.userID, fx.repoID, agentIssueBranch(fx.iid), 1, src.ID, "manual rework", "rework", nil, ReviewPlan{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if bindingOfRun(manual) != bindingOfRun(src) {
		t.Fatalf("manual successor binding = %+v, want %+v", bindingOfRun(manual), bindingOfRun(src))
	}

	judge := judgeEnqueueSvc(fx.env, fx.userID)
	judge.p.ProviderAllowedBaseURLs = fx.svc.p.ProviderAllowedBaseURLs
	fx.env.exec(`UPDATE runs SET finished_at=now() WHERE id=$1`, src.ID)
	judge.maybeEnqueueJudge(fx.env.ctx, mustRun(t, fx.env, src.ID))
	judgeID, _, ok := judgeForTarget(t, fx.env, src.ID)
	if !ok {
		t.Fatal("the named issue run did not get a judge")
	}
	judged := mustRun(t, fx.env, judgeID)
	if !judged.ModelProviderID.Valid || uuid.UUID(judged.ModelProviderID.Bytes) != other || judged.ProviderChoice.Valid {
		t.Fatalf("judge retained the lead choice instead of freezing its own source: %+v", bindingOfRun(judged))
	}
}
