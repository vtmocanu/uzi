package workersvc

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5338: an issues-mode run proceeds without a human when its plan revisions run out. These
// tests drive the real submit, decide, status-read and state-report paths.

const exhaustedFindings = `{"summary":"still wrong","items":[{"severity":"error","file":"api/x.go","summary":"confidential finding","rationale":"confidential rationale"}]}`

type exhaustedProceedFixture struct {
	env       codexTestEnv
	svc       *Service
	bcast     *fakeBroadcaster
	worker    store.Worker
	lead      uuid.UUID
	candidate PlanCrossCheckCandidate
	limit     int32
}

// newExhaustedProceedFixture is an eligible run: issues-mode, auto-approved, plan cross-check
// required, a worker that advertises the capability and a guarded recovery hold for the claim.
func newExhaustedProceedFixture(t *testing.T, limit int32) exhaustedProceedFixture {
	t.Helper()
	env, svc, worker, lead, candidate := newAutomaticRoundsFixture(t, limit)
	t.Cleanup(func() {
		env.exec(`DELETE FROM recovery_custody_holds WHERE run_id=$1`, lead)
		env.exec(`DELETE FROM users WHERE id=$1`, worker.UserID)
	})
	env.exec(`UPDATE runs SET kind='prompt', issue_iid=NULL, output_mode='issues' WHERE id=$1`, lead)
	env.exec(`UPDATE workers SET protocol_capabilities=ARRAY['cross_check_v1','cross_check_rounds_v1','issues_mode_proceed_v1'] WHERE id=$1`, worker.ID)
	f := exhaustedProceedFixture{env: env, svc: svc, bcast: &fakeBroadcaster{}, worker: worker, lead: lead, candidate: candidate, limit: limit}
	svc.SetBroadcaster(f.bcast)
	f.hold(1, true)
	return f
}

func (f exhaustedProceedFixture) hold(generation int64, guarded bool) {
	f.env.exec(`INSERT INTO recovery_custody_holds(id,user_id,repo_id,run_id,generation,state,original_worker_id,
 original_worker_identity,live_worker_id,live_run_id,inventory_guarded)
 SELECT gen_random_uuid(), r.user_id, r.repo_id, r.id, $2, 'open', $3::uuid, 'ident', $3::uuid, r.id, $4 FROM runs r WHERE r.id=$1`,
		f.lead, generation, f.worker.ID, guarded)
}

// decideRounds submits and decides REVISE on the first n plan rounds.
func (f exhaustedProceedFixture) decideRounds(t *testing.T, n int32, findings string) {
	t.Helper()
	for round := int32(1); round <= n; round++ {
		cc, err := f.svc.SubmitPlanCrossCheck(f.env.ctx, f.worker, f.lead, 1, f.candidate, round)
		if err != nil {
			t.Fatalf("submit round %d: %v", round, err)
		}
		child := uuid.UUID(cc.CheckerRunID.Bytes)
		f.env.exec(`UPDATE runs SET worker_id=$2,status='running',claim_generation=1 WHERE id=$1`, child, f.worker.ID)
		if _, err := f.svc.DecidePlanCrossCheck(f.env.ctx, f.worker, child, 1, "revise", "revise", []byte(findings)); err != nil {
			t.Fatalf("decide round %d: %v", round, err)
		}
	}
}

func (f exhaustedProceedFixture) status(t *testing.T, generation int64, round int32) PlanCrossCheckStatusResult {
	t.Helper()
	result, err := f.svc.PlanCrossCheckStatusWithReconciliation(f.env.ctx, f.worker, f.lead, generation, round)
	if err != nil {
		t.Fatalf("status: %v", err)
	}
	return result
}

