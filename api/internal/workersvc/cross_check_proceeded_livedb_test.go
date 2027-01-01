package workersvc

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5338: what a run that proceeded past an exhausted REVISE may file. These tests drive the
// real submit, decide, status-read and state-report paths with a fake forge.

const (
	advisoryFindings = `{"summary":"small points","items":[{"severity":"warning","file":"api/x.go","summary":"w","rationale":"r"},{"severity":"info","file":"api/y.go","summary":"i","rationale":"r"}]}`

	// The wire strings, written out so a change to either constant is a test change.
	wantProceededNotice = "The plan checker did not approve the plan before its automatic revisions ran out.\n\n"
	wantPrivateHeader   = "Proposal kept private and not filed as an issue: the plan checker did not approve the plan before its automatic revisions ran out."
)

// issuesFilingFix is the exhausted fixture's run on an issues-mode schedule with a fake forge.
type issuesFilingFix struct {
	exhaustedProceedFixture
	forge    *fakeForge
	schedule uuid.UUID
}

func newIssuesFilingFix(t *testing.T, limit int32) issuesFilingFix {
	t.Helper()
	f := issuesFilingFix{exhaustedProceedFixture: newExhaustedProceedFixture(t, limit), forge: &fakeForge{}}
	var repo uuid.UUID
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT repo_id FROM runs WHERE id=$1`, f.lead).Scan(&repo); err != nil {
		t.Fatal(err)
	}
	sched, err := f.env.q.CreateRunSchedule(f.env.ctx, store.CreateRunScheduleParams{
		UserID: f.worker.UserID, RepoID: repo, Target: "prompt", Prompt: pgtype.Text{String: "propose", Valid: true},
		Timing: "recurring", CronExpr: pgtype.Text{String: "0 * * * *", Valid: true}, Timezone: "UTC",
		NextFireAt: pgtype.Timestamptz{Time: time.Now().Add(time.Hour), Valid: true}, Enabled: true,
		OutputMode: pgtype.Text{String: "issues", Valid: true},
	})
	if err != nil {
		t.Fatalf("create schedule: %v", err)
	}
	f.schedule = sched.ID
	// Registered after the fixture's user delete, so it runs first.
	t.Cleanup(func() {
		f.env.exec(`DELETE FROM issue_proposals WHERE run_id=$1`, f.lead)
		f.env.exec(`UPDATE runs SET schedule_id=NULL WHERE id=$1`, f.lead)
		f.env.exec(`DELETE FROM run_schedules WHERE id=$1`, sched.ID)
	})
	f.env.exec(`UPDATE run_schedules SET catalog_slug='idea-slug' WHERE id=$1`, sched.ID)
	f.env.exec(`UPDATE runs SET schedule_id=$2 WHERE id=$1`, f.lead, sched.ID)
	f.svc.SetForges(&fakeForges{f: f.forge})
	return f
}

// skipPlanCheck turns the fixture's run into an ordinary issues-mode run, which may complete with
// no plan cross-check at all.
func (f issuesFilingFix) skipPlanCheck() {
	f.env.exec(`UPDATE runs SET plan_cross_check_required=false WHERE id=$1`, f.lead)
}

// proceed drives the run through the grant and the plan write that stamps proceeded_at.
func (f issuesFilingFix) proceed(t *testing.T) {
	t.Helper()
	if !f.status(t, 1, f.limit+1).ProceedOnExhausted {
		t.Fatal("not granted")
	}
	if result, err := f.report(t, 1); err != nil || !result.Applied {
		t.Fatalf("plan write: applied=%v err=%v", result.Applied, err)
	}
	if !f.state(t).proceeded.Valid {
		t.Fatal("proceeded_at not stamped")
	}
}

// completion is a completed report that proves an empty diff.
func completion(generation int64, title, body string) StateRequest {
	return StateRequest{
		State: "completed", ClaimGeneration: &generation, ReportOnly: boolp(true), ReportMd: strp("the summary"),
		Proposal: &ProposalPayload{Title: title, Body: body},
	}
}

func (f issuesFilingFix) complete(t *testing.T, req StateRequest) store.Run {
	t.Helper()
	run, applied, err := f.svc.SetState(f.env.ctx, f.worker, f.lead, req)
	if err != nil || !applied || run.Status != "completed" {
		t.Fatalf("completed report: applied=%v status=%q err=%v", applied, run.Status, err)
	}
	return mustRun(t, f.env, f.lead)
}

func (f issuesFilingFix) proposals(t *testing.T) int {
	t.Helper()
	var n int
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT count(*) FROM issue_proposals WHERE run_id=$1`, f.lead).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func (f issuesFilingFix) assertNothingFiled(t *testing.T) {
	t.Helper()
	if n := f.proposals(t); f.forge.createCalls != 0 || n != 0 {
		t.Fatalf("creates=%d proposal rows=%d, want none", f.forge.createCalls, n)
	}
}

