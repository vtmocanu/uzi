package evalsvc

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
)

// trial_wall_livedb_test.go covers issue #5140's per-eval trial_wall_seconds against a real Postgres: the stored,
// frozen and stamped value, its bounds, the fail-closed low limit, and replay and conflict semantics of the
// idempotency digest. Run it via ./e2e/run-store-it.sh.

func wallReq(s *opScenario, wall *int64) CreateRequest {
	r := s.request(s.vendor("a"), s.vendor("b"))
	r.TrialWallSeconds = wall
	return r
}

func nullWallJSON(t *testing.T, r CreateRequest) CreateRequest {
	t.Helper()
	raw, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	fields := map[string]any{}
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatal(err)
	}
	fields["trial_wall_seconds"] = nil
	if raw, err = json.Marshal(fields); err != nil {
		t.Fatal(err)
	}
	var out CreateRequest
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	if out.TrialWallSeconds != nil {
		t.Fatalf("null decoded to %d", *out.TrialWallSeconds)
	}
	return out
}

func TestEvalTrialWallStoredFrozenStampedLiveDB(t *testing.T) {
	s := newOpEnv(t).newScenario(t, "")
	s.svc.SetTrialWallLimit(6 * time.Hour)
	draft, err := s.svc.Create(t.Context(), s.owner, wallReq(s, ptr64(18000)))
	if err != nil || draft.AdmissionSummary.TrialWallSeconds != 18000 {
		t.Fatalf("create: summary wall=%d err=%v", draft.AdmissionSummary.TrialWallSeconds, err)
	}
	var column int
	var summaryWall, settingsWall int
	if err := s.env.pool.QueryRow(t.Context(), `SELECT trial_wall_seconds,
		(admission_summary->>'trial_wall_seconds')::int, (trial_settings->>'wall_seconds')::int
		FROM evals WHERE id = $1`, draft.ID).Scan(&column, &summaryWall, &settingsWall); err != nil {
		t.Fatal(err)
	}
	if column != 18000 || summaryWall != 18000 || settingsWall != 18000 {
		t.Fatalf("stored column=%d summary=%d trial_settings=%d, want 18000 each", column, summaryWall, settingsWall)
	}
	view, err := s.confirm(t.Context(), s.svc, draft)
	if err != nil || view.Status != "running" || view.Trials[0].RunID == nil {
		t.Fatalf("confirm: status=%q err=%v", view.Status, err)
	}
	trial := view.Trials[0].ID
	var budget *int
	if err := s.env.pool.QueryRow(t.Context(), `SELECT budget_wall_seconds FROM runs WHERE id = $1`, *view.Trials[0].RunID).Scan(&budget); err != nil {
		t.Fatal(err)
	}
	if budget == nil || *budget != 18000 {
		t.Fatalf("runs.budget_wall_seconds = %v, want 18000", budget)
	}
	s.env.exec(t, `UPDATE runs SET claimed_at = now() WHERE id = $1`, *view.Trials[0].RunID)
	if _, err := s.env.q.StampEvalTrialDeadline(t.Context(), pgconv.UUID(*view.Trials[0].RunID)); err != nil {
		t.Fatal(err)
	}
	if n := s.env.count(t, `SELECT count(*) FROM eval_trials t JOIN runs r ON r.id = t.run_id
		WHERE t.id = $1 AND t.wall_deadline_at = r.claimed_at + make_interval(secs => 18000)`, trial); n != 1 {
		t.Fatal("wall_deadline_at is not claimed_at + 18000s")
	}
}