// report is the worker's running report that stores the checked plan.
func (f exhaustedProceedFixture) report(t *testing.T, generation int64) (StateReportResult, error) {
	t.Helper()
	digest, err := f.candidate.Digest()
	if err != nil {
		t.Fatal(err)
	}
	c := f.candidate
	return f.svc.SetStateReportWithReconciliation(f.env.ctx, f.worker, f.lead, StateRequest{
		State: "running", ClaimGeneration: &generation, PlanMd: &c.PlanMd, SizeClass: &c.SizeClass,
		Milestones: &[]Milestone{}, RequiredCapabilities: &c.RequiredCapabilities, RequiredTools: &c.RequiredTools,
		CandidateDigest: hex.EncodeToString(digest),
	})
}

type exhaustedProceedState struct {
	granted, proceeded pgtype.Timestamptz
	verdict            string
	plan               pgtype.Text
	messages           int
	lastSeq            int32
}

func (f exhaustedProceedFixture) state(t *testing.T) exhaustedProceedState {
	t.Helper()
	var s exhaustedProceedState
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT cc.proceed_granted_at, cc.proceeded_at, cc.verdict, r.plan_md,
 (SELECT count(*) FROM run_messages m WHERE m.run_id=r.id AND m.payload->>'outcome'='proceeded_on_exhausted'), r.last_seq
 FROM runs r JOIN cross_checks cc ON cc.lead_run_id=r.id AND cc.stage='plan'
 WHERE r.id=$1 ORDER BY cc.round DESC LIMIT 1`, f.lead).Scan(&s.granted, &s.proceeded, &s.verdict, &s.plan, &s.messages, &s.lastSeq); err != nil {
		t.Fatal(err)
	}
	return s
}

// assertRefusedWrite asserts that the running report stored nothing.
func (f exhaustedProceedFixture) assertRefusedWrite(t *testing.T, generation int64) {
	t.Helper()
	before := f.state(t)
	result, err := f.report(t, generation)
	// A semantic attempt is refused by its own binding check, before the guarded write.
	if (!errors.Is(err, ErrInvalidState) && !errors.Is(err, ErrSemanticGateMismatch)) || result.Applied {
		t.Fatalf("plan write: applied=%v err=%v, want refused", result.Applied, err)
	}
	if after := f.state(t); after != before {
		t.Fatalf("refused report changed state: before=%+v after=%+v", before, after)
	}
}

func TestExhaustedProceedGrantAndPlanWriteLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int32
	}{{"zero budget", 0}, {"one automatic revision", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExhaustedProceedFixture(t, tc.limit)
			f.decideRounds(t, tc.limit+1, exhaustedFindings)

			// Without a status read there is no grant, and the REVISE cannot store the plan.
			f.assertRefusedWrite(t, 1)

			status := f.status(t, 1, tc.limit+1)
			if !status.ProceedOnExhausted || status.Verdict != "revise" {
				t.Fatalf("status: proceed=%v verdict=%s", status.ProceedOnExhausted, status.Verdict)
			}
			granted := f.state(t)
			if !granted.granted.Valid || granted.proceeded.Valid || granted.plan.Valid || granted.verdict != "revise" {
				t.Fatalf("after grant: %+v", granted)
			}

			// A lost answer is re-asked and gets the same grant, and a pause that arrives after
			// the answer does not withdraw it.
			f.env.exec(`UPDATE runs SET pause_requested_at=now(), pause_mode='milestone' WHERE id=$1`, f.lead)
			again := f.status(t, 1, tc.limit+1)
			if !again.ProceedOnExhausted {
				t.Fatal("repeat answer lost the grant")
			}
			if state := f.state(t); state != granted {
				t.Fatalf("repeat wrote: %+v want %+v", state, granted)
			}

			published := len(f.bcast.msgSeqs)
			result, err := f.report(t, 1)
			if err != nil || !result.Applied {
				t.Fatalf("plan write: applied=%v err=%v", result.Applied, err)
			}
			stored := f.state(t)
			if stored.plan.String != f.candidate.PlanMd || !stored.proceeded.Valid || stored.verdict != "revise" ||
				stored.messages != 1 || stored.lastSeq != granted.lastSeq+1 {
				t.Fatalf("after plan write: %+v", stored)
			}
			if result.Reconciliation == nil || result.Reconciliation.LeadLastSeq != stored.lastSeq {
				t.Fatalf("reconciliation does not cover the message: %+v", result.Reconciliation)
			}
			if len(f.bcast.msgSeqs) != published+1 || f.bcast.msgSeqs[published] != stored.lastSeq {
				t.Fatalf("broadcast seqs %v, want one more at %d", f.bcast.msgSeqs, stored.lastSeq)
			}
			var kind, payload string
			if err := f.env.pool.QueryRow(f.env.ctx, `SELECT kind, payload::text FROM run_messages WHERE run_id=$1 AND seq=$2`,
				f.lead, stored.lastSeq).Scan(&kind, &payload); err != nil {
				t.Fatal(err)
			}
			var fields struct {
				text, outcome, round, digest, generation string
			}
			if err := f.env.pool.QueryRow(f.env.ctx, `SELECT payload->>'text', payload->>'outcome', payload->>'round',
 payload->>'candidate_digest', payload->>'claim_generation' FROM run_messages WHERE run_id=$1 AND seq=$2`,
				f.lead, stored.lastSeq).Scan(&fields.text, &fields.outcome, &fields.round, &fields.digest, &fields.generation); err != nil {
				t.Fatal(err)
			}
			digest, err := f.candidate.Digest()
			if err != nil {
				t.Fatal(err)
			}
			wantRound := map[int32]string{0: "1", 1: "2"}[tc.limit]
			if kind != "status" || fields.text == "" || fields.outcome != "proceeded_on_exhausted" || fields.round != wantRound ||
				fields.digest != hex.EncodeToString(digest) || fields.generation != "1" {
				t.Fatalf("message: kind=%s %+v", kind, fields)
			}
			if strings.Contains(payload, "confidential") || strings.Contains(payload, "api/x.go") {
				t.Fatalf("message carries findings: %s", payload)
			}

			// A retried report and a later status read add nothing.
			published = len(f.bcast.msgSeqs)
			retry, err := f.report(t, 1)
			if err != nil || !retry.Applied {
				t.Fatalf("retry: applied=%v err=%v", retry.Applied, err)
			}
			if !f.status(t, 1, tc.limit+1).ProceedOnExhausted {
				t.Fatal("status after the plan write lost the grant")
			}
			if state := f.state(t); state.messages != 1 || state.proceeded != stored.proceeded || state.lastSeq != stored.lastSeq ||
				len(f.bcast.msgSeqs) != published {
				t.Fatalf("retry added a message: %+v broadcasts=%v", state, f.bcast.msgSeqs)
			}
		})
	}
}

func TestExhaustedProceedIneligibleLiveDB(t *testing.T) {
	setRow := func(assignment string) func(*testing.T, exhaustedProceedFixture) {
		return func(_ *testing.T, f exhaustedProceedFixture) {
			f.env.exec(`UPDATE cross_checks SET `+assignment+` WHERE lead_run_id=$1`, f.lead)
		}
	}
	setRun := func(assignment string) func(*testing.T, exhaustedProceedFixture) {
		return func(_ *testing.T, f exhaustedProceedFixture) {
			f.env.exec(`UPDATE runs SET `+assignment+` WHERE id=$1`, f.lead)
		}
	}
	setFindings := func(findings string) func(*testing.T, exhaustedProceedFixture) {
		return func(_ *testing.T, f exhaustedProceedFixture) {
			f.env.exec(`UPDATE cross_checks SET findings=$2::jsonb WHERE lead_run_id=$1`, f.lead, findings)
		}
	}
	attempt := func(generation any) func(*testing.T, exhaustedProceedFixture) {
		return func(_ *testing.T, f exhaustedProceedFixture) {
			f.env.exec(`INSERT INTO checkpoint_publish_attempts(run_id,branch,ref,tip,claim_generation)
 VALUES($1,'uzi/run','refs/uzi-wip/run',$2,$3)`, f.lead, strings.Repeat("b", 40), generation)
		}
	}
	for _, tc := range []struct {
		name  string
		limit int32
		// rounds is how many REVISE rounds are decided; zero means all limit+1.
		rounds int32
		apply  func(*testing.T, exhaustedProceedFixture)
		// generation is the claim generation of the status read; zero means 1.
		generation int64
		eligible   bool
	}{
		{name: "control", eligible: true},
		{name: "revisions not exhausted", limit: 1, rounds: 1},
		{name: "block", apply: setRow(`verdict='block', reason_class='block'`)},
		{name: "approve", apply: setRow(`verdict='approve', reason_class='approve'`)},
		{name: "timed out", apply: setRow(`verdict='failed', reason_class='timed_out'`)},
		{name: "model timeout", apply: setRow(`verdict='failed', reason_class='model_timeout'`)},
		{name: "model error", apply: setRow(`verdict='failed', reason_class='model_error'`)},
		{name: "interrupted", apply: setRow(`interrupted_at=now()`)},
		{name: "invalid findings", apply: setFindings(`{"summary":"s","items":"none"}`)},
		{name: "invalid severity", apply: setFindings(`{"summary":"s","items":[{"severity":"huge","file":"f","summary":"s","rationale":"r"}]}`)},
		{name: "empty findings", apply: setFindings(`{}`)},
		{name: "no items", apply: setFindings(`{"summary":"s","items":[]}`)},
		{name: "blank summary", apply: setFindings(`{"summary":" ","items":[{"severity":"error","file":"f","summary":"s","rationale":"r"}]}`)},
		{name: "blank item file", apply: setFindings(`{"summary":"s","items":[{"severity":"error","file":"","summary":"s","rationale":"r"}]}`)},
		{name: "missing rationale", apply: setFindings(`{"summary":"s","items":[{"severity":"error","file":"f","summary":"s"}]}`)},
		{name: "pending pause", apply: setRun(`pause_requested_at=now(), pause_mode='milestone'`)},
		{name: "unfinished publication", apply: attempt(int64(1))},
		{name: "unfinished publication of an earlier generation", apply: attempt(int64(0))},
		{name: "unfinished publication without a generation", apply: attempt(nil)},
		{name: "no recovery hold", apply: func(_ *testing.T, f exhaustedProceedFixture) {
			f.env.exec(`DELETE FROM recovery_custody_holds WHERE run_id=$1`, f.lead)
		}},
		{name: "unguarded recovery hold", apply: func(_ *testing.T, f exhaustedProceedFixture) {
			f.env.exec(`DELETE FROM recovery_custody_holds WHERE run_id=$1`, f.lead)
			f.hold(1, false)
		}},
		{name: "stale generation", generation: 2, apply: func(_ *testing.T, f exhaustedProceedFixture) {
			f.env.exec(`UPDATE runs SET claim_generation=2 WHERE id=$1`, f.lead)
			f.hold(2, true)
		}},
		{name: "worker without the capability", apply: func(_ *testing.T, f exhaustedProceedFixture) {
			f.env.exec(`UPDATE workers SET protocol_capabilities=ARRAY['cross_check_v1','cross_check_rounds_v1'] WHERE id=$1`, f.worker.ID)
		}},
		{name: "mr output mode", apply: setRun(`output_mode='mr'`)},
		{name: "no output mode", apply: setRun(`output_mode=NULL`)},
		{name: "not auto-approved", apply: setRun(`auto_approve=false`)},
		// runs_plan_cross_check_mode_check allows gated only without required and auto-approve.
		{name: "gated", apply: setRun(`plan_cross_check_required=false, auto_approve=false, plan_cross_check_gated=true`)},
		{name: "issue run", apply: setRun(`kind='issue', issue_iid=2150, output_mode=NULL`)},
		{name: "self-improve run", apply: setRun(`kind='self_improve', issue_iid=2150, output_mode=NULL`)},
		{name: "stored plan", apply: setRun(`plan_md='an earlier plan'`)},
		{name: "semantic planning", apply: enrollExhaustedSemantic},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newExhaustedProceedFixture(t, tc.limit)
			rounds := tc.rounds
			if rounds == 0 {
				rounds = tc.limit + 1
			}
			f.decideRounds(t, rounds, exhaustedFindings)
			if tc.apply != nil {
				tc.apply(t, f)
			}
			generation := tc.generation
			if generation == 0 {
				generation = 1
			}
			status := f.status(t, generation, rounds)
			if status.ProceedOnExhausted != tc.eligible || f.state(t).granted.Valid != tc.eligible {
				t.Fatalf("proceed=%v state=%+v, want eligible=%v", status.ProceedOnExhausted, f.state(t), tc.eligible)
			}
			// Without a grant no REVISE stores a plan. An approval stores one as before.
			if !tc.eligible && tc.name != "approve" && tc.name != "stored plan" {
				f.assertRefusedWrite(t, generation)
			}
		})
	}
}

func TestExhaustedProceedDiscardedHoldKeepsGateLiveDB(t *testing.T) {
	f := newExhaustedProceedFixture(t, 0)
	f.decideRounds(t, 1, exhaustedFindings)

	f.discardHold(t)

	status := f.status(t, 1, 1)
	if status.ProceedOnExhausted || status.Verdict != "revise" || f.state(t).granted.Valid {
		t.Fatalf("discarded hold authorized proceeding: %+v", status)
	}
	f.assertRefusedWrite(t, 1)

	c := f.candidate
	generation, presentation, reason := int64(1), uuid.New(), "revisions_exhausted"
	gate, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.worker, f.lead, StateRequest{
		State: "awaiting_approval", ClaimGeneration: &generation, PlanMd: &c.PlanMd, SizeClass: &c.SizeClass,
		Milestones: &[]Milestone{}, RequiredCapabilities: &c.RequiredCapabilities, RequiredTools: &c.RequiredTools,
		PresentationID: &presentation, PlanCrossCheckGateReason: &reason,
	})
	if err != nil || !gate.Applied || !f.status(t, 1, 1).Parked {
		t.Fatalf("human gate: applied=%v err=%v", gate.Applied, err)
	}
}

func TestExhaustedProceedGrantReplaysAfterDiscardLiveDB(t *testing.T) {
	f := newExhaustedProceedFixture(t, 0)
	f.decideRounds(t, 1, exhaustedFindings)
	if !f.status(t, 1, 1).ProceedOnExhausted {
		t.Fatal("an open guarded hold did not authorize proceeding")
	}
	granted := f.state(t).granted
	f.discardHold(t)

	if !f.status(t, 1, 1).ProceedOnExhausted || !granted.Valid || f.state(t).granted != granted {
		t.Fatal("discard withdrew or replaced a committed grant")
	}
}

func (f exhaustedProceedFixture) discardHold(t *testing.T) {
	t.Helper()
	var holdID uuid.UUID
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT id FROM recovery_custody_holds WHERE run_id=$1 AND generation=1`, f.lead).Scan(&holdID); err != nil {
		t.Fatal(err)
	}
	rows, err := store.New(f.env.pool).DiscardCustodyHoldForOwner(f.env.ctx, store.DiscardCustodyHoldForOwnerParams{
		HoldID: holdID, RunID: f.lead, UserID: f.worker.UserID,
		ReleaseEvidence: pgtype.Text{String: "owner_discard", Valid: true},
	})
	if err != nil || rows != 1 {
		t.Fatalf("discard: rows=%d err=%v", rows, err)
	}
}

