package workersvc

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5233: unit tests for the wall-parked interactive flight helpers in diskpark.go and for
// the two service sites that answer a refused follow-up park stale_claim. The LiveDB proofs
// (planning_wall_session_livedb_test.go) cover the SQL fences and the end-to-end answers.

const wallGen = int64(2)

// wallRun is an interactive task at claim generation wallGen in the given wall shape.
func wallRun(shape string) store.Run {
	r := store.Run{
		ID: uuid.New(), Kind: runkind.Task, Interactive: true, Status: "running",
		ClaimGeneration: wallGen,
	}
	switch shape {
	case "paused":
		r.Status = "paused"
		r.HoldReason = pgtype.Text{String: "budget_exhausted", Valid: true}
	case "queued":
		r.Status = "queued"
		r.PlanningWallGeneration = pgtype.Int8{Int64: wallGen, Valid: true}
	case "running":
	default:
		panic("unknown wall shape " + shape)
	}
	return r
}

func stampedReport(state string) StateRequest {
	g := wallGen
	return StateRequest{State: state, ClaimGeneration: &g}
}

func TestDiskparkWallOwnerHoldRefusesReport(t *testing.T) {
	mut := func(shape string, f func(*store.Run)) store.Run {
		r := wallRun(shape)
		f(&r)
		return r
	}
	for _, tc := range []struct {
		name string
		run  store.Run
		req  StateRequest
		want bool
	}{
		{"queued_marker_input", wallRun("queued"), stampedReport("awaiting_input"), true},
		{"queued_marker_approval", wallRun("queued"), stampedReport("awaiting_approval"), true},
		{"queued_marker_followup_stamped", wallRun("queued"), stampedReport("awaiting_followup"), true},
		{"queued_marker_followup_unstamped", wallRun("queued"), StateRequest{State: "awaiting_followup"}, false},
		{"queued_marker_followup_non_interactive", mut("queued", func(r *store.Run) { r.Interactive = false }), stampedReport("awaiting_followup"), false},
		{"queued_marker_followup_issue_kind", mut("queued", func(r *store.Run) { r.Kind = runkind.Issue }), stampedReport("awaiting_followup"), false},
		{"queued_marker_below_generation", mut("queued", func(r *store.Run) { r.PlanningWallGeneration.Int64 = wallGen - 1 }), stampedReport("awaiting_followup"), false},
		{"queued_null_marker", mut("queued", func(r *store.Run) { r.PlanningWallGeneration = pgtype.Int8{} }), stampedReport("awaiting_followup"), false},
		{"queued_marker_other_state", wallRun("queued"), stampedReport("running"), false},
		{"paused_wall_followup_stamped", wallRun("paused"), stampedReport("awaiting_followup"), true},
		{"paused_wall_followup_unstamped", wallRun("paused"), StateRequest{State: "awaiting_followup"}, false},
		{"paused_wall_followup_non_interactive", mut("paused", func(r *store.Run) { r.Interactive = false }), stampedReport("awaiting_followup"), false},
		{"paused_wall_followup_issue_kind", mut("paused", func(r *store.Run) { r.Kind = runkind.Issue }), stampedReport("awaiting_followup"), false},
		{"paused_other_hold_followup", mut("paused", func(r *store.Run) { r.HoldReason.String = "iteration_budget_exhausted" }), stampedReport("awaiting_followup"), false},
		{"paused_wall_other_state", wallRun("paused"), stampedReport("running"), false},
		{"running_followup", wallRun("running"), stampedReport("awaiting_followup"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := ownerHoldRefusesReport(tc.run, tc.req); got != tc.want {
				t.Fatalf("ownerHoldRefusesReport = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestDiskparkWallParkedFollowupStale(t *testing.T) {
	for _, shape := range []string{"paused", "queued"} {
		mut := func(f func(*store.Run)) store.Run {
			r := wallRun(shape)
			f(&r)
			return r
		}
		for _, tc := range []struct {
			name string
			run  store.Run
			req  StateRequest
			want bool
		}{
			{"interactive_current_generation", wallRun(shape), stampedReport("awaiting_followup"), true},
			{"non_interactive_task", mut(func(r *store.Run) { r.Interactive = false }), stampedReport("awaiting_followup"), false},
			{"issue_kind", mut(func(r *store.Run) { r.Kind = runkind.Issue }), stampedReport("awaiting_followup"), false},
			{"chat_kind", mut(func(r *store.Run) { r.Kind = runkind.Chat }), stampedReport("awaiting_followup"), false},
			{"stop_cancelled", mut(func(r *store.Run) { r.StopKind = pgconv.TextOrNull("cancelled") }), stampedReport("awaiting_followup"), false},
			{"stop_stopped", mut(func(r *store.Run) { r.StopKind = pgconv.TextOrNull("stopped") }), stampedReport("awaiting_followup"), false},
			{"stop_plan_rejected", mut(func(r *store.Run) { r.StopKind = pgconv.TextOrNull("plan_rejected") }), stampedReport("awaiting_followup"), false},
			{"stop_auto_stopped", mut(func(r *store.Run) { r.StopKind = pgconv.TextOrNull("auto_stopped") }), stampedReport("awaiting_followup"), false},
			{"empty_stop_kind_string", mut(func(r *store.Run) { r.StopKind = pgtype.Text{Valid: true} }), stampedReport("awaiting_followup"), true},
			{"nil_generation", wallRun(shape), StateRequest{State: "awaiting_followup"}, false},
			{"mismatched_generation", wallRun(shape), func() StateRequest {
				r := stampedReport("awaiting_followup")
				*r.ClaimGeneration = wallGen - 1
				return r
			}(), false},
			{"released_claim", mut(func(r *store.Run) { r.ClaimReleasedAt = pgtype.Timestamptz{Time: time.Unix(1, 0), Valid: true} }), stampedReport("awaiting_followup"), false},
			{"other_state", wallRun(shape), stampedReport("failed"), false},
			{"publication_auth_fenced", mut(func(r *store.Run) { r.PublicationAuthHoldGeneration = pgtype.Int8{Int64: wallGen, Valid: true} }), stampedReport("awaiting_followup"), false},
			{"publication_auth_fence_other_generation", mut(func(r *store.Run) { r.PublicationAuthHoldGeneration = pgtype.Int8{Int64: wallGen - 1, Valid: true} }), stampedReport("awaiting_followup"), true},
		} {
			t.Run(shape+"_"+tc.name, func(t *testing.T) {
				if got := wallParkedFollowupStale(tc.run, tc.req); got != tc.want {
					t.Fatalf("wallParkedFollowupStale = %v, want %v", got, tc.want)
				}
			})
		}
	}

	// Neither wall shape: a marker below the generation, a NULL marker, another hold and a
	// running row all keep the generic refusal (or the SQL fence).
	for name, run := range map[string]store.Run{
		"queued_marker_below_generation": func() store.Run {
			r := wallRun("queued")
			r.PlanningWallGeneration.Int64 = wallGen - 1
			return r
		}(),
		"queued_null_marker": func() store.Run {
			r := wallRun("queued")
			r.PlanningWallGeneration = pgtype.Int8{}
			return r
		}(),
		"paused_iteration_budget": func() store.Run {
			r := wallRun("paused")
			r.HoldReason.String = "iteration_budget_exhausted"
			return r
		}(),
		"running": wallRun("running"),
	} {
		t.Run("not_wall_"+name, func(t *testing.T) {
			if wallParkedFollowupStale(run, stampedReport("awaiting_followup")) {
				t.Fatal("wallParkedFollowupStale = true on a row that is neither wall-parked nor queued at the marker")
			}
		})
	}
}

func TestDiskparkWallParkedFlightFailure(t *testing.T) {
	for _, shape := range []string{"paused", "queued"} {
		mut := func(f func(*store.Run)) store.Run {
			r := wallRun(shape)
			f(&r)
			return r
		}
		for _, tc := range []struct {
			name string
			run  store.Run
			req  StateRequest
			want bool
		}{
			{"interactive_current_generation", wallRun(shape), stampedReport("failed"), true},
			{"non_interactive_task", mut(func(r *store.Run) { r.Interactive = false }), stampedReport("failed"), false},
			{"issue_kind", mut(func(r *store.Run) { r.Kind = runkind.Issue }), stampedReport("failed"), false},
			{"stop_cancelled", mut(func(r *store.Run) { r.StopKind = pgconv.TextOrNull("cancelled") }), stampedReport("failed"), false},
			{"stop_stopped", mut(func(r *store.Run) { r.StopKind = pgconv.TextOrNull("stopped") }), stampedReport("failed"), false},
			{"stop_plan_rejected", mut(func(r *store.Run) { r.StopKind = pgconv.TextOrNull("plan_rejected") }), stampedReport("failed"), false},
			{"stop_auto_stopped", mut(func(r *store.Run) { r.StopKind = pgconv.TextOrNull("auto_stopped") }), stampedReport("failed"), false},
			{"stop_branch_moved", mut(func(r *store.Run) { r.StopKind = pgconv.TextOrNull("branch_moved") }), stampedReport("failed"), false},
			{"nil_generation", wallRun(shape), StateRequest{State: "failed"}, false},
			{"mismatched_generation", wallRun(shape), func() StateRequest { r := stampedReport("failed"); *r.ClaimGeneration = wallGen + 1; return r }(), false},
			{"released_claim", mut(func(r *store.Run) { r.ClaimReleasedAt = pgtype.Timestamptz{Time: time.Unix(1, 0), Valid: true} }), stampedReport("failed"), false},
			{"other_state", wallRun(shape), stampedReport("awaiting_followup"), false},
			{"completed_state", wallRun(shape), stampedReport("completed"), false},
		} {
			t.Run(shape+"_"+tc.name, func(t *testing.T) {
				if got := wallParkedFlightFailure(tc.run, tc.req); got != tc.want {
					t.Fatalf("wallParkedFlightFailure = %v, want %v", got, tc.want)
				}
			})
		}
	}
	for name, run := range map[string]store.Run{
		"running": wallRun("running"),
		"queued_marker_below_generation": func() store.Run {
			r := wallRun("queued")
			r.PlanningWallGeneration.Int64 = wallGen - 1
			return r
		}(),
		"queued_null_marker": func() store.Run {
			r := wallRun("queued")
			r.PlanningWallGeneration = pgtype.Int8{}
			return r
		}(),
		"paused_iteration_budget": func() store.Run {
			r := wallRun("paused")
			r.HoldReason.String = "iteration_budget_exhausted"
			return r
		}(),
	} {
		t.Run("not_wall_"+name, func(t *testing.T) {
			if wallParkedFlightFailure(run, stampedReport("failed")) {
				t.Fatal("wallParkedFlightFailure = true on a row that is neither wall-parked nor queued at the marker")
			}
		})
	}
}

// failOnBegin is a TxBeginner that fails the test: a report answered by the unlocked pre-check
// must not open the FOR UPDATE fence transaction.
type failOnBegin struct{ t *testing.T }

func (b failOnBegin) Begin(context.Context) (pgx.Tx, error) {
	b.t.Helper()
	b.t.Fatal("the unlocked pre-check must answer before any transaction begins")
	return nil, errors.New("unreachable")
}

// Site separation, pre-check arm: the unlocked ownership read returns the wall-parked row and the
// transaction beginner fails the test, so only the pre-check can return ErrStaleClaim.
func TestDiskparkWallFollowupPreCheckAnswersStaleClaim(t *testing.T) {
	for _, shape := range []string{"paused", "queued"} {
		t.Run(shape, func(t *testing.T) {
			w := worker()
			run := wallRun(shape)
			run.WorkerID = pgconv.UUID(w.ID)
			fs := &fakeStore{runOwned: run, setFollowupRows: 1}
			svc := New(fs, newBox(t), testParams())
			svc.SetTxBeginner(failOnBegin{t})
			got, applied, err := svc.SetState(context.Background(), w, run.ID, stampedReport("awaiting_followup"))
			if applied || !errors.Is(err, ErrStaleClaim) {
				t.Fatalf("SetState: applied=%t err=%v, want ErrStaleClaim", applied, err)
			}
			if got.Status != run.Status {
				t.Fatalf("returned status %q, want the unchanged %q", got.Status, run.Status)
			}
			if fs.setFollowup != nil {
				t.Fatal("SetRunAwaitingFollowup was called: the refusal must not write")
			}
		})
	}
}

// Site separation, locked arm: the unlocked read returns the row running at the reported
// generation (so the pre-check passes) and the FOR UPDATE read returns it wall-parked, as when the
// flight's own wall-park report commits between the two reads. Only the locked-site call can
// answer ErrStaleClaim here, with no write and no commit.
func TestDiskparkWallFollowupLockedArmAnswersStaleClaim(t *testing.T) {
	for _, shape := range []string{"paused", "queued"} {
		t.Run(shape, func(t *testing.T) {
			w := worker()
			unlocked := wallRun("running")
			unlocked.WorkerID = pgconv.UUID(w.ID)
			locked := wallRun(shape)
			locked.ID, locked.WorkerID = unlocked.ID, unlocked.WorkerID
			fs := &fakeStore{runOwned: unlocked, setFollowupRows: 1}
			tx := &crossCheckBoundaryTx{t: t, run: locked}
			svc := New(fs, newBox(t), testParams())
			svc.SetTxBeginner(tx)
			got, applied, err := svc.SetState(context.Background(), w, unlocked.ID, stampedReport("awaiting_followup"))
			if applied || !errors.Is(err, ErrStaleClaim) {
				t.Fatalf("SetState: applied=%t err=%v, want ErrStaleClaim", applied, err)
			}
			if got.Status != locked.Status {
				t.Fatalf("returned status %q, want the locked row's %q", got.Status, locked.Status)
			}
			if tx.committed || tx.writes != 0 || fs.setFollowup != nil {
				t.Fatalf("committed=%t writes=%d setFollowup=%v: a refusal must write nothing", tx.committed, tx.writes, fs.setFollowup)
			}
		})
	}
}

// A refused follow-up park that is not the wall-parked flight's own keeps the generic answer
// (applied=false, nil error): a stop kind, a publication auth fence, or a terminal row.
func TestDiskparkWallFollowupOtherRefusalsStayGeneric(t *testing.T) {
	for _, tc := range []struct {
		name  string
		shape string
		edit  func(*store.Run)
	}{
		{"paused_stop_kind", "paused", func(r *store.Run) { r.StopKind = pgconv.TextOrNull("stopped") }},
		{"queued_stop_kind", "queued", func(r *store.Run) { r.StopKind = pgconv.TextOrNull("stopped") }},
		{"queued_publication_auth", "queued", func(r *store.Run) { r.PublicationAuthHoldGeneration = pgtype.Int8{Int64: wallGen, Valid: true} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := worker()
			run := wallRun(tc.shape)
			tc.edit(&run)
			run.WorkerID = pgconv.UUID(w.ID)
			fs := &fakeStore{runOwned: run, setFollowupRows: 1}
			svc := New(fs, newBox(t), testParams())
			svc.SetTxBeginner(failOnBegin{t})
			_, applied, err := svc.SetState(context.Background(), w, run.ID, stampedReport("awaiting_followup"))
			if applied || err != nil {
				t.Fatalf("SetState: applied=%t err=%v, want the generic refusal (false, nil)", applied, err)
			}
			if fs.setFollowup != nil {
				t.Fatal("SetRunAwaitingFollowup was called: the refusal must not write")
			}
		})
	}
}

// Every worker-report caller of SetRunFailed opts into the planning-wall queued refusal: the failed
// report arm, the limit_wait non-park and the degraded forge park.
func TestDiskparkWallFailedCallersOptIn(t *testing.T) {
	want := pgtype.Bool{Bool: true, Valid: true}
	for _, tc := range []struct {
		name string
		req  StateRequest
	}{
		{"failed_arm", StateRequest{State: "failed"}},
		{"limit_wait_non_park", StateRequest{State: "limit_wait", RateLimitType: strPtr("seven_day"), LimitResetsAt: ms(2 * time.Hour)}},
		{"forge_park_degraded", StateRequest{State: "recovery_wait", RecoveryCause: strPtr("forge_unreachable")}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := runningRun(false)
			fs, svc, w := limitParkFixture(t, run)
			if _, applied, err := svc.SetState(context.Background(), w, run.ID, tc.req); err != nil || !applied {
				t.Fatalf("SetState(%s): applied=%v err=%v", tc.req.State, applied, err)
			}
			if fs.setFailed == nil {
				t.Fatal("SetRunFailed was not called")
			}
			if fs.setFailed.RefusePlanningWallQueued != want {
				t.Fatalf("RefusePlanningWallQueued = %+v, want %+v", fs.setFailed.RefusePlanningWallQueued, want)
			}
		})
	}
}
