package workersvc

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

func seedRevisionTarget(t *testing.T, f *gateFix, run uuid.UUID, source int64) int64 {
	t.Helper()
	var id int64
	if err := f.pool.QueryRow(f.ctx, `INSERT INTO run_user_inputs
 (run_id, kind, body, gate_binding, gate_revision, consumed_at, consumed_worker_id, consumed_claim_generation)
 VALUES ($1, 'revise_plan', 'revise', 'bound', $2, now(), $3, 1) RETURNING id`, run, source, f.wkr.ID).Scan(&id); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestPlanRevisionRetrySettlementLiveDB(t *testing.T) {
	f := newGateFix(t, 1)
	run := f.newRun("issue")
	source := gateReq(i64(1), uid())
	f.mustPublish(run, source, 1)
	spare := seedRevisionTarget(t, f, run, 1)
	predecessor := seedRevisionTarget(t, f, run, 1)
	active := seedRevisionTarget(t, f, run, 1)
	req := gateReq(i64(1), uid())
	plan := "# Revised plan"
	req.PlanMd, req.ExpectedGateRevision, req.RevisionInputID = &plan, i64(1), &active
	req.SupersededRevisionInputIDs = []int64{predecessor}
	result, err := f.svc.SetStateReportWithReconciliation(f.ctx, f.wkr, run, req)
	if err != nil || !result.Applied || result.GateRevision != 2 ||
		result.RevisionInputID == nil || *result.RevisionInputID != active ||
		!reflect.DeepEqual(result.SupersededRevisionInputIDs, []int64{predecessor}) {
		t.Fatalf("publication: %+v %v", result, err)
	}
	var settled bool
	if err := f.pool.QueryRow(f.ctx, `SELECT count(*) = 2 AND bool_and(applied_at IS NOT NULL)
 AND bool_and(CASE WHEN id = $2 THEN disposition = 'superseded' ELSE disposition IS DISTINCT FROM 'superseded' END)
 FROM run_user_inputs WHERE run_id = $1 AND id = ANY($3::bigint[])`, run, predecessor, []int64{predecessor, active}).Scan(&settled); err != nil || !settled {
		t.Fatalf("settlement=%v err=%v", settled, err)
	}
	// The same plan published without receipt metadata has the same approval digest
	// and candidate snapshot. Retaining the presentation must preserve replay proof.
	plainRun := f.newRun("issue")
	plainReq := req
	plainReq.ExpectedGateRevision, plainReq.RevisionInputID, plainReq.SupersededRevisionInputIDs = nil, nil, nil
	f.mustPublish(plainRun, plainReq, 1)
	published, plain := f.row(run), f.row(plainRun)
	if !reflect.DeepEqual(published.digest, plain.digest) || !reflect.DeepEqual(published.candidate, plain.candidate) {
		t.Fatal("receipt changed approval digest or candidate")
	}
	f.mustPublish(run, plainReq, 2)
	retained := f.row(run)
	if !reflect.DeepEqual(published.payload, retained.payload) || !reflect.DeepEqual(published.digest, retained.digest) || !reflect.DeepEqual(published.candidate, retained.candidate) {
		t.Fatal("retain changed snapshot or receipt proof")
	}
	var before string
	if err := f.pool.QueryRow(f.ctx, `SELECT applied_at::text FROM run_user_inputs WHERE id=$1`, active).Scan(&before); err != nil {
		t.Fatal(err)
	}
	replay, err := f.svc.SetStateReportWithReconciliation(f.ctx, f.wkr, run, req)
	if err != nil || !replay.Applied || replay.GateRevision != 2 || replay.RevisionInputID == nil || *replay.RevisionInputID != active {
		t.Fatalf("replay: %+v %v", replay, err)
	}
	var after string
	if err := f.pool.QueryRow(f.ctx, `SELECT applied_at::text FROM run_user_inputs WHERE id=$1`, active).Scan(&after); err != nil || before != after {
		t.Fatalf("replay changed settlement: %q %q %v", before, after, err)
	}
	for _, mode := range []string{"extra target", "historical", "changed payload"} {
		t.Run(mode, func(t *testing.T) {
			stale := req
			switch mode {
			case "extra target":
				// A pending older target cannot be swept into an already committed receipt.
				stale.SupersededRevisionInputIDs = []int64{spare, predecessor}
			case "historical":
				stale.PresentationID = source.PresentationID
			case "changed payload":
				changed := "# Changed"
				stale.PlanMd = &changed
			}
			_, applied, _, err := f.report(run, stale)
			if !errors.Is(err, ErrStaleRevisionSource) || applied {
				t.Fatalf("refusal: applied=%v err=%v", applied, err)
			}
			// The refused modes (historical, changed payload) charge once for claim 1 (issue #3081).
			wantRefusals := int32(1)
			if mode == "extra target" {
				wantRefusals = 0
			}
			row := f.row(run)
			if row.revision != 2 || row.refusals != wantRefusals || row.status != "awaiting_approval" {
				t.Fatalf("refusal changed newer plan: %+v", row)
			}
		})
	}
}

func TestPlanRevisionRetryRequiresPersistablePlanLiveDB(t *testing.T) {
	planPointer := func(body string) *string { return &body }
	for _, value := range []*string{nil, planPointer(""), planPointer(" \n\t"), planPointer("\x00")} {
		f := newGateFix(t, 1)
		run := f.newRun("issue")
		f.mustPublish(run, gateReq(i64(1), uid()), 1)
		active := seedRevisionTarget(t, f, run, 1)
		req := gateReq(i64(1), uid())
		req.PlanMd, req.ExpectedGateRevision, req.RevisionInputID = value, i64(1), &active
		if _, applied, _, err := f.report(run, req); !errors.Is(err, ErrInvalidState) || applied {
			t.Fatalf("missing plan accepted: applied=%v err=%v", applied, err)
		}
		var pending bool
		if err := f.pool.QueryRow(f.ctx, "SELECT applied_at IS NULL FROM run_user_inputs WHERE id=$1", active).Scan(&pending); err != nil || !pending {
			t.Fatalf("missing plan settled feedback: pending=%v err=%v", pending, err)
		}
		if row := f.row(run); row.revision != 1 || row.refusals != 0 {
			t.Fatalf("missing plan changed the gate: %+v", row)
		}
	}
}

func TestPlanRevisionRetryValidationAndRestorationLiveDB(t *testing.T) {
	f := newGateFix(t, 1)
	run := f.newRun("issue")
	source := gateReq(i64(1), uid())
	f.mustPublish(run, source, 1)
	active := seedRevisionTarget(t, f, run, 1)
	req := gateReq(i64(1), uid())
	req.ExpectedGateRevision, req.RevisionInputID = i64(1), &active
	// A current publication must not persist if one target is not ACKed by this claim.
	f.exec(`UPDATE run_user_inputs SET consumed_worker_id=$2 WHERE id=$1`, active, uuid.New())
	if _, applied, _, err := f.report(run, req); !errors.Is(err, ErrStaleRevisionSource) || applied {
		t.Fatalf("wrong ACK: %v %v", applied, err)
	}
	if row := f.row(run); row.revision != 1 || row.refusals != 0 {
		t.Fatalf("failed publication mutated: %+v", row)
	}
	f.exec(`UPDATE runs SET status='awaiting_input', status_since=now() - interval '1 hour' WHERE id=$1`, run)
	source.ExpectedGateRevision = i64(1)
	f.mustPublish(run, source, 1)
	var pending bool
	if err := f.pool.QueryRow(f.ctx, `SELECT applied_at IS NULL FROM run_user_inputs WHERE id=$1`, active).Scan(&pending); err != nil || !pending {
		t.Fatalf("restoration settled input: %v %v", pending, err)
	}
}

func TestPlanRevisionRetryControlsLiveDB(t *testing.T) {
	for _, mode := range []string{"stale claim", "released", "paused", "terminal", "wrong target source", "duplicate predecessor"} {
		t.Run(mode, func(t *testing.T) {
			f := newGateFix(t, 1)
			run := f.newRun("issue")
			f.mustPublish(run, gateReq(i64(1), uid()), 1)
			predecessor := seedRevisionTarget(t, f, run, 1)
			active := seedRevisionTarget(t, f, run, 1)
			req := gateReq(i64(1), uid())
			req.ExpectedGateRevision, req.RevisionInputID = i64(1), &active
			req.SupersededRevisionInputIDs = []int64{predecessor}
			var want error
			switch mode {
			case "stale claim":
				req.ClaimGeneration = i64(2)
				want = ErrStaleClaim
			case "released":
				f.exec("UPDATE runs SET claim_released_at=now() WHERE id=$1", run)
				want = ErrStaleClaim
			case "paused":
				f.exec("UPDATE runs SET status='paused' WHERE id=$1", run)
			case "terminal":
				f.exec("UPDATE runs SET status='cancelled' WHERE id=$1", run)
			case "wrong target source":
				f.exec("UPDATE run_user_inputs SET gate_revision=2 WHERE id=$1", predecessor)
				want = ErrStaleRevisionSource
			case "duplicate predecessor":
				req.SupersededRevisionInputIDs = []int64{predecessor, predecessor}
				want = ErrInvalidState
			}
			before := f.row(run)
			_, applied, _, err := f.report(run, req)
			if applied || !errors.Is(err, want) {
				t.Fatalf("control: applied=%v err=%v want=%v", applied, err, want)
			}
			if after := f.row(run); !reflect.DeepEqual(before, after) {
				t.Fatalf("declined report mutated run: before=%+v after=%+v", before, after)
			}
			var pending bool
			if err := f.pool.QueryRow(f.ctx, "SELECT bool_and(applied_at IS NULL) FROM run_user_inputs WHERE run_id=$1", run).Scan(&pending); err != nil || !pending {
				t.Fatalf("declined report settled targets: %v %v", pending, err)
			}
		})
	}
}

// revisionSourceRaceStore advances the committed source between the initial
// ownership read and SetState's locking read. It fires once and never retries.
type revisionSourceRaceStore struct {
	Store
	afterRead func()
}

func (q *revisionSourceRaceStore) GetRunOwnedByWorker(ctx context.Context, arg store.GetRunOwnedByWorkerParams) (store.Run, error) {
	run, err := q.Store.GetRunOwnedByWorker(ctx, arg)
	if err == nil && q.afterRead != nil {
		hook := q.afterRead
		q.afterRead = nil
		hook()
	}
	return run, err
}

func TestPlanRevisionRetrySourceLockRaceLiveDB(t *testing.T) {
	for _, state := range []string{"awaiting_approval", "failed"} {
		t.Run(state, func(t *testing.T) {
			f := newGateFix(t, 1)
			run := f.newRun("issue")
			f.mustPublish(run, gateReq(i64(1), uid()), 1)
			req := StateRequest{State: state, ClaimGeneration: i64(1), ExpectedGateRevision: i64(1)}
			if state == "awaiting_approval" {
				req = gateReq(i64(1), uid())
				req.ExpectedGateRevision = i64(1)
				id := seedRevisionTarget(t, f, run, 1)
				req.RevisionInputID = &id
			} else {
				f.exec(`UPDATE runs SET stop_kind='plan_rejected' WHERE id=$1`, run)
			}
			f.svc.q = &revisionSourceRaceStore{Store: f.q, afterRead: func() {
				f.exec(`UPDATE runs SET gate_revision=2, gate_presentation_id=$2 WHERE id=$1`, run, uuid.New())
			}}
			_, applied, _, err := f.report(run, req)
			if !errors.Is(err, ErrStaleRevisionSource) || applied {
				t.Fatalf("stale source race: applied=%v err=%v", applied, err)
			}
			row := f.row(run)
			if row.revision != 2 || row.status != "awaiting_approval" || row.refusals != 0 {
				t.Fatalf("race changed winner: %+v", row)
			}
		})
	}
}

// A reclaimed flight whose `running` report the api declined is still `claimed` at the new claim
// generation. Before an owed plan-revision turn it re-presents the retained source presentation:
// a source-fenced awaiting_approval report under the run's current presentation id, carrying
// expected_gate_revision, no revision_input_id, no milestones and no plan_changed_files. The
// tests below pin the existing api behaviour that acknowledgment depends on.

const claimedAckPlan = "# Plan under revision\n\nThe presentation the revision retry is sourced from."

// claimedAck is one run modelled in that state: its source presentation published at revision
// 2, a bound revise_plan input owed against it, and (after reclaim) the same worker holding the
// run `claimed` at the next claim generation with the input re-consumed at that generation.
type claimedAck struct {
	f        *gateFix
	run      uuid.UUID
	source   StateRequest // the presentation the revision retry is sourced from
	revision int64        // the gate revision that presentation holds
	target   int64        // the bound revise_plan input owed against that revision
	reason   string       // the stored plan_cross_check_gate_reason, empty when NULL
	before   gateRow      // the run row once the source presentation is published
	files    []string     // the plan_changed_files the source presentation stored
	gen      int64        // the claim generation after reclaim
}

// newClaimedAck publishes the source presentation and seeds the owed input. A gated run stores
// plan_cross_check_gate_reason 'revise': the fixture worker does not advertise
// cross_check_gated_v1, so the server would otherwise record worker_unsupported itself, and a
// stored reason that no re-derivation produces shows that a retained gate keeps what it stored.
func newClaimedAck(t *testing.T, shared *gateFix, gated bool) *claimedAck {
	t.Helper()
	// Bind the fixture to this subtest so its helpers fail the subtest rather than the parent.
	bound := *shared
	bound.t = t
	f := &bound
	run := f.newRun("issue")
	if gated {
		f.exec(`UPDATE runs SET plan_cross_check_gated = true WHERE id = $1`, run)
	}
	// An earlier presentation first, so the retry source is not revision 1.
	f.mustPublish(run, gateReq(i64(1), uid()), 1)
	plan, tools, size := claimedAckPlan, []string{capability.ToolGo}, "m"
	source := gateReq(i64(1), uid())
	source.PlanMd, source.RequiredTools, source.SizeClass = &plan, &tools, &size
	f.mustPublish(run, source, 2)
	a := &claimedAck{f: f, run: run, source: source, revision: 2, before: f.row(run)}
	if gated {
		a.reason = "revise"
		f.exec(`UPDATE runs SET plan_cross_check_gate_reason = $2 WHERE id = $1`, run, a.reason)
	}
	a.files = a.changedFiles()
	if len(a.files) == 0 {
		t.Fatal("the source presentation stored no plan_changed_files")
	}
	a.target = seedRevisionTarget(t, f, run, a.revision)
	return a
}

func (a *claimedAck) changedFiles() []string {
	a.f.t.Helper()
	var files []string
	if err := a.f.pool.QueryRow(a.f.ctx, `SELECT plan_changed_files FROM runs WHERE id = $1`, a.run).Scan(&files); err != nil {
		a.f.t.Fatal(err)
	}
	return files
}

// reclaim moves the run to the next claim generation under the same worker with the claim
// unreleased and the status still `claimed`, then re-consumes the owed input at that generation
// as the reclaimed worker's input acknowledgment does.
func (a *claimedAck) reclaim() {
	t := a.f.t
	t.Helper()
	if err := a.f.pool.QueryRow(a.f.ctx, `UPDATE runs SET status = 'claimed', claim_generation = claim_generation + 1,
	        claim_released_at = NULL WHERE id = $1 RETURNING claim_generation`, a.run).Scan(&a.gen); err != nil {
		t.Fatal(err)
	}
	a.f.exec(`UPDATE run_user_inputs SET consumed_at = now(), consumed_worker_id = $2, consumed_claim_generation = $3,
	        applied_at = NULL WHERE id = $1`, a.target, a.f.wkr.ID, a.gen)
	if row := a.f.row(a.run); row.status != "claimed" || row.generation != a.before.generation+1 || row.generation != a.gen {
		t.Fatalf("reclaim modelled status %q at generation %d, want claimed at %d", row.status, row.generation, a.before.generation+1)
	}
}

// ack is the acknowledgment the reclaimed worker builds from its claim: the retained
// presentation's id, plan and presented requirement fields, the source revision, and nothing
// else (no revision_input_id, no milestones, no plan_changed_files).
func (a *claimedAck) ack(gen int64) StateRequest {
	return StateRequest{
		State:                "awaiting_approval",
		ClaimGeneration:      &gen,
		PresentationID:       a.source.PresentationID,
		PlanMd:               a.source.PlanMd,
		RequiredCapabilities: a.source.RequiredCapabilities,
		RequiredTools:        a.source.RequiredTools,
		SizeClass:            a.source.SizeClass,
		ExpectedGateRevision: i64(a.revision),
	}
}

// acknowledge sends the acknowledgment through the entry the worker's state report reaches
// (SetStateReportWithReconciliation) and requires what the worker accepts as confirmation: applied,
// answered with the source revision, and the run returned as awaiting_approval, not as the
// pre-write `claimed` (or `queued`) row.
func (a *claimedAck) acknowledge(step string, req StateRequest) {
	t := a.f.t
	t.Helper()
	result, err := a.f.svc.SetStateReportWithReconciliation(a.f.ctx, a.f.wkr, a.run, req)
	if err != nil || !result.Applied || result.GateRevision != a.revision || result.Run.Status != "awaiting_approval" {
		t.Fatalf("%s: acknowledgment = (applied %v, revision %d, returned status %q, err %v), want applied at revision %d with the run returned awaiting_approval",
			step, result.Applied, result.GateRevision, result.Run.Status, err, a.revision)
	}
}

// revised is the owed turn's publication: a fresh presentation under the source revision,
// settling the input.
func (a *claimedAck) revised() StateRequest {
	req := gateReq(i64(a.gen), uid())
	plan, target := "# Revised plan", a.target
	req.PlanMd, req.ExpectedGateRevision, req.RevisionInputID = &plan, i64(a.revision), &target
	return req
}

// requireRetained requires the run to hold exactly the source presentation, as awaiting_approval
// at the reclaim generation: same revision and presentation id, snapshot, digest, plan,
// requirement columns and candidate, no refusal accounting, the stored gate reason and the
// stored plan_changed_files. status_since and updated_at are deliberately not compared: every
// accepted retain refreshes them.
func (a *claimedAck) requireRetained(step string) {
	t := a.f.t
	t.Helper()
	got := a.f.row(a.run)
	want := a.before
	want.status, want.generation = "awaiting_approval", a.gen
	if !reflect.DeepEqual(want, got) {
		t.Fatalf("%s: the retained gate changed: status %q (want %q), revision %d (want %d), generation %d (want %d), refusals %d (want %d); presentation kept %v, payload kept %v, digest kept %v, plan kept %v, requirements kept %v, candidate kept %v",
			step, got.status, want.status, got.revision, want.revision, got.generation, want.generation, got.refusals, want.refusals,
			reflect.DeepEqual(got.presentation, want.presentation), string(got.payload) == string(want.payload),
			string(got.digest) == string(want.digest), reflect.DeepEqual(got.planMd, want.planMd),
			reflect.DeepEqual(got.caps, want.caps) && reflect.DeepEqual(got.tools, want.tools) && got.sizeClass == want.sizeClass,
			string(got.candidate) == string(want.candidate))
	}
	if reason, set := a.f.gateReasonOf(t, a.run); set != (a.reason != "") || reason != a.reason {
		t.Fatalf("%s: plan_cross_check_gate_reason = %q (set %v), want %q", step, reason, set, a.reason)
	}
	if files := a.changedFiles(); !reflect.DeepEqual(files, a.files) {
		t.Fatalf("%s: plan_changed_files = %q, want the source presentation's %q", step, files, a.files)
	}
	a.requireTargetOwed(step)
}

// requireTargetOwed requires the input to still be consumed at the reclaim generation, unapplied
// and not superseded.
func (a *claimedAck) requireTargetOwed(step string) {
	t := a.f.t
	t.Helper()
	var owed bool
	if err := a.f.pool.QueryRow(a.f.ctx, `SELECT applied_at IS NULL AND disposition IS DISTINCT FROM 'superseded'
	        AND consumed_claim_generation = $2 FROM run_user_inputs WHERE id = $1`, a.target, a.gen).Scan(&owed); err != nil || !owed {
		t.Fatalf("%s: the owed revision input is no longer pending at generation %d: owed=%v err=%v", step, a.gen, owed, err)
	}
}

func TestPlanRevisionClaimedAcknowledgmentLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	for _, c := range []struct {
		name  string
		gated bool
	}{{"ordinary", false}, {"gated", true}} {
		t.Run(c.name, func(t *testing.T) {
			a := newClaimedAck(t, f, c.gated)
			a.reclaim()
			ack := a.ack(a.gen)

			// The acknowledgment is applied from `claimed`, answered with the source revision, and
			// leaves the presentation, its requirements, the gate reason and the owed input alone.
			a.acknowledge("acknowledgment", ack)
			a.requireRetained("acknowledgment")

			// A lost ACK: the identical report is applied again with the same properties.
			a.acknowledge("replay", ack)
			a.requireRetained("replay")

			// The owed turn then publishes the revision against the same source: R+1, input settled.
			revised := a.revised()
			a.f.mustPublish(a.run, revised, a.revision+1)
			row := a.f.row(a.run)
			if row.status != "awaiting_approval" || row.revision != a.revision+1 || row.generation != a.gen || row.refusals != 0 ||
				row.presentation == nil || *row.presentation != *revised.PresentationID ||
				row.planMd == nil || *row.planMd != *revised.PlanMd {
				t.Fatalf("revised publication: %+v", row)
			}
			if got := a.f.presentations(a.run); got[*a.source.PresentationID] != a.revision || got[*revised.PresentationID] != a.revision+1 {
				t.Fatalf("presentations = %v, want the source at %d and the revision at %d", got, a.revision, a.revision+1)
			}
			var applied bool
			if err := a.f.pool.QueryRow(a.f.ctx, `SELECT applied_at IS NOT NULL FROM run_user_inputs WHERE id = $1`, a.target).Scan(&applied); err != nil || !applied {
				t.Fatalf("the revised publication did not settle the input: applied=%v err=%v", applied, err)
			}
		})
	}
}

