package workersvc

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// operator_rollback_reupgrade_livedb_test.go is PRD #4540 R14, the re-upgrade half of the image-only
// rollback: an older image treats an operator_key binding as stale (it cannot open one) and settles the
// run by lane. Issue, task and chat claims park provider_binding_stale; judges and jobs fail terminally
// (credential_unavailable, reason provider_binding_stale). Nothing rewrites the run, so the operator
// binding survives, and once the current image is back the parked rows must stay parked: the promoter's
// worklist excludes provider_binding_stale, the promoter passes ignore them and an owner Resume refuses
// them. wantReupgradeSurvival is the shared check; the rollbackevidence verifier runs it over the rows a
// real older image settled. Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; every
// test name ends LiveDB.

// residueRun is one run an older image settled: its kind, owner and the state the older image left it in.
type residueRun struct {
	id     uuid.UUID
	userID uuid.UUID
	kind   string
	// parked is true for a paused provider_binding_stale hold, false for a terminal failure.
	parked bool
}

// residueState is what must not change across the re-upgrade passes.
type residueState struct {
	Status        string
	Hold          pgtype.Text
	FailureReason pgtype.Text
	FailOrigin    pgtype.Text
	WorkerID      pgtype.UUID
	Generation    int64
	Binding       bindingParams
}

func residueOf(r store.Run) residueState {
	return residueState{r.Status, r.HoldReason, r.FailureReason, r.FailOrigin, r.WorkerID, r.ClaimGeneration, bindingOfRun(r)}
}

// wantReupgradeSurvival asserts, over the current code and the rows an older image left, that each run
// keeps its settled state and operator binding through the promoter's worklist reads, both promoter
// entry points and an owner Resume.
func wantReupgradeSurvival(t *testing.T, env codexTestEnv, svc *Service, runs []residueRun) {
	t.Helper()
	before := map[uuid.UUID]residueState{}
	owners := map[uuid.UUID]bool{}
	for _, r := range runs {
		row := mustRun(t, env, r.id)
		st := residueOf(row)
		before[r.id] = st
		owners[r.userID] = true
		if r.parked && (st.Status != "paused" || st.Hold.String != holdProviderBindingStale) {
			t.Fatalf("%s run %s: status=%s hold=%v, want paused/%s as an older image leaves it", r.kind, r.id, st.Status, st.Hold, holdProviderBindingStale)
		}
		if !r.parked && (st.Status != "failed" || st.FailOrigin.String != "credential_unavailable" || st.FailureReason.String == "") {
			t.Fatalf("%s run %s: status=%s origin=%v reason=%v, want failed/credential_unavailable with a reason", r.kind, r.id, st.Status, st.FailOrigin, st.FailureReason)
		}
		if !st.Binding.ProviderID.Valid || st.Binding.KeyMode.String != providerKeyModeOperator {
			t.Fatalf("%s run %s lost its operator binding: %+v", r.kind, r.id, st.Binding)
		}
	}
	// The worklist reads the promoter pages: neither the owner's held runs nor the sweep's owner list names
	// a settled run (a different hold of the same owner would, so the fixtures park nothing else).
	for owner := range owners {
		page, err := env.q.ListCredentialDisabledRuns(env.ctx, store.ListCredentialDisabledRunsParams{UserID: owner, PageSize: 500})
		if err != nil {
			t.Fatal(err)
		}
		for _, p := range page {
			if _, mine := before[p.ID]; mine {
				t.Errorf("the promoter worklist lists run %s, a provider_binding_stale residue", p.ID)
			}
		}
	}
	var after pgtype.UUID
	for {
		users, err := env.q.ListCredentialDisabledUsers(env.ctx, store.ListCredentialDisabledUsersParams{AfterUserID: after, PageSize: 200})
		if err != nil {
			t.Fatal(err)
		}
		for _, u := range users {
			if owners[u] {
				t.Errorf("the sweep worklist lists owner %s, whose only holds are provider_binding_stale residues", u)
			}
		}
		if len(users) < 200 {
			break
		}
		after = pgtype.UUID{Bytes: users[len(users)-1], Valid: true}
	}
	// The promoter ignores them: the owner pass promotes nothing, and the per-run transaction
	// reports "no longer this hold" (an empty status) without writing.
	for owner := range owners {
		if n, err := svc.promoteCredentialDisabledRuns(env.ctx, owner); err != nil || n != 0 {
			t.Errorf("the promoter pass for owner %s = (%d, %v), want nothing promoted", owner, n, err)
		}
	}
	for _, r := range runs {
		if status, err := svc.promoteCredentialDisabledRun(env.ctx, r.userID, r.id); err != nil || status != "" {
			t.Errorf("the promoter on %s run %s = (%q, %v), want it left alone", r.kind, r.id, status, err)
		}
		if _, err := env.q.ResumePausedRun(env.ctx, store.ResumePausedRunParams{ID: r.id, UserID: r.userID, GlobalTimeoutSeconds: 3600}); !errors.Is(err, pgx.ErrNoRows) {
			t.Errorf("Resume of %s run %s = %v, want it refused with no row", r.kind, r.id, err)
		}
		if got := residueOf(mustRun(t, env, r.id)); got != before[r.id] {
			t.Errorf("%s run %s changed across the re-upgrade passes:\n before %+v\n after  %+v", r.kind, r.id, before[r.id], got)
		}
	}
}

