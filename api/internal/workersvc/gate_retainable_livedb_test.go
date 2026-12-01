package workersvc

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #4158: live-DB coverage of the claim field resume_gate_retainable. Gates are seeded through
// the real Service.SetState, the worker registers through the real Register path (so the
// capability passes FilterProtocol), and the claim comes from the real Service.Claim.
//
// Skipped unless UZI_TEST_DATABASE_URL points at a throwaway Postgres; run via
// ./e2e/run-store-it.sh. A package that prints `ok` with PASS=0 is INVALID, not green.

// registerRetainable registers the fixture worker through Register with the given protocol
// capabilities and makes it the fixture's claiming worker.
func (f *gateFix) registerRetainable(proto ...string) {
	f.t.Helper()
	// Register requeues the worker's active runs; retire earlier subtests' runs so the next
	// Claim sees only its own.
	f.exec(`UPDATE runs SET status = 'cancelled', claim_released_at = now(), finished_at = now() WHERE user_id = $1 AND status NOT IN ('completed', 'failed', 'cancelled')`, f.userID)
	w, _, err := f.svc.Register(f.ctx, store.Worker{ID: f.wkr.ID, UserID: f.userID}, "v1", "base", nil,
		[]string{capability.Docker}, proto, nil)
	if err != nil {
		f.t.Fatalf("Register: %v", err)
	}
	f.wkr = w
}

func retainableProto(extra ...string) []string {
	return append([]string{capability.InputReceiptsV1, capability.GateRevisionV1, capability.GateRetainableV1}, extra...)
}

// seedClaimed publishes a gate through the real SetState, requeues the run, lets mutate rewrite the
// queued row, and returns the claim the real Service.Claim assembles for it.
func (f *gateFix) seedClaimed(pub func(gen *int64, pid *uuid.UUID) StateRequest, withID bool, mutate func(run uuid.UUID)) (*ClaimPayload, uuid.UUID) {
	f.t.Helper()
	run := f.newRun("issue")
	var pid *uuid.UUID
	if withID {
		pid = uid()
	}
	f.mustPublish(run, pub(i64(1), pid), 1)
	f.exec(`UPDATE runs SET status = 'queued' WHERE id = $1`, run)
	if mutate != nil {
		mutate(run)
	}
	claim, err := f.svc.Claim(f.ctx, f.wkr, nil)
	if err != nil || claim == nil || claim.RunID != run.String() {
		f.t.Fatalf("svc.Claim = %+v, %v, want run %s", claim, err, run)
	}
	return claim, run
}

// rewriteSnapshot edits the stored presented snapshot and recomputes its digest, so only the edited
// property differs from a valid gate.
func (f *gateFix) rewriteSnapshot(run uuid.UUID, mut func(*gatePresentedPayload)) {
	f.t.Helper()
	var raw []byte
	if err := f.pool.QueryRow(f.ctx, `SELECT gate_presented_payload FROM runs WHERE id = $1`, run).Scan(&raw); err != nil {
		f.t.Fatal(err)
	}
	p, ok, err := decodeGatePresentedPayload(raw)
	if err != nil || !ok {
		f.t.Fatalf("decode snapshot: %v ok=%v", err, ok)
	}
	mut(&p)
	canonical, sum, err := p.digest()
	if err != nil {
		f.t.Fatal(err)
	}
	f.exec(`UPDATE runs SET gate_presented_payload = $2, gate_payload_digest = $3 WHERE id = $1`, run, canonical, sum)
}

func retainableValue(t *testing.T, claim *ClaimPayload) bool {
	t.Helper()
	if claim.ResumeGateRetainable == nil {
		t.Fatalf("a gate_retainable_v1 worker's claim carries no resume_gate_retainable")
	}
	return *claim.ResumeGateRetainable
}

func TestResumeGateRetainableLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.registerRetainable(retainableProto()...)
	plain := func(gen *int64, pid *uuid.UUID) StateRequest { return gateReq(gen, pid) }

	t.Run("a valid plain gate is retainable", func(t *testing.T) {
		claim, _ := f.seedClaimed(plain, true, nil)
		if claim.ResumePhase != "awaiting_approval" || !retainableValue(t, claim) {
			t.Fatalf("phase %q retainable %v, want awaiting_approval/true", claim.ResumePhase, *claim.ResumeGateRetainable)
		}
		wire, err := json.Marshal(claim)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(wire, &m); err != nil {
			t.Fatal(err)
		}
		if m["resume_gate_retainable"] != true {
			t.Fatalf("wire resume_gate_retainable = %v, want true: %s", m["resume_gate_retainable"], wire)
		}
	})

	t.Run("a candidate that survived a milestones_frozen rewrite is retainable", func(t *testing.T) {
		claim, _ := f.seedClaimed(plain, true, func(run uuid.UUID) {
			f.exec(`UPDATE runs SET milestones_frozen = '[{"id":"X1","title":"older frozen"}]'::jsonb WHERE id = $1`, run)
		})
		if !retainableValue(t, claim) {
			t.Fatal("a frozen-list rewrite must not affect a gate whose candidate is unchanged")
		}
	})

	t.Run("a milestone candidate removed from the row is not retainable", func(t *testing.T) {
		claim, _ := f.seedClaimed(plain, true, func(run uuid.UUID) {
			f.exec(`UPDATE runs SET milestones_candidate = '[{"id":"M1","title":"Rewritten"}]'::jsonb WHERE id = $1`, run)
		})
		if retainableValue(t, claim) {
			t.Fatal("delivered milestones that differ from the snapshot must be false")
		}
	})

	falseCases := []struct {
		name   string
		withID bool
		mutate func(run uuid.UUID)
	}{
		{"snapshot decode failure", true, func(r uuid.UUID) {
			f.exec(`UPDATE runs SET gate_presented_payload = '"not an object"'::jsonb WHERE id = $1`, r)
		}},
		{"snapshot JSON null", true, func(r uuid.UUID) {
			f.exec(`UPDATE runs SET gate_presented_payload = 'null'::jsonb WHERE id = $1`, r)
		}},
		{"snapshot empty object", true, func(r uuid.UUID) {
			f.exec(`UPDATE runs SET gate_presented_payload = '{}'::jsonb WHERE id = $1`, r)
		}},
		{"incomplete snapshot", true, func(r uuid.UUID) {
			f.exec(`UPDATE runs SET gate_presented_payload = '{"milestones":[{"id":"M1","title":"First"}]}'::jsonb WHERE id = $1`, r)
		}},
		{"no snapshot", true, func(r uuid.UUID) {
			f.exec(`UPDATE runs SET gate_presented_payload = NULL WHERE id = $1`, r)
		}},
		{"revision mismatch", true, func(r uuid.UUID) {
			f.exec(`UPDATE runs SET gate_revision = 2 WHERE id = $1`, r)
		}},
		{"presentation id unpublished", true, func(r uuid.UUID) {
			f.exec(`UPDATE runs SET gate_presentation_id = $2 WHERE id = $1`, r, uuid.New())
		}},
		{"digest mismatch", true, func(r uuid.UUID) {
			f.exec(`UPDATE runs SET gate_payload_digest = '\x00'::bytea WHERE id = $1`, r)
		}},
		{"empty digest", true, func(r uuid.UUID) {
			f.exec(`UPDATE runs SET gate_payload_digest = NULL WHERE id = $1`, r)
		}},
		{"checkpoint witness", true, func(r uuid.UUID) {
			f.rewriteSnapshot(r, func(p *gatePresentedPayload) {
				p.CheckpointWitness = &apitypes.GateCheckpointWitness{SourceHead: "a", PublishedCheckpoint: "b"}
			})
		}},
		{"witness worker", true, func(r uuid.UUID) {
			f.rewriteSnapshot(r, func(p *gatePresentedPayload) { id := uuid.New(); p.WitnessWorkerID = &id })
		}},
		{"witness generation", true, func(r uuid.UUID) {
			f.rewriteSnapshot(r, func(p *gatePresentedPayload) { p.WitnessClaimGeneration = i64(1) })
		}},
		{"revise count", true, func(r uuid.UUID) {
			f.rewriteSnapshot(r, func(p *gatePresentedPayload) { n := int32(0); p.ReviseCount = &n })
		}},
		{"semantic snapshot", true, func(r uuid.UUID) {
			f.rewriteSnapshot(r, func(p *gatePresentedPayload) { p.Semantic = &apitypes.SemanticGatePresentation{} })
		}},
		{"plan drift", true, func(r uuid.UUID) {
			f.exec(`UPDATE runs SET plan_md = plan_md || ' drift' WHERE id = $1`, r)
		}},
		{"milestone drift", true, func(r uuid.UUID) {
			f.exec(`UPDATE runs SET milestones_candidate = '[{"id":"M9","title":"Other"}]'::jsonb WHERE id = $1`, r)
		}},
		{"candidate cleared", true, func(r uuid.UUID) {
			f.exec(`UPDATE runs SET milestones_candidate = NULL WHERE id = $1`, r)
		}},
		{"vocabulary-filtered tool", true, func(r uuid.UUID) {
			f.rewriteSnapshot(r, func(p *gatePresentedPayload) { p.RequiredTools = []string{capability.ToolGo, "not-a-tool"} })
		}},
		{"plan approved", true, func(r uuid.UUID) {
			f.exec(`UPDATE runs SET auto_approve = true WHERE id = $1`, r)
		}},
	}
	for _, c := range falseCases {
		t.Run("not retainable: "+c.name, func(t *testing.T) {
			claim, _ := f.seedClaimed(plain, c.withID, c.mutate)
			if retainableValue(t, claim) {
				t.Fatalf("%s: resume_gate_retainable = true, want false", c.name)
			}
		})
	}

	t.Run("not retainable: id-less gate", func(t *testing.T) {
		claim, _ := f.seedClaimed(plain, false, nil)
		if claim.ResumeGatePresentationID != nil || retainableValue(t, claim) {
			t.Fatalf("id-less gate: id %v retainable true, want no id and false", claim.ResumeGatePresentationID)
		}
	})

	t.Run("an interlocked gate resumed with an empty list does not retain a non-empty snapshot", func(t *testing.T) {
		// The interlocked arm of milestone resolution: the stored candidate becomes the empty list
		// while the presented snapshot still holds one, which the delivered [] must not paper over.
		w := f.wkr
		f.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, w.ID,
			append(append([]string{}, w.ProtocolCapabilities...), capability.CompletionInterlockV1))
		w.ProtocolCapabilities = append(append([]string{}, w.ProtocolCapabilities...), capability.CompletionInterlockV1)
		prev := f.wkr
		f.wkr = w
		t.Cleanup(func() {
			f.wkr = prev
			f.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, prev.ID, prev.ProtocolCapabilities)
		})
		claim, _ := f.seedClaimed(plain, true, func(r uuid.UUID) {
			f.exec(`UPDATE runs SET completion_contract_version = 1, milestones_candidate = '[]'::jsonb WHERE id = $1`, r)
		})
		if retainableValue(t, claim) {
			t.Fatal("an emptied candidate over a non-empty snapshot must be false")
		}
	})

	t.Run("an interlocked gate published without milestones is retainable", func(t *testing.T) {
		w := f.wkr
		w.ProtocolCapabilities = append(append([]string{}, w.ProtocolCapabilities...), capability.CompletionInterlockV1)
		f.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, w.ID, w.ProtocolCapabilities)
		prev := f.wkr
		f.wkr = w
		t.Cleanup(func() {
			f.wkr = prev
			f.exec(`UPDATE workers SET protocol_capabilities = $2 WHERE id = $1`, prev.ID, prev.ProtocolCapabilities)
		})
		run := f.newRun("issue")
		f.exec(`UPDATE runs SET completion_contract_version = 1 WHERE id = $1`, run)
		a := uid()
		req := gateReq(i64(1), a)
		req.Milestones = nil
		f.mustPublish(run, req, 1)
		f.exec(`UPDATE runs SET status = 'queued' WHERE id = $1`, run)
		claim, err := f.svc.Claim(f.ctx, f.wkr, nil)
		if err != nil || claim == nil || claim.RunID != run.String() {
			t.Fatalf("svc.Claim = %+v, %v", claim, err)
		}
		t.Logf("interlocked milestone-less gate: delivered milestones %v retainable %v", claim.Milestones, *claim.ResumeGateRetainable)
		// The value must equal what the real classifier does with the report the worker would
		// send, so replay that report through the real SetState and compare.
		_, applied, rev, rerr := f.report(run, handoffGateReport(f.row2(run), claim, *claim.ResumeGatePresentationID))
		wantRetain := rerr == nil && applied && rev == 1
		if retainableValue(t, claim) != wantRetain {
			t.Fatalf("retainable = %v but the real re-present gave (applied %v rev %d err %v)", *claim.ResumeGateRetainable, applied, rev, rerr)
		}
	})
}