// An error item, or findings that cannot be read, keep the proposal in the run's report with no
// forge call.
func TestProceededProposalPrivateLiveDB(t *testing.T) {
	// Assembled at runtime: a token shape the scrubber redacts, no whole literal in source.
	token := "gh" + "p_" + strings.Repeat("A", 36)
	setFindings := func(raw any) func(issuesFilingFix) {
		return func(f issuesFilingFix) {
			f.env.exec(`UPDATE cross_checks SET findings=$2::jsonb WHERE lead_run_id=$1`, f.lead, raw)
		}
	}
	for _, tc := range []struct {
		name       string
		findings   string
		generation int64
		after      func(issuesFilingFix) // applied after the run proceeded
	}{
		{name: "error item"},
		{name: "schedule deleted", after: func(f issuesFilingFix) {
			f.env.exec(`DELETE FROM run_schedules WHERE id=$1`, f.schedule)
		}},
		{name: "later generation", generation: 2, after: func(f issuesFilingFix) {
			f.env.exec(`UPDATE runs SET claim_generation=2 WHERE id=$1`, f.lead)
		}},
		{name: "unreadable findings", findings: advisoryFindings, after: setFindings(`{"summary":"s","items":"none"}`)},
		{name: "no findings", findings: advisoryFindings, after: setFindings(nil)},
		{name: "no items", findings: advisoryFindings, after: setFindings(`{"summary":"s","items":[]}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIssuesFilingFix(t, 0)
			findings := tc.findings
			if findings == "" {
				findings = exhaustedFindings
			}
			f.decideRounds(t, 1, findings)
			f.proceed(t)
			if tc.after != nil {
				tc.after(f)
			}
			generation := max(tc.generation, 1)
			req := completion(generation, "idea "+token, "details "+token)
			run := f.complete(t, req)
			f.assertNothingFiled(t)
			want := wantPrivateHeader + "\n\nidea [redacted]\n\ndetails [redacted]"
			if run.ReportMd.String != want || !run.ReportOnly {
				t.Fatalf("report_only=%v report_md=%q, want %q", run.ReportOnly, run.ReportMd.String, want)
			}
			// A retried report files nothing and keeps the text.
			if _, _, err := f.svc.SetState(f.env.ctx, f.worker, f.lead, req); err != nil {
				t.Fatalf("retry: %v", err)
			}
			f.assertNothingFiled(t)
			if got := mustRun(t, f.env, f.lead).ReportMd.String; got != want {
				t.Fatalf("report_md after retry = %q", got)
			}
		})
	}
}

// An empty title keeps the body, and the combined text is cut to the report limit.
func TestProceededPrivateProposalBoundsLiveDB(t *testing.T) {
	for _, tc := range []struct{ name, title, body string }{
		{"empty title", "", "the only body"},
		{"over the limit", "idea", strings.Repeat("x", 9000)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newIssuesFilingFix(t, 0)
			f.decideRounds(t, 1, exhaustedFindings)
			f.proceed(t)
			got := f.complete(t, completion(1, tc.title, tc.body)).ReportMd.String
			f.assertNothingFiled(t)
			if !strings.HasPrefix(got, wantPrivateHeader) || len(got) > 8*1024 {
				t.Fatalf("len=%d report_md=%.200q", len(got), got)
			}
			if tc.title == "" && !strings.HasSuffix(got, "the only body") {
				t.Fatalf("an empty title dropped the body: %q", got)
			}
			if tc.title != "" && (len(got) < 8*1024-100 || !strings.Contains(got, "\n\nidea\n\nxxx")) {
				t.Fatalf("len=%d report_md=%.200q", len(got), got)
			}
		})
	}
}

// With no error item in the proceeded round the proposal is filed once, under the fixed notice.
func TestProceededProposalFiledLiveDB(t *testing.T) {
	t.Run("exact body and label", func(t *testing.T) {
		f := newIssuesFilingFix(t, 0)
		f.decideRounds(t, 1, advisoryFindings)
		f.proceed(t)
		req := completion(1, "an idea", "the body")
		run := f.complete(t, req)
		if f.forge.createCalls != 1 || f.proposals(t) != 1 || f.forge.createTitle != "an idea" ||
			f.forge.createBody != wantProceededNotice+"the body" {
			t.Fatalf("creates=%d rows=%d title=%q body=%q", f.forge.createCalls, f.proposals(t), f.forge.createTitle, f.forge.createBody)
		}
		if len(f.forge.createLabels) != 1 || f.forge.createLabels[0] != "proposal::idea-slug" {
			t.Fatalf("labels = %v", f.forge.createLabels)
		}
		// As for every prompt run: the worker's own report_only and report_md are not stored.
		if run.ReportMd.Valid || run.ReportOnly {
			t.Fatalf("report_only=%v report_md=%q", run.ReportOnly, run.ReportMd.String)
		}
		if _, _, err := f.svc.SetState(f.env.ctx, f.worker, f.lead, req); err != nil {
			t.Fatalf("retry: %v", err)
		}
		if f.forge.createCalls != 1 {
			t.Fatalf("a retried report filed again: %d", f.forge.createCalls)
		}
	})
	t.Run("body at the size limit", func(t *testing.T) {
		f := newIssuesFilingFix(t, 0)
		f.decideRounds(t, 1, advisoryFindings)
		f.proceed(t)
		f.complete(t, completion(1, "an idea", strings.Repeat("x", ProposalBodyMaxBytes)))
		got := f.forge.createBody
		if !strings.HasPrefix(got, wantProceededNotice+"xxx") || len(got) > ProposalBodyMaxBytes ||
			len(got) < ProposalBodyMaxBytes-100 {
			t.Fatalf("len=%d body=%.200q", len(got), got)
		}
	})
	t.Run("error item only in an earlier round", func(t *testing.T) {
		f := newIssuesFilingFix(t, 1)
		f.decideRounds(t, 2, exhaustedFindings)
		f.env.exec(`UPDATE cross_checks SET findings=$2::jsonb WHERE lead_run_id=$1 AND round=2`, f.lead, advisoryFindings)
		f.proceed(t)
		f.complete(t, completion(1, "an idea", "the body"))
		if f.forge.createCalls != 1 || f.forge.createBody != wantProceededNotice+"the body" {
			t.Fatalf("creates=%d body=%q", f.forge.createCalls, f.forge.createBody)
		}
	})
	t.Run("a run that did not proceed has no notice", func(t *testing.T) {
		f := newIssuesFilingFix(t, 0)
		f.skipPlanCheck()
		f.complete(t, completion(1, "an idea", "the body"))
		if f.forge.createCalls != 1 || f.forge.createBody != "the body" {
			t.Fatalf("creates=%d body=%q", f.forge.createCalls, f.forge.createBody)
		}
	})
}

// No proposal is filed, stored or kept private unless the raw report proves an empty diff.
func TestProposalFilingNeedsEmptyDiffProofLiveDB(t *testing.T) {
	iid := int64(7)
	head := strings.Repeat("a", 40)
	unproven := func(set func(*StateRequest)) func(*StateRequest) {
		return func(r *StateRequest) {
			r.ReportOnly = nil
			set(r)
		}
	}
	for _, proof := range []struct {
		name string
		drop func(*StateRequest)
		// refused: a report_only report naming published work is rejected whole.
		refused bool
	}{
		{name: "report_only missing", drop: unproven(func(*StateRequest) {})},
		{name: "report_only false", drop: func(r *StateRequest) { r.ReportOnly = boolp(false) }},
		{name: "branch", drop: unproven(func(r *StateRequest) { r.Branch = strp("uzi/run") })},
		{name: "head", drop: unproven(func(r *StateRequest) { r.Head = &head })},
		{name: "completion head", drop: unproven(func(r *StateRequest) { r.CompletionFinalHead = &head })},
		{name: "merge request iid", drop: unproven(func(r *StateRequest) { r.MrIID = &iid })},
		{name: "merge request url", drop: unproven(func(r *StateRequest) { r.MrWebURL = strp("https://forge.e2e/mr/7") })},
		{name: "report_only with a branch", drop: func(r *StateRequest) { r.Branch = strp("uzi/run") }, refused: true},
		{name: "report_only with a head", drop: func(r *StateRequest) { r.Head = &head }, refused: true},
		{name: "report_only with a merge request", drop: func(r *StateRequest) { r.MrIID = &iid }, refused: true},
	} {
		for _, run := range []struct {
			name     string
			findings string // empty: the run did not proceed
		}{{"ordinary", ""}, {"proceeded", advisoryFindings}, {"proceeded private", exhaustedFindings}} {
			t.Run(proof.name+"/"+run.name, func(t *testing.T) {
				f := newIssuesFilingFix(t, 0)
				if run.findings == "" {
					f.skipPlanCheck()
				} else {
					f.decideRounds(t, 1, run.findings)
					f.proceed(t)
				}
				req := completion(1, "an idea", "the body")
				proof.drop(&req)
				_, applied, err := f.svc.SetState(f.env.ctx, f.worker, f.lead, req)
				if proof.refused {
					if !errors.Is(err, ErrInvalidState) || applied {
						t.Fatalf("applied=%v err=%v, want refused", applied, err)
					}
					f.assertNothingFiled(t)
					return
				}
				if err != nil || !applied {
					t.Fatalf("completed report: applied=%v err=%v", applied, err)
				}
				f.assertNothingFiled(t)
				if got := mustRun(t, f.env, f.lead); got.Status != "completed" || strings.Contains(got.ReportMd.String, "an idea") {
					t.Fatalf("status=%s report_md=%q", got.Status, got.ReportMd.String)
				}
			})
		}
	}
}

// A proceeded run that reports prompt_publication_unverified files nothing, and neither a
// checkpoint nor a held ref is published for it.
func TestProceededRunServerControlLiveDB(t *testing.T) {
	f := newIssuesFilingFix(t, 0)
	f.decideRounds(t, 1, advisoryFindings)
	f.proceed(t)
	generation, origin, reason := int64(1), pubUnverifiedOrigin, pubUnverifiedReason
	run, applied, err := f.svc.SetState(f.env.ctx, f.worker, f.lead, StateRequest{
		State: "failed", ClaimGeneration: &generation, FailOrigin: &origin, FailureReason: &reason,
		Proposal: &ProposalPayload{Title: "an idea", Body: "the body"},
	})
	if err != nil || !applied || run.Status != "failed" || run.FailOrigin.String != origin {
		t.Fatalf("failed report: applied=%v status=%q origin=%q err=%v", applied, run.Status, run.FailOrigin.String, err)
	}
	f.assertNothingFiled(t)

	published, err := f.svc.Publish(f.env.ctx, f.worker, f.lead, strings.Repeat("b", 40), []byte("pack"))
	if err != nil || published.Published || published.Skipped != "unsupported" {
		t.Fatalf("checkpoint = %+v, %v", published, err)
	}

	f.svc.p.HeldPublication = true
	holder := f.worker
	holder.ProtocolCapabilities = []string{capability.RecoveryHeldPublicationV1}
	f.env.exec(`UPDATE workers SET protocol_capabilities=$2 WHERE id=$1`, holder.ID, holder.ProtocolCapabilities)
	held := HeldPublishRequest{Tip: heldTestTip, Generation: 1, Coverage: heldTestCov}
	_, gateErr := f.svc.HeldPublishGate(f.env.ctx, holder, f.lead, held)
	_, publishErr := f.svc.PublishHeld(f.env.ctx, holder, f.lead, held, []byte("pack"))
	for _, err := range []error{gateErr, publishErr} {
		if got := heldReason(t, err); got != HeldReasonExcludedOrigin {
			t.Fatalf("held reason = %s", got)
		}
	}
	if _, err := f.env.q.GetHeldPublicationByRunGeneration(f.env.ctx, store.GetHeldPublicationByRunGenerationParams{RunID: f.lead, Generation: 1}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("held row: %v", err)
	}
}

// ClaimRun: a proceeded run goes only to a worker that advertises issues_mode_proceed_v1, and an
// older idle peer does not make a capable claimant defer it.
func TestProceededRunClaimLiveDB(t *testing.T) {
	capable := []string{capability.IssuesModeProceedV1}
	queued := func(t *testing.T, e interlockLiveDB, kind string, mode any) uuid.UUID {
		t.Helper()
		id := e.seedQueuedRun(t, nil, nil)
		if kind == "prompt" {
			e.exec(t, `UPDATE runs SET kind='prompt', issue_iid=NULL, output_mode=$2 WHERE id=$1`, id, mode)
		}
		return id
	}
	claim := func(t *testing.T, e interlockLiveDB, worker uuid.UUID) (uuid.UUID, bool) {
		t.Helper()
		row, err := e.q.GetWorkerByID(e.ctx, worker)
		if err != nil {
			t.Fatal(err)
		}
		run, err := e.q.ClaimRun(e.ctx, claimRunParamsFor(row))
		if errors.Is(err, pgx.ErrNoRows) {
			return uuid.Nil, false
		}
		if err != nil {
			t.Fatalf("ClaimRun: %v", err)
		}
		return run.ID, true
	}

	for _, tc := range []struct {
		name      string
		kind      string
		mode      any
		row       *bool // proceeded; nil: no plan cross-check row
		olderGets bool
	}{
		{name: "proceeded", kind: "prompt", mode: "issues", row: boolp(true)},
		{name: "granted only", kind: "prompt", mode: "issues", row: boolp(false), olderGets: true},
		{name: "ordinary issues mode", kind: "prompt", mode: "issues", olderGets: true},
		{name: "mr mode", kind: "prompt", mode: "mr", olderGets: true},
		{name: "no mode", kind: "prompt", mode: nil, olderGets: true},
		{name: "issue run", kind: "issue", olderGets: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setupInterlockLiveDB(t)
			id := queued(t, e, tc.kind, tc.mode)
			if tc.row != nil {
				insertProceededRound(t, e, id, *tc.row)
			}
			got, claimed := claim(t, e, e.seedWorker(t, nil))
			if claimed != tc.olderGets || (claimed && got != id) {
				t.Fatalf("older worker: claimed=%v run=%s, want claimed=%v", claimed, got, tc.olderGets)
			}
			if tc.olderGets {
				return
			}
			if got, claimed = claim(t, e, e.seedWorker(t, capable)); !claimed || got != id {
				t.Fatalf("capable worker: claimed=%v run=%s", claimed, got)
			}
		})
	}

	for _, tc := range []struct {
		name      string
		peer      []string
		proceeded bool
		claims    bool // the loaded capable claimant takes the run now
	}{
		{name: "older peer does not hold a proceeded run", proceeded: true, claims: true},
		{name: "capable peer holds a proceeded run", peer: capable, proceeded: true},
		// The control: without the mark the same older peer is a spread target.
		{name: "older peer holds an ordinary run"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := setupInterlockLiveDB(t)
			claimant := e.seedSpreadWorker(t, capable, 2)
			e.seedActiveRunOwnedBy(t, claimant)
			e.seedSpreadWorker(t, tc.peer, 2)
			id := queued(t, e, "prompt", "issues")
			if tc.proceeded {
				insertProceededRound(t, e, id, true)
			}
			got, claimed := claim(t, e, claimant)
			if claimed != tc.claims || (claimed && got != id) {
				t.Fatalf("claimed=%v run=%s, want claimed=%v", claimed, got, tc.claims)
			}
		})
	}
}
