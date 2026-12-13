package evalsvc

import (
	"encoding/json"
	"errors"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

func wallRequest(wall *int64) CreateRequest {
	return CreateRequest{
		RepoID:         uuid.MustParse("11111111-1111-4111-8111-111111111111"),
		IssueIID:       7,
		IdempotencyKey: "golden-key",
		Candidates: []Candidate{
			{Label: "a", Harness: "claude", Model: "sonnet", Effort: "medium", Trials: 1},
			{Label: "b", Harness: "claude", Model: "sonnet", Effort: "medium", Trials: 1},
		},
		LeadReviewer:     &ReviewerRequest{Harness: "claude", Model: "opus"},
		TrialWallSeconds: wall,
	}
}

func ptr64(v int64) *int64 { return &v }

func TestTrialWallBounds(t *testing.T) {
	const max = 21600
	for _, v := range []int64{1799, 21601} {
		_, err := trialWall(wallRequest(ptr64(v)), max)
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "1800") || !strings.Contains(err.Error(), "21600") {
			t.Fatalf("wall %d: want bounds refusal naming 1800 and 21600, got %v", v, err)
		}
	}
	for _, v := range []int64{1800, 21600} {
		got, err := trialWall(wallRequest(ptr64(v)), max)
		if err != nil || int64(got) != v {
			t.Fatalf("wall %d: got %d, %v", v, got, err)
		}
	}
}

func TestTrialWallSetterClamps(t *testing.T) {
	s := &Service{}
	s.SetTrialWallLimit(6 * time.Hour)
	if s.trialWallMaxSeconds != 21600 {
		t.Fatalf("6h: got %d", s.trialWallMaxSeconds)
	}
	s.SetTrialWallLimit(1000 * time.Hour)
	if s.trialWallMaxSeconds != 2_073_600 {
		t.Fatalf("1000h: got %d", s.trialWallMaxSeconds)
	}
	if _, err := trialWall(wallRequest(ptr64(2_073_601)), s.trialWallMaxSeconds); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("2073601 must be refused, got %v", err)
	}
	if got, err := trialWall(wallRequest(ptr64(2_073_600)), s.trialWallMaxSeconds); err != nil || got != 2_073_600 {
		t.Fatalf("2073600: got %d, %v", got, err)
	}
	s.SetTrialWallLimit(0)
	if s.trialWallMaxSeconds != 0 {
		t.Fatalf("zero: got %d", s.trialWallMaxSeconds)
	}
	s.SetTrialWallLimit(-time.Hour)
	if s.trialWallMaxSeconds != 0 {
		t.Fatalf("negative: got %d", s.trialWallMaxSeconds)
	}
}

func TestTrialWallFailsClosedBelowThirtyMinutes(t *testing.T) {
	for _, max := range []int64{0, 1200} {
		got, err := trialWall(wallRequest(nil), max)
		if err != nil || got != trialWallSeconds {
			t.Fatalf("max %d omitted: got %d, %v", max, got, err)
		}
		_, err = trialWall(wallRequest(ptr64(1800)), max)
		if !errors.Is(err, ErrInvalidRequest) || !strings.Contains(err.Error(), "run timeout") {
			t.Fatalf("max %d explicit: want run-timeout refusal, got %v", max, err)
		}
	}
}

func TestTrialWallCeilingArithmetic(t *testing.T) {
	if int64(workerTimerMaxWallSeconds)*1000+20*3600*1000 >= math.MaxInt32 {
		t.Fatal("ceiling leaves under 20h of timer margin")
	}
	if workerTimerMaxWallSeconds > workersvc.MaxRunWallSeconds {
		t.Fatal("ceiling exceeds the run wall limit")
	}
}

// The digest of a field-less request is frozen on the pre-change code so a
// stored idempotency digest keeps replaying.
const goldenFieldlessDigest = "77a1925ba68b10e0c6c794e6ef90e0a321079cbd2d8c61067166edd2f97d42e3"

func TestTrialWallDigestUnchangedWhenOmitted(t *testing.T) {
	norm, err := normalize(wallRequest(nil))
	if err != nil {
		t.Fatal(err)
	}
	got, err := digestJSON(norm)
	if err != nil {
		t.Fatal(err)
	}
	if got != goldenFieldlessDigest {
		t.Fatalf("digest drifted: %s", got)
	}
	body := `{"repo_id":"11111111-1111-4111-8111-111111111111","issue_iid":7,"idempotency_key":"golden-key",` +
		`"candidates":[{"label":"a","harness":"claude","model":"sonnet","effort":"medium","trials":1},` +
		`{"label":"b","harness":"claude","model":"sonnet","effort":"medium","trials":1}],` +
		`"lead_reviewer":{"harness":"claude","model":"opus"},"trial_wall_seconds":null}`
	var decoded CreateRequest
	if err := json.Unmarshal([]byte(body), &decoded); err != nil {
		t.Fatal(err)
	}
	norm, err = normalize(decoded)
	if err != nil {
		t.Fatal(err)
	}
	if got, err = digestJSON(norm); err != nil || got != goldenFieldlessDigest {
		t.Fatalf("null digest: %s, %v", got, err)
	}
}