// row2 reads the whole run row (the typed form handoffGateReport and gateRetainable consume).
func (f *gateFix) row2(run uuid.UUID) store.Run {
	f.t.Helper()
	r, err := f.q.GetRunByID(f.ctx, run)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

func TestResumeGateRetainableCapabilitySkewLiveDB(t *testing.T) {
	f := newGateFix(t, 3)

	t.Run("a worker without gate_retainable_v1 gets no field", func(t *testing.T) {
		f.registerRetainable(capability.InputReceiptsV1, capability.GateRevisionV1)
		claim, _ := f.seedClaimed(gateReq, true, nil)
		if claim.ResumeGateRetainable != nil {
			t.Fatalf("old worker got resume_gate_retainable = %v", *claim.ResumeGateRetainable)
		}
		wire, err := json.Marshal(claim)
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]json.RawMessage
		if err := json.Unmarshal(wire, &m); err != nil {
			t.Fatal(err)
		}
		if _, has := m["resume_gate_retainable"]; has {
			t.Fatalf("old worker's wire carries resume_gate_retainable: %s", wire)
		}
	})

	t.Run("the capability survives Register's vocabulary filter and a capable worker gets the field", func(t *testing.T) {
		f.registerRetainable(retainableProto()...)
		var stored []string
		if err := f.pool.QueryRow(f.ctx, `SELECT protocol_capabilities FROM workers WHERE id = $1`, f.wkr.ID).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		found := false
		for _, c := range stored {
			found = found || c == capability.GateRetainableV1
		}
		if !found {
			t.Fatalf("stored protocol capabilities %v lack %s", stored, capability.GateRetainableV1)
		}
		claim, _ := f.seedClaimed(gateReq, true, nil)
		if !retainableValue(t, claim) {
			t.Fatal("a capable worker's valid gate must be retainable")
		}
	})

	t.Run("a capable worker's non-gate claim carries an explicit false", func(t *testing.T) {
		f.registerRetainable(retainableProto()...)
		run := f.newRun("issue")
		f.exec(`UPDATE runs SET status = 'queued', session_id = NULL WHERE id = $1`, run)
		claim, err := f.svc.Claim(f.ctx, f.wkr, nil)
		if err != nil || claim == nil || claim.RunID != run.String() {
			t.Fatalf("svc.Claim = %+v, %v", claim, err)
		}
		if retainableValue(t, claim) {
			t.Fatal("a claim with no gate resume must not be retainable")
		}
	})
}