// enrollExhaustedSemantic turns the decided attempt into a semantic one: an immutable candidate in
// history, its digest on the row, and the run's semantic_planning enrollment.
func enrollExhaustedSemantic(t *testing.T, f exhaustedProceedFixture) {
	t.Helper()
	structural, proposal, captures := semanticFixture()
	f.candidate.Milestones = structural.Milestones
	candidate, _, err := compileSemanticProposal(f.candidate, semanticJSON(t, proposal), captures)
	if err != nil {
		t.Fatal(err)
	}
	// The server mints criterion IDs and history revisions from 1; the checker digest covers both.
	candidate.Revision = 1
	for i := range candidate.Criteria {
		candidate.Criteria[i].ID = uuid.NewString()
	}
	identity := f.candidate
	identity.CandidateIdentityVersion, identity.SemanticCandidate = semanticIdentityVersion, &candidate
	digest, err := semanticCheckerDigest(identity, candidate)
	if err != nil {
		t.Fatal(err)
	}
	candidate.Digest = hex.EncodeToString(digest)
	// A prompt run stores no milestones, so the criteria's milestone is set on the row directly.
	f.env.exec(`UPDATE cross_checks SET candidate_digest=decode($2,'hex'), milestones=$3::jsonb WHERE lead_run_id=$1`,
		f.lead, candidate.Digest, string(f.candidate.Milestones))
	f.env.exec(`INSERT INTO semantic_planning(run_id,enrollment) VALUES($1,$2::jsonb)`, f.lead,
		`{"profile":"semantic","policy":{"version":1,"model":"sonnet","max_reviews":3,"max_invocations":2,"max_tokens":120000,"max_seconds":900}}`)
	f.env.exec(`INSERT INTO semantic_candidate_history(run_id,revision,candidate) VALUES($1,$2,$3::jsonb)`,
		f.lead, candidate.Revision, string(semanticJSON(t, candidate)))
}

