package workersvc

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/store"
)

type fakeRevisionReader struct {
	rev   int64
	err   error
	calls int
}

func (f *fakeRevisionReader) GetRunGatePresentationRevision(context.Context, store.GetRunGatePresentationRevisionParams) (int64, error) {
	f.calls++
	return f.rev, f.err
}

// retainableFixture is a consistent gate-resume row and payload: the snapshot, its digest, the
// delivered plan_md and milestones, and the presented requirements all agree.
func retainableFixture(t *testing.T) (store.Run, *ClaimPayload, *fakeRevisionReader) {
	t.Helper()
	plan := "# Plan\n\nDo it."
	ms := []Milestone{{ID: "M1", Title: "First"}}
	rawMs := []byte(`[{"id":"M1","title":"First"}]`)
	snap := gatePresentedPayload{PlanMd: &plan, Milestones: rawMs, RequiredCapabilities: []string{"docker"}, RequiredTools: []string{"go"}}
	canonical, sum, err := snap.digest()
	if err != nil {
		t.Fatal(err)
	}
	id := uuid.New()
	run := store.Run{
		ID: uuid.New(), Kind: "issue", Status: "claimed", ClaimGeneration: 2,
		PlanMd: pgtype.Text{String: plan, Valid: true}, SessionID: pgtype.Text{String: "s", Valid: true},
		GateRevision: 3, GatePresentationID: pgtype.UUID{Bytes: id, Valid: true},
		GatePresentedPayload: canonical, GatePayloadDigest: sum, MilestonesCandidate: rawMs,
		RequiredCapabilities: []string{"docker"}, RequiredTools: []string{"go"},
	}
	payload := &ClaimPayload{
		ResumePhase: "awaiting_approval", PlanMd: &plan, Milestones: ms,
		ResumeGateRevision: 3, ResumeGatePresentationID: &id, ResumeGatePresented: snap.requirements(),
	}
	return run, payload, &fakeRevisionReader{rev: 3}
}