// taskRun seeds a queued, dispatched organization-bound task run (a task is claimable only once dispatched).
func (f *opClaim) taskRun(t *testing.T) uuid.UUID {
	t.Helper()
	task := uuid.New()
	f.env.exec(`INSERT INTO runs (id, user_id, repo_id, kind, branch, issue_title, issue_description,
	    status, status_since, worker_id, started_at, budget_wall_seconds, session_id, harness,
	    model_provider_id, model_provider_revision, model_provider_key_mode, model_provider_key_secret_id, model_provider_key_rev, dispatched_at)
	    VALUES ($1, $2, $3, 'task', $8, 't', 'd', 'queued', now(), $4, now() - interval '15 minutes', 3600, 'sess-task', 'claude',
	            $5, 1, 'operator_key', $6, $7, now())`, task, f.userID, f.repoID, f.workerID, f.d.op, f.d.custody, f.d.custRev, "uzi/task/"+task.String())
	return task
}

// opResidue settles one run of every lane through the CURRENT finisher with an opened fact that differs
// from the frozen binding. That is exactly the outcome an older image reaches for an operator_key row (it
// cannot open one: the binding reads as stale), written by the same park and fail statements, so the rows
// are the residue R14 names. The older image's own claim code is exercised separately by the
// rollbackevidence harness.
func opResidue(t *testing.T) (env codexTestEnv, svc *Service, runs []residueRun) {
	t.Helper()
	stale := func(p *ClaimPayload) { p.Secrets.Provider.CustodyID = uuid.New() }

	f := newOpClaim(t)
	f.d.grant()
	env, svc = f.env, f.svc
	f.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
		if err == nil && p != nil {
			stale(p)
		}
	}}
	issue := f.issue(t)
	if p, err := f.claim(t); err != nil || p != nil {
		t.Fatalf("issue claim = (%v, %v), want it refused as stale", p != nil, err)
	}
	task := f.taskRun(t)
	if p, err := f.claim(t); err != nil || p != nil {
		t.Fatalf("task claim = (%v, %v), want it refused as stale", p != nil, err)
	}
	f.svc.claimHooks = nil
	chat := f.chatRun(t)
	wkr := f.worker(t)
	run, err := f.svc.claimChatRun(f.env.ctx, wkr, f.chatClaimParams(wkr))
	if err != nil || run.ID != chat {
		t.Fatalf("claimChat = (%v, %v)", run.ID, err)
	}
	payload, err := f.svc.assembleChatClaim(f.env.ctx, wkr, run)
	if err != nil {
		t.Fatal(err)
	}
	payload.Secrets.Provider.CustodyID = uuid.New()
	if got, err := f.svc.finishChatClaim(f.env.ctx, wkr, run, payload); err != nil || got != nil {
		t.Fatalf("finishChatClaim = (%v, %v), want zero deliveries", got != nil, err)
	}
	runs = []residueRun{
		{id: issue, userID: f.userID, kind: "issue", parked: true},
		{id: task, userID: f.userID, kind: "task", parked: true},
		{id: chat, userID: f.userID, kind: "chat", parked: true},
	}

	pj := newPJFix(t)
	jd := newOpDef(t, pj.env, pj.userID)
	jd.grant()
	judge := pj.createdJudge()
	jd.bindRun(judge.ID)
	pj.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
		if err == nil && p != nil {
			stale(p)
		}
	}}
	if p, err := pj.svc.Claim(pj.env.ctx, pj.worker(), nil); err != nil || p != nil {
		t.Fatalf("judge claim = (%v, %v), want it failed as stale", p != nil, err)
	}
	runs = append(runs, residueRun{id: judge.ID, userID: pj.userID, kind: "judge"})

	pjob := newPJobFix(t)
	jod := newOpDef(t, pjob.env, pjob.userID)
	jod.grant()
	job := pjob.mustCreate()
	jod.bindRun(job.ID)
	pjob.svc.claimHooks = &claimTestHooks{afterAssembly: func(_ context.Context, _ store.Run, p *ClaimPayload, err error) {
		if err == nil && p != nil {
			stale(p)
		}
	}}
	if p, err := pjob.claim(pjob.jobWorker(pjobWorkerCaps...)); err != nil || p != nil {
		t.Fatalf("job claim = (%v, %v), want it failed as stale", p != nil, err)
	}
	runs = append(runs, residueRun{id: job.ID, userID: pjob.userID, kind: "job"})
	return env, svc, runs
}

// TestOperatorRollbackResidueSurvivesReupgradeLiveDB: the parked and failed operator-bound runs an older
// image leaves are ignored by the current promoter and refused by Resume, with the binding preserved.
func TestOperatorRollbackResidueSurvivesReupgradeLiveDB(t *testing.T) {
	env, svc, runs := opResidue(t)
	wantReupgradeSurvival(t, env, svc, runs)
	// Each lane settled by its own rule: the first three hold, the last two are terminal.
	for _, r := range runs {
		row := mustRun(t, env, r.id)
		if r.parked && row.Status != "paused" || !r.parked && row.Status != "failed" {
			t.Errorf("%s run %s = %s, want %s", r.kind, r.id, row.Status, map[bool]string{true: "paused", false: "failed"}[r.parked])
		}
	}
}