// A grant relies on no unfinished publication. If a row appears afterwards, the plan write refuses.
func TestExhaustedProceedAttemptAfterGrantRefusesWriteLiveDB(t *testing.T) {
	f := newExhaustedProceedFixture(t, 0)
	f.decideRounds(t, 1, exhaustedFindings)
	if !f.status(t, 1, 1).ProceedOnExhausted {
		t.Fatal("not granted")
	}
	f.env.exec(`INSERT INTO checkpoint_publish_attempts(run_id,branch,ref,tip,claim_generation)
 VALUES($1,'uzi/run','refs/uzi-wip/run',$2,1)`, f.lead, strings.Repeat("b", 40))
	f.assertRefusedWrite(t, 1)
}

// The worker is told only after the grant is committed.
func TestExhaustedProceedCommitFailureLiveDB(t *testing.T) {
	f := newExhaustedProceedFixture(t, 0)
	f.decideRounds(t, 1, exhaustedFindings)
	f.svc.SetTxBeginner(&failFirstCommitBeginner{pool: f.env.pool})
	result, err := f.svc.PlanCrossCheckStatusWithReconciliation(f.env.ctx, f.worker, f.lead, 1, 1)
	if !errors.Is(err, errInjectedCommit) || result.ProceedOnExhausted {
		t.Fatalf("failed commit: proceed=%v err=%v", result.ProceedOnExhausted, err)
	}
	if f.state(t).granted.Valid {
		t.Fatal("grant survived a failed commit")
	}
	if !f.status(t, 1, 1).ProceedOnExhausted {
		t.Fatal("retry not granted")
	}
}