func TestGateRetainableDerivation(t *testing.T) {
	ctx := context.Background()
	t.Run("a consistent gate is retainable and reads exactly one row", func(t *testing.T) {
		run, payload, rd := retainableFixture(t)
		got, err := gateRetainable(ctx, rd, run, payload)
		if err != nil || !got || rd.calls != 1 {
			t.Fatalf("gateRetainable = %v, %v with %d reads, want true, nil, 1", got, err, rd.calls)
		}
	})

	cases := []struct {
		name   string
		mutate func(run *store.Run, p *ClaimPayload, rd *fakeRevisionReader)
	}{
		{"nil payload", func(_ *store.Run, p *ClaimPayload, _ *fakeRevisionReader) { *p = ClaimPayload{} }},
		{"wrong phase", func(_ *store.Run, p *ClaimPayload, _ *fakeRevisionReader) { p.ResumePhase = "implementing" }},
		{"plan approved", func(_ *store.Run, p *ClaimPayload, _ *fakeRevisionReader) { p.PlanApproved = true }},
		{"autopilot row", func(r *store.Run, _ *ClaimPayload, _ *fakeRevisionReader) { r.AutoApprove = true }},
		{"seeded plan", func(r *store.Run, _ *ClaimPayload, _ *fakeRevisionReader) { r.PlanSource = planSourceSeeded }},
		{"session cleared", func(r *store.Run, _ *ClaimPayload, _ *fakeRevisionReader) { r.SessionID = pgtype.Text{} }},
		{"semantic enrollment", func(_ *store.Run, p *ClaimPayload, _ *fakeRevisionReader) {
			p.SemanticPlanning = &apitypes.SemanticEnrollment{}
		}},
		{"zero revision", func(r *store.Run, p *ClaimPayload, _ *fakeRevisionReader) {
			r.GateRevision, p.ResumeGateRevision = 0, 0
		}},
		{"payload revision differs", func(_ *store.Run, p *ClaimPayload, _ *fakeRevisionReader) { p.ResumeGateRevision = 4 }},
		{"id-less row", func(r *store.Run, _ *ClaimPayload, _ *fakeRevisionReader) { r.GatePresentationID = pgtype.UUID{} }},
		{"id-less payload", func(_ *store.Run, p *ClaimPayload, _ *fakeRevisionReader) { p.ResumeGatePresentationID = nil }},
		{"payload id differs", func(_ *store.Run, p *ClaimPayload, _ *fakeRevisionReader) {
			id := uuid.New()
			p.ResumeGatePresentationID = &id
		}},
		{"no snapshot", func(r *store.Run, _ *ClaimPayload, _ *fakeRevisionReader) { r.GatePresentedPayload = nil }},
		{"null snapshot", func(r *store.Run, _ *ClaimPayload, _ *fakeRevisionReader) { r.GatePresentedPayload = []byte("null") }},
		{"empty-object snapshot", func(r *store.Run, _ *ClaimPayload, _ *fakeRevisionReader) { r.GatePresentedPayload = []byte("{}") }},
		{"undecodable snapshot", func(r *store.Run, _ *ClaimPayload, _ *fakeRevisionReader) { r.GatePresentedPayload = []byte(`"x"`) }},
		{"empty digest", func(r *store.Run, _ *ClaimPayload, _ *fakeRevisionReader) { r.GatePayloadDigest = nil }},
		{"digest mismatch", func(r *store.Run, _ *ClaimPayload, _ *fakeRevisionReader) { r.GatePayloadDigest = []byte{1, 2, 3} }},
		{"stored revision differs", func(_ *store.Run, _ *ClaimPayload, rd *fakeRevisionReader) { rd.rev = 2 }},
		{"revision read fails", func(_ *store.Run, _ *ClaimPayload, rd *fakeRevisionReader) { rd.err = errors.New("boom") }},
		{"delivered plan differs", func(_ *store.Run, p *ClaimPayload, _ *fakeRevisionReader) { s := "other"; p.PlanMd = &s }},
		{"row plan differs", func(r *store.Run, _ *ClaimPayload, _ *fakeRevisionReader) {
			r.PlanMd = pgtype.Text{String: "other", Valid: true}
		}},
		{"delivered milestones differ", func(_ *store.Run, p *ClaimPayload, _ *fakeRevisionReader) {
			p.Milestones = []Milestone{{ID: "M2", Title: "x"}}
		}},
		{"delivered milestones absent", func(_ *store.Run, p *ClaimPayload, _ *fakeRevisionReader) { p.Milestones = nil }},
		{"row candidate differs", func(r *store.Run, _ *ClaimPayload, _ *fakeRevisionReader) {
			r.MilestonesCandidate = []byte(`[{"id":"M2","title":"x"}]`)
		}},
		{"presented requirements differ", func(_ *store.Run, p *ClaimPayload, _ *fakeRevisionReader) {
			p.ResumeGatePresented.RequiredTools = []string{"node"}
		}},
		{"presented requirements absent", func(_ *store.Run, p *ClaimPayload, _ *fakeRevisionReader) { p.ResumeGatePresented = nil }},
	}
	for _, c := range cases {
		t.Run("false: "+c.name, func(t *testing.T) {
			run, payload, rd := retainableFixture(t)
			c.mutate(&run, payload, rd)
			got, _ := gateRetainable(ctx, rd, run, payload)
			if got {
				t.Fatalf("%s: gateRetainable = true, want false", c.name)
			}
		})
	}

	t.Run("false without error: no stored revision row", func(t *testing.T) {
		run, payload, rd := retainableFixture(t)
		rd.err = pgx.ErrNoRows
		got, err := gateRetainable(ctx, rd, run, payload)
		if got || err != nil {
			t.Fatalf("gateRetainable = %v, %v, want false, nil", got, err)
		}
	})

	for name, mutate := range map[string]func(*gatePresentedPayload){
		"witness":      func(p *gatePresentedPayload) { p.CheckpointWitness = &apitypes.GateCheckpointWitness{SourceHead: "a"} },
		"revise count": func(p *gatePresentedPayload) { n := int32(1); p.ReviseCount = &n },
		"semantic":     func(p *gatePresentedPayload) { p.Semantic = &apitypes.SemanticGatePresentation{} },
		"unfiltered tool": func(p *gatePresentedPayload) {
			p.RequiredTools = []string{"go", "not-a-tool"}
		},
	} {
		t.Run("false: snapshot with "+name, func(t *testing.T) {
			run, payload, rd := retainableFixture(t)
			snap, _, err := decodeGatePresentedPayload(run.GatePresentedPayload)
			if err != nil {
				t.Fatal(err)
			}
			mutate(&snap)
			canonical, sum, err := snap.digest()
			if err != nil {
				t.Fatal(err)
			}
			run.GatePresentedPayload, run.GatePayloadDigest = canonical, sum
			payload.ResumeGatePresented = snap.requirements()
			if got, _ := gateRetainable(ctx, rd, run, payload); got {
				t.Fatalf("%s: gateRetainable = true, want false", name)
			}
		})
	}
}

