package handler

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

func checkerResponseFixture(t *testing.T) *workersvc.ClaimPayload {
	t.Helper()
	c := workersvc.PlanCrossCheckCandidate{PlanMd: "plan", Milestones: json.RawMessage("[]"), SizeClass: "s", BaseCommit: strings.Repeat("a", 40)}
	digest, err := c.Digest()
	if err != nil {
		t.Fatal(err)
	}
	return &workersvc.ClaimPayload{Kind: "cross_check", RunID: uuid.NewString(), CrossCheck: &workersvc.ClaimPlanCrossCheck{
		Stage: "plan", Round: 1, LeadRunID: uuid.NewString(), CandidateDigest: hex.EncodeToString(digest), DeadlineAt: time.Now().Add(time.Minute), PlanCrossCheckCandidate: c}}
}

func TestCheckerClaimResponseEnvelopeAndMarker(t *testing.T) {
	p := checkerResponseFixture(t)
	p.IssueDescription = strings.Repeat("<", 262144)
	branch := ""
	p.Branch = &branch
	base, err := workersvc.MarshalCrossCheckClaim(p)
	if err != nil {
		t.Fatal(err)
	}
	branch = strings.Repeat("x", (2<<20)-len(base))
	rec := httptest.NewRecorder()
	writeWorkerRunClaim(rec, p)
	assertUnmarkedClaimBytes(t, rec, p)
	if rec.Code != http.StatusOK || rec.Body.Len() != 2<<20 || rec.Header().Get("X-Uzi-Claim-Kind") != "cross_check" {
		t.Fatalf("exact-bound response: status=%d bytes=%d marker=%q", rec.Code, rec.Body.Len(), rec.Header().Get("X-Uzi-Claim-Kind"))
	}
	var decoded workersvc.ClaimPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil || decoded.Kind != "cross_check" {
		t.Fatal("checker response kind mismatch")
	}
	branch += "x"
	rec = httptest.NewRecorder()
	writeWorkerRunClaim(rec, p)
	assertUnmarkedClaimBytes(t, rec, p)
	if rec.Code != http.StatusInternalServerError || rec.Header().Get("X-Uzi-Claim-Kind") != "" || rec.Body.Len() > 1024 {
		t.Fatal("oversized checker envelope escaped the independent kind guard")
	}
	// Unmarked ordinary claims retain their existing JSON response behavior.
	p.Kind = "issue"
	p.CrossCheck = nil
	p.IssueTitle = strings.Repeat("x", 4097)
	rec = httptest.NewRecorder()
	writeWorkerRunClaim(rec, p)
	assertUnmarkedClaimBytes(t, rec, p)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Uzi-Claim-Kind") != "" || rec.Body.Len() <= 2<<20 {
		t.Fatal("ordinary response changed")
	}
	p.Kind = "cross_check"
	rec = httptest.NewRecorder()
	writeWorkerRunClaim(rec, p)
	assertUnmarkedClaimBytes(t, rec, p)
	if rec.Code != http.StatusInternalServerError || rec.Header().Get("X-Uzi-Claim-Kind") != "" {
		t.Fatal("checker without input delivered")
	}
}

func assertUnmarkedClaimBytes(t *testing.T, rec *httptest.ResponseRecorder, p *workersvc.ClaimPayload) {
	t.Helper()
	if rec.Header().Get("X-Uzi-Candidate-Identity-Version") != "" {
		t.Fatal("legacy or error response emitted semantic marker")
	}
	if rec.Code == http.StatusOK {
		raw, err := json.Marshal(p)
		if err != nil || !bytes.Equal(rec.Body.Bytes(), append(raw, '\n')) {
			t.Fatal("legacy response bytes changed")
		}
	}
}

func TestCodeCheckerClaimResponseKeepsLegacyBytes(t *testing.T) {
	p := checkerResponseFixture(t)
	p.CrossCheck.Stage = "code"
	p.CrossCheck.HeadCommit = strings.Repeat("b", 40)
	p.CrossCheck.CodeContext = json.RawMessage(`{"issue_title":"","issue_description":""}`)
	// Recorded digest for this fixed legacy code candidate.
	p.CrossCheck.CandidateDigest = "4a89fd146fc716236e990fd1bb8b44beb515b7e45768f19c14848c8c2ce91351"
	rec := httptest.NewRecorder()
	writeWorkerRunClaim(rec, p)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Uzi-Claim-Kind") != "cross_check" {
		t.Fatalf("code claim: %d %s", rec.Code, rec.Body.String())
	}
	assertUnmarkedClaimBytes(t, rec, p)
}