func TestPlanRevisionClaimedAcknowledgmentFencesLiveDB(t *testing.T) {
	f := newGateFix(t, 3)

	// The api's provisional requeue keeps the generation and the claim: the acknowledgment still
	// applies, and it is the report that moves the run back to the plan gate.
	t.Run("same-generation queued", func(t *testing.T) {
		a := newClaimedAck(t, f, false)
		a.reclaim()
		a.f.exec(`UPDATE runs SET status = 'queued' WHERE id = $1`, a.run)
		a.acknowledge("acknowledgment from queued", a.ack(a.gen))
		a.requireRetained("acknowledgment from queued")
	})

	// A pause or a cancel takes the run out of the plan gate: the report is declined and writes
	// nothing, charging no refusal. A server cancel (CancelRunServerSide) stamps stop_kind
	// 'cancelled' beside the status; setState skips its early admissibility fence for such a row
	// and declines the report in the gate classification instead, so both cancelled shapes
	// (with and without stop_kind) are pinned.
	for _, c := range []struct{ name, status, stopKind string }{
		{"same-generation paused", "paused", ""},
		{"cancelled", "cancelled", "cancelled"},
		{"cancelled without stop_kind", "cancelled", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			a := newClaimedAck(t, f, false)
			a.reclaim()
			a.f.exec(`UPDATE runs SET status = $2, stop_kind = NULLIF($3::text, '') WHERE id = $1`, a.run, c.status, c.stopKind)
			stopKind := func() string {
				var got string
				if err := a.f.pool.QueryRow(a.f.ctx, `SELECT coalesce(stop_kind, '') FROM runs WHERE id = $1`, a.run).Scan(&got); err != nil {
					t.Fatal(err)
				}
				return got
			}
			before := a.f.row(a.run)
			if before.status != c.status || before.revision != a.revision || before.generation != a.gen || before.refusals != 0 || stopKind() != c.stopKind {
				t.Fatalf("modelled row: %+v stop_kind %q, want stop_kind %q", before, stopKind(), c.stopKind)
			}
			_, applied, rev, err := a.f.report(a.run, a.ack(a.gen))
			if err != nil || applied || rev != 0 {
				t.Fatalf("declined acknowledgment = (applied %v, rev %d, err %v), want declined with no error", applied, rev, err)
			}
			if after := a.f.row(a.run); !reflect.DeepEqual(before, after) || stopKind() != c.stopKind {
				t.Fatalf("declined acknowledgment mutated the run: before %+v after %+v stop_kind %q, want %q", before, after, stopKind(), c.stopKind)
			}
			a.requireTargetOwed(c.name)
		})
	}

	// A report stamped with the generation before the reclaim is stale: nothing is written and no
	// refusal is charged.
	t.Run("wrong generation", func(t *testing.T) {
		a := newClaimedAck(t, f, false)
		a.reclaim()
		before := a.f.row(a.run)
		_, applied, rev, err := a.f.report(a.run, a.ack(a.before.generation))
		if !errors.Is(err, ErrStaleClaim) || applied || rev != 0 {
			t.Fatalf("stale acknowledgment = (applied %v, rev %d, err %v), want ErrStaleClaim", applied, rev, err)
		}
		after := a.f.row(a.run)
		if !reflect.DeepEqual(before, after) || after.refusals != before.refusals || after.status != "claimed" {
			t.Fatalf("stale acknowledgment mutated the run: before %+v after %+v", before, after)
		}
		a.requireTargetOwed("wrong generation")
	})
}
