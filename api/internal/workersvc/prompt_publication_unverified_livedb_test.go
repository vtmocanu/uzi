package workersvc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forge/forgetest"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// prompt_publication_unverified_livedb_test.go pins #5157's failed-arm summary append: a
// worker-reported prompt_publication_unverified failure on a prompt run appends the scrubbed
// report_md as one transcript text message inside SetState's fence transaction, and a fault in
// that append rolls the failed transition back. Skipped unless UZI_TEST_DATABASE_URL points at
// a throwaway Postgres (./e2e/run-store-it.sh).

const (
	pubUnverifiedOrigin = "prompt_publication_unverified"
	pubUnverifiedReason = "diff could not be computed; nothing was pushed"
)

type pubUnverifiedEnv struct {
	usageTailEnv
	gen int64
}

// newPubUnverifiedEnv seeds a running claim at generation 1 with `stored` contiguous status
// messages, as a prompt run unless kind says otherwise.
func newPubUnverifiedEnv(t *testing.T, kind string, stored int) pubUnverifiedEnv {
	t.Helper()
	e := pubUnverifiedEnv{usageTailEnv: setupUsageTail(t), gen: 1}
	if kind != "issue" {
		e.exec(`UPDATE runs SET kind = $2, issue_iid = NULL WHERE id = $1`, e.runID, kind)
	}
	for seq := 1; seq <= stored; seq++ {
		e.insertMsg(seq)
	}
	e.exec(`UPDATE runs SET last_seq = $2 WHERE id = $1`, e.runID, stored)
	return e
}

func (e pubUnverifiedEnv) insertMsg(seq int) {
	e.exec(`INSERT INTO run_messages (run_id, seq, kind, payload) VALUES ($1, $2, 'status', '{}'::jsonb)`, e.runID, seq)
}

// report builds the worker's failed report; report may be nil (absent report_md).
func (e pubUnverifiedEnv) report(through *int64, report *string) StateRequest {
	gen, origin, reason := e.gen, pubUnverifiedOrigin, pubUnverifiedReason
	return StateRequest{
		State: "failed", ClaimGeneration: &gen, FailOrigin: &origin, FailureReason: &reason,
		MessagesThroughSeq: through, ReportMd: report,
	}
}

func (e pubUnverifiedEnv) messages(t *testing.T) []store.RunMessage {
	t.Helper()
	rows, err := e.q.ListRunMessagesAfter(e.ctx, store.ListRunMessagesAfterParams{RunID: e.runID})
	if err != nil {
		t.Fatal(err)
	}
	return rows
}

func (e pubUnverifiedEnv) textMessages(t *testing.T) []store.RunMessage {
	t.Helper()
	var out []store.RunMessage
	for _, m := range e.messages(t) {
		if m.Kind == "text" {
			out = append(out, m)
		}
	}
	return out
}

func (e pubUnverifiedEnv) wantUnchanged(t *testing.T, stored int) {
	t.Helper()
	run := mustRun(t, e.codexTestEnv, e.runID)
	if run.Status != "running" || run.FailOrigin.Valid || run.FailureReason.Valid {
		t.Fatalf("run = status %q origin %+v reason %+v, want untouched running", run.Status, run.FailOrigin, run.FailureReason)
	}
	if got := len(e.messages(t)); got != stored || run.LastSeq != int32(stored) {
		t.Fatalf("messages=%d last_seq=%d, want %d and %d", got, run.LastSeq, stored, stored)
	}
}

func (e pubUnverifiedEnv) wantOneSummary(t *testing.T, seq int32, wantIn, wantOut []string) {
	t.Helper()
	texts := e.textMessages(t)
	if len(texts) != 1 {
		t.Fatalf("text messages = %d, want exactly 1", len(texts))
	}
	m := texts[0]
	if m.Seq != seq || !m.Agent.Valid || m.Agent.String != "worker" ||
		!m.ClaimGeneration.Valid || m.ClaimGeneration.Int64 != e.gen {
		t.Fatalf("summary message = seq %d agent %+v generation %+v, want seq %d agent worker generation %d",
			m.Seq, m.Agent, m.ClaimGeneration, seq, e.gen)
	}
	var p struct {
		Text string `json:"text"`
	}
	if err := json.Unmarshal(m.Payload, &p); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(p.Text, "Run summary (proposal not filed):") {
		t.Fatalf("summary text lacks the lead-in: %q", p.Text)
	}
	for _, w := range wantIn {
		if !strings.Contains(p.Text, w) {
			t.Fatalf("summary text %q lacks %q", p.Text, w)
		}
	}
	for _, w := range wantOut {
		if strings.Contains(p.Text, w) {
			t.Fatalf("summary text contains %q", w)
		}
	}
	if run := mustRun(t, e.codexTestEnv, e.runID); run.LastSeq != seq {
		t.Fatalf("last_seq = %d, want %d", run.LastSeq, seq)
	}
}