func TestResumeGateRetainableClaimFinishDriftLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.registerRetainable(retainableProto()...)

	run := func(t *testing.T, hook func(ctx context.Context, run store.Run)) *ClaimPayload {
		t.Helper()
		id := f.newRun("issue")
		a := uid()
		f.mustPublish(id, gateReq(i64(1), a), 1)
		f.exec(`UPDATE runs SET status = 'queued' WHERE id = $1`, id)
		f.svc.claimHooks = &claimTestHooks{afterAssembly: func(ctx context.Context, r store.Run, payload *ClaimPayload, err error) {
			if err != nil || payload == nil {
				t.Errorf("assembly = %v, %v", payload, err)
				return
			}
			if payload.ResumeGateRetainable == nil || !*payload.ResumeGateRetainable {
				t.Errorf("the provisional value must be true before the drift")
			}
			if hook != nil {
				hook(ctx, r)
			}
		}}
		t.Cleanup(func() { f.svc.claimHooks = nil })
		claim, err := f.svc.Claim(f.ctx, f.wkr, nil)
		if err != nil || claim == nil || claim.RunID != id.String() {
			t.Fatalf("svc.Claim = %+v, %v, want run %s", claim, err, id)
		}
		return claim
	}

	t.Run("no drift stays true", func(t *testing.T) {
		if !retainableValue(t, run(t, nil)) {
			t.Fatal("an undrifted claim must stay retainable")
		}
	})

	drifts := []struct {
		name string
		sql  string
		args func() []any
	}{
		{"gate_payload_digest", `UPDATE runs SET gate_payload_digest = '\x00'::bytea WHERE id = $1`, nil},
		{"gate_presentation_id", `UPDATE runs SET gate_presentation_id = $2 WHERE id = $1`, func() []any { return []any{uuid.New()} }},
		{"plan_md", `UPDATE runs SET plan_md = plan_md || ' drift' WHERE id = $1`, nil},
		{"milestones_candidate", `UPDATE runs SET milestones_candidate = '[{"id":"M7","title":"Drift"}]'::jsonb WHERE id = $1`, nil},
		{"resume_phase input: session_id", `UPDATE runs SET session_id = NULL WHERE id = $1`, nil},
		{"resume_phase input: open_question_id", `UPDATE runs SET open_question_id = 'q1' WHERE id = $1`, nil},
		{"auto_approve", `UPDATE runs SET auto_approve = true WHERE id = $1`, nil},
	}
	for _, d := range drifts {
		t.Run("drift: "+d.name, func(t *testing.T) {
			claim := run(t, func(ctx context.Context, r store.Run) {
				args := []any{r.ID}
				if d.args != nil {
					args = append(args, d.args()...)
				}
				if _, err := f.pool.Exec(ctx, d.sql, args...); err != nil {
					t.Errorf("drift %s: %v", d.name, err)
				}
			})
			if retainableValue(t, claim) {
				t.Fatalf("drift in %s must turn resume_gate_retainable false before delivery", d.name)
			}
		})
	}
}

