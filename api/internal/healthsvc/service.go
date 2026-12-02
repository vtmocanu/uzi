// Package healthsvc evaluates the closed registry of admin-health checks over data the
// api already holds (PRD #1484). It exposes one Evaluate(ctx) that the admin-health
// handler — and, from M2, the once-a-minute danger-episode evaluator — both call, so the
// endpoint and the notice can never disagree about the instance's health.
//
// It depends on an INJECTED Store interface, a Settings accessor, a slack-state accessor,
// a clock, a pgxpool.Pool (the db check) and two version/config scalars, so its severity
// logic is unit-tested with fakes and no database. It MAY import store for row types (it
// is not a loop package, so there is no import-cycle concern). It composes every
// user-visible string itself from a fixed template per check id plus numbers, closed enums
// and already-sanitized identifiers; NEVER free text from kube/forge/run/worker.
package healthsvc

import (
	"context"
	"log/slog"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/dbdiskfull"
	"github.com/vtmocanu/uzi/api/internal/settings"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// Doc is the evaluated health document. It is the exact wire type the handler marshals,
// so healthsvc and the JSON contract share one shape (no second copy to drift).
type Doc = apitypes.HealthDocDTO

// Severity values (closed enum). "unknown" ranks as "warn" for the overall status; "na"
// never contributes to it.
const (
	sevOK      = "ok"
	sevWarn    = "warn"
	sevDanger  = "danger"
	sevUnknown = "unknown"
	sevNA      = "na"
)

// Check groups (closed enum).
const (
	groupWorkers      = "workers"
	groupQueue        = "queue"
	groupControl      = "control"
	groupIntegrations = "integrations"
	groupHousekeeping = "housekeeping"
)

// healthDetectorState is the tri-state read of the run-health kill switch that gates the
// sole writer of the waiting_worker signal. It is deliberately three-valued: a read that
// ERRORS is distinct from a known-off detector, because in neither case can fleet.capacity
// or queue.waiting be trusted to read green — a missing signal is `unknown`, never `ok`
// (D6). This mirrors how release.check degrades a settings-read error to `unknown`.
type healthDetectorState int

const (
	// healthDetectorEnabled: the detector is on, so the run tables carry a live signal.
	healthDetectorEnabled healthDetectorState = iota
	// healthDetectorDisabled: the detector is off, so the signal is absent (known-off).
	healthDetectorDisabled
	// healthDetectorUnknown: the kill-switch read failed, so we cannot tell whether the
	// signal is being written; the two derived checks must degrade to `unknown`.
	healthDetectorUnknown
)

// Store is the exact slice of read methods the M1 checks need. *store.Queries satisfies
// it structurally, so healthsvc never depends on the concrete Queries and its severity
// logic is driven by a fake in unit tests.
type Store interface {
	RecoveryStorageHealth(context.Context, store.RecoveryStorageHealthParams) ([]store.RecoveryStorageHealthRow, error)
	ListEnabledRepoIDs(context.Context) ([]uuid.UUID, error)
	ListEnabledLinkedRepoIDs(context.Context) ([]uuid.UUID, error)
	// fleet.roll + fleet.disk read every worker with its roll-health join.
	ListAllWorkers(ctx context.Context) ([]store.ListAllWorkersRow, error)
	ListWorkerUpgradeBlockers(context.Context, []uuid.UUID) ([]store.ListWorkerUpgradeBlockersRow, error)
	// fleet.rundisk (PRD #1809 M6): each listed worker's largest fresh run HOME size (per_worker 1).
	ListLargestRunDiskForWorkers(ctx context.Context, arg store.ListLargestRunDiskForWorkersParams) ([]store.WorkerRunDisk, error)
	// fleet.capacity: owners waiting with zero usable (online, non-draining, fresh) workers.
	ListOwnersWaitingNoCapacity(ctx context.Context, arg store.ListOwnersWaitingNoCapacityParams) ([]store.ListOwnersWaitingNoCapacityRow, error)
	// queue.waiting: every waiting run, including nullable reason and age.
	ListWaitingWorkerRuns(ctx context.Context) ([]store.ListWaitingWorkerRunsRow, error)
	GetUserByID(context.Context, uuid.UUID) (store.User, error)
	// queue.undispatched: oldest undispatched task run's created_at (nullable).
	OldestUndispatchedTaskRun(ctx context.Context) (pgtype.Timestamptz, error)
	// schedules.paused: count of users with a pause-all and >= 1 enabled schedule.
	CountUsersPausedWithEnabledSchedules(ctx context.Context, now pgtype.Timestamptz) (int64, error)
	// maintenance.active: the instance intake-pause singleton (pgx.ErrNoRows when the row was
	// deleted, which fn_instance_intake_paused reads as paused).
	GetInstanceIntakePause(ctx context.Context) (store.InstanceIntakePause, error)
	// board.drift: pending column moves read in two cutoff bands (still retrying, given up);
	// issue_iid is filtered in Go (D12).
	ListGaveUpColumnMoves(ctx context.Context, arg store.ListGaveUpColumnMovesParams) ([]store.ListGaveUpColumnMovesRow, error)
	// custody.holds: owners at/over the custody admission limit.
	ListOwnersOverCustodyLimit(ctx context.Context, arg store.ListOwnersOverCustodyLimitParams) ([]uuid.UUID, error)
	GetCustodyAggregateForOwner(ctx context.Context, arg store.GetCustodyAggregateForOwnerParams) (store.GetCustodyAggregateForOwnerRow, error)
	ListCustodyHoldsForOwner(ctx context.Context, arg store.ListCustodyHoldsForOwnerParams) ([]store.ListCustodyHoldsForOwnerRow, error)
	// controller.report: the fleet-independent controller-report singleton's observed_at
	// (pgx.ErrNoRows when the controller has never reported).
	GetControllerReport(ctx context.Context) (pgtype.Timestamptz, error)
	// forge.ciwatch: eligible run-branch counts per repo (one row per repo with >= 1
	// eligible branch), compared to CIWatchMaxRefs. finishedAfter = now - CIWatchRunWindow.
	CountEligibleCIWatchRefsPerRepo(ctx context.Context, finishedAfter pgtype.Timestamptz) ([]store.CountEligibleCIWatchRefsPerRepoRow, error)
	ListRecentUnpricedCodexModels(context.Context, store.ListRecentUnpricedCodexModelsParams) ([]store.ListRecentUnpricedCodexModelsRow, error)
	// fleet.hibernation (issue #4207): idle workers the automatic pass could not hibernate, and
	// workers whose only runs are parked; each row carries the exact window total.
	ListAutoHibernationBlockers(context.Context, store.ListAutoHibernationBlockersParams) ([]store.ListAutoHibernationBlockersRow, error)
	ListAutoHibernationBlockersSurplusMode(context.Context, store.ListAutoHibernationBlockersSurplusModeParams) ([]store.ListAutoHibernationBlockersSurplusModeRow, error)
}

// Settings is the slice of the settings cache healthsvc reads: the run-health kill switch
// (which gates the waiting_worker writer) and the release-check facts. *settings.Cache
// satisfies it.
type Settings interface {
	HealthEnabled(ctx context.Context) (bool, error)
	ReleaseCheckEnabled(ctx context.Context) (bool, error)
	ReleaseStatus(ctx context.Context) (settings.ReleaseStatus, error)
	AgentSourceEnabled(context.Context) (bool, error)
	// CustodyHoldLimit is the custody_hold_limit admin setting, the admission ceiling
	// custody.holds keys on; it fails closed (an error, never a default) when unreadable.
	CustodyHoldLimit(ctx context.Context) (int32, error)
	AgentSourceRepoURL(context.Context) (string, error)
	AgentSourceRef(context.Context) (string, error)
	AgentSourceStatus(context.Context) (settings.AgentSourceStatus, error)
	// fleet.hibernation (issue #4207): the check is live only while hibernation and its
	// automatic pass are both on; idleAfter is the threshold a blocker is measured against.
	WorkerHibernationEnabled(context.Context) (bool, error)
	WorkerHibernationAuto(context.Context) (bool, error)
	WorkerHibernationIdleAfter(context.Context) (time.Duration, error)
	// Warm-reserve surplus hibernation (issue #4395).
	WorkerHibernationSurplus(context.Context) (bool, error)
	WorkerHibernationSurplusIdleAfter(context.Context) (time.Duration, error)
}

// dbStat is the db check's raw probe result. Separating it from the severity logic is what
// lets the db check be unit-tested (a fake probe) while production reads the live pool.
type dbStat struct {
	pingDur       time.Duration
	pingErr       error
	acquiredConns int32
	maxConns      int32
	schemaApplied int64
	schemaHead    int64
	schemaAtHead  bool
	schemaErr     error
	// Cumulative pgxpool counters since pool creation; the db check works on their deltas.
	emptyAcquireCount    int64
	emptyAcquireWait     time.Duration
	canceledAcquireCount int64
	// newConnsCount is pgxpool's NewConnsCount: connection attempts, incremented before
	// dialing, so it also counts failed attempts and background pool maintenance.
	newConnsCount int64
}

// Config carries the injected collaborators. Every field is a seam a unit test overrides.
type Config struct {
	// WorkerEligibilityForHealth confirms a stored roll reason against current composed eligibility.
	// A nil callback or an error leaves the row on the genuine-capacity path.
	WorkerEligibilityForHealth func(context.Context, time.Time, uuid.UUID) (store.CountOnlineWorkersClaimableForRunRow, error)
	// ResidueQuarantine reports a worker's last heartbeat-reported residue-quarantine latch
	// (issue #2213); workersvc.Service.ResidueQuarantineFor satisfies it. nil reads as
	// "nothing latched" (a struct-literal test, or a deployment without a worker service),
	// so fleet.quarantine is ok.
	ResidueQuarantine func(workerID uuid.UUID) (workersvc.ResidueQuarantine, bool)
	// MemoryAuthorityLost reports when the api first gated a worker's run-lane claims for lost
	// memory authority (issue #3142); workersvc.Service.MemoryAuthorityLostFor satisfies it.
	// nil reads as "nobody gated", so fleet.memory_authority is ok.
	MemoryAuthorityLost func(workerID uuid.UUID) (time.Time, bool)
	// HibernationRetirement is the PRD #4208 M1 dry-run retirement evaluator;
	// workersvc.Service.EvaluateHibernationRetirement satisfies it. nil reads as "no hibernated
	// worker", so fleet.hibernation_retirement is `na`.
	HibernationRetirement func(context.Context) (workersvc.RetirementReport, error)
	Store                 Store
	// MaintenanceReadout reads the maintenance drain readout (PRD #3454), called only while
	// maintenance is active; wired to store.ReadMaintenanceReadout over the pool. nil leaves
	// the counts out of maintenance.active's evidence.
	MaintenanceReadout func(context.Context) (store.MaintenanceReadout, error)
	Pool               *pgxpool.Pool
	Settings           Settings
	// DiskFull is the shared disk-full (SQLSTATE 53100) sighting signal fed by the api
	// pool's query tracer. nil means the db check never reports disk-full.
	DiskFull *dbdiskfull.Signal
	// DBStorageCapacityBytes is cfg.DBStorageCapacityBytes; <= 0 makes db.size `na`.
	DBStorageCapacityBytes int64
	// SlackState reports the live Slack socket state (slacksvc.State* strings); nil reads
	// as StateDisabled, so slack.socket is `na`.
	SlackState func() string
	// Now is the clock seam. nil defaults to time.Now.
	Now func() time.Time
	// HostedWorkerVersion is cfg.HostedWorkerVersion (config.go): non-empty means hosted
	// workers are CONFIGURED, which (with "any kind='hosted' worker exists") is the na
	// gate for the hosted checks.
	HostedWorkerVersion string
	// RunningVersion is this api's own served version ("dev" on an unstamped build), the
	// left operand of release.check's far-behind derivation.
	RunningVersion string
	// HeartbeatStale is config.WorkerHeartbeatStale: the "fresh heartbeat" window
	// fleet.capacity and fleet.disk use. <= 0 falls back to defaultHeartbeatStale.
	HeartbeatStale time.Duration
	// Effective admission limits; non-positive values disable the respective ceiling.
	RecoveryReadyPayloadPerOwner int64
	RecoveryInstanceBytes        int64
	StoredFilesBudgetBytes       int64
	// BootTime is the api process start (the handler's startedAt). controller.report uses
	// it for the first-5-minutes-after-boot grace: with no report yet it degrades to
	// `unknown` rather than `danger` for that window. Zero (a struct-literal test handler
	// with no report ever) makes the grace not apply, which is the safe direction — the
	// check only reads danger when hosted workers ARE configured, and tests that configure
	// them write a report first.
	BootTime time.Time
	// CIWatchMaxRefs is cfg.CIWatchMaxRefs: the per-repo cap on watched run branches.
	// forge.ciwatch is `na` when it is 0 (the CI watch is disabled), and warns when any
	// repo's eligible-branch count exceeds it.
	CIWatchMaxRefs int
	// CIWatchRunWindow is cfg.CIWatchRunWindow: how long a finished run's branch stays
	// eligible. forge.ciwatch passes now-CIWatchRunWindow as the eligibility floor, exactly
	// as the pipeline watcher does.
	CIWatchRunWindow time.Duration
	// Registry is the shared loop-beat registry (main.go builds ONE and injects the SAME
	// one here and into each loop's Beat callback). The loops check reads its Snapshot. nil
	// (a struct-literal test handler that never wired loops) makes loops degrade to `na`.
	Registry          *BeatRegistry
	ForgeSyncRegistry *SyncRegistry
	// IssueTrackerSyncRegistry feeds issue_tracker.sync (linked repos' issue sync results).
	IssueTrackerSyncRegistry *SyncRegistry
	ForgeSyncInterval        time.Duration
}

// Service holds the injected deps plus the process-memory slack "first-saw-non-connected"
// timestamp the 5-minute slack.socket threshold needs (the manager exposes only the
// current state, not when it entered it).
type Service struct {
	cfg     Config
	now     func() time.Time
	probeDB func(ctx context.Context) dbStat
	// probeDBSize reads the database size for db.size (the bool asks for the largest-relations
	// evidence too); nil without a pool.
	probeDBSize func(ctx context.Context, withRelations bool) (store.DatabaseSize, error)

	mu                     sync.Mutex
	slackNonConnectedSince *time.Time

	pricingMu          sync.Mutex
	pricingInitialized bool
	pricingResult      apitypes.HealthCheckDTO
	pricingRefreshedAt time.Time

	dbSizeMu          sync.Mutex
	dbSizeInitialized bool
	dbSizeResult      apitypes.HealthCheckDTO
	dbSizeRefreshedAt time.Time

	// poolWaitMu guards the db pool-wait window state (see poolWaitVerdict).
	poolWaitMu           sync.Mutex
	poolWaitInitialized  bool
	poolWaitBaselineAt   time.Time
	poolWaitBaseCount    int64
	poolWaitBaseWait     time.Duration
	poolWaitBaseCancels  int64
	poolWaitBaseNewConns int64
	poolWaitCached       poolWait
}

// New builds a Service from cfg. The db probe defaults to the live-pool probe; a nil pool
// leaves it nil (a struct-literal test that never runs the db check), and a test may
// assign s.probeDB directly to drive the db severity logic without a database.
func New(cfg Config) *Service {
	now := cfg.Now
	if now == nil {
		now = time.Now
	}
	s := &Service{cfg: cfg, now: now}
	if cfg.Pool != nil {
		s.probeDB = s.livePoolProbe
		s.probeDBSize = s.livePoolSizeProbe
	}
	return s
}

// heartbeatStale returns the configured fresh-heartbeat window, or the default.
func (s *Service) heartbeatStale() time.Duration {
	if s.cfg.HeartbeatStale > 0 {
		return s.cfg.HeartbeatStale
	}
	return defaultHeartbeatStale
}

// Evaluate runs the whole M1 registry and rolls the checks into one document. The checks
// are emitted in a stable order; a per-check DB failure degrades that check to `unknown`
// (never `ok`, per the PRD's "a missing signal is unknown" rule) rather than failing the
// whole evaluation, so one broken query cannot blank the page. The one error path is a
// failed worker-list read: fleet.roll and fleet.disk both depend on it and an admin-health
// page that cannot read the fleet is not a health page.
func (s *Service) Evaluate(ctx context.Context) (Doc, error) {
	now := s.now()

	workers, err := s.cfg.Store.ListAllWorkers(ctx)
	if err != nil {
		return Doc{}, err
	}

	// Resolve the run-health kill switch as a tri-state. A read ERROR is NOT treated as
	// enabled: fleet.capacity and queue.waiting then degrade to `unknown` rather than query
	// the run tables for a possibly-green verdict, exactly as when the detector is known-off
	// (D6, "a health page must never read green while blind"). A nil Settings collaborator
	// keeps the known-enabled default, as before.
	healthState := healthDetectorEnabled
	if s.cfg.Settings != nil {
		v, herr := s.cfg.Settings.HealthEnabled(ctx)
		switch {
		case herr != nil:
			slog.Warn("healthsvc: run-health kill switch read failed", "error", herr)
			healthState = healthDetectorUnknown
		case !v:
			healthState = healthDetectorDisabled
		}
	}

	// "Hosted workers are configured" (HOSTED_WORKER_VERSION set OR any kind='hosted'
	// worker) is the shared `na` predicate for the two hosted checks; compute it once so
	// fleet.roll and controller.report can never disagree about it.
	hostedConfigured := s.hostedConfigured(workers)

	// controller.report is evaluated FIRST because fleet.roll's `unknown` conjunct reads
	// its ok-ness: fleet.roll only degrades to `unknown` on a stale roll signal when the
	// controller is ALSO not reporting cleanly (M2 conjunct). Its position in the emitted
	// registry is unchanged (control group, below).
	controllerReport := s.checkControllerReport(ctx, now, hostedConfigured)
	controllerReportOK := controllerReport.Severity == sevOK

	confirm := &waitConfirmations{}
	capacity := s.checkFleetCapacityWithWorkers(ctx, now, healthState, workers, nil, confirm)
	waiting := s.checkQueueWaiting(ctx, now, healthState, confirm)
	confirm.close()

	checks := []apitypes.HealthCheckDTO{
		s.checkFleetRoll(now, workers, controllerReportOK),
		capacity,
		s.checkFleetDisk(now, workers),
		s.checkFleetRunDisk(ctx, now, workers),
		s.checkFleetQuarantine(now, workers),
		s.checkFleetMemoryAuthority(now, workers),
		s.checkFleetHibernationWake(now, workers),
		s.checkFleetHibernationCleanup(workers),
		s.checkFleetHibernation(ctx, now, workers),
		s.checkFleetHibernationRetirement(ctx),
		waiting,
		s.checkQueueUndispatched(ctx, now),
		controllerReport,
		s.checkDB(ctx, now),
		s.checkDBSize(ctx, now),
		s.checkLoops(now),
		s.checkForgeCIWatch(ctx, now),
		s.checkForgeSync(ctx, now),
		s.checkIssueTrackerSync(ctx, now),
		s.checkSlackSocket(now),
		s.checkSchedulesPaused(ctx, now),
		s.checkMaintenanceActive(ctx),
		s.checkBoardDrift(ctx, now),
		s.checkCustodyHolds(ctx, now),
		s.checkRecoveryStorage(ctx, now),
		s.checkReleaseCheck(ctx, now),
		s.checkAgentSourceUpdate(ctx),
		s.checkCodexPricing(ctx, now),
	}

	blocking := false
	for _, c := range checks {
		if c.Scope == "instance" && c.Severity == sevDanger {
			blocking = true
			break
		}
	}

	return Doc{
		Blocking:  blocking,
		Status:    overallStatus(checks),
		CheckedAt: now.UTC().Format(time.RFC3339),
		Counts:    tally(checks),
		Checks:    checks,
	}, nil
}

// overallStatus is the worst check: danger, then warn (with unknown ranking as warn). na
// never contributes, so an all-na / all-ok instance is ok.
func overallStatus(checks []apitypes.HealthCheckDTO) string {
	worst := sevOK
	for _, c := range checks {
		switch c.Severity {
		case sevDanger:
			return sevDanger
		case sevWarn, sevUnknown:
			worst = sevWarn
		}
	}
	return worst
}

// tally counts the checks by severity for the header pills.
func tally(checks []apitypes.HealthCheckDTO) apitypes.HealthCountsDTO {
	var c apitypes.HealthCountsDTO
	for _, chk := range checks {
		switch chk.Severity {
		case sevOK:
			c.OK++
		case sevWarn:
			c.Warn++
		case sevDanger:
			c.Danger++
		case sevUnknown:
			c.Unknown++
		case sevNA:
			c.NA++
		}
	}
	return c
}