func TestCrossCheckStatusLegacyAndErrorRemainUnmarked(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status workersvc.PlanCrossCheckStatusResult
		err    error
	}{
		{name: "structural"},
		{name: "no_row", err: workersvc.ErrCrossCheckNoRow},
		{name: "parked", status: workersvc.PlanCrossCheckStatusResult{Parked: true, Reconciliation: &workersvc.LeadReconciliation{}}},
		{name: "error", err: workersvc.ErrCrossCheckRefused},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := httptest.NewRecorder()
			writeCrossCheckStatus(rec, tc.status, tc.err)
			if rec.Header().Get("X-Uzi-Candidate-Identity-Version") != "" {
				t.Fatal("non-semantic status emitted marker")
			}
			if tc.name == "structural" {
				want, err := json.Marshal(crossCheckResponse(tc.status.CrossCheck, tc.status.LeadLastSeq))
				if err != nil || !bytes.Equal(rec.Body.Bytes(), append(want, '\n')) {
					t.Fatal("structural status bytes changed")
				}
			}
		})
	}
}

// Issue #5338: the proceed answer is on the wire only when the server granted it. An absent field is
// what an older api sends, and a worker then keeps the human gate.
func TestCrossCheckStatusProceedOnExhaustedField(t *testing.T) {
	for _, granted := range []bool{true, false} {
		rec := httptest.NewRecorder()
		writeCrossCheckStatus(rec, workersvc.PlanCrossCheckStatusResult{ProceedOnExhausted: granted}, nil)
		var body map[string]json.RawMessage
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("status=%d err=%v", rec.Code, err)
		}
		value, present := body["proceed_on_exhausted"]
		if present != granted || (granted && string(value) != "true") {
			t.Fatalf("granted=%v: field present=%v value=%s", granted, present, value)
		}
	}
}

func TestCheckerClaimResponseOwnerSteeringHeader(t *testing.T) {
	snapshot := `{"version":1}`
	sum := sha256.Sum256([]byte(snapshot))
	p := checkerResponseFixture(t)
	rec := httptest.NewRecorder()
	writeWorkerRunClaim(rec, p)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Uzi-Owner-Steering") != "" || strings.Contains(rec.Body.String(), "cross_check_owner_steering") {
		t.Fatal("claim without steering carries the marker or field")
	}
	p.CrossCheckOwnerSteering = &workersvc.ClaimOwnerSteering{Snapshot: snapshot, Digest: hex.EncodeToString(sum[:])}
	rec = httptest.NewRecorder()
	writeWorkerRunClaim(rec, p)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Uzi-Owner-Steering") != "v1" {
		t.Fatalf("steering claim: status=%d marker=%q", rec.Code, rec.Header().Get("X-Uzi-Owner-Steering"))
	}
	var decoded workersvc.ClaimPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil || decoded.CrossCheckOwnerSteering == nil || decoded.CrossCheckOwnerSteering.Snapshot != snapshot {
		t.Fatalf("steering bytes not delivered unchanged: %v", err)
	}
	p.CrossCheckOwnerSteering.Digest = strings.Repeat("0", 64)
	rec = httptest.NewRecorder()
	writeWorkerRunClaim(rec, p)
	if rec.Code != http.StatusInternalServerError || rec.Header().Get("X-Uzi-Owner-Steering") != "" {
		t.Fatal("tampered steering delivered")
	}
}

