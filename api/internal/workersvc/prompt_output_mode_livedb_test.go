package workersvc

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// prompt_output_mode_livedb_test.go pins #5157: the resolved prompt output mode is frozen onto
// the run row at fire time and delivered on every claim, so a schedule edit or delete between
// the fire and a (re)claim cannot change it. Skipped unless UZI_TEST_DATABASE_URL points at a
// throwaway Postgres (./e2e/run-store-it.sh).

// outputModeSchedule creates a prompt schedule whose stored output_mode is mode ("" = NULL).
func (f *crFix) outputModeSchedule(t *testing.T, mode string) store.RunSchedule {
	t.Helper()
	sched, err := f.env.q.CreateRunSchedule(f.env.ctx, store.CreateRunScheduleParams{
		UserID: f.user, RepoID: f.repo, Target: "prompt", Prompt: pgtype.Text{String: "p", Valid: true}, Timing: "recurring",
		CronExpr: pgtype.Text{String: "0 * * * *", Valid: true}, Timezone: "UTC", Enabled: true,
		OutputMode: pgconv.TextOrNull(mode),
		NextFireAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true},
	})
	if err != nil {
		t.Fatal(err)
	}
	return sched
}

// firePromptRun fires the schedule with the given resolved mode and returns the queued run.
func (f *crFix) firePromptRun(t *testing.T, sched store.RunSchedule, mode string) store.Run {
	t.Helper()
	run, err := f.svc.CreatePromptRun(f.env.ctx, f.user, f.repo, sched.ID, "t", "p", false, false, nil, nil, false, nil, nil, mode)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func claimedOutputMode(t *testing.T, p *ClaimPayload) *string {
	t.Helper()
	return p.Config.OutputMode
}

func wantMode(t *testing.T, got *string, want, why string) {
	t.Helper()
	if got == nil || *got != want {
		t.Fatalf("%s: claim output_mode = %v, want %q", why, got, want)
	}
}

// requeueAndReclaim returns a claimed run to queued and claims it again with the same worker.
func (f *crFix) requeueAndReclaim(t *testing.T, w store.Worker, run uuid.UUID) *ClaimPayload {
	t.Helper()
	n, err := f.env.q.RequeueClaimedRunToQueued(f.env.ctx, run)
	if err != nil || n != 1 {
		t.Fatalf("RequeueClaimedRunToQueued = %d, %v; want 1 row", n, err)
	}
	return f.acceptClaim(t, w, run, "reclaim")
}

// TestPromptRunOutputModeIssuesFrozenLiveDB: an issues fire stores "issues" and its claim carries it.
func TestPromptRunOutputModeIssuesFrozenLiveDB(t *testing.T) {
	f := newCRFix(t)
	run := f.firePromptRun(t, f.outputModeSchedule(t, "issues"), "issues")
	if !run.OutputMode.Valid || run.OutputMode.String != "issues" {
		t.Fatalf("stored output_mode = %+v, want issues", run.OutputMode)
	}
	p := f.acceptClaim(t, f.guardWorker(t, 0), run.ID, "first claim")
	wantMode(t, claimedOutputMode(t, p), "issues", "first claim")
}

// TestPromptRunOutputModeSurvivesScheduleEditLiveDB: editing the schedule to mr after the fire
// leaves the reclaimed run on issues. MUTATION: read the mode from the schedule at claim time
// and the reclaim reports mr.
func TestPromptRunOutputModeSurvivesScheduleEditLiveDB(t *testing.T) {
	f := newCRFix(t)
	sched := f.outputModeSchedule(t, "issues")
	run := f.firePromptRun(t, sched, "issues")
	w := f.guardWorker(t, 0)
	wantMode(t, claimedOutputMode(t, f.acceptClaim(t, w, run.ID, "first claim")), "issues", "first claim")

	cur, err := f.env.q.GetRunSchedule(f.env.ctx, sched.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.env.q.UpdateRunSchedule(f.env.ctx, store.UpdateRunScheduleParams{
		CiWorkflows: cur.CiWorkflows, CiArtifacts: cur.CiArtifacts, Target: cur.Target, RepoID: cur.RepoID,
		IssueIid: cur.IssueIid, Labels: cur.Labels, Prompt: cur.Prompt, Timing: cur.Timing, CronExpr: cur.CronExpr,
		RunAt: cur.RunAt, Timezone: cur.Timezone, NextFireAt: cur.NextFireAt, AutoApprove: cur.AutoApprove,
		WaitOnLimit: cur.WaitOnLimit, MrReworkEnabled: cur.MrReworkEnabled, MaxIssues: cur.MaxIssues,
		Guidance: cur.Guidance, Model: cur.Model, OutputMode: pgtype.Text{String: "mr", Valid: true},
		RemoveLabelOnDispatch: cur.RemoveLabelOnDispatch, OverrideSubagentModel: cur.OverrideSubagentModel,
		CapacityLimit: cur.CapacityLimit, CapacityRoomNeeded: cur.CapacityRoomNeeded, Harness: cur.Harness,
		CredentialOverrideMode: cur.CredentialOverrideMode, CredentialOverrideSecretID: cur.CredentialOverrideSecretID,
		ProviderChoiceMode: cur.ProviderChoiceMode, ProviderChoiceID: cur.ProviderChoiceID,
		Customized: cur.Customized, PreserveStatus: true, ID: cur.ID, UserID: cur.UserID,
	}); err != nil {
		t.Fatalf("UpdateRunSchedule: %v", err)
	}
	var stored string
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT output_mode FROM run_schedules WHERE id = $1`, sched.ID).Scan(&stored); err != nil || stored != "mr" {
		t.Fatalf("schedule output_mode = %q, %v; want the edit to have landed as mr", stored, err)
	}
	wantMode(t, claimedOutputMode(t, f.requeueAndReclaim(t, w, run.ID)), "issues", "reclaim after schedule edit")
}

// TestPromptRunOutputModeSurvivesScheduleDeleteLiveDB: deleting the schedule nulls the run's
// schedule_id yet the reclaim still delivers issues.
func TestPromptRunOutputModeSurvivesScheduleDeleteLiveDB(t *testing.T) {
	f := newCRFix(t)
	sched := f.outputModeSchedule(t, "issues")
	run := f.firePromptRun(t, sched, "issues")
	w := f.guardWorker(t, 0)
	wantMode(t, claimedOutputMode(t, f.acceptClaim(t, w, run.ID, "first claim")), "issues", "first claim")

	n, err := f.env.q.DeleteRunSchedule(f.env.ctx, store.DeleteRunScheduleParams{ID: sched.ID, UserID: f.user})
	if err != nil || n != 1 {
		t.Fatalf("DeleteRunSchedule = %d, %v; want 1 row", n, err)
	}
	var sid pgtype.UUID
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT schedule_id FROM runs WHERE id = $1`, run.ID).Scan(&sid); err != nil || sid.Valid {
		t.Fatalf("runs.schedule_id valid=%v err=%v; want NULL after the schedule delete", sid.Valid, err)
	}
	wantMode(t, claimedOutputMode(t, f.requeueAndReclaim(t, w, run.ID)), "issues", "reclaim after schedule delete")
}

// TestPromptRunOutputModeMrFrozenLiveDB: an mr fire stores and claims "mr".
func TestPromptRunOutputModeMrFrozenLiveDB(t *testing.T) {
	f := newCRFix(t)
	run := f.firePromptRun(t, f.outputModeSchedule(t, "mr"), "mr")
	p := f.acceptClaim(t, f.guardWorker(t, 0), run.ID, "claim")
	wantMode(t, claimedOutputMode(t, p), "mr", "claim")
}

// TestPromptRunOutputModeLegacyNullOmittedLiveDB: a run with NULL output_mode (legacy, or a
// fire that passed no mode) claims with no output_mode key at all.
func TestPromptRunOutputModeLegacyNullOmittedLiveDB(t *testing.T) {
	f := newCRFix(t)
	run := f.firePromptRun(t, f.outputModeSchedule(t, ""), "")
	if run.OutputMode.Valid {
		t.Fatalf("stored output_mode = %+v, want NULL", run.OutputMode)
	}
	p := f.acceptClaim(t, f.guardWorker(t, 0), run.ID, "claim")
	raw, err := json.Marshal(p.Config)
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["output_mode"]; ok {
		t.Fatalf("legacy claim config carries output_mode: %s", raw)
	}
}

// TestPromptRunOutputModeCheckConstraintLiveDB: a bogus value, or a mode on a non-prompt run,
// is refused by runs_output_mode_check (SQLSTATE 23514).
func TestPromptRunOutputModeCheckConstraintLiveDB(t *testing.T) {
	f := newCRFix(t)
	run := f.firePromptRun(t, f.outputModeSchedule(t, "mr"), "mr")
	wantCheck := func(why string, err error) {
		t.Helper()
		var pe *pgconn.PgError
		if !errors.As(err, &pe) || pe.Code != "23514" || pe.ConstraintName != "runs_output_mode_check" {
			t.Fatalf("%s: err = %v, want SQLSTATE 23514 on runs_output_mode_check", why, err)
		}
	}
	_, err := f.env.pool.Exec(f.env.ctx, `UPDATE runs SET output_mode = 'bogus' WHERE id = $1`, run.ID)
	wantCheck("bogus value on a prompt run", err)

	_, err = f.env.pool.Exec(f.env.ctx,
		`INSERT INTO runs (user_id, kind, issue_title, issue_description, title, trigger_source, harness, output_mode)
		 VALUES ($1, 'chat', 'x', '', 'x', 'resume', 'claude', 'issues')`, f.user)
	wantCheck("issues on a non-prompt run", err)
}
