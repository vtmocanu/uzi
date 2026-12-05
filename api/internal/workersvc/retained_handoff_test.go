package workersvc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/capability"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const retainedHandoffFixtureDir = "../../../fixtures/retained-gate-handoff"

// TestHandoffWireReportMatchesFixture pins the shared wire fixture: the report handoffWireReport
// builds from each case's claim is, key for key, the body the agent's builder is checked against.
func TestHandoffWireReportMatchesFixture(t *testing.T) {
	root, err := os.OpenRoot(retainedHandoffFixtureDir)
	if err != nil {
		t.Fatalf("open fixture dir: %v", err)
	}
	defer func() { _ = root.Close() }()
	raw, err := root.ReadFile("wire-report.json")
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var fx struct {
		Cases []struct {
			Name   string          `json:"name"`
			Claim  json.RawMessage `json:"claim"`
			Report json.RawMessage `json:"report"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &fx); err != nil {
		t.Fatal(err)
	}
	if len(fx.Cases) != 3 {
		t.Fatalf("fixture has %d cases, want the three milestone forms", len(fx.Cases))
	}
	for _, c := range fx.Cases {
		t.Run(c.Name, func(t *testing.T) {
			var claim ClaimPayload
			if err := json.Unmarshal(c.Claim, &claim); err != nil {
				t.Fatal(err)
			}
			wire, ok := handoffWireReport(&claim)
			if !ok {
				t.Fatal("handoffWireReport refused a complete claim")
			}
			got, err := json.Marshal(wire)
			if err != nil {
				t.Fatal(err)
			}
			if !wireBodiesEqual(t, got, c.Report) {
				t.Fatalf("handoff body\n got %s\nwant %s", got, c.Report)
			}
			// The same body is a valid flagged request at both the key and the struct level.
			var fields map[string]json.RawMessage
			if err := json.Unmarshal(got, &fields); err != nil {
				t.Fatal(err)
			}
			if err := ValidateRetainedHandoffKeys(fields); err != nil {
				t.Fatalf("keys: %v", err)
			}
			if err := validateRetainedHandoffShape(capableWorker(), wire.request()); err != nil {
				t.Fatalf("struct shape: %v", err)
			}
		})
	}
}

func wireBodiesEqual(t *testing.T, a, b []byte) bool {
	t.Helper()
	var x, y any
	if err := json.Unmarshal(a, &x); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &y); err != nil {
		t.Fatal(err)
	}
	ca, _ := json.Marshal(x)
	cb, _ := json.Marshal(y)
	return bytes.Equal(ca, cb)
}

func capableWorker() store.Worker {
	return store.Worker{ID: uuid.New(), ProtocolCapabilities: []string{capability.RetainedGateHandoffV1}}
}

func TestHandoffWireReportRefusesIncompleteClaim(t *testing.T) {
	sess, plan, pid := "s", "p", uuid.New()
	full := ClaimPayload{ClaimGeneration: 1, SessionID: &sess, PlanMd: &plan, ResumeGatePresentationID: &pid,
		ResumeGatePresented: &GatePresentedRequirements{}}
	if _, ok := handoffWireReport(&full); !ok {
		t.Fatal("complete claim refused")
	}
	for name, mut := range map[string]func(*ClaimPayload){
		"session":   func(p *ClaimPayload) { p.SessionID = nil },
		"plan":      func(p *ClaimPayload) { p.PlanMd = nil },
		"id":        func(p *ClaimPayload) { p.ResumeGatePresentationID = nil },
		"presented": func(p *ClaimPayload) { p.ResumeGatePresented = nil },
	} {
		p := full
		mut(&p)
		if _, ok := handoffWireReport(&p); ok {
			t.Errorf("%s missing: report built", name)
		}
	}
	if _, ok := handoffWireReport(nil); ok {
		t.Error("nil claim: report built")
	}
}

func TestClaimPayloadOmitsRetainableWhenFalse(t *testing.T) {
	wire, err := json.Marshal(ClaimPayload{})
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(wire, &m); err != nil {
		t.Fatal(err)
	}
	if _, ok := m["resume_gate_retainable"]; ok {
		t.Fatalf("a non-retainable claim carries resume_gate_retainable: %s", wire)
	}
	wire, _ = json.Marshal(ClaimPayload{ResumeGateRetainable: true})
	if !bytes.Contains(wire, []byte(`"resume_gate_retainable":true`)) {
		t.Fatalf("a retainable claim lost the field: %s", wire)
	}
}

func TestValidateRetainedHandoffKeys(t *testing.T) {
	s2 := `{"status":"running","claim_generation":4,"require_no_switch_pending":true}`
	s2s := `{"status":"running","claim_generation":4,"session_id":"s","require_no_switch_pending":true}`
	s3 := `{"status":"awaiting_approval","claim_generation":4,"session_id":"s","presentation_id":"6f0b1f3e-0c53-4c1e-9d7e-1d2b9a1e4a01","plan_md":"p","required_capabilities":[],"required_tools":[],"require_claimed_source":true}`
	s3full := `{"status":"awaiting_approval","claim_generation":4,"session_id":"s","presentation_id":"6f0b1f3e-0c53-4c1e-9d7e-1d2b9a1e4a01","plan_md":"p","milestones":[],"required_capabilities":[],"required_tools":[],"size_class":"m","require_claimed_source":true}`
	for name, tc := range map[string]struct {
		body string
		ok   bool
	}{
		"unflagged running":     {`{"status":"running","claim_generation":4,"iteration_count":1}`, true},
		"unflagged gate":        {`{"status":"awaiting_approval","plan_md":"p","candidate_digest":"x"}`, true},
		"s2":                    {s2, true},
		"s2 session":            {s2s, true},
		"s2 extra registration": {`{"status":"running","claim_generation":4,"require_no_switch_pending":true,"registration_evidence":{}}`, false},
		"s2 extra iteration":    {`{"status":"running","claim_generation":4,"require_no_switch_pending":true,"iteration_count":0}`, false},
		"s2 no generation":      {`{"status":"running","require_no_switch_pending":true}`, false},
		"s2 null generation":    {`{"status":"running","claim_generation":null,"require_no_switch_pending":true}`, false},
		"s2 false flag":         {`{"status":"running","claim_generation":4,"require_no_switch_pending":false}`, false},
		"s2 null flag":          {`{"status":"running","claim_generation":4,"require_no_switch_pending":null}`, false},
		"s2 null session":       {`{"status":"running","claim_generation":4,"session_id":null,"require_no_switch_pending":true}`, false},
		"s2 miscased flag":      {`{"status":"running","claim_generation":4,"Require_No_Switch_Pending":true}`, false},
		"s2 plus s3 flag":       {`{"status":"running","claim_generation":4,"require_no_switch_pending":true,"require_claimed_source":true}`, false},
		"s3":                    {s3, true},
		"s3 full":               {s3full, true},
		"s3 no session":         {`{"status":"awaiting_approval","claim_generation":4,"presentation_id":"6f0b1f3e-0c53-4c1e-9d7e-1d2b9a1e4a01","plan_md":"p","required_capabilities":[],"required_tools":[],"require_claimed_source":true}`, false},
		"s3 null milestones":    {`{"status":"awaiting_approval","claim_generation":4,"session_id":"s","presentation_id":"6f0b1f3e-0c53-4c1e-9d7e-1d2b9a1e4a01","plan_md":"p","milestones":null,"required_capabilities":[],"required_tools":[],"require_claimed_source":true}`, false},
		"s3 gate reason":        {`{"status":"awaiting_approval","claim_generation":4,"session_id":"s","presentation_id":"6f0b1f3e-0c53-4c1e-9d7e-1d2b9a1e4a01","plan_md":"p","required_capabilities":[],"required_tools":[],"plan_cross_check_gate_reason":null,"require_claimed_source":true}`, false},
		"s3 adopt":              {`{"status":"awaiting_approval","claim_generation":4,"session_id":"s","presentation_id":"6f0b1f3e-0c53-4c1e-9d7e-1d2b9a1e4a01","plan_md":"p","required_capabilities":[],"required_tools":[],"adopt_gate_revision":1,"require_claimed_source":true}`, false},
		"s3 changed files":      {`{"status":"awaiting_approval","claim_generation":4,"session_id":"s","presentation_id":"6f0b1f3e-0c53-4c1e-9d7e-1d2b9a1e4a01","plan_md":"p","required_capabilities":[],"required_tools":[],"plan_changed_files":[],"require_claimed_source":true}`, false},
	} {
		var fields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(tc.body), &fields); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		err := ValidateRetainedHandoffKeys(fields)
		if tc.ok != (err == nil) {
			t.Errorf("%s: err=%v, want ok=%v", name, err, tc.ok)
		}
		if err != nil && !errors.Is(err, ErrRetainedHandoffShape) {
			t.Errorf("%s: untyped error %v", name, err)
		}
	}
}

func TestValidateRetainedHandoffShapeStruct(t *testing.T) {
	gen, sess, plan, pid := int64(4), "s", "p", uuid.New()
	s2 := StateRequest{State: "running", ClaimGeneration: &gen, RequireNoSwitchPending: true}
	caps, tools := []string{}, []string{}
	s3 := StateRequest{State: "awaiting_approval", ClaimGeneration: &gen, SessionID: &sess, PresentationID: &pid, PlanMd: &plan,
		RequiredCapabilities: &caps, RequiredTools: &tools, RequireClaimedSource: true}
	capable, plain := capableWorker(), store.Worker{ID: uuid.New()}

	if err := validateRetainedHandoffShape(plain, StateRequest{State: "running"}); err != nil {
		t.Fatalf("unflagged request refused: %v", err)
	}
	for name, tc := range map[string]struct {
		w   store.Worker
		req func() StateRequest
		ok  bool
	}{
		"s2":                  {capable, func() StateRequest { return s2 }, true},
		"s2 with session":     {capable, func() StateRequest { r := s2; r.SessionID = &sess; return r }, true},
		"s3":                  {capable, func() StateRequest { return s3 }, true},
		"s2 skew":             {plain, func() StateRequest { return s2 }, false},
		"s3 skew":             {plain, func() StateRequest { return s3 }, false},
		"s2 awaiting":         {capable, func() StateRequest { r := s2; r.State = "awaiting_approval"; return r }, false},
		"s2 zero generation":  {capable, func() StateRequest { r := s2; z := int64(0); r.ClaimGeneration = &z; return r }, false},
		"s2 evidence":         {capable, func() StateRequest { r := s2; r.RegistrationEvidence = &RegistrationEvidence{}; return r }, false},
		"s2 publication":      {capable, func() StateRequest { r := s2; r.CheckpointPublication = &CheckpointPublicationReport{}; return r }, false},
		"s2 iteration":        {capable, func() StateRequest { r := s2; r.IterationCount = 3; return r }, false},
		"s2 nonce":            {capable, func() StateRequest { r := s2; r.RegisterNonce = "n"; return r }, false},
		"s2 plus s3":          {capable, func() StateRequest { r := s2; r.RequireClaimedSource = true; return r }, false},
		"s3 running":          {capable, func() StateRequest { r := s3; r.State = "running"; return r }, false},
		"s3 blank session":    {capable, func() StateRequest { r := s3; b := "  "; r.SessionID = &b; return r }, false},
		"s3 no id":            {capable, func() StateRequest { r := s3; r.PresentationID = nil; return r }, false},
		"s3 adopt":            {capable, func() StateRequest { r := s3; a := int64(1); r.AdoptGateRevision = &a; return r }, false},
		"s3 witness":          {capable, func() StateRequest { r := s3; r.GateCheckpointWitness = &s3GateWitness; return r }, false},
		"s3 gate reason":      {capable, func() StateRequest { r := s3; x := "revise"; r.PlanCrossCheckGateReason = &x; return r }, false},
		"s3 changed files":    {capable, func() StateRequest { r := s3; f := []string{"a"}; r.PlanChangedFiles = &f; return r }, false},
		"s3 empty milestones": {capable, func() StateRequest { r := s3; m := []Milestone{}; r.Milestones = &m; return r }, true},
		"s3 size class":       {capable, func() StateRequest { r := s3; m := "m"; r.SizeClass = &m; return r }, true},
		"s3 candidate digest": {capable, func() StateRequest { r := s3; r.CandidateDigest = "ab"; return r }, false},
		"s3 missing tools":    {capable, func() StateRequest { r := s3; r.RequiredTools = nil; return r }, false},
	} {
		err := validateRetainedHandoffShape(tc.w, tc.req())
		if tc.ok != (err == nil) {
			t.Errorf("%s: err=%v, want ok=%v", name, err, tc.ok)
		}
		if err != nil && !errors.Is(err, ErrRetainedHandoffShape) {
			t.Errorf("%s: untyped error %v", name, err)
		}
	}
}

// s3GateWitness is any non-nil witness: the shape check rejects the field's presence.
var s3GateWitness = apitypes.GateCheckpointWitness{SourceHead: "a", PublishedCheckpoint: "b"}

// panicStore fails the test the moment the service touches its store.
type panicStore struct{ Store }

func TestFlaggedReportShapeRefusedBeforeAnyStoreRead(t *testing.T) {
	svc := New(panicStore{}, nil, testParams())
	gen := int64(2)
	req := StateRequest{State: "running", ClaimGeneration: &gen, RequireNoSwitchPending: true}
	// A worker without the capability: refused before the run is even read, so an eval-trial run
	// can never reach setEvalTrialState with a flagged report.
	for _, run := range []uuid.UUID{uuid.New(), uuid.New()} {
		if _, _, err := svc.SetState(context.Background(), store.Worker{ID: uuid.New()}, run, req); !errors.Is(err, ErrRetainedHandoffShape) {
			t.Fatalf("SetState = %v, want ErrRetainedHandoffShape", err)
		}
		if _, err := svc.SetStateReportWithReconciliation(context.Background(), store.Worker{ID: uuid.New()}, run, req); !errors.Is(err, ErrRetainedHandoffShape) {
			t.Fatalf("SetStateReportWithReconciliation = %v, want ErrRetainedHandoffShape", err)
		}
	}
	// A capable worker with a smuggled registration witness: refused before it is recorded.
	req.RegistrationEvidence = &RegistrationEvidence{}
	if _, err := svc.SetStateReportWithReconciliation(context.Background(), capableWorker(), uuid.New(), req); !errors.Is(err, ErrRetainedHandoffShape) {
		t.Fatalf("flagged running with registration_evidence = %v, want ErrRetainedHandoffShape", err)
	}
}

func TestRetainedHandoffRefusalReasons(t *testing.T) {
	for err, want := range map[error]string{ErrRunningSwitchPending: "switch_pending", ErrRetainedHandoffRefused: "retained_handoff_refused"} {
		got, ok := RetainedHandoffRefusalReason(errors.Join(errors.New("ctx"), err))
		if !ok || got != want {
			t.Errorf("reason(%v) = %q, %v, want %q", err, got, ok, want)
		}
	}
	if _, ok := RetainedHandoffRefusalReason(ErrRetainedHandoffShape); ok {
		t.Error("the shape error is a 400, not a refusal reason")
	}
	if _, ok := GatePresentationRefusalReason(ErrRetainedHandoffRefused); ok {
		t.Error("the handoff refusal must not map through GatePresentationRefusalReason")
	}
}

func TestAdmitRetainedHandoff(t *testing.T) {
	id := uuid.New()
	gen := int64(3)
	sess := "sess-1"
	req := StateRequest{ClaimGeneration: &gen, PresentationID: &id, SessionID: &sess}
	run := func(status string) store.Run {
		return store.Run{Status: status, ClaimGeneration: 3, GatePresentationID: pgtype.UUID{Bytes: id, Valid: true},
			SessionID: pgtype.Text{String: sess, Valid: true}}
	}
	retain := gateDecision{class: gateClassRetain}
	for name, tc := range map[string]struct {
		run     store.Run
		tracked bool
		d       gateDecision
		ok      bool
	}{
		"claimed retain":      {run("claimed"), true, retain, true},
		"awaiting retry":      {run("awaiting_approval"), true, retain, true},
		"queued":              {run("queued"), true, retain, false},
		"running":             {run("running"), true, retain, false},
		"paused":              {run("paused"), true, retain, false},
		"untracked":           {run("claimed"), false, retain, false},
		"unclassified":        {run("claimed"), true, gateDecision{class: gateClassUntracked}, false},
		"publish":             {run("claimed"), true, gateDecision{class: gateClassPublish}, false},
		"adopt":               {run("claimed"), true, gateDecision{class: gateClassAdopt}, false},
		"declined":            {run("claimed"), true, gateDecision{class: gateClassDeclined}, false},
		"refusal":             {run("claimed"), true, gateDecision{refusal: ErrGatePresentationConflict}, false},
		"retain with refusal": {run("claimed"), true, gateDecision{class: gateClassRetain, refusal: ErrGatePresentationConflict}, false},
		"generation moved":    {func() store.Run { r := run("claimed"); r.ClaimGeneration = 4; return r }(), true, retain, false},
		"released":            {func() store.Run { r := run("claimed"); r.ClaimReleasedAt = pgtype.Timestamptz{Valid: true}; return r }(), true, retain, false},
		"other current id": {func() store.Run {
			r := run("claimed")
			r.GatePresentationID = pgtype.UUID{Bytes: uuid.New(), Valid: true}
			return r
		}(), true, retain, false},
		"no current id": {func() store.Run { r := run("claimed"); r.GatePresentationID = pgtype.UUID{}; return r }(), true, retain, false},
		"session moved": {func() store.Run {
			r := run("claimed")
			r.SessionID = pgtype.Text{String: "sess-2", Valid: true}
			return r
		}(), true, retain, false},
		"no locked session": {func() store.Run { r := run("awaiting_approval"); r.SessionID = pgtype.Text{}; return r }(), true, retain, false},
	} {
		err := admitRetainedHandoff(tc.run, req, tc.tracked, tc.d)
		if tc.ok != (err == nil) {
			t.Errorf("%s: err=%v, want ok=%v", name, err, tc.ok)
		}
		if err != nil && !errors.Is(err, ErrRetainedHandoffRefused) {
			t.Errorf("%s: untyped error %v", name, err)
		}
	}
}