// The plan-only repo-instructions consent rides the outer claim struct. A legacy plan claim
// without it keeps its exact envelope bound; adding only the field tips the largest accepted
// claim over the bound, and a normal-size claim carries the key.
func TestPlanCheckerClaimResponseRepoInstructionsConsentField(t *testing.T) {
	p := checkerResponseFixture(t)
	branch := ""
	p.Branch = &branch
	base, err := workersvc.MarshalCrossCheckClaim(p)
	if err != nil {
		t.Fatal(err)
	}
	branch = strings.Repeat("x", (2<<20)-len(base))
	rec := httptest.NewRecorder()
	writeWorkerRunClaim(rec, p)
	if rec.Code != http.StatusOK || rec.Body.Len() != 2<<20 || strings.Contains(rec.Body.String(), "plan_repo_instructions_enabled") {
		t.Fatalf("largest accepted legacy plan claim: status=%d bytes=%d", rec.Code, rec.Body.Len())
	}
	yes := true
	p.CrossCheck.PlanRepoInstructionsEnabled = &yes
	rec = httptest.NewRecorder()
	writeWorkerRunClaim(rec, p)
	if rec.Code != http.StatusInternalServerError || rec.Header().Get("X-Uzi-Claim-Kind") != "" {
		t.Fatalf("field-only growth past the bound: status=%d marker=%q", rec.Code, rec.Header().Get("X-Uzi-Claim-Kind"))
	}
	small := checkerResponseFixture(t)
	small.CrossCheck.PlanRepoInstructionsEnabled = &yes
	rec = httptest.NewRecorder()
	writeWorkerRunClaim(rec, small)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"plan_repo_instructions_enabled":true`) {
		t.Fatalf("normal plan claim body: status=%d %s", rec.Code, rec.Body.String())
	}
}

// lead_kind rides the outer claim struct but never decides admission: the largest accepted plan
// claim keeps its exact size and bytes when the field is set (the field is dropped), a normal
// claim carries the key, and a code claim carrying it is refused.
func TestPlanCheckerClaimResponseLeadKindField(t *testing.T) {
	p := checkerResponseFixture(t)
	branch := ""
	p.Branch = &branch
	base, err := workersvc.MarshalCrossCheckClaim(p)
	if err != nil {
		t.Fatal(err)
	}
	branch = strings.Repeat("x", (2<<20)-len(base))
	plain := httptest.NewRecorder()
	writeWorkerRunClaim(plain, p)
	if plain.Code != http.StatusOK || plain.Body.Len() != 2<<20 || strings.Contains(plain.Body.String(), "lead_kind") {
		t.Fatalf("largest accepted plan claim: status=%d bytes=%d", plain.Code, plain.Body.Len())
	}
	p.CrossCheck.LeadKind = "self_improve"
	rec := httptest.NewRecorder()
	writeWorkerRunClaim(rec, p)
	if rec.Code != http.StatusOK || rec.Header().Get("X-Uzi-Claim-Kind") != "cross_check" ||
		!bytes.Equal(rec.Body.Bytes(), plain.Body.Bytes()) || strings.Contains(rec.Body.String(), "lead_kind") {
		t.Fatalf("lead_kind on the largest accepted claim: status=%d bytes=%d marker=%q", rec.Code, rec.Body.Len(), rec.Header().Get("X-Uzi-Claim-Kind"))
	}
	if p.CrossCheck.LeadKind != "self_improve" {
		t.Fatal("the response writer changed the caller's lead_kind")
	}
	small := checkerResponseFixture(t)
	small.CrossCheck.LeadKind = "self_improve"
	rec = httptest.NewRecorder()
	writeWorkerRunClaim(rec, small)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"lead_kind":"self_improve"`) {
		t.Fatalf("normal self_improve claim body: status=%d %s", rec.Code, rec.Body.String())
	}
	var decoded workersvc.ClaimPayload
	if err := json.Unmarshal(rec.Body.Bytes(), &decoded); err != nil || decoded.CrossCheck == nil || decoded.CrossCheck.LeadKind != "self_improve" {
		t.Fatalf("lead_kind did not survive delivery: %v", err)
	}
	ordinary := checkerResponseFixture(t)
	rec = httptest.NewRecorder()
	writeWorkerRunClaim(rec, ordinary)
	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "lead_kind") {
		t.Fatalf("claim without lead_kind carries the key: status=%d", rec.Code)
	}
}

func TestCodeCheckerClaimResponseRefusesLeadKind(t *testing.T) {
	p := checkerResponseFixture(t)
	p.CrossCheck.Stage = "code"
	p.CrossCheck.HeadCommit = strings.Repeat("b", 40)
	p.CrossCheck.CodeContext = json.RawMessage(`{"issue_title":"","issue_description":""}`)
	p.CrossCheck.CandidateDigest = "4a89fd146fc716236e990fd1bb8b44beb515b7e45768f19c14848c8c2ce91351"
	rec := httptest.NewRecorder()
	writeWorkerRunClaim(rec, p)
	if rec.Code != http.StatusOK {
		t.Fatalf("baseline code claim: %d %s", rec.Code, rec.Body.String())
	}
	p.CrossCheck.LeadKind = "self_improve"
	rec = httptest.NewRecorder()
	writeWorkerRunClaim(rec, p)
	if rec.Code != http.StatusInternalServerError || rec.Header().Get("X-Uzi-Claim-Kind") != "" || strings.Contains(rec.Body.String(), "lead_kind") {
		t.Fatalf("code claim with lead_kind delivered: status=%d", rec.Code)
	}
}