// A run that went to the human gate after a grant, and was approved there, did not proceed.
func TestExhaustedProceedHumanApprovalIsNotProceededLiveDB(t *testing.T) {
	f := newExhaustedProceedFixture(t, 0)
	f.decideRounds(t, 1, exhaustedFindings)
	if !f.status(t, 1, 1).ProceedOnExhausted {
		t.Fatal("not granted")
	}
	c := f.candidate
	generation, presentation, reason := int64(1), uuid.New(), "revisions_exhausted"
	gate, err := f.svc.SetStateReportWithReconciliation(f.env.ctx, f.worker, f.lead, StateRequest{
		State: "awaiting_approval", ClaimGeneration: &generation, PlanMd: &c.PlanMd, SizeClass: &c.SizeClass,
		Milestones: &[]Milestone{}, RequiredCapabilities: &c.RequiredCapabilities, RequiredTools: &c.RequiredTools,
		PresentationID: &presentation, PlanCrossCheckGateReason: &reason,
	})
	if err != nil || !gate.Applied {
		t.Fatalf("gate: applied=%v err=%v", gate.Applied, err)
	}
	if f.status(t, 1, 1).ProceedOnExhausted {
		t.Fatal("a parked run was told to proceed")
	}
	if _, err := f.svc.SubmitInput(f.env.ctx, f.worker.UserID, f.lead, "approve_plan", "", nil); err != nil {
		t.Fatalf("approve: %v", err)
	}
	f.worker.ProtocolCapabilities = []string{capability.InputReceiptsV1}
	var approval int64
	if err := f.env.pool.QueryRow(f.env.ctx, `SELECT id FROM run_user_inputs WHERE run_id=$1 AND kind='approve_plan'`, f.lead).Scan(&approval); err != nil {
		t.Fatal(err)
	}
	if receipt, err := f.svc.AckInputs(f.env.ctx, f.worker, f.lead, 1, []int64{approval}); err != nil || !receipt.Active {
		t.Fatalf("ack: %+v %v", receipt, err)
	}
	if receipt, err := f.svc.ApplyInputs(f.env.ctx, f.worker, f.lead, 1, []int64{approval}); err != nil || !receipt.Active {
		t.Fatalf("apply: %+v %v", receipt, err)
	}
	// After a human approval the worker's running report carries no plan.
	_, applied, err := f.svc.SetState(f.env.ctx, f.worker, f.lead, StateRequest{State: "running", ClaimGeneration: &generation})
	if err != nil || !applied {
		t.Fatalf("running after approval: applied=%v err=%v", applied, err)
	}
	if state := f.state(t); state.proceeded.Valid || state.messages != 0 {
		t.Fatalf("a human approval was recorded as proceeding: %+v", state)
	}
	if f.status(t, 1, 1).ProceedOnExhausted {
		t.Fatal("an approved run was told it proceeded")
	}
}