func TestGateRetainableShapeAndReasons(t *testing.T) {
	gen := int64(2)
	pid := uuid.New()
	valid := StateRequest{State: "awaiting_approval", ClaimGeneration: &gen, PresentationID: &pid, RequireClaimedSource: true}
	if err := validateGateRetainableShape(valid); err != nil {
		t.Fatalf("valid re-present shape: %v", err)
	}
	if err := validateGateRetainableShape(StateRequest{State: "running", ClaimGeneration: &gen, RequireNoSwitchPending: true}); err != nil {
		t.Fatalf("valid running shape: %v", err)
	}
	if err := validateGateRetainableShape(StateRequest{State: "running"}); err != nil {
		t.Fatalf("an unflagged report is never shape-checked: %v", err)
	}
	zero := int64(0)
	one := int64(1)
	bad := map[string]StateRequest{
		"running flag, no generation":   {State: "running", RequireNoSwitchPending: true},
		"running flag, zero generation": {State: "running", ClaimGeneration: &zero, RequireNoSwitchPending: true},
		"running flag, wrong state":     {State: "awaiting_input", ClaimGeneration: &gen, RequireNoSwitchPending: true},
		"source flag, wrong state":      {State: "running", ClaimGeneration: &gen, PresentationID: &pid, RequireClaimedSource: true},
		"source flag, no generation":    {State: "awaiting_approval", PresentationID: &pid, RequireClaimedSource: true},
		"source flag, no id":            {State: "awaiting_approval", ClaimGeneration: &gen, RequireClaimedSource: true},
		"source flag, adopt":            {State: "awaiting_approval", ClaimGeneration: &gen, PresentationID: &pid, AdoptGateRevision: &one, RequireClaimedSource: true},
		"source flag, expected":         {State: "awaiting_approval", ClaimGeneration: &gen, PresentationID: &pid, ExpectedGateRevision: &one, RequireClaimedSource: true},
		"source flag, revision input":   {State: "awaiting_approval", ClaimGeneration: &gen, PresentationID: &pid, RevisionInputID: &one, RequireClaimedSource: true},
	}
	for name, req := range bad {
		if err := validateGateRetainableShape(req); !errors.Is(err, ErrInvalidState) {
			t.Errorf("%s: err = %v, want ErrInvalidState", name, err)
		}
	}

	for err, want := range map[error]string{
		ErrRunningSwitchPending:      "running_switch_pending",
		ErrRepresentSourceNotClaimed: "represent_source_not_claimed",
		ErrRepresentNotRetainable:    "represent_not_retainable",
	} {
		wrapped := fmt.Errorf("outer: %w", err)
		if got, ok := RepresentRefusalReason(wrapped); !ok || got != want {
			t.Errorf("RepresentRefusalReason(%v) = %q, %v, want %q", err, got, ok, want)
		}
		// Never caught by the gate-presentation mapping, which would route it into refusal accounting.
		if _, ok := GatePresentationRefusalReason(wrapped); ok {
			t.Errorf("%v is mapped as a gate presentation refusal", err)
		}
		if errors.Is(err, ErrStaleClaim) {
			t.Errorf("%v must not read as a stale claim", err)
		}
	}
	for _, err := range []error{ErrGatePresentationConflict, ErrGatePresentationHistorical, ErrGateAdoptionStale, ErrStaleClaim, nil} {
		if reason, ok := RepresentRefusalReason(err); ok {
			t.Errorf("RepresentRefusalReason(%v) = %q, want none", err, reason)
		}
	}
}