// installClaimLogCapture swaps the process-global slog default for a recorder and restores it on
// cleanup, so each call can be captured alone. Callers must not run in parallel.
func installClaimLogCapture(t *testing.T) *captureHandler {
	t.Helper()
	c := &captureHandler{}
	prev := slog.Default()
	slog.SetDefault(slog.New(c))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return c
}

// A self_improve plan claim whose lead_kind does not fit is delivered without it and logs exactly
// one warn event naming the runs, stage and a fixed reason, and none of the claim's text (#5184).
func TestPlanCheckerClaimResponseLogsLeadKindSizeOmission(t *testing.T) {
	const planMarker, issueMarker = "PLAN-MARKER-5184-q7", "ISSUE-MARKER-5184-z3"
	p := checkerResponseFixture(t)
	p.CrossCheck.PlanMd = planMarker
	digest, err := p.CrossCheck.Digest()
	if err != nil {
		t.Fatal(err)
	}
	p.CrossCheck.CandidateDigest = hex.EncodeToString(digest)
	p.IssueDescription = issueMarker
	branch := ""
	p.Branch = &branch
	base, err := workersvc.MarshalCrossCheckClaim(p)
	if err != nil {
		t.Fatal(err)
	}
	// len(base) includes the trailing newline, so the padded claim encodes at 2 MiB - 1 without
	// lead_kind (admitted) and over the limit with it (dropped for size).
	branch = strings.Repeat("x", (2<<20)-len(base))
	p.CrossCheck.LeadKind = "self_improve"

	capture := installClaimLogCapture(t)
	rec := httptest.NewRecorder()
	writeWorkerRunClaim(rec, p)
	capture.mu.Lock()
	recs := append([]slog.Record(nil), capture.recs...)
	capture.mu.Unlock()

	if rec.Code != http.StatusOK || strings.Contains(rec.Body.String(), "lead_kind") {
		t.Fatalf("oversize self_improve claim: status=%d, lead_kind present=%v", rec.Code, strings.Contains(rec.Body.String(), "lead_kind"))
	}
	if !strings.Contains(rec.Body.String(), planMarker) || !strings.Contains(rec.Body.String(), issueMarker) {
		t.Fatal("fixture markers missing from the claim body")
	}
	if len(recs) != 1 {
		t.Fatalf("want exactly one log record for the omission, got %d", len(recs))
	}
	r := recs[0]
	if r.Level != slog.LevelWarn || r.Message != "cross-check claim encoded without lead_kind" {
		t.Fatalf("record level=%v msg=%q", r.Level, r.Message)
	}
	want := map[string]any{"lead_run_id": p.CrossCheck.LeadRunID, "checker_run_id": p.RunID,
		"stage": "plan", "reason": "claim_size_limit"}
	// Count the raw attrs first: recordAttrs collapses a duplicate key, which could hide text.
	if r.NumAttrs() != len(want) {
		t.Fatalf("record carries %d attrs, want exactly %d", r.NumAttrs(), len(want))
	}
	got := recordAttrs(r)
	if len(got) != len(want) {
		t.Fatalf("attrs %v, want exactly %v", got, want)
	}
	for k, v := range want {
		if got[k] != v {
			t.Fatalf("attr %s=%v, want %v", k, got[k], v)
		}
	}
	for k, v := range got {
		if s := fmt.Sprint(v); strings.Contains(s, planMarker) || strings.Contains(s, issueMarker) || strings.Contains(s, "xxxx") {
			t.Fatalf("attr %s carries claim text", k)
		}
	}
}

// A self_improve claim whose lead_kind fits, and an ordinary plan claim, log nothing at any level.
func TestPlanCheckerClaimResponseLeadKindFitLogsNothing(t *testing.T) {
	small := checkerResponseFixture(t)
	small.CrossCheck.LeadKind = "self_improve"
	ordinary := checkerResponseFixture(t)
	for name, p := range map[string]*workersvc.ClaimPayload{"fits": small, "absent": ordinary} {
		capture := installClaimLogCapture(t)
		rec := httptest.NewRecorder()
		writeWorkerRunClaim(rec, p)
		capture.mu.Lock()
		n := len(capture.recs)
		capture.mu.Unlock()
		if rec.Code != http.StatusOK || n != 0 {
			t.Fatalf("%s: status=%d records=%d", name, rec.Code, n)
		}
	}
	rec := httptest.NewRecorder()
	writeWorkerRunClaim(rec, small)
	if !strings.Contains(rec.Body.String(), `"lead_kind":"self_improve"`) {
		t.Fatal("fitting lead_kind not delivered")
	}
}