func (e pubUnverifiedEnv) wantFailedWithOrigin(t *testing.T) store.Run {
	t.Helper()
	run := mustRun(t, e.codexTestEnv, e.runID)
	if run.Status != "failed" || !run.FailOrigin.Valid || run.FailOrigin.String != pubUnverifiedOrigin ||
		!run.FailureReason.Valid || run.FailureReason.String != pubUnverifiedReason || run.ReportMd.Valid {
		t.Fatalf("run = status %q origin %+v reason %+v report_md %+v; want failed/%s/fixed reason/NULL report_md",
			run.Status, run.FailOrigin, run.FailureReason, run.ReportMd, pubUnverifiedOrigin)
	}
	return run
}

// faultTrigger installs a BEFORE INSERT trigger on run_messages scoped to this run's `text`
// messages above seq 2 (the seeded frontier) and drops it on cleanup. body is the plpgsql body.
func (e pubUnverifiedEnv) faultTrigger(t *testing.T, body string) (drop func()) {
	t.Helper()
	name := "pub_unverified_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	e.exec(fmt.Sprintf(`CREATE FUNCTION %s() RETURNS trigger LANGUAGE plpgsql AS $$
BEGIN
  IF NEW.run_id = '%s'::uuid AND NEW.kind = 'text' AND NEW.seq > 2 THEN %s END IF;
  RETURN NEW;
END $$`, name, e.runID, body))
	e.exec(fmt.Sprintf("CREATE TRIGGER %s BEFORE INSERT ON run_messages FOR EACH ROW EXECUTE FUNCTION %s()", name, name))
	dropped := false
	drop = func() {
		if !dropped {
			dropped = true
			e.exec("DROP FUNCTION " + name + "() CASCADE")
		}
	}
	t.Cleanup(drop)
	return drop
}

func TestPromptPublicationUnverifiedAppliedAndReplayLiveDB(t *testing.T) {
	e := newPubUnverifiedEnv(t, "prompt", 2)
	// Assembled at runtime: a GitHub classic PAT shape the scrubber redacts, no whole literal in source.
	token := "gh" + "p_" + strings.Repeat("A", 36)
	report := strp("Findings: the diff step failed. " + token + " end")

	run, applied, err := e.svc.SetState(e.ctx, e.wkr, e.runID, e.report(throughPtr(2), report))
	if err != nil || !applied || run.Status != "failed" {
		t.Fatalf("SetState: applied=%v status=%q err=%v", applied, run.Status, err)
	}
	e.wantFailedWithOrigin(t)
	e.wantOneSummary(t, 3, []string{"Findings: the diff step failed.", "[redacted]", " end"}, []string{token})

	// Replaying the identical report is a no-op: still exactly one summary.
	_, applied, err = e.svc.SetState(e.ctx, e.wkr, e.runID, e.report(throughPtr(2), report))
	if err != nil || applied {
		t.Fatalf("replay: applied=%v err=%v, want not applied", applied, err)
	}
	e.wantOneSummary(t, 3, nil, nil)
	if got := len(e.messages(t)); got != 3 {
		t.Fatalf("messages after replay = %d, want 3", got)
	}
}

func TestPromptPublicationUnverifiedTriggerRaiseRollsBackLiveDB(t *testing.T) {
	e := newPubUnverifiedEnv(t, "prompt", 2)
	drop := e.faultTrigger(t, `RAISE EXCEPTION 'injected' USING ERRCODE = 'UZ001';`)
	report := strp("the summary")

	_, applied, err := e.svc.SetState(e.ctx, e.wkr, e.runID, e.report(throughPtr(2), report))
	var pgErr *pgconn.PgError
	if applied || !errors.As(err, &pgErr) || pgErr.Code != "UZ001" {
		t.Fatalf("SetState: applied=%v err=%v, want SQLSTATE UZ001", applied, err)
	}
	e.wantUnchanged(t, 2)

	drop()
	if _, applied, err = e.svc.SetState(e.ctx, e.wkr, e.runID, e.report(throughPtr(2), report)); err != nil || !applied {
		t.Fatalf("retry: applied=%v err=%v", applied, err)
	}
	e.wantFailedWithOrigin(t)
	e.wantOneSummary(t, 3, []string{"the summary"}, nil)
}

func TestPromptPublicationUnverifiedCommittableFaultRollsBackLiveDB(t *testing.T) {
	e := newPubUnverifiedEnv(t, "prompt", 2)
	drop := e.faultTrigger(t, `RETURN NULL;`)
	report := strp("the summary")

	_, applied, err := e.svc.SetState(e.ctx, e.wkr, e.runID, e.report(throughPtr(2), report))
	if applied || !errors.Is(err, ErrPromptSummaryNotAppended) {
		t.Fatalf("SetState: applied=%v err=%v, want ErrPromptSummaryNotAppended", applied, err)
	}
	e.wantUnchanged(t, 2)

	drop()
	if _, applied, err = e.svc.SetState(e.ctx, e.wkr, e.runID, e.report(throughPtr(2), report)); err != nil || !applied {
		t.Fatalf("retry: applied=%v err=%v", applied, err)
	}
	e.wantFailedWithOrigin(t)
	e.wantOneSummary(t, 3, nil, nil)
}

func TestPromptPublicationUnverifiedPendingTailLiveDB(t *testing.T) {
	e := newPubUnverifiedEnv(t, "prompt", 2)
	report := strp("the summary")

	_, applied, err := e.svc.SetState(e.ctx, e.wkr, e.runID, e.report(throughPtr(4), report))
	if applied || !errors.Is(err, ErrMessagesPending) {
		t.Fatalf("SetState: applied=%v err=%v, want ErrMessagesPending", applied, err)
	}
	e.wantUnchanged(t, 2)
	if n := len(e.textMessages(t)); n != 0 {
		t.Fatalf("text messages = %d, want 0", n)
	}

	// The tail lands without advancing last_seq: the summary still goes above the frontier.
	e.insertMsg(3)
	e.insertMsg(4)
	if _, applied, err = e.svc.SetState(e.ctx, e.wkr, e.runID, e.report(throughPtr(4), report)); err != nil || !applied {
		t.Fatalf("retry: applied=%v err=%v", applied, err)
	}
	e.wantFailedWithOrigin(t)
	e.wantOneSummary(t, 5, nil, nil)
}

// TestPromptPublicationUnverifiedNoSummaryLiveDB: every report that misses one of the append
// conditions still stores origin and reason, and appends nothing.
func TestPromptPublicationUnverifiedNoSummaryLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name   string
		kind   string
		mutate func(*StateRequest)
	}{
		{"no fence", "prompt", func(r *StateRequest) { r.MessagesThroughSeq = nil }},
		{"nil claim generation", "prompt", func(r *StateRequest) { r.ClaimGeneration = nil }},
		{"absent report_md", "prompt", func(r *StateRequest) { r.ReportMd = nil }},
		{"empty report_md", "prompt", func(r *StateRequest) { r.ReportMd = strp("") }},
		{"non-prompt kind", "issue", func(*StateRequest) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newPubUnverifiedEnv(t, tc.kind, 2)
			req := e.report(throughPtr(2), strp("the summary"))
			tc.mutate(&req)
			run, applied, err := e.svc.SetState(e.ctx, e.wkr, e.runID, req)
			if err != nil || !applied || run.Status != "failed" {
				t.Fatalf("SetState: applied=%v status=%q err=%v", applied, run.Status, err)
			}
			e.wantFailedWithOrigin(t)
			if n := len(e.textMessages(t)); n != 0 {
				t.Fatalf("text messages = %d, want 0", n)
			}
			if got := mustRun(t, e.codexTestEnv, e.runID).LastSeq; got != 2 {
				t.Fatalf("last_seq = %d, want 2", got)
			}
		})
	}
}

func TestPromptPublicationUnverifiedStaleGenerationLiveDB(t *testing.T) {
	e := newPubUnverifiedEnv(t, "prompt", 2)
	e.exec(`UPDATE runs SET claim_generation = 2 WHERE id = $1`, e.runID)
	_, applied, err := e.svc.SetState(e.ctx, e.wkr, e.runID, e.report(throughPtr(2), strp("the summary")))
	if applied || !errors.Is(err, ErrStaleClaim) {
		t.Fatalf("SetState: applied=%v err=%v, want ErrStaleClaim", applied, err)
	}
	e.wantUnchanged(t, 2)
}

func TestPromptPublicationUnverifiedOwnerStoppedLiveDB(t *testing.T) {
	e := newPubUnverifiedEnv(t, "prompt", 2)
	e.exec(`UPDATE runs SET stop_kind = 'stopped' WHERE id = $1`, e.runID)
	run, applied, err := e.svc.SetState(e.ctx, e.wkr, e.runID, e.report(throughPtr(2), strp("the summary")))
	if err != nil || !applied || run.Status != "cancelled" {
		t.Fatalf("SetState: applied=%v status=%q err=%v, want cancelled", applied, run.Status, err)
	}
	if n := len(e.textMessages(t)); n != 0 {
		t.Fatalf("text messages = %d, want 0", n)
	}
	if got := mustRun(t, e.codexTestEnv, e.runID); got.FailOrigin.Valid {
		t.Fatalf("fail_origin = %+v, want NULL on a stopped run", got.FailOrigin)
	}
}

// countingIssueForge counts forge issue creations; any call here means a proposal was filed.
type countingIssueForge struct {
	forgetest.BaseFake
	creates int
}

func (f *countingIssueForge) CreateIssue(context.Context, int64, string, string, []string) (forge.Issue, error) {
	f.creates++
	return forge.Issue{IID: 1}, nil
}

// TestPromptPublicationUnverifiedIgnoresProposalLiveDB: a proposal riding on the failed report
// is never read, filed or echoed. The run is a scheduled issues-mode prompt run with a forge
// wired, so the only thing standing between the proposal and a forge issue is the failed
// status: the schedule, kind and forge gates of maybeFileProposal all pass.
func TestPromptPublicationUnverifiedIgnoresProposalLiveDB(t *testing.T) {
	e := newPubUnverifiedEnv(t, "prompt", 2)
	sched, err := e.q.CreateRunSchedule(e.ctx, store.CreateRunScheduleParams{
		UserID: e.userID, RepoID: e.repoID, Target: "prompt", Prompt: pgtype.Text{String: "propose", Valid: true},
		Timing: "recurring", CronExpr: pgtype.Text{String: "0 * * * *", Valid: true}, Timezone: "UTC",
		NextFireAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true}, Enabled: true,
		OutputMode: pgtype.Text{String: "issues", Valid: true},
	})
	if err != nil {
		t.Fatalf("create schedule: %v", err)
	}
	t.Cleanup(func() {
		_, _ = e.pool.Exec(e.ctx, `DELETE FROM runs WHERE schedule_id = $1`, sched.ID)
		_, _ = e.pool.Exec(e.ctx, `DELETE FROM run_schedules WHERE id = $1`, sched.ID)
	})
	e.exec(`UPDATE runs SET schedule_id = $2 WHERE id = $1`, e.runID, sched.ID)
	ff := &countingIssueForge{}
	e.svc.SetForges(m2Builder{ff})

	req := e.report(throughPtr(2), strp("the summary"))
	req.Proposal = &ProposalPayload{Title: "PROPOSAL-TITLE-MARKER", Body: "PROPOSAL-BODY-MARKER"}
	if _, applied, err := e.svc.SetState(e.ctx, e.wkr, e.runID, req); err != nil || !applied {
		t.Fatalf("SetState: applied=%v err=%v", applied, err)
	}
	e.wantFailedWithOrigin(t)
	e.wantOneSummary(t, 3, []string{"the summary"}, []string{"PROPOSAL-TITLE-MARKER", "PROPOSAL-BODY-MARKER"})
	if ff.creates != 0 {
		t.Fatalf("forge CreateIssue calls = %d, want 0", ff.creates)
	}
	var n int
	if err := e.pool.QueryRow(e.ctx, `SELECT count(*) FROM issue_proposals WHERE run_id = $1`, e.runID).Scan(&n); err != nil || n != 0 {
		t.Fatalf("issue_proposals rows = %d, err %v; want 0", n, err)
	}
	run := mustRun(t, e.codexTestEnv, e.runID)
	if strings.Contains(run.FailureReason.String, "PROPOSAL-") {
		t.Fatalf("failure_reason carries proposal text: %q", run.FailureReason.String)
	}
	for _, m := range e.messages(t) {
		if strings.Contains(string(m.Payload), "PROPOSAL-") {
			t.Fatalf("message %d carries proposal text", m.Seq)
		}
	}
}