func TestEvalTrialWallBoundsLiveDB(t *testing.T) {
	s := newOpEnv(t).newScenario(t, "")
	s.svc.SetTrialWallLimit(6 * time.Hour)
	for _, v := range []int64{1799, 21601} {
		if _, err := s.svc.Create(t.Context(), s.owner, wallReq(s, ptr64(v))); !errors.Is(err, ErrInvalidRequest) {
			t.Fatalf("wall %d: want ErrInvalidRequest, got %v", v, err)
		}
	}
	if s.evalCount(t) != 0 {
		t.Fatal("a refused create stored an eval")
	}
	for _, v := range []int64{1800, 21600} {
		view, err := s.svc.Create(t.Context(), s.owner, wallReq(s, ptr64(v)))
		if err != nil || int64(view.AdmissionSummary.TrialWallSeconds) != v {
			t.Fatalf("wall %d: summary=%d err=%v", v, view.AdmissionSummary.TrialWallSeconds, err)
		}
		if err := s.svc.Delete(t.Context(), s.owner, view.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestEvalTrialWallLowLimitLiveDB(t *testing.T) {
	s := newOpEnv(t).newScenario(t, "")
	s.svc.SetTrialWallLimit(20 * time.Minute)
	if _, err := s.svc.Create(t.Context(), s.owner, wallReq(s, ptr64(1800))); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("explicit 1800 under a 20m limit: %v", err)
	}
	omitted, err := s.svc.Create(t.Context(), s.owner, wallReq(s, nil))
	if err != nil || omitted.AdmissionSummary.TrialWallSeconds != trialWallSeconds {
		t.Fatalf("omitted: wall=%d err=%v", omitted.AdmissionSummary.TrialWallSeconds, err)
	}
	null, err := s.svc.Create(t.Context(), s.owner, nullWallJSON(t, wallReq(s, nil)))
	if err != nil || null.AdmissionSummary.TrialWallSeconds != trialWallSeconds {
		t.Fatalf("null: wall=%d err=%v", null.AdmissionSummary.TrialWallSeconds, err)
	}
}

func TestEvalTrialWallReplayAfterLoweringLiveDB(t *testing.T) {
	s := newOpEnv(t).newScenario(t, "")
	s.svc.SetTrialWallLimit(6 * time.Hour)
	req := wallReq(s, ptr64(18000))
	first, err := s.svc.Create(t.Context(), s.owner, req)
	if err != nil {
		t.Fatal(err)
	}
	// Replay through fresh services that only know the lowered limit.
	for _, db := range []DB{s.env.pool, firstEvalLookupMiss{DB: s.env.pool}} {
		svc := New(db, s.src, s.resolver)
		svc.SetTrialWallLimit(20 * time.Minute)
		view, err := svc.Create(t.Context(), s.owner, req)
		if err != nil || view.ID != first.ID || view.AdmissionSummary.TrialWallSeconds != 18000 {
			t.Fatalf("replay via %T = id %s wall %d, %v", db, view.ID, view.AdmissionSummary.TrialWallSeconds, err)
		}
	}
}

func TestEvalTrialWallConflictsLiveDB(t *testing.T) {
	s := newOpEnv(t).newScenario(t, "")
	s.svc.SetTrialWallLimit(6 * time.Hour)
	explicit := wallReq(s, ptr64(18000))
	if _, err := s.svc.Create(t.Context(), s.owner, explicit); err != nil {
		t.Fatal(err)
	}
	other := explicit
	other.TrialWallSeconds = ptr64(19000)
	if _, err := s.svc.Create(t.Context(), s.owner, other); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("different wall under the same key: %v", err)
	}

	omittedReq := wallReq(s, nil)
	if _, err := s.svc.Create(t.Context(), s.owner, omittedReq); err != nil {
		t.Fatal(err)
	}
	explicitDefault := omittedReq
	explicitDefault.TrialWallSeconds = ptr64(trialWallSeconds)
	if _, err := s.svc.Create(t.Context(), s.owner, explicitDefault); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("explicit 7200 against an omitted original: %v", err)
	}
}

func TestEvalTrialWallNullReplaysOmittedLiveDB(t *testing.T) {
	s := newOpEnv(t).newScenario(t, "")
	s.svc.SetTrialWallLimit(6 * time.Hour)
	omittedReq := wallReq(s, nil)
	first, err := s.svc.Create(t.Context(), s.owner, omittedReq)
	if err != nil || first.AdmissionSummary.TrialWallSeconds != trialWallSeconds {
		t.Fatalf("omitted: wall=%d err=%v", first.AdmissionSummary.TrialWallSeconds, err)
	}
	replay, err := s.svc.Create(t.Context(), s.owner, nullWallJSON(t, omittedReq))
	if err != nil || replay.ID != first.ID {
		t.Fatalf("null replay: id %s want %s, %v", replay.ID, first.ID, err)
	}
}

func TestEvalTrialWallPairedDisabledPrecedenceLiveDB(t *testing.T) {
	s := newOpEnv(t).newScenario(t, "")
	s.svc.SetTrialWallLimit(6 * time.Hour)
	s.svc.SetPairedAdmission(false)
	r := wallReq(s, ptr64(99999999))
	r.Paired = true
	if _, err := s.svc.Create(t.Context(), s.owner, r); !errors.Is(err, ErrPairedAdmissionDisabled) {
		t.Fatalf("paired disabled with an out-of-range wall: %v", err)
	}
}
