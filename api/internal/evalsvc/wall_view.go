package evalsvc

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// Issue #5142: the eval view carries the owner's wall extensions and, for each running trial, how much of its
// time limit is used. Both are derived at read time from the ledger, the deliveries and the trial rows of one
// snapshot (Get and Report read under REPEATABLE READ READ ONLY).

// Delivery states of an extension (WallExtensionView.Delivery and TrialTimeLimit.ExtensionDelivery).
const (
	deliveryPending = "pending"
	deliveryApplied = "applied"
	deliveryFailed  = "failed"
)

// WallExtensionView is one ledger row of the owner's extensions, oldest first in View.WallExtensions.
type WallExtensionView struct {
	ID               uuid.UUID `json:"id"`
	Seconds          int32     `json:"seconds"`
	CreatedAt        time.Time `json:"created_at"`
	WallSecondsAfter int32     `json:"wall_seconds_after"`
	// Delivery is pending while a live running trial (held by a worker, or waiting for a reclaim after an
	// undelivered release) has not yet acknowledged the extension, failed when a worker refused it or no worker
	// can any longer acknowledge it, and applied otherwise (an extension that moved no trial included).
	Delivery string `json:"delivery"`
}

// TrialTimeLimit is the time limit of a running trial whose wall deadline is stamped.
type TrialTimeLimit struct {
	// StartedAt is the first claim: the deadline less WallSeconds, so setup and limit waits count.
	StartedAt  time.Time `json:"started_at"`
	DeadlineAt time.Time `json:"deadline_at"`
	// WallSeconds is the base limit plus the extensions this trial carries.
	WallSeconds int64 `json:"wall_seconds"`
	// UsedPercent is the whole percent of the limit used so far, from 0 to 100.
	UsedPercent int  `json:"used_percent"`
	NearLimit   bool `json:"near_limit"`
	// ExtensionDelivery is the state of the newest extension at the trial's current claim. Absent when the trial
	// is not live (no worker holds it and it is not waiting for a reclaim after an undelivered release) or no
	// extension targets its current claim.
	ExtensionDelivery string `json:"extension_delivery,omitempty"`
}

// trialWallState is the trial and run state the time limit and the delivery derivation read. It is filled from
// the trial list, so the view stays one snapshot.
type trialWallState struct {
	trialID          uuid.UUID
	trialStatus      string
	deadline         pgtype.Timestamptz
	extensionSeconds int32
	// The run's claim state. runStatus is empty and generation 0 for a trial with no run.
	runStatus  string
	generation int64
	released   bool
	stopped    bool
	started    bool
}

// held reports a run a worker holds right now: the claimed, running or limit_wait state of an unreleased,
// unstopped claim.
func (w trialWallState) held() bool {
	switch w.runStatus {
	case "claimed", "running", "limit_wait":
		return w.generation >= 1 && !w.released && !w.stopped
	}
	return false
}

// undeliveredRelease mirrors workersvc's lockedEvalTrial.undeliveredRelease: a run queued at its claimed
// generation, never started, that the finisher released undelivered and that waits for the reclaim.
func (w trialWallState) undeliveredRelease(evalRunning bool) bool {
	return evalRunning && w.runStatus == "queued" && w.generation >= 1 && !w.released && !w.stopped && !w.started
}

// live reports a running trial a worker holds, or one waiting for its reclaim after an undelivered release.
func (w trialWallState) live(evalRunning bool) bool {
	return w.trialStatus == "running" && (w.held() || w.undeliveredRelease(evalRunning))
}

// deliveryRow is one extension delivery of one trial.
type deliveryRow struct {
	extensionID uuid.UUID
	trialID     uuid.UUID
	generation  int64
	target      time.Time
	state       string
}

// extensionDelivery derives one extension's delivery from its rows. A pending row is live when its trial is
// live and the run's claim generation has reached the row's; live and pending is the only state that keeps
// the extension pending. Otherwise a failed row, or a pending one nothing can acknowledge any more, makes it
// failed, and anything else (no rows at all included) applied.
func extensionDelivery(rows []deliveryRow, trials map[uuid.UUID]trialWallState, evalRunning bool) string {
	failed := false
	for _, d := range rows {
		switch d.state {
		case deliveryPending:
			if t, ok := trials[d.trialID]; ok && t.live(evalRunning) && t.generation >= d.generation {
				return deliveryPending
			}
			failed = true
		case deliveryFailed:
			failed = true
		}
	}
	if failed {
		return deliveryFailed
	}
	return deliveryApplied
}

// trialDelivery is the delivery state a live trial shows: its row at the run's current claim generation with
// the greatest target deadline, which is the newest extension that claim has been asked to acknowledge. Empty
// when the trial is not live or no row targets its current claim.
func trialDelivery(rows []deliveryRow, t trialWallState, evalRunning bool) string {
	if !t.live(evalRunning) {
		return ""
	}
	var newest *deliveryRow
	for i := range rows {
		d := &rows[i]
		if d.generation == t.generation && (newest == nil || d.target.After(newest.target)) {
			newest = d
		}
	}
	if newest == nil {
		return ""
	}
	return newest.state
}

