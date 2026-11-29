package handler

import (
	"reflect"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// run_detail_card_livedb_test.go pins that RunDetail's ForCard read loses nothing the Slack live
// run card projects: slacksvc.ProjectCardDTO of the trimmed read equals that of the full read, in
// every progress state. Skipped unless UZI_TEST_DATABASE_URL is set (./e2e/run-store-it.sh).

// seedCardRun seeds an issue run with frozen milestones (m1 done), a lead config, a now note, a
// tool_use frame and a usage row, then sets the status and health under test.
func seedCardRun(t *testing.T, e *leadOverlayEnv, status, health string, inProgress string, withLive bool) uuid.UUID {
	t.Helper()
	runID := rmSeedRun(t, e.pool, e.owner, e.repo, status)
	cliMustExec(t, e.pool, `UPDATE runs SET issue_iid=$2 WHERE id=$1`, runID, e.nextIID())
	cliMustExec(t, e.pool, `UPDATE runs SET status=$2, health=$3, claim_generation=1, worker_id=$4, iteration_count=1,
		milestones_frozen='[{"id":"m1","title":"One"},{"id":"m2","title":"Two"},{"id":"m3","title":"Three"}]',
		milestones_completed='["m1"]', milestones_in_progress=$5::jsonb,
		started_at = now() - interval '10 minutes', first_started_at = now() - interval '12 minutes'
		WHERE id=$1`, runID, status, health, e.worker, inProgress)
	cliMustExec(t, e.pool, `INSERT INTO run_lead_configs (run_id, claim_generation, phase, phase_entry, seq, harness,
		requested_model, requested_model_source, requested_effort_mode, requested_effort_source, observed_model, observed_model_evidence, truncated)
		VALUES ($1, 1, 'plan', 1, 1, 'claude', 'opus', 'user_default', 'runtime_default', 'builtin', NULL, NULL, false),
		       ($1, 1, 'implement', 1, 2, 'claude', 'opus', 'user_default', 'runtime_default', 'builtin', 'claude-opus-observed', 'claude_init', false)`, runID)
	if withLive {
		insertNote(t, e.pool, runID, 1, "m2", "Running the tests for the second milestone")
		cliMustExec(t, e.pool, `INSERT INTO run_messages (run_id, seq, kind, agent, payload, claim_generation)
			VALUES ($1, 2, 'tool_use', 'lead', '{"id":"call-1","name":"Edit","input":{"file_path":"api/a.go"}}', 1)`, runID)
	}
	cliMustExec(t, e.pool, `INSERT INTO run_usage (run_id, session_id, model, lineage_epoch, lineage_index, usage_basis,
		input_tokens, cache_read_tokens, cache_creation_tokens, output_tokens, cost_usd, cost_status)
		VALUES ($1, $2, 'claude-opus', 0, 0, 'per_leg', 100, 50, 10, 20, 1.25, 'metered')`, runID, "card-"+runID.String())
	return runID
}

func TestRunDetailForCardEquivalenceLiveDB(t *testing.T) {
	e := newLeadOverlayEnv(t)
	h := e.h
	fixed := time.Now().UTC().Truncate(time.Second)
	h.now = func() time.Time { return fixed }
	withInstanceNowSummary(h, "")
	setUserNowSummary(t, e.pool, e.owner, nil)

	cases := []struct {
		name     string
		status   string
		health   string
		prog     string // expected progress.state; "" means no progress block
		live     bool   // seed a note and a tool frame
		wantPct  bool
		wantNote bool
		wantAct  bool
	}{
		{"queued", "queued", "ok", "queued", false, false, false, false},
		{"planning", "running", "ok", "planning", false, false, false, false},
		{"percent", "running", "ok", "percent", true, true, true, true},
		{"stalled", "running", "stalled", "stalled", true, false, false, true},
		{"waiting", "awaiting_approval", "ok", "waiting", true, false, false, true},
		{"terminal", "completed", "ok", "", true, false, false, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			runID := seedCardRun(t, e, c.status, c.health, `["m2"]`, c.live)
			if c.name == "planning" {
				cliMustExec(t, e.pool, `UPDATE runs SET iteration_count=0 WHERE id=$1`, runID)
			}
			full, _, err := h.RunDetail(t.Context(), e.viewer, runID, RunDetailOptions{OwnerOnly: true})
			if err != nil {
				t.Fatalf("full read: %v", err)
			}
			card, meta, err := h.RunDetail(t.Context(), e.viewer, runID, RunDetailOptions{OwnerOnly: true, ForCard: true})
			if err != nil {
				t.Fatalf("card read: %v", err)
			}
			if !meta.ReadAt.Equal(fixed) {
				t.Errorf("ReadAt = %v, want %v", meta.ReadAt, fixed)
			}
			got, want := slacksvc.ProjectCardDTO(card), slacksvc.ProjectCardDTO(full)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("card projection differs from the full read:\n card=%+v\n full=%+v", got, want)
			}

			if got.Engine.Harness != "claude" {
				t.Errorf("harness = %q", got.Engine.Harness)
			}
			if got.Usage == nil || got.Usage.TotalInput != 160 || got.Usage.Output != 20 || got.Usage.CostUSD != 1.25 || got.Usage.CostStatus != "metered" {
				t.Errorf("usage = %+v", got.Usage)
			}
			if len(got.Milestones.IDs) != 3 || !got.Milestones.Completed["m1"] || !got.Milestones.InProgress["m2"] {
				t.Errorf("milestones = %+v", got.Milestones)
			}
			if got.Timing.FirstStartedAt == nil {
				t.Errorf("first_started_at absent")
			}
			if c.prog == "" {
				if got.Progress != nil {
					t.Errorf("terminal run carries progress %+v", got.Progress)
				}
			} else {
				if got.Progress == nil || got.Progress.State != c.prog {
					t.Fatalf("progress = %+v, want state %s", got.Progress, c.prog)
				}
				if (got.Progress.Pct != nil) != c.wantPct {
					t.Errorf("pct = %v, want present=%v", got.Progress.Pct, c.wantPct)
				}
				if (got.Progress.NowNote != "") != c.wantNote {
					t.Errorf("now note = %q, want present=%v", got.Progress.NowNote, c.wantNote)
				}
				if got.Progress.MilestoneTotal != 3 || got.Progress.MilestoneDone != 1 {
					t.Errorf("milestone counts = %+v", got.Progress)
				}
			}
			if c.wantPct {
				if got.Progress.ActiveMilestoneTitle != "Two" {
					t.Errorf("active milestone title = %q", got.Progress.ActiveMilestoneTitle)
				}
				if got.Progress.Phase == "" {
					t.Errorf("phase empty with current activity")
				}
			}
			if (got.Activity != nil) != c.wantAct {
				t.Errorf("activity = %+v, want present=%v", got.Activity, c.wantAct)
			}
			if got.Activity != nil && (got.Activity.Tool != "Edit" || got.Activity.Detail != "api/a.go" || got.Activity.At.IsZero()) {
				t.Errorf("activity fields = %+v", got.Activity)
			}
			// The implement phase's observed model wins over the plan phase and the requested one.
			if got.Engine.Model != "claude-opus-observed" || got.Engine.ModelConfigured {
				t.Errorf("engine = %+v", got.Engine)
			}
		})
	}
}

// OwnerOnly reads through the owner-scoped query even for an admin viewer, so another user's
// run is not found.
func TestRunDetailOwnerOnlyHidesForeignRunFromAdminLiveDB(t *testing.T) {
	e := newLeadOverlayEnv(t)
	runID := seedCardRun(t, e, "running", "ok", `["m2"]`, false)
	admin := store.User{ID: cliSeedUser(t, e.pool, true), IsAdmin: true}
	t.Cleanup(func() { cliMustExec(t, e.pool, `DELETE FROM users WHERE id=$1`, admin.ID) })
	if _, _, err := e.h.RunDetail(t.Context(), admin, runID, RunDetailOptions{}); err != nil {
		t.Fatalf("admin full read: %v", err)
	}
	if _, _, err := e.h.RunDetail(t.Context(), admin, runID, RunDetailOptions{OwnerOnly: true}); err != ErrRunNotFound {
		t.Fatalf("OwnerOnly admin read err = %v, want ErrRunNotFound", err)
	}
}