// When the running write matches no row after the plan write matched, the plan, proceeded_at and
// the message are all rolled back.
func TestExhaustedProceedRunningRefusalRollsBackLiveDB(t *testing.T) {
	f := newExhaustedProceedFixture(t, 0)
	f.decideRounds(t, 1, exhaustedFindings)
	if !f.status(t, 1, 1).ProceedOnExhausted {
		t.Fatal("not granted")
	}
	before := f.state(t)
	// An unresolved policy hold is refused by SetRunRunning and not read by SetRunAutopilotPlan.
	f.env.exec(`UPDATE runs SET policy_outcome_id=gen_random_uuid(), policy_continuation_mode='same_conversation',
 policy_applying_worker_id=$2, policy_source_generation=1, policy_applying_generation=1, policy_preserve_required=true WHERE id=$1`,
		f.lead, f.worker.ID)
	published := len(f.bcast.msgSeqs)
	result, err := f.report(t, 1)
	if err != nil || result.Applied || result.Reconciliation != nil {
		t.Fatalf("refused running write: applied=%v reconciliation=%+v err=%v", result.Applied, result.Reconciliation, err)
	}
	if after := f.state(t); after != before || len(f.bcast.msgSeqs) != published {
		t.Fatalf("partial write: before=%+v after=%+v broadcasts=%v", before, after, f.bcast.msgSeqs)
	}
	f.env.exec(`UPDATE runs SET policy_resolved_at=now() WHERE id=$1`, f.lead)
	result, err = f.report(t, 1)
	if err != nil || !result.Applied {
		t.Fatalf("after the hold resolved: applied=%v err=%v", result.Applied, err)
	}
	if state := f.state(t); !state.proceeded.Valid || state.messages != 1 || !state.plan.Valid {
		t.Fatalf("after the hold resolved: %+v", state)
	}
}