// trialTimeLimit builds the time limit of a running stamped trial as of now: started = deadline less the
// wall, used = floor(100 * elapsed / wall) from 0 to 100, near when the warning is on and used has reached it.
// A trial that is not running or has no deadline has none.
func trialTimeLimit(base int32, t trialWallState, now time.Time, nearPercent int) *TrialTimeLimit {
	wall := int64(base) + int64(t.extensionSeconds)
	if t.trialStatus != "running" || !t.deadline.Valid || wall <= 0 {
		return nil
	}
	total := time.Duration(wall) * time.Second
	started := t.deadline.Time.Add(-total)
	elapsed := min(max(now.Sub(started), 0), total)
	used := int(int64(elapsed) * 100 / int64(total))
	return &TrialTimeLimit{
		StartedAt: started, DeadlineAt: t.deadline.Time, WallSeconds: wall,
		UsedPercent: used, NearLimit: nearPercent > 0 && used >= nearPercent,
	}
}

// WallExtensionConfig configures the owner's extend of a running eval's trial wall.
type WallExtensionConfig struct {
	// Enabled is the rollout flag (UZI_EVAL_WALL_EXTEND_ENABLED). While off, a request that is not a replay
	// answers eval_extend_disabled.
	Enabled bool
	// WallCeiling is the instance's RUN_WALL_CEILING: no trial limit may be extended past it.
	WallCeiling time.Duration
	// Settings resolves the per-request extension cap from the app_settings rows of the extend's own
	// transaction. A nil Settings reads as a cap of 0: extending is off.
	Settings WallExtensionSettings
}

// WallExtensionSettings resolves run_extension_cap_seconds from transaction rows. *settings.Cache satisfies it.
type WallExtensionSettings interface {
	RunExtensionCapSecondsFromRows([]store.AppSetting) (int, error)
}

// SetWallExtension configures the owner's wall extension before serving traffic.
func (s *Service) SetWallExtension(cfg WallExtensionConfig) {
	s.wallExtension = cfg
}

// SetNearLimitPercent injects the near-limit warning threshold as a resolver over the settings rows, because it
// is a live setting: every view reads the rows again, so an admin's change applies without a restart. The view
// reads the rows on its own transaction, never through a pooled settings cache: the cache reloads on the pool at
// expiry, which waits for a second connection while the view holds one (#1626). A percentage of 0 or less turns
// the warning off. A failed read of the rows fails the view (attachWallView returns it). The resolver itself
// reads no settings: its error is ignored and the percentage it returns with one is used, so a nil settings
// cache (its one error) gives 0, the warning off.
func (s *Service) SetNearLimitPercent(resolve func([]store.AppSetting) (int, error)) {
	s.nearLimitPercent = resolve
}

func (s *Service) nearLimit(rows []store.AppSetting) int {
	if s.nearLimitPercent == nil {
		return 0
	}
	pct, _ := s.nearLimitPercent(rows)
	return min(max(pct, 0), 100)
}

// attachWallView fills the extension ledger, the delivery states and each running trial's time limit from the
// snapshot the caller reads. The trial rows were read before it, so the deadlines and the ledger belong to the
// same snapshot only when the caller's transaction gives one (a REPEATABLE READ read does).
func (s *Service) attachWallView(ctx context.Context, db store.DBTX, row store.Eval, view *View, walls []trialWallState) error {
	q := store.New(db)
	ledger, err := q.ListEvalWallExtensions(ctx, row.ID)
	if err != nil {
		return err
	}
	var deliveries []store.ListEvalWallExtensionDeliveriesRow
	if len(ledger) > 0 {
		if deliveries, err = q.ListEvalWallExtensionDeliveries(ctx, row.ID); err != nil {
			return err
		}
	}
	trials := make(map[uuid.UUID]trialWallState, len(walls))
	for _, w := range walls {
		trials[w.trialID] = w
	}
	byExtension := make(map[uuid.UUID][]deliveryRow, len(ledger))
	byTrial := make(map[uuid.UUID][]deliveryRow, len(walls))
	for _, d := range deliveries {
		item := deliveryRow{extensionID: d.ExtensionID, trialID: d.TrialID, generation: d.ClaimGeneration, target: d.TargetDeadlineAt.Time, state: d.State}
		byExtension[d.ExtensionID] = append(byExtension[d.ExtensionID], item)
		byTrial[d.TrialID] = append(byTrial[d.TrialID], item)
	}
	evalRunning := row.Status == "running"
	total := int64(0)
	view.WallExtensions = make([]WallExtensionView, 0, len(ledger))
	for _, ext := range ledger {
		total += int64(ext.Seconds)
		view.WallExtensions = append(view.WallExtensions, WallExtensionView{
			ID: ext.ID, Seconds: ext.Seconds, CreatedAt: ext.CreatedAt.Time, WallSecondsAfter: ext.WallSecondsAfter,
			Delivery: extensionDelivery(byExtension[ext.ID], trials, evalRunning),
		})
	}
	view.EffectiveTrialWallSeconds = int64(row.TrialWallSeconds) + total
	// The percentage comes from this snapshot's own settings rows, on the view's querier.
	var settingRows []store.AppSetting
	if s.nearLimitPercent != nil {
		if settingRows, err = q.ListAppSettings(ctx); err != nil {
			return err
		}
	}
	pct := s.nearLimit(settingRows)
	view.NearLimitPercent = pct

	var now time.Time
	for i, w := range walls {
		if w.trialStatus != "running" || !w.deadline.Valid {
			continue
		}
		if now.IsZero() {
			// One clock reading for every trial of the view.
			if err := db.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
				return err
			}
		}
		if limit := trialTimeLimit(row.TrialWallSeconds, w, now, pct); limit != nil {
			limit.ExtensionDelivery = trialDelivery(byTrial[w.trialID], w, evalRunning)
			view.Trials[i].TimeLimit = limit
		}
	}
	return nil
}