// A server-side SQL error inside the final recompute must abort only its savepoint: the claim
// transaction stays usable, the claim is delivered and committed, and the value is false.
func TestResumeGateRetainableSavepointIsolatesServerErrorLiveDB(t *testing.T) {
	f := newGateFix(t, 3)
	f.registerRetainable(retainableProto()...)

	id := f.newRun("issue")
	f.mustPublish(id, gateReq(i64(1), uid()), 1)
	f.exec(`UPDATE runs SET status = 'queued' WHERE id = $1`, id)
	before := f.row2(id).ClaimGeneration
	hookRan := false
	f.svc.claimHooks = &claimTestHooks{inGateRetainable: func(ctx context.Context, sp pgx.Tx) error {
		hookRan = true
		_, err := sp.Exec(ctx, `SELECT 1/0`)
		if err == nil {
			t.Error("SELECT 1/0 must fail on the server")
		}
		return err
	}}
	t.Cleanup(func() { f.svc.claimHooks = nil })

	claim, err := f.svc.Claim(f.ctx, f.wkr, nil)
	if err != nil || claim == nil || claim.RunID != id.String() {
		t.Fatalf("svc.Claim = %+v, %v, want run %s", claim, err, id)
	}
	if !hookRan {
		t.Fatal("the in-recompute hook never ran")
	}
	if retainableValue(t, claim) {
		t.Fatal("a failed recompute must deliver resume_gate_retainable=false")
	}
	row := f.row2(id)
	if row.Status != "claimed" || row.ClaimGeneration != before+1 {
		t.Fatalf("run row = status %q generation %d, want claimed at generation %d (committed)", row.Status, row.ClaimGeneration, before+1)
	}
}
