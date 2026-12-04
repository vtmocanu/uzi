package healthsvc

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/recovery"
	"github.com/vtmocanu/uzi/api/internal/releasecheck"
	"github.com/vtmocanu/uzi/api/internal/slacksvc"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/termsafe"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// maxEvidenceBytes bounds any identifier/enum interpolated into a summary or evidence
// value — worker names, blocking reasons, tags. It is the last line of the text-discipline
// defense: even an already-sanitized enum is re-bounded and re-stripped here so a hostile
// value that slipped a prior gate cannot render control bytes or an unbounded string into
// an admin surface.
const maxEvidenceBytes = 96

// maxRefusedNamesShown caps the worker names in the "Refused workers" evidence row; the
// rest are counted as "and K more" (each name is already bounded by maxEvidenceBytes).
const maxRefusedNamesShown = 5

// checkMeta is the fixed per-id metadata: the scope, group, human title, and docs slug
// (empty ⇒ no doc link in M1). The registry order in Evaluate is the stable order; this
// map only supplies the constant fields so each check builder sets just severity + text.
var checkMeta = map[string]struct {
	scope string
	group string
	title string
	doc   string
}{
	"fleet.roll":                   {"instance", groupWorkers, "Worker image roll", "worker-upgrades"},
	"fleet.capacity":               {"owner", groupWorkers, "Worker capacity", "hosted-workers"},
	"fleet.disk":                   {"owner", groupWorkers, "Worker disk", "hosted-workers"},
	"fleet.rundisk":                {"owner", groupWorkers, "Run disk size", "hosted-workers"},
	"fleet.quarantine":             {"owner", groupWorkers, "Worker residue quarantine", "hosted-workers"},
	"fleet.memory_authority":       {"owner", groupWorkers, "Worker memory authority", "hosted-workers"},
	"fleet.hibernation_wake":       {"instance", groupWorkers, "Hibernation wakes", "hosted-workers"},
	"fleet.hibernation_cleanup":    {"instance", groupWorkers, "Hibernation cache cleanup", "hosted-workers"},
	"fleet.hibernation":            {"instance", groupWorkers, "Automatic hibernation", "hosted-workers"},
	"fleet.hibernation_retirement": {"instance", groupWorkers, "Hibernation volume retirement (dry run)", "hosted-workers"},
	"queue.waiting":                {"owner", groupQueue, "Runs waiting for a worker", ""},
	"queue.undispatched":           {"owner", groupQueue, "Undispatched task runs", ""},
	"controller.report":            {"instance", groupControl, "Controller reporting", "hosted-workers"},
	"db":                           {"instance", groupControl, "Database", ""},
	"db.size":                      {"instance", groupControl, "Database size", "admin-health"},
	"loops":                        {"instance", groupControl, "Background loops", ""},
	"forge.sync":                   {"owner", groupIntegrations, "Forge issue sync", ""},
	"issue_tracker.sync":           {"owner", groupIntegrations, "Issue tracker sync", ""},
	"forge.ciwatch":                {"owner", groupIntegrations, "CI watch capacity", ""},
	"slack.socket":                 {"owner", groupIntegrations, "Slack socket", ""},
	"schedules.paused":             {"owner", groupHousekeeping, "Paused schedules", ""},
	"maintenance.active":           {"instance", groupHousekeeping, "Maintenance mode", "instance-maintenance"},
	"board.drift":                  {"owner", groupHousekeeping, "Board drift", ""},
	"custody.holds":                {"owner", groupHousekeeping, "Recovery custody holds", ""},
	"recovery.storage":             {"owner", groupHousekeeping, "Recovery storage", ""},
	"release.check":                {"owner", groupHousekeeping, "Upstream release", ""},
	"agentsource.update":           {"instance", groupHousekeeping, "Agent source update", "agent-source"},
	"pricing.codex":                {"instance", groupHousekeeping, "Codex price coverage", "admin-health"},
}

// base returns a check DTO pre-filled with the id's fixed metadata and a non-nil (empty)
// evidence slice, so every check marshals evidence as [] rather than null.
func (s *Service) base(id string) apitypes.HealthCheckDTO {
	m := checkMeta[id]
	c := apitypes.HealthCheckDTO{
		ID:       id,
		Group:    m.group,
		Scope:    m.scope,
		Title:    m.title,
		Evidence: []apitypes.HealthEvidenceDTO{},
	}
	if m.doc != "" {
		c.Doc = strPtr(m.doc)
	}
	return c
}

// strPtr returns a pointer to s (a required-non-nil string field).
func strPtr(s string) *string { return &s }

// sincePtr formats a source timestamp as an RFC3339 UTC string pointer for a check's
// `since`, nil when the source has none.
func sincePtr(t time.Time) *string {
	s := t.UTC().Format(time.RFC3339)
	return &s
}

// safe strips control bytes (incl. tabs/newlines) and bounds an untrusted identifier or
// enum before it renders into an admin surface. CellText folds \t/\n to spaces and strips
// terminal control bytes / bidi overrides; SanitizeBounded then caps the length. The result
// carries no control characters and is at most maxEvidenceBytes long.
func safe(v string) string {
	clean := termsafe.SanitizeBounded(termsafe.CellText(v), maxEvidenceBytes)
	if len(clean) > maxEvidenceBytes {
		end := maxEvidenceBytes
		for end > 0 && !utf8.RuneStart(clean[end]) {
			end--
		}
		clean = clean[:end]
	}
	return clean
}

// humanDur renders a duration for a summary: whole minutes under an hour, else Hh Mm.
func humanDur(d time.Duration) string {
	if d < time.Minute {
		return "under a minute"
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	h := int(d.Hours())
	m := int(d.Minutes()) - h*60
	if m == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh%dm", h, m)
}

// -------------------------------------------------------------------------
// workers group
// -------------------------------------------------------------------------

// hostedConfigured is the shared "hosted workers are configured" predicate for the two
// hosted checks (fleet.roll, controller.report): HostedWorkerVersion non-empty OR any
// kind='hosted' worker row exists (confirmed against config.go). Computing it in one place
// keeps the two checks' `na` gate identical.
func (s *Service) hostedConfigured(workers []store.ListAllWorkersRow) bool {
	if s.cfg.HostedWorkerVersion != "" {
		return true
	}
	for _, w := range workers {
		if w.Worker.Kind == "hosted" {
			return true
		}
	}
	return false
}

// rollSignalOfRow rebuilds the persisted roll signal of a fleet row.
func rollSignalOfRow(w store.ListAllWorkersRow) *workersvc.RollSignal {
	sig := &workersvc.RollSignal{
		BlockingKind: w.RollBlockingKind.String, Phase: w.RollPhase.String,
		PodPhase: w.RollPodPhase.String, BlockingReason: w.RollBlockingReason.String,
		BlockingContainer: w.RollBlockingContainer.String,
	}
	if w.RollRestartCount.Valid {
		sig.RestartCount = w.RollRestartCount.Int32
	}
	if w.RollLastExitCode.Valid {
		code := w.RollLastExitCode.Int32
		sig.LastExitCode = &code
	}
	return sig
}

// freshRefusalKind is size_refused or pvc_rejected when the worker's roll signal is fresh,
// stuck and stored as one of those controller refusals (PRD #4213), else "". It is how a
// pod-less worker, which has no pod to be stuck, is still reported: the controller refused to
// create one.
func freshRefusalKind(now time.Time, w store.ListAllWorkersRow) string {
	if !w.RollPhase.Valid || w.RollPhase.String != workersvc.PhaseStuck ||
		!w.RollObservedAt.Valid || now.Sub(w.RollObservedAt.Time) > rollSignalTTL {
		return ""
	}
	switch kind := workersvc.StoredBlockingKind(rollSignalOfRow(w)); kind {
	case workersvc.BlockingKindSizeRefused, workersvc.BlockingKindPVCRejected:
		return kind
	}
	return ""
}

// checkFleetRoll counts every fresh hosted stuck signal, including capacity blocks
// and first-provision failures, independent of history or the upgrading ceiling.
// warn when some hosted workers are stuck, danger when every one is.
// `na` when hosted workers are not configured — HostedWorkerVersion=="" AND no kind='hosted'
// worker exists (the predicate confirmed against config.go:641).
//
// `unknown` is the M2 conjunct: the NEWEST roll signal is stale (older than rollSignalTTL)
// AND controller.report is NOT ok. A silent controller must not read green (D6) — but when
// the controller IS reporting cleanly (controllerReportOK), a stale per-worker roll signal
// is not blindness (that worker simply left the report), so fleet.roll does NOT double-alarm
// on it and falls through to the ordinary classification (ok, since no fresh signal means no
// stuck worker).
func (s *Service) checkFleetRoll(now time.Time, workers []store.ListAllWorkersRow, controllerReportOK bool) apitypes.HealthCheckDTO {
	c := s.base("fleet.roll")

	hosted := make([]store.ListAllWorkersRow, 0, len(workers))
	excluded := 0
	for _, w := range workers {
		if w.Worker.Kind != "hosted" {
			continue
		}
		// A preparing, hibernated or waking worker is outside the roll: it is neither rolling
		// nor stuck (PRD #4205). A wake that fails is reported by fleet.hibernation_wake.
		// A controller refusal (size above its ceiling, PVC rejected) is the exception: the
		// pod-less state is what the refusal produced or left in place, so it is reported.
		if workersvc.IsPodless(w.Worker.HibernationState) && freshRefusalKind(now, w) == "" {
			excluded++
			continue
		}
		hosted = append(hosted, w)
	}
	excludedNote := ""
	if excluded > 0 {
		excludedNote = fmt.Sprintf(" %d hibernated (excluded).", excluded)
	}

	if !s.hostedConfigured(workers) {
		c.Severity = sevNA
		c.Summary = "No hosted workers are configured on this deployment."
		return c
	}
	if len(hosted) == 0 {
		// Configured but nothing to roll: either no hosted rows (a pinned tag only) or
		// every hosted worker is hibernated. Nothing is stuck and we are not blind.
		c.Severity = sevOK
		c.Summary = "No hosted workers are present."
		if excluded > 0 {
			c.Summary = fmt.Sprintf("No hosted workers are running; %d hibernated (excluded).", excluded)
		}
		return c
	}

	var (
		failed          int
		capacityBlocked int
		provisionFailed int
		sizeRefused     int
		pvcRejected     int
		refusedNames    []string
		anyFreshSignal  bool
		stuckSince      time.Time
		haveStuckSince  bool
		blockingCont    string
		targetTag       string
		firstStuckName  string
		haveStuckWorker bool
	)
	causes := map[string]int{}
	for _, w := range hosted {
		signalFresh := w.RollPhase.Valid && w.RollPhase.String != "" &&
			w.RollObservedAt.Valid && now.Sub(w.RollObservedAt.Time) <= rollSignalTTL
		if signalFresh {
			anyFreshSignal = true
		}
		if signalFresh && w.RollPhase.String == workersvc.PhaseStuck {
			failed++
			sig := rollSignalOfRow(w)
			refusal := freshRefusalKind(now, w)
			switch refusal {
			case workersvc.BlockingKindSizeRefused:
				sizeRefused++
				refusedNames = append(refusedNames, safe(w.Worker.Name))
			case workersvc.BlockingKindPVCRejected:
				pvcRejected++
				refusedNames = append(refusedNames, safe(w.Worker.Name))
			}
			if workersvc.EffectiveBlockingKind(sig) == workersvc.BlockingKindSchedulerCapacity {
				capacityBlocked++
			} else if refusal == "" && workersvc.NeverRegistered(w.Worker.Status, w.Worker.LastHeartbeatAt.Valid,
				w.Worker.Version.Valid, w.Worker.SnapshotRegisterNonce.Valid,
				w.Worker.RegisteredPodUid.Valid, w.Worker.RollHeartbeatAt.Valid) {
				provisionFailed++
			}
			reason := safe(w.RollBlockingReason.String)
			if reason == "" {
				reason = "unknown reason"
			}
			causes[reason]++
			if !haveStuckWorker {
				haveStuckWorker = true
				firstStuckName = w.Worker.Name
				blockingCont = w.RollBlockingContainer.String
				targetTag = w.RollWorkerImageTag.String
			}
			// Oldest phase_since across the stuck workers is the best "since" the source
			// carries (for a stuck pod it is the pod creation time, not the transition).
			if w.RollPhaseSince.Valid && (!haveStuckSince || w.RollPhaseSince.Time.Before(stuckSince)) {
				stuckSince = w.RollPhaseSince.Time
				haveStuckSince = true
			}
		}
	}

	// Each reason is sanitized and counted; one worker's cause cannot conceal siblings.
	reasons := make([]string, 0, len(causes))
	for reason := range causes {
		reasons = append(reasons, reason)
	}
	slices.Sort(reasons)
	causeCounts := make([]string, 0, len(reasons))
	for _, reason := range reasons {
		causeCounts = append(causeCounts, fmt.Sprintf("%s (%d)", reason, causes[reason]))
	}
	failureCounts := fmt.Sprintf("%d of %d hosted workers stuck", failed, len(hosted))
	if capacityBlocked > 0 {
		failureCounts += fmt.Sprintf("; %d capacity blocked", capacityBlocked)
	}
	if provisionFailed > 0 {
		failureCounts += fmt.Sprintf("; %d first-provision failures", provisionFailed)
	}
	if sizeRefused > 0 {
		failureCounts += fmt.Sprintf("; %d %s refused: size above ceiling", sizeRefused, workerNoun(sizeRefused))
	}
	if pvcRejected > 0 {
		failureCounts += fmt.Sprintf("; %d %s refused: PVC rejected", pvcRejected, workerNoun(pvcRejected))
	}
	addFailures := func(paced bool) {
		if failed == 0 {
			return
		}
		if paced {
			c.Summary += " " + failureCounts + ": " + strings.Join(causeCounts, "; ") + "."
		} else if capacityBlocked > 0 || provisionFailed > 0 || sizeRefused > 0 || pvcRejected > 0 {
			c.Summary += ". " + failureCounts + "."
		}
		c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Failure causes", Value: safe(strings.Join(causeCounts, "; "))})
		if paced {
			c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Stuck workers", Value: fmt.Sprintf("%d of %d", failed, len(hosted))})
		}
		if len(refusedNames) > 0 {
			shown, more := refusedNames, 0
			if len(shown) > maxRefusedNamesShown {
				shown, more = shown[:maxRefusedNamesShown], len(shown)-maxRefusedNamesShown
			}
			value := strings.Join(shown, ", ")
			if more > 0 {
				value += fmt.Sprintf(" and %d more", more)
			}
			c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Refused workers", Value: value})
		}
		actions := []string{}
		if sizeRefused > 0 {
			actions = append(actions, "Lower the worker size on Admin > Workers or raise the chart ceiling it names.")
		}
		if pvcRejected > 0 {
			actions = append(actions, "The cluster rejected a worker volume claim: check the namespace LimitRange maxPVCStorage, ResourceQuota and StorageClass.")
		}
		if capacityBlocked > 0 {
			actions = append(actions, "Wait for available capacity, choose a smaller worker, or ask an operator to add capacity.")
		}
		if failed > capacityBlocked+sizeRefused+pvcRejected {
			actions = append(actions, "Inspect the blocking diagnostics for failed workers; resolve storage or runtime faults, or publish the image or a chart naming a published tag for image failures.")
		}
		c.Action = strPtr(strings.Join(actions, " "))
		c.Command = strPtr("kubectl -n <worker-namespace> describe pod -l uzi.dev/hosted-worker-id=<id>")
		if haveStuckSince {
			c.Since = sincePtr(stuckSince)
		}
	}

	// Pacing has its own API receipt. A readiness report cannot renew a hold.
	var pacing *workersvc.PacingReport
	var pacingID uuid.UUID
	retained := map[string]struct{}{}
	for _, w := range hosted {
		p := workersvc.ParseFreshPacingReport(w.RollPacing, w.RollPacingObservedAt, now)
		if p == nil {
			continue
		}
		rank := func(state string) int {
			switch state {
			case "held":
				return 3
			case "override":
				return 2
			default:
				return 1
			}
		}
		if pacing == nil || rank(p.State) > rank(pacing.State) ||
			(rank(p.State) == rank(pacing.State) && w.Worker.ID.String() < pacingID.String()) {
			pacing, pacingID = p, w.Worker.ID
		}
	}
	if pacing != nil && (pacing.State == "held" || pacing.State == "override") {
		for _, w := range hosted {
			p := workersvc.ParseFreshPacingReport(w.RollPacing, w.RollPacingObservedAt, now)
			if p == nil || p.TargetImage != pacing.TargetImage || p.TargetVersion != pacing.TargetVersion ||
				(p.RetainedImage == nil && p.RetainedVersion == nil) {
				continue
			}
			image, version := "", ""
			if p.RetainedImage != nil {
				image = *p.RetainedImage
			}
			if p.RetainedVersion != nil {
				version = *p.RetainedVersion
			}
			retained[safe(image+" / "+version)] = struct{}{}
		}
		c.Severity = sevWarn
		cause := "waiting for replacement evidence"
		if pacing.BlockingReason != nil && *pacing.BlockingReason != "" {
			cause = safe(*pacing.BlockingReason)
		} else {
			for _, w := range hosted {
				if w.Worker.ID == pacingID && w.RollBlockingReason.Valid {
					cause = safe(w.RollBlockingReason.String)
				}
			}
		}
		c.Summary = fmt.Sprintf("Worker roll held at %s: %s.", safe(pacing.TargetImage), cause)
		if pacing.State == "override" {
			c.Summary = fmt.Sprintf("Worker roll override to %s: pacing protection bypassed; retained capacity is at risk.", safe(pacing.TargetImage))
		}
		// Pacing adds containment details; it cannot lower the existing
		// all-workers-stuck danger signal or suppress its instance alerts.
		if failed == len(hosted) {
			c.Severity = sevDanger
			c.Summary = fmt.Sprintf("Worker roll %s at %s: %s. All %d hosted workers are stuck.", pacing.State, safe(pacing.TargetImage), cause, failed)
			if haveStuckSince {
				c.Since = sincePtr(stuckSince)
			}
		}
		keys := make([]string, 0, len(retained))
		for key := range retained {
			keys = append(keys, key)
		}
		slices.Sort(keys)
		coverage := keys[:min(len(keys), 8)]
		if len(coverage) == 0 {
			coverage = append(coverage, "none confirmed")
		}
		c.Evidence = []apitypes.HealthEvidenceDTO{
			{Label: "Target image", Value: safe(pacing.TargetImage)},
			{Label: "Blocking reason", Value: cause},
			{Label: "Retained image / version coverage", Value: safe(strings.Join(coverage, "; "))},
		}
		addFailures(true)
		return c
	}

	if !anyFreshSignal {
		// M2 conjunct: only degrade to `unknown` when the controller is ALSO not reporting
		// cleanly. If controller.report is ok, the controller is alive and simply carries no
		// active roll signal — fall through to the ordinary classification (ok below) rather
		// than double-alarm on staleness controller.report already covers.
		if !controllerReportOK {
			c.Severity = sevUnknown
			c.Summary = "No fresh controller signal for the hosted fleet; roll health cannot be determined."
			c.Action = strPtr("Check that the worker controller is running and reporting.")
			return c
		}
	}

	if failed == 0 {
		c.Severity = sevOK
		c.Summary = fmt.Sprintf("All %d hosted workers are rolling cleanly.", len(hosted)) + excludedNote
		if pacing != nil {
			c.Summary = fmt.Sprintf("Worker roll %s to %s; waiting for replacement evidence.", pacing.State, safe(pacing.TargetImage)) + excludedNote
		}
		return c
	}

	tagLabel := "the pinned tag"
	if t := safe(targetTag); t != "" {
		tagLabel = t
	}
	reasonLabel := strings.Join(reasons, "; ")
	if reasonLabel == "" {
		reasonLabel = "unknown reason"
	}
	c.Summary = fmt.Sprintf("%d of %d hosted workers stuck rolling to %s: %s", failed, len(hosted), tagLabel, reasonLabel)
	c.Evidence = []apitypes.HealthEvidenceDTO{
		{Label: "Target tag", Value: tagLabel},
		{Label: "Blocking container", Value: orDash(safe(blockingCont))},
		{Label: "Blocking reason", Value: safe(reasonLabel)},
		{Label: "Worker", Value: orDash(safe(firstStuckName))},
		{Label: "Stuck workers", Value: fmt.Sprintf("%d of %d", failed, len(hosted))},
	}
	addFailures(false)
	if excluded > 0 {
		c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Hibernated (excluded)", Value: fmt.Sprintf("%d", excluded)})
	}
	if failed == len(hosted) {
		c.Severity = sevDanger
	} else {
		c.Severity = sevWarn
	}
	return c
}

func (s *Service) checkFleetCapacity(ctx context.Context, now time.Time, health healthDetectorState, shared ...*waitConfirmations) apitypes.HealthCheckDTO {
	workers, err := s.cfg.Store.ListAllWorkers(ctx)
	return s.checkFleetCapacityWithWorkers(ctx, now, health, workers, err, shared...)
}

func (s *Service) checkFleetCapacityWithWorkers(ctx context.Context, now time.Time, health healthDetectorState, workers []store.ListAllWorkersRow, workersErr error, shared ...*waitConfirmations) apitypes.HealthCheckDTO {
	c := s.base("fleet.capacity")
	switch health {
	case healthDetectorDisabled:
		return unknownHealthDisabled(c)
	case healthDetectorUnknown:
		return unknownHealthReadFailed(c)
	}
	rows, err := s.cfg.Store.ListOwnersWaitingNoCapacity(ctx, store.ListOwnersWaitingNoCapacityParams{
		HeartbeatCutoff: pgconv.Time(now.Add(-s.heartbeatStale())), RollReason: workersvc.ReasonWorkersUpgrading,
		WakeTimeout: pgtype.Interval{Microseconds: workersvc.WorkerWakeTimeout.Microseconds(), Valid: true},
	})
	if err != nil {
		return degradeUnknown(c, "fleet.capacity", err)
	}
	if len(rows) == 0 {
		c.Severity = sevOK
		c.Summary = "Every owner with queued work has a usable worker."
		return c
	}
	genuine, overdue, affected, rolling := map[uuid.UUID]bool{}, map[uuid.UUID]bool{}, map[uuid.UUID]bool{}, map[uuid.UUID]bool{}
	unconfirmed := map[uuid.UUID]bool{}
	var genuineSince, overdueSince time.Time
	confirm := &waitConfirmations{}
	if len(shared) > 0 {
		confirm = shared[0]
	} else {
		defer confirm.close()
	}
	unknownAge := false
	evidence := waitEvidence{rows: c.Evidence}
	for _, r := range rows {
		evidence.append(r.RunID, r.UserID, r.HealthReason, r.HealthSince, now)
	}
	// Read display-only blocker facts before the first confirmation starts its
	// shared capacity/queue deadline. Diagnostic latency must not spend that budget.
	s.enrichCapacityBlockers(ctx, &evidence, workers, workersErr)
	for _, r := range rows {
		confirmed, overlap := confirm.confirm(s, ctx, now, r.RunID, r.HealthReason, r.HealthSince)
		if confirmed {
			rolling[r.UserID] = true
			if now.Sub(overlap) >= fleetCapacityRollDanger {
				overdue[r.UserID], affected[r.UserID] = true, true
				if overdueSince.IsZero() || overlap.Before(overdueSince) {
					overdueSince = overlap
				}
			}
			continue
		}
		unconfirmed[r.UserID] = true
		if !validWaitTime(r.HealthSince, now) {
			unknownAge = true
			continue
		}
		if now.Sub(r.HealthSince.Time) >= fleetCapacityDanger {
			genuine[r.UserID], affected[r.UserID] = true, true
			if genuineSince.IsZero() || r.HealthSince.Time.Before(genuineSince) {
				genuineSince = r.HealthSince.Time
			}
		}
	}
	c.Evidence = evidence.finish()
	// Only owners whose every waiting row was confirmed can be described as rolling.
	for owner := range unconfirmed {
		delete(rolling, owner)
	}
	if len(affected) > 0 {
		c.Severity = sevDanger
		c.Summary = fmt.Sprintf("%d owner(s) affected.", len(affected))
		c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Owners affected", Value: fmt.Sprint(len(affected))})
		if len(genuine) > 0 {
			c.Summary += fmt.Sprintf(" %d owner(s) have queued runs and no usable worker (oldest waiting %s).", len(genuine), humanDur(now.Sub(genuineSince)))
			c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Owners without capacity", Value: fmt.Sprint(len(genuine))}, apitypes.HealthEvidenceDTO{Label: "Capacity wait since", Value: genuineSince.UTC().Format(time.RFC3339)})
			c.Since = sincePtr(genuineSince)
		}
		if len(overdue) > 0 {
			c.Summary += fmt.Sprintf(" %d owner(s) have an overdue wait while workers upgrade (oldest overlap %s).", len(overdue), humanDur(now.Sub(overdueSince)))
			c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Owners overdue during upgrade", Value: fmt.Sprint(len(overdue))}, apitypes.HealthEvidenceDTO{Label: "Upgrade overlap since", Value: overdueSince.UTC().Format(time.RFC3339)})
			if genuineSince.IsZero() || overdueSince.Before(genuineSince) {
				c.Since = sincePtr(overdueSince)
			}
		}
		switch {
		case len(genuine) > 0 && len(overdue) > 0:
			c.Action = strPtr("Recover or provision a worker for owners without capacity; investigate overdue upgrades in fleet.roll and check worker pods.")
		case len(genuine) > 0:
			c.Action = strPtr("Recover or provision a worker for the affected owners, or check fleet.roll for stuck pods.")
		default:
			c.Action = strPtr("Investigate overdue upgrades in fleet.roll and check worker pods and their running runs.")
		}
		c.Command = strPtr("kubectl -n <worker-namespace> get pods")
		return c
	}
	c.Severity = sevOK
	c.Summary = "Owners waiting for a worker are within the transient window."
	if unknownAge {
		c.Severity = sevUnknown
		c.Summary = "Waiting run age is unavailable."
		return c
	}
	if len(rolling) > 0 {
		c.Summary = fmt.Sprintf("%d owner(s) are waiting while workers finish their current runs before an upgrade.", len(rolling))
	}
	return c
}

// checkFleetDisk preserves the legacy disk-pressure count, adds fresh sustained DinD
// pressure, and displays pending cleanup even when an operation has outlasted telemetry.
// There is no danger, unknown or na band.
func (s *Service) checkFleetDisk(now time.Time, workers []store.ListAllWorkersRow) apitypes.HealthCheckDTO {
	c := s.base("fleet.disk")
	var affected, pending int
	var dockerDataPressure bool
	for _, row := range workers {
		w := row.Worker
		// Keep the legacy heartbeat/streak count unchanged, including its clock semantics.
		fresh := w.LastHeartbeatAt.Valid && now.Sub(w.LastHeartbeatAt.Time) <= s.heartbeatStale()
		dind := fresh && !w.LastHeartbeatAt.Time.After(now) && w.DindPressureStreak >= 2 &&
			w.DindMeterAt.Valid && !w.DindMeterAt.Time.After(now) && now.Sub(w.DindMeterAt.Time) <= 45*time.Second
		if (fresh && w.StatsDiskPressureStreak >= diskPressureStreakWarn) || dind {
			affected++
		}
		if fresh && w.StatsDiskPressureStreak >= diskPressureStreakWarn &&
			w.Kind == "hosted" && w.DockerEnabled.Valid && w.DockerEnabled.Bool && w.DataPressure {
			dockerDataPressure = true
		}
		cleanup := dind
		if w.MaintenanceID.Valid {
			switch w.MaintenancePhase {
			case "requested", "ready", "stopping", "recycling":
				cleanup = true
			}
		}
		if cleanup {
			pending++
		}
	}
	c.Severity = sevOK
	c.Summary = "No worker is under sustained disk pressure."
	if affected > 0 {
		c.Severity = sevWarn
		c.Summary = fmt.Sprintf("%d worker(s) are under sustained disk pressure.", affected)
		c.Evidence = []apitypes.HealthEvidenceDTO{{Label: "Workers", Value: fmt.Sprintf("%d", affected)}}
		c.Action = strPtr("Free disk on the affected worker(s) or increase the worker volume size.")
	}
	if pending > 0 {
		c.Severity = sevWarn
		c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Cleanup pending", Value: fmt.Sprintf("%d worker(s)", pending)})
		c.Action = strPtr("DinD cleanup pending can be report-only or waiting safely for active work and retained unpublished work to clear. An active operation can outlast fresh telemetry. Inspect uzi admin workers; wait for safe cleanup, or increase volume capacity.")
	}
	if dockerDataPressure {
		c.Action = strPtr(*c.Action + " Automatic Docker data-PVC pressure recycling is disabled; this protection requires the fixed controller deployment. Preserve work first: use uzi run recovery to identify open holds and uzi run export <run-id> --output FILE for available archives. For retained sources with no open hold, use worker-local inspect first; see docs/run-recovery.md, Retained sources with no open hold (worker-local inspect and discard). Stop if inspect is refused, source coverage is unproven, or removal fails with not permitted. Discard only through supported hold discard (uzi run discard <run-id> --hold <hold-id> --yes) or worker-local discard after its checks; see Reviewing and resolving held work in docs/run-recovery.md. Enlarge the PVC where the StorageClass allows it. Do not delete the PVC or pod by hand to free space.")
	}
	return c
}

// checkFleetQuarantine (issue #2213) warns when any worker with a fresh heartbeat reports
// a latched residue quarantine: it found an unreadable, unattributed runner-uid process
// and claims nothing until its container restarts. The latch is the worker's own
// heartbeat self-report held in an in-process tracker (Config.ResidueQuarantine), so a
// worker without a fresh heartbeat is skipped: its last report may be stale and
// fleet.capacity already covers a silent worker. The summary and evidence are a fixed
// template plus the worker name (re-bounded through safe), the latch age and the detecting
// run id (a parsed UUID); the raw worker-reported cause is NOT rendered. There is no
// danger band: the remedy is a container restart, and fleet.capacity owns the
// no-usable-worker case.
// maxQuarantineEvidence caps the per-worker evidence rows; the summary carries the full count.
const maxQuarantineEvidence = 10

func (s *Service) checkFleetQuarantine(now time.Time, workers []store.ListAllWorkersRow) apitypes.HealthCheckDTO {
	c := s.base("fleet.quarantine")
	var latched []string
	var oldest time.Time
	if s.cfg.ResidueQuarantine != nil {
		for _, row := range workers {
			w := row.Worker
			if !w.LastHeartbeatAt.Valid || now.Sub(w.LastHeartbeatAt.Time) > s.heartbeatStale() {
				continue
			}
			q, ok := s.cfg.ResidueQuarantine(w.ID)
			if !ok {
				continue
			}
			age := now.Sub(q.LatchedAt)
			if age < 0 {
				age = 0
			}
			run := "no run"
			if q.RunID != nil {
				run = "run " + q.RunID.String()
			}
			latched = append(latched, fmt.Sprintf("%s (latched %s ago, detected by %s)", orDash(safe(w.Name)), humanDur(age), run))
			if oldest.IsZero() || q.LatchedAt.Before(oldest) {
				oldest = q.LatchedAt
			}
		}
	}
	if len(latched) == 0 {
		c.Severity = sevOK
		c.Summary = "No worker reports a residue quarantine."
		return c
	}
	c.Severity = sevWarn
	c.Summary = fmt.Sprintf("%d worker(s) are quarantined and claim nothing until restarted.", len(latched))
	for i, l := range latched {
		if i == maxQuarantineEvidence {
			break
		}
		c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Worker", Value: l})
	}
	c.Action = strPtr("Restart the quarantined worker's container to clear the latch; read the reported cause in `uzi admin workers --json` (residue_quarantine_cause) or the worker view in `uzi tui`.")
	c.Since = sincePtr(oldest)
	return c
}

// checkFleetMemoryAuthority (issue #3142) warns when the api is withholding guard-bound runs
// from a worker with a fresh heartbeat because its run-lane claims did not report memory
// authority. The record is the api's own in-process gate tracker (Config.MemoryAuthorityLost),
// so a worker without a fresh heartbeat is skipped, as in checkFleetQuarantine. Worker names
// are re-bounded through safe; nothing else worker-supplied is rendered.
func (s *Service) checkFleetMemoryAuthority(now time.Time, workers []store.ListAllWorkersRow) apitypes.HealthCheckDTO {
	c := s.base("fleet.memory_authority")
	var gated []string
	var oldest time.Time
	if s.cfg.MemoryAuthorityLost != nil {
		for _, row := range workers {
			w := row.Worker
			if !w.LastHeartbeatAt.Valid || now.Sub(w.LastHeartbeatAt.Time) > s.heartbeatStale() {
				continue
			}
			since, ok := s.cfg.MemoryAuthorityLost(w.ID)
			if !ok {
				continue
			}
			age := now.Sub(since)
			if age < 0 {
				age = 0
			}
			gated = append(gated, fmt.Sprintf("%s (gated %s ago)", orDash(safe(w.Name)), humanDur(age)))
			if oldest.IsZero() || since.Before(oldest) {
				oldest = since
			}
		}
	}
	if len(gated) == 0 {
		c.Severity = sevOK
		c.Summary = "No worker has lost memory authority."
		return c
	}
	c.Severity = sevWarn
	c.Summary = fmt.Sprintf("%d worker(s) have lost memory authority; guard-bound runs are withheld from them.", len(gated))
	for i, g := range gated {
		if i == maxQuarantineEvidence {
			break
		}
		c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Worker", Value: g})
	}
	c.Action = strPtr("Restart the worker's container: memory authority returns only with a fresh registration. Until then the api withholds guard-bound runs (every run-lane kind except judge, job, cross-check, review and isolated-fetch runs) from it; read memory_authority_lost_at in `uzi admin workers --json`.")
	c.Since = sincePtr(oldest)
	return c
}

// checkFleetHibernationWake (PRD #4205 M6) warns when a hosted worker's wake failed (wake_error is
// set) or has been waking longer than workersvc.WorkerWakeTimeout since wake_requested_at. It reads
// the worker list Evaluate already holds, so it adds no query. `na` when no hosted workers are
// configured. The summary is fixed text; evidence is the full count plus at most
// maxQuarantineEvidence sanitized worker names.
func (s *Service) checkFleetHibernationWake(now time.Time, workers []store.ListAllWorkersRow) apitypes.HealthCheckDTO {
	c := s.base("fleet.hibernation_wake")
	if !s.hostedConfigured(workers) {
		c.Severity = sevNA
		c.Summary = "No hosted workers are configured on this deployment."
		return c
	}
	var names []string
	var oldest time.Time
	for _, row := range workers {
		w := row.Worker
		if w.Kind != "hosted" {
			continue
		}
		failed := w.WakeError.Valid && w.WakeError.String != ""
		slow := w.HibernationState == "waking" && w.WakeRequestedAt.Valid &&
			now.Sub(w.WakeRequestedAt.Time) > workersvc.WorkerWakeTimeout
		if !failed && !slow {
			continue
		}
		names = append(names, orDash(safe(w.Name)))
		if w.WakeRequestedAt.Valid && (oldest.IsZero() || w.WakeRequestedAt.Time.Before(oldest)) {
			oldest = w.WakeRequestedAt.Time
		}
	}
	if len(names) == 0 {
		c.Severity = sevOK
		c.Summary = "No hosted worker has a failed or overdue wake."
		return c
	}
	c.Severity = sevWarn
	c.Summary = "Some hosted workers failed to wake from hibernation or are overdue."
	c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Workers", Value: fmt.Sprintf("%d", len(names))})
	for i, n := range names {
		if i == maxQuarantineEvidence {
			break
		}
		c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Worker", Value: n})
	}
	c.Action = strPtr("Runs queued for a hibernated worker are not starting. Check the worker's pod and the controller logs; `uzi admin workers --json` shows wake_error.")
	if !oldest.IsZero() {
		c.Since = sincePtr(oldest)
	}
	return c
}

// checkFleetHibernationCleanup (PRD #4206) is danger when a hosted worker's hibernation cache
// prune settlement is unknown (cleanup_phase "unknown"): the claim fence stays until that
// attempt's own evidence settles it, and there is no acknowledge route. It reads the worker
// list Evaluate already holds. `na` when no hosted workers are configured. The summary is fixed
// text; evidence is the count plus at most maxQuarantineEvidence sanitized worker names. Since
// is the oldest cleanup_unknown_at.
func (s *Service) checkFleetHibernationCleanup(workers []store.ListAllWorkersRow) apitypes.HealthCheckDTO {
	c := s.base("fleet.hibernation_cleanup")
	if !s.hostedConfigured(workers) {
		c.Severity = sevNA
		c.Summary = "No hosted workers are configured on this deployment."
		return c
	}
	var names []string
	var oldest time.Time
	for _, row := range workers {
		w := row.Worker
		if w.CleanupPhase != workersvc.CleanupPhaseUnknown {
			continue
		}
		names = append(names, orDash(safe(w.Name)))
		if w.CleanupUnknownAt.Valid && (oldest.IsZero() || w.CleanupUnknownAt.Time.Before(oldest)) {
			oldest = w.CleanupUnknownAt.Time
		}
	}
	if len(names) == 0 {
		c.Severity = sevOK
		c.Summary = "No hosted worker has an unsettled hibernation cache cleanup."
		return c
	}
	c.Severity = sevDanger
	c.Summary = "Some hosted workers have a hibernation cache cleanup whose outcome is unknown; their claim fence stays in place."
	c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Workers", Value: fmt.Sprintf("%d", len(names))})
	for i, n := range names {
		if i == maxQuarantineEvidence {
			break
		}
		c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Worker", Value: n})
	}
	c.Action = strPtr("The claim fence stays until the worker's prune settlement is confirmed by its own evidence: a late result from the same worker process, or the controller observing that attempt's pod terminated. There is no acknowledge route. Deleting the stuck pod only helps if the controller observes it terminated before it disappears.")
	if !oldest.IsZero() {
		c.Since = sincePtr(oldest)
	}
	return c
}

// retirementConditionalSentence is the fixed evidence value of a worker whose volumes M1 cannot
// show to be blocked. It is deliberately not "would retire": the two facts it names are not
// evidence M1 has. It is a constant, so it is not run through safe and its length is not bounded
// by maxEvidenceBytes.
const retirementConditionalSentence = "would retire only after M2 verifies: actual PV reclaim policy; no intervening pod between observations (sampled only in M1)"

// checkFleetHibernationRetirement (PRD #4208 M1) is the dry run of volume retirement: it lists
// hibernated workers whose volumes would be kept, and says which source keeps them. Nothing is
// deleted. `na` when no worker is hibernated or waking (or no evaluator is wired), `warn` when an
// evaluated worker past the retirement period is blocked or more workers exist than one
// evaluation covers, else `ok`. An evaluator error degrades to `unknown`. Evidence is at most
// maxQuarantineEvidence rows, blocked workers first; every worker-written fragment goes through safe.
func (s *Service) checkFleetHibernationRetirement(ctx context.Context) apitypes.HealthCheckDTO {
	c := s.base("fleet.hibernation_retirement")
	const dryRun = "Dry run: no volumes are deleted."
	if s.cfg.HibernationRetirement == nil {
		c.Severity = sevNA
		c.Summary = dryRun + " No hibernated worker is waiting for volume retirement."
		return c
	}
	rep, err := s.cfg.HibernationRetirement(ctx)
	// A service built without a transaction beginner cannot hibernate a worker at all, so there is
	// nothing to retire: not applicable, not an unreadable signal.
	if errors.Is(err, workersvc.ErrHibernationUnavailable) {
		rep, err = workersvc.RetirementReport{}, nil
	}
	if err != nil {
		return degradeUnknown(c, "fleet.hibernation_retirement", err)
	}
	if rep.Total == 0 {
		c.Severity = sevNA
		c.Summary = dryRun + " No hibernated worker is waiting for volume retirement."
		return c
	}
	blocked, conditional := 0, 0
	for _, v := range rep.Verdicts {
		switch v.Outcome {
		case workersvc.RetirementBlocked:
			blocked++
		case workersvc.RetirementConditionalRetire:
			conditional++
		}
	}
	capped := rep.Total > int64(workersvc.RetirementEvaluationLimit)
	c.Severity = sevOK
	if blocked > 0 || capped {
		c.Severity = sevWarn
	}
	c.Summary = fmt.Sprintf("%s %d of %d evaluated worker(s) are blocked past the retirement period; %d would retire only after M2 verifies the PV reclaim policy and pod exclusion.",
		dryRun, blocked, rep.Evaluated, conditional)
	if capped {
		c.Summary += fmt.Sprintf(" This check evaluated %d of %d (oldest first).", rep.Evaluated, rep.Total)
	}
	ordered := slices.Clone(rep.Verdicts)
	slices.SortStableFunc(ordered, func(a, b workersvc.RetirementVerdict) int {
		return retirementRank(a) - retirementRank(b)
	})
	for i, v := range ordered {
		if i == maxQuarantineEvidence {
			break
		}
		c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: safe(shortWorkerID(v.WorkerID)), Value: retirementEvidenceValue(v)})
	}
	if c.Severity == sevWarn {
		c.Action = strPtr("Nothing is deleted in this release. A blocked worker keeps its volumes until the named source is resolved (for example a failed run's tracking ref with no capture, or Docker state on the data volume); `uzi admin workers --json` shows the worker.")
	}
	return c
}

func retirementRank(v workersvc.RetirementVerdict) int {
	if v.Outcome == workersvc.RetirementBlocked {
		return 0
	}
	return 1
}

func shortWorkerID(id uuid.UUID) string { return id.String()[:8] }

// retirementEvidenceValue renders one verdict. Worker-written fragments (blocker codes and sources)
// are re-bounded through safe.
func retirementEvidenceValue(v workersvc.RetirementVerdict) string {
	blocker := ""
	if b, ok := v.FirstBlocker(); ok {
		blocker = fmt.Sprintf("blocked by %s (%s)", safe(b.Code), safe(b.Source))
	}
	switch v.Outcome {
	case workersvc.RetirementConditionalRetire:
		return retirementConditionalSentence + classPolicyText(v)
	case workersvc.RetirementBlocked:
		return blocker + unverifiedClassPolicyText(v)
	case workersvc.RetirementCancelled:
		return "cancelled: wake requested"
	case workersvc.RetirementNotYetEligible:
		out := "not yet eligible: " + retirementRemaining(v.Remaining) + " left"
		if blocker != "" {
			out += "; " + blocker
		}
		return out + unverifiedClassPolicyText(v)
	}
	return safe(v.Outcome)
}

// classPolicyText is the class reclaim policy proxy: one policy when every claim agrees, else
// role=policy pairs. Retain and unknown are flagged.
func classPolicyText(v workersvc.RetirementVerdict) string {
	if len(v.ClassPolicies) == 0 {
		return ""
	}
	same := true
	for _, p := range v.ClassPolicies {
		same = same && p.Policy == v.ClassPolicies[0].Policy
	}
	var text string
	if same {
		text = safe(v.ClassPolicies[0].Policy)
	} else {
		parts := make([]string, 0, len(v.ClassPolicies))
		for _, p := range v.ClassPolicies {
			parts = append(parts, safe(p.Role)+"="+safe(p.Policy))
		}
		text = strings.Join(parts, ", ")
	}
	if v.Retain || v.Unknown {
		text += " (flagged)"
	}
	return "; class policy " + text
}

// unverifiedClassPolicyText is the class policy proxy for a row that is not conditional_retire,
// worded so the reader does not take the class policy for the actual PV's reclaim policy.
func unverifiedClassPolicyText(v workersvc.RetirementVerdict) string {
	if text := classPolicyText(v); text != "" {
		return text + ", actual PV unverified"
	}
	return ""
}

func retirementRemaining(d time.Duration) string {
	if d >= 24*time.Hour {
		days := int(d / (24 * time.Hour))
		if h := int((d % (24 * time.Hour)) / time.Hour); h > 0 {
			return fmt.Sprintf("%dd%dh", days, h)
		}
		return fmt.Sprintf("%dd", days)
	}
	return humanDur(d)
}

// checkFleetRunDisk (PRD #1809 M6, D8) warns before one run fills a worker's data volume: any
// worker with a fresh heartbeat whose largest reported run HOME is at least runDiskWarnFraction of
// its data volume's total bytes, or whose data volume has less than runDiskInodeFreeWarn of its
// inodes free. Both inputs are the worker's own display-only self-report (the run_disk list and
// the stats_disk_data_* columns); a worker that reports neither is skipped, never counted. A
// failed size read degrades the check to `unknown`. There is no danger band: fleet.disk and the
// worker's own disk handling (the D6 park) own the full-volume case. The size rows' freshness is
// ListLargestRunDiskForWorkers' 25-minute sampled_at window (queries/run_disk.sql, which names its
// coupling to the agent's sample interval and deadline); this check holds no window of its own.
func (s *Service) checkFleetRunDisk(ctx context.Context, now time.Time, workers []store.ListAllWorkersRow) apitypes.HealthCheckDTO {
	c := s.base("fleet.rundisk")
	fresh := make([]store.ListAllWorkersRow, 0, len(workers))
	ids := make([]uuid.UUID, 0, len(workers))
	for _, w := range workers {
		if w.Worker.LastHeartbeatAt.Valid && now.Sub(w.Worker.LastHeartbeatAt.Time) <= s.heartbeatStale() {
			fresh = append(fresh, w)
			ids = append(ids, w.Worker.ID)
		}
	}
	largest := map[uuid.UUID]int64{}
	if len(ids) > 0 {
		rows, err := s.cfg.Store.ListLargestRunDiskForWorkers(ctx, store.ListLargestRunDiskForWorkersParams{WorkerIds: ids, PerWorker: 1})
		if err != nil {
			return degradeUnknown(c, "fleet.rundisk", err)
		}
		for _, r := range rows {
			largest[r.WorkerID] = r.HomeBytes
		}
	}
	var bigRun, lowInodes int
	for _, w := range fresh {
		total := w.Worker.StatsDiskDataTotalBytes
		if home, ok := largest[w.Worker.ID]; ok && total.Valid && total.Int64 > 0 &&
			float64(home) >= runDiskWarnFraction*float64(total.Int64) {
			bigRun++
		}
		used, all := w.Worker.StatsDiskDataInodes, w.Worker.StatsDiskDataTotalInodes
		if used.Valid && all.Valid && all.Int64 > 0 && used.Int64 <= all.Int64 &&
			float64(all.Int64-used.Int64) < runDiskInodeFreeWarn*float64(all.Int64) {
			lowInodes++
		}
	}
	if bigRun == 0 && lowInodes == 0 {
		c.Severity = sevOK
		c.Summary = "No run is close to filling its worker's data volume."
		return c
	}
	c.Severity = sevWarn
	switch {
	case bigRun > 0 && lowInodes > 0:
		c.Summary = fmt.Sprintf("%d worker(s) hold a run using %d%% or more of the data volume, and %d worker(s) are low on data-volume inodes.", bigRun, runDiskWarnPercent(), lowInodes)
	case bigRun > 0:
		c.Summary = fmt.Sprintf("%d worker(s) hold a run using %d%% or more of the data volume.", bigRun, runDiskWarnPercent())
	default:
		c.Summary = fmt.Sprintf("%d worker(s) are low on data-volume inodes.", lowInodes)
	}
	if bigRun > 0 {
		c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Workers with a large run", Value: fmt.Sprintf("%d", bigRun)})
	}
	if lowInodes > 0 {
		c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Workers low on inodes", Value: fmt.Sprintf("%d", lowInodes)})
	}
	c.Action = strPtr("Check the largest run on each affected worker (uzi admin workers, LARGEST RUN column) and cancel, finish or move it before the volume fills.")
	return c
}

// runDiskWarnPercent renders runDiskWarnFraction as a whole percentage for a summary.
func runDiskWarnPercent() int {
	f := runDiskWarnFraction * 100
	return int(math.Round(f))
}

// -------------------------------------------------------------------------
// queue group
// -------------------------------------------------------------------------

// checkQueueWaiting evaluates every genuine waiting row; confirmed drains belong to capacity.
func (s *Service) checkQueueWaiting(ctx context.Context, now time.Time, health healthDetectorState, shared ...*waitConfirmations) apitypes.HealthCheckDTO {
	c := s.base("queue.waiting")
	switch health {
	case healthDetectorDisabled:
		return unknownHealthDisabled(c)
	case healthDetectorUnknown:
		return unknownHealthReadFailed(c)
	}
	rows, err := s.cfg.Store.ListWaitingWorkerRuns(ctx)
	if err != nil {
		return degradeUnknown(c, "queue.waiting", err)
	}
	confirm := &waitConfirmations{}
	if len(shared) > 0 {
		confirm = shared[0]
	} else {
		defer confirm.close()
	}
	var oldest time.Time
	unknownAge := false
	genuine := 0
	evidence := waitEvidence{rows: c.Evidence}
	for _, r := range rows {
		if confirmed, _ := confirm.confirm(s, ctx, now, r.RunID, r.HealthReason, r.HealthSince); confirmed {
			continue
		}
		genuine++
		evidence.append(r.RunID, r.UserID, r.HealthReason, r.HealthSince, now)
		if !validWaitTime(r.HealthSince, now) {
			unknownAge = true
			continue
		}
		if oldest.IsZero() || r.HealthSince.Time.Before(oldest) {
			oldest = r.HealthSince.Time
		}
	}
	s.presentQueue(ctx, &evidence)
	c.Evidence = evidence.finish()
	c.Severity = sevOK
	c.Summary = "No run has been waiting for a worker longer than 10 minutes."
	if genuine == 0 {
		c.Summary = "No run is waiting for a worker."
		if len(rows) > 0 {
			c.Summary = "Runs are waiting while workers finish their current runs before an upgrade."
		}
	}
	if !oldest.IsZero() && now.Sub(oldest) >= queueWaitingWarn {
		c.Severity = sevWarn
		if now.Sub(oldest) >= queueWaitingDanger {
			c.Severity = sevDanger
		}
		c.Summary = fmt.Sprintf("A run has been waiting for a worker for %s.", humanDur(now.Sub(oldest)))
		c.Since = sincePtr(oldest)
		c.Action = strPtr("Open the waiting run for details, then check Worker capacity and Worker image roll for availability or upgrade problems.")
	}
	if unknownAge && c.Severity != sevDanger {
		c.Severity = sevUnknown
		c.Summary = "Waiting run age is unavailable."
		c.Since = nil
	}
	return c
}

// checkQueueUndispatched is danger when a task run has been queued with no dispatch for
// longer than queueUndispatchedDanger (the #1367 failure class). No warn / unknown / na.
func (s *Service) checkQueueUndispatched(ctx context.Context, now time.Time) apitypes.HealthCheckDTO {
	c := s.base("queue.undispatched")
	ts, err := s.cfg.Store.OldestUndispatchedTaskRun(ctx)
	if err != nil {
		return degradeUnknown(c, "queue.undispatched", err)
	}
	if !ts.Valid || now.Sub(ts.Time) < queueUndispatchedDanger {
		c.Severity = sevOK
		c.Summary = "No task run is stuck undispatched."
		return c
	}
	c.Severity = sevDanger
	c.Summary = fmt.Sprintf("A task run has been queued undispatched for %s.", humanDur(now.Sub(ts.Time)))
	c.Since = sincePtr(ts.Time)
	c.Action = strPtr("A queued task run was never dispatched (issue #1367); re-dispatch it or check the CLI push.")
	return c
}

// -------------------------------------------------------------------------
// control group
// -------------------------------------------------------------------------

// checkDB warns on a slow ping or on connection acquisition delay (windowed empty-acquire wait
// time, see poolWaitVerdict; occupancy alone never warns). The wait counts both queueing for a
// full pool and opening new connections, so the warning does not by itself show saturation
// and its action never recommends a larger pool outright (#4946). It is danger on
// a failed ping or a migration-version mismatch. It reads the injected probe (the live pool
// in production, a fake in unit tests). A nil probe (no pool wired) is `unknown`.
func (s *Service) checkDB(ctx context.Context, now time.Time) apitypes.HealthCheckDTO {
	c := s.base("db")
	// Evaluated before the nil-probe return so a recorded 53100 is never hidden behind
	// "probe not configured". It is a fixed server-authored string; no DB error text.
	if active, last, start := s.cfg.DiskFull.Snapshot(now); active {
		c.Severity = sevDanger
		c.Summary = emergencyDiskFullLine
		c.Evidence = []apitypes.HealthEvidenceDTO{{Label: "Last seen", Value: last.UTC().Format(time.RFC3339)}}
		c.Since = sincePtr(start)
		c.Action = strPtr("The database volume is full. Free space or grow the volume; see the admin health docs for the recommended infrastructure free-space alert.")
		return c
	}
	if s.probeDB == nil {
		c.Severity = sevUnknown
		c.Summary = "The database probe is not configured."
		return c
	}
	st := s.probeDB(ctx)
	pw := s.poolWaitVerdict(now, st)
	switch {
	case st.pingErr != nil:
		c.Severity = sevDanger
		c.Summary = "Database ping failed."
		c.Action = strPtr("The database is unreachable; check the Postgres pod and connection.")
		return c
	case st.schemaErr != nil:
		c.Severity = sevDanger
		c.Summary = "Could not read the applied migration version."
		c.Action = strPtr("Check that migrations have been applied to this database.")
		return c
	case !st.schemaAtHead:
		c.Severity = sevDanger
		c.Summary = fmt.Sprintf("Applied migration version %d differs from the embedded head %d.", st.schemaApplied, st.schemaHead)
		c.Evidence = []apitypes.HealthEvidenceDTO{
			{Label: "Applied", Value: fmt.Sprintf("%d", st.schemaApplied)},
			{Label: "Head", Value: fmt.Sprintf("%d", st.schemaHead)},
		}
		c.Action = strPtr("Run the pending migrations, or roll back to the release whose embedded head matches.")
		return c
	}
	if st.pingDur > dbPingWarn {
		c.Severity = sevWarn
		c.Summary = fmt.Sprintf("Database ping is slow (%dms).", st.pingDur.Milliseconds())
		c.Action = strPtr("The database is slow to respond; check its load and the network path.")
		return c
	}
	c.Evidence = []apitypes.HealthEvidenceDTO{{Label: "In use", Value: fmt.Sprintf("%d of %d", st.acquiredConns, st.maxConns)}}
	if pw.hasWindow {
		c.Evidence = append(c.Evidence,
			apitypes.HealthEvidenceDTO{Label: "Waits", Value: fmt.Sprintf("%d", pw.waits)},
			apitypes.HealthEvidenceDTO{Label: "Wait time", Value: fmt.Sprintf("%dms", pw.waitTime.Milliseconds())},
			apitypes.HealthEvidenceDTO{Label: "Cancelled acquires", Value: fmt.Sprintf("%d", pw.cancels)},
			apitypes.HealthEvidenceDTO{Label: "New connection attempts", Value: fmt.Sprintf("%d", pw.newConns)},
			apitypes.HealthEvidenceDTO{Label: "Interval", Value: fmt.Sprintf("%ds", int64(pw.elapsed.Seconds()))},
		)
	} else {
		c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Wait window", Value: "collecting (first window not complete)"})
	}
	if pw.warn {
		c.Severity = sevWarn
		c.Summary = fmt.Sprintf("Database connection acquisition was delayed (%d waits, %dms total over the last %ds).",
			pw.waits, pw.waitTime.Milliseconds(), int64(pw.elapsed.Seconds()))
		c.Action = strPtr(dbAcquisitionDelayAction)
		return c
	}
	c.Severity = sevOK
	c.Summary = fmt.Sprintf("Database reachable (%dms); schema at head.", st.pingDur.Milliseconds())
	return c
}

// dbAcquisitionDelayAction is the db warn action. It is the same whether or not the pool was at
// its cap when sampled: one end-of-window sample cannot show saturation.
const dbAcquisitionDelayAction = "Connection acquisition was delayed. The wait counts both queueing for a full pool and opening new connections, so on its own it does not show the pool is too small. Many new connection attempts (attempts include failures and background maintenance) warrant investigating connection setup latency or churn. Consider a larger DB_MAX_CONNS only when saturation is shown independently, such as repeated observations of a full pool coinciding with acquisition queueing, budgeting replicas × DB_MAX_CONNS against Postgres max_connections."

// poolWait is the db check's connection-acquisition delay verdict for one completed window.
// newConns is the window's new connection attempts (pgxpool NewConnsCount delta), which
// include failed attempts and background pool maintenance; it is evidence only.
type poolWait struct {
	hasWindow bool
	waits     int64
	cancels   int64
	newConns  int64
	waitTime  time.Duration
	elapsed   time.Duration
	warn      bool
}

// poolWaitVerdict turns the pool's cumulative empty-acquire counters into a windowed
// verdict. The first call records a baseline and reports no window. Calls inside
// dbPoolWaitWindow of the baseline return the cached verdict without consuming any delta.
// Once the window has elapsed it computes the deltas against the baseline over the actual
// elapsed interval, caches the verdict and resets the baseline. It is lazy (no timer) and
// uses the caller's now. Cancelled acquires and new connection attempts are reported but never
// warn on their own.
func (s *Service) poolWaitVerdict(now time.Time, st dbStat) poolWait {
	s.poolWaitMu.Lock()
	defer s.poolWaitMu.Unlock()
	reset := func() {
		s.poolWaitBaselineAt = now
		s.poolWaitBaseCount = st.emptyAcquireCount
		s.poolWaitBaseWait = st.emptyAcquireWait
		s.poolWaitBaseCancels = st.canceledAcquireCount
		s.poolWaitBaseNewConns = st.newConnsCount
	}
	if !s.poolWaitInitialized {
		s.poolWaitInitialized = true
		reset()
		s.poolWaitCached = poolWait{}
		return s.poolWaitCached
	}
	elapsed := now.Sub(s.poolWaitBaselineAt)
	if elapsed < dbPoolWaitWindow {
		return s.poolWaitCached
	}
	pw := poolWait{
		hasWindow: true,
		waits:     max(st.emptyAcquireCount-s.poolWaitBaseCount, 0),
		cancels:   max(st.canceledAcquireCount-s.poolWaitBaseCancels, 0),
		newConns:  max(st.newConnsCount-s.poolWaitBaseNewConns, 0),
		waitTime:  max(st.emptyAcquireWait-s.poolWaitBaseWait, 0),
		elapsed:   elapsed,
	}
	wd := int64(pw.waitTime)
	pw.warn = wd > math.MaxInt64/dbPoolWaitRatio || wd*dbPoolWaitRatio >= int64(elapsed)
	s.poolWaitCached = pw
	reset()
	return pw
}

// livePoolProbe is the production db probe: a real ping (timed with wall-clock time, not
// the injected clock), the pool stat, and the goose applied-vs-embedded-head comparison.
func (s *Service) livePoolProbe(ctx context.Context) dbStat {
	var st dbStat
	start := time.Now()
	st.pingErr = s.cfg.Pool.Ping(ctx)
	st.pingDur = time.Since(start)
	stat := s.cfg.Pool.Stat()
	st.acquiredConns = stat.AcquiredConns()
	st.maxConns = stat.MaxConns()
	// The counters are cumulative, so this probe's own acquires (the ping above, the schema
	// read below) count in a window like any other request.
	st.emptyAcquireCount = stat.EmptyAcquireCount()
	st.emptyAcquireWait = stat.EmptyAcquireWaitTime()
	st.canceledAcquireCount = stat.CanceledAcquireCount()
	// NewConnsCount is incremented before dialing, so it counts attempts, including failed
	// ones and background pool maintenance, not only connections that opened.
	st.newConnsCount = stat.NewConnsCount()
	st.schemaApplied, st.schemaHead, st.schemaAtHead, st.schemaErr = store.SchemaVersionStatus(ctx, s.cfg.Pool)
	return st
}

// checkControllerReport classifies the fleet-INDEPENDENT "is the controller still
// reporting" signal — the singleton row ControllerStatus advances on EVERY report,
// including a zero-worker one (so it is the only liveness trace when there are no hosted
// worker rows to stamp). There is no warn band. `na` when hosted workers are not configured
// (the same predicate as fleet.roll). `danger` when there has been no report for
// controllerReportDanger (5 min). `unknown` from 3 missed intervals up to 5 min, and for the
// boot grace: the first controllerReportDanger after api boot with no report received SINCE
// boot — whether the singleton row is absent (first-ever boot) or a stale pre-boot row
// persists across a restart. `ok` otherwise. Once a report arrives after boot the age-based
// bands apply exactly, and a stale-report restart past the boot grace correctly becomes danger.
func (s *Service) checkControllerReport(ctx context.Context, now time.Time, hostedConfigured bool) apitypes.HealthCheckDTO {
	c := s.base("controller.report")
	if !hostedConfigured {
		c.Severity = sevNA
		c.Summary = "No hosted workers are configured, so the controller does not report."
		return c
	}

	observed, err := s.cfg.Store.GetControllerReport(ctx)
	switch {
	case errors.Is(err, pgx.ErrNoRows) || (err == nil && !observed.Valid):
		// The controller has never reported. Inside the boot grace it is unknown (the api
		// just started and the first report has not arrived yet); past the grace it is a
		// danger (the controller has been silent since boot).
		sinceBoot := now.Sub(s.cfg.BootTime)
		if sinceBoot < controllerReportDanger {
			c.Severity = sevUnknown
			c.Summary = "The controller has not reported yet (within the startup grace)."
			return c
		}
		c.Severity = sevDanger
		c.Summary = "The controller has never reported since api start."
		c.Action = strPtr("Check that the worker controller is running and can reach the api.")
		c.Command = strPtr("kubectl -n <worker-namespace> get pods -l app.kubernetes.io/component=controller")
		c.Since = sincePtr(s.cfg.BootTime)
		return c
	case err != nil:
		return degradeUnknown(c, "controller.report", err)
	}

	// Boot grace on RESTART: the singleton persists across api restarts, so immediately
	// after a restart whose downtime exceeded the danger window we read a stale-but-valid
	// row with no report received SINCE this process booted (the boot-pass evaluation runs
	// before the api is even listening for reports). That is the same first-report latency
	// the no-row grace above covers, not a silent controller — within the boot grace degrade
	// to unknown rather than opening a spurious danger episode. Once a report arrives after
	// boot (observed.Time is not before BootTime) the age bands below apply unchanged, and a
	// stale-report restart PAST the grace still becomes danger.
	if observed.Time.Before(s.cfg.BootTime) && now.Sub(s.cfg.BootTime) < controllerReportDanger {
		c.Severity = sevUnknown
		c.Summary = "The controller has not reported since api start (within the startup grace)."
		return c
	}

	age := now.Sub(observed.Time)
	switch {
	case age >= controllerReportDanger:
		c.Severity = sevDanger
		c.Summary = fmt.Sprintf("The controller has not reported for %s.", humanDur(age))
		c.Since = sincePtr(observed.Time)
		c.Action = strPtr("Check that the worker controller is running and can reach the api.")
		c.Command = strPtr("kubectl -n <worker-namespace> get pods -l app.kubernetes.io/component=controller")
		return c
	case age >= loopBeatWarnIntervals*controllerReportInterval:
		// From 3 missed intervals up to the danger window: the controller may just be slow
		// this tick, so this is unknown, never a warn or a green.
		c.Severity = sevUnknown
		c.Summary = fmt.Sprintf("The controller's last report is %s old (a few intervals late).", humanDur(age))
		c.Since = sincePtr(observed.Time)
		return c
	default:
		c.Severity = sevOK
		c.Summary = "The controller is reporting."
		return c
	}
}

// checkLoops classifies each REGISTERED background loop against its own tick interval
// (D8). Per loop: danger past loopBeatDangerIntervals of its intervals, warn past
// loopBeatWarnIntervals; unknown for a loop that has not beaten since registration and is
// still within loopBeatWarnIntervals intervals (it has not had a chance yet). A loop that
// was never registered (the conditional scheduler when not started, D15) is absent from
// the snapshot and left out entirely. The loops severity is the worst across registered
// loops. An empty/nil registry (a struct-literal test handler that wired no loops) has no
// loops to report, so the check is `na` — it cannot apply on this deployment — rather than
// inventing a warn.
func (s *Service) checkLoops(now time.Time) apitypes.HealthCheckDTO {
	c := s.base("loops")
	var snapshot []LoopBeat
	if s.cfg.Registry != nil {
		snapshot = s.cfg.Registry.Snapshot()
	}
	if len(snapshot) == 0 {
		c.Severity = sevNA
		c.Summary = "No background loops are registered on this deployment."
		return c
	}

	worst := sevOK
	var worstName string
	var worstAge time.Duration
	var worstSince time.Time
	haveWorstSince := false
	rank := map[string]int{sevOK: 0, sevUnknown: 1, sevWarn: 2, sevDanger: 3}
	stalled := 0
	for _, lb := range snapshot {
		beaten := !lb.LastBeat.IsZero()
		ref := lb.RegisteredAt
		if beaten {
			ref = lb.LastBeat
		}
		age := now.Sub(ref)
		var sev string
		switch {
		case age >= time.Duration(loopBeatDangerIntervals)*lb.Interval:
			sev = sevDanger
		case age >= time.Duration(loopBeatWarnIntervals)*lb.Interval:
			sev = sevWarn
		case !beaten:
			sev = sevUnknown
		default:
			sev = sevOK
		}
		if sev != sevOK {
			stalled++
		}
		if rank[sev] > rank[worst] {
			worst = sev
			worstName = lb.Name
			worstAge = age
			worstSince = ref
			haveWorstSince = beaten
		}
	}

	if worst == sevOK {
		c.Severity = sevOK
		c.Summary = fmt.Sprintf("All %d background loops are ticking.", len(snapshot))
		return c
	}
	c.Severity = worst
	switch worst {
	case sevUnknown:
		c.Summary = fmt.Sprintf("The %s loop has not ticked yet since api start.", safe(worstName))
	default:
		c.Summary = fmt.Sprintf("The %s loop last ticked %s ago.", safe(worstName), humanDur(worstAge))
	}
	c.Evidence = []apitypes.HealthEvidenceDTO{{Label: "Loops needing attention", Value: fmt.Sprintf("%d of %d", stalled, len(snapshot))}}
	if worst == sevWarn || worst == sevDanger {
		c.Action = strPtr("A background loop has stopped ticking; check the api logs and restart it if needed.")
	}
	if haveWorstSince {
		c.Since = sincePtr(worstSince)
	}
	return c
}

// -------------------------------------------------------------------------
// integrations group
// -------------------------------------------------------------------------

// checkForgeCIWatch warns when ANY repo has more ELIGIBLE run branches than
// CIWatchMaxRefs, so some run branches go unwatched (the watcher LIMITs to the cap). The
// comparison is PER REPO — each returned row is one repo with >= 1 eligible branch — never
// a fleet-wide sum. `na` when CIWatchMaxRefs is 0 (the CI watch is disabled). No danger
// band.
func (s *Service) checkForgeCIWatch(ctx context.Context, now time.Time) apitypes.HealthCheckDTO {
	c := s.base("forge.ciwatch")
	if s.cfg.CIWatchMaxRefs == 0 {
		c.Severity = sevNA
		c.Summary = "The CI watch is disabled (CI_WATCH_MAX_REFS is 0)."
		return c
	}
	rows, err := s.cfg.Store.CountEligibleCIWatchRefsPerRepo(ctx, pgconv.Time(now.Add(-s.cfg.CIWatchRunWindow)))
	if err != nil {
		return degradeUnknown(c, "forge.ciwatch", err)
	}
	cap64 := int64(s.cfg.CIWatchMaxRefs)
	var over int
	var worstRow store.CountEligibleCIWatchRefsPerRepoRow
	haveWorst := false
	for _, r := range rows {
		if r.EligibleRefs > cap64 {
			over++
			if !haveWorst || r.EligibleRefs > worstRow.EligibleRefs {
				worstRow = r
				haveWorst = true
			}
		}
	}
	if over == 0 {
		c.Severity = sevOK
		c.Summary = "Every repo's run branches fit within the CI watch cap."
		return c
	}
	c.Severity = sevWarn
	c.Summary = fmt.Sprintf("%d repo(s) have more run branches than the CI watch cap of %d, so some go unwatched.", over, s.cfg.CIWatchMaxRefs)
	c.Evidence = []apitypes.HealthEvidenceDTO{
		{Label: "Repos over the cap", Value: fmt.Sprintf("%d", over)},
		{Label: "Busiest repo", Value: orDash(safe(worstRow.RepoPath))},
		{Label: "Eligible branches", Value: fmt.Sprintf("%d of %d watched", worstRow.EligibleRefs, s.cfg.CIWatchMaxRefs)},
	}
	c.Action = strPtr("Raise CI_WATCH_MAX_REFS, or close finished run branches, so every run branch is watched.")
	return c
}

// checkSlackSocket is `na` when Slack is not configured (StateDisabled), ok when connected,
// and warn when configured but disconnected for at least slackDisconnectedWarn. The manager
// exposes only the current state, so the "first saw non-connected" timestamp is tracked in
// process memory here (mutex-guarded), set on the first non-connected evaluation and reset
// on connect. Below the threshold it is ok (a reconnect blip is not worth alarming).
func (s *Service) checkSlackSocket(now time.Time) apitypes.HealthCheckDTO {
	c := s.base("slack.socket")
	state := slacksvc.StateDisabled
	if s.cfg.SlackState != nil {
		state = s.cfg.SlackState()
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	switch state {
	case slacksvc.StateDisabled:
		s.slackNonConnectedSince = nil
		c.Severity = sevNA
		c.Summary = "Slack is not configured."
		return c
	case slacksvc.StateConnected:
		s.slackNonConnectedSince = nil
		c.Severity = sevOK
		c.Summary = "Slack socket is connected."
		return c
	}

	if s.slackNonConnectedSince == nil {
		t := now
		s.slackNonConnectedSince = &t
	}
	disconnectedFor := now.Sub(*s.slackNonConnectedSince)
	if disconnectedFor >= slackDisconnectedWarn {
		c.Severity = sevWarn
		c.Summary = fmt.Sprintf("Slack socket has been disconnected for %s (state: %s).", humanDur(disconnectedFor), state)
		c.Since = sincePtr(*s.slackNonConnectedSince)
		c.Action = strPtr("Check the Slack app tokens and the socket connection.")
		return c
	}
	c.Severity = sevOK
	c.Summary = fmt.Sprintf("Slack socket is reconnecting (state: %s).", state)
	return c
}

// -------------------------------------------------------------------------
// housekeeping group
// -------------------------------------------------------------------------

// checkSchedulesPaused warns when at least one user has a pause-all in force AND owns at
// least one enabled schedule — the set whose labelled issues look queued forever.
func (s *Service) checkSchedulesPaused(ctx context.Context, now time.Time) apitypes.HealthCheckDTO {
	c := s.base("schedules.paused")
	n, err := s.cfg.Store.CountUsersPausedWithEnabledSchedules(ctx, pgconv.Time(now))
	if err != nil {
		return degradeUnknown(c, "schedules.paused", err)
	}
	if n == 0 {
		c.Severity = sevOK
		c.Summary = "No user has paused schedules while owning enabled ones."
		return c
	}
	c.Severity = sevWarn
	c.Summary = fmt.Sprintf("%d user(s) have paused all schedules while owning enabled schedules.", n)
	c.Evidence = []apitypes.HealthEvidenceDTO{{Label: "Users", Value: fmt.Sprintf("%d", n)}}
	c.Action = strPtr("Their labelled issues look queued but will not run until they unpause.")
	return c
}

// maintenanceReasonMax matches store.IntakePauseReasonMax: the pause reason is already
// sanitized and capped when written, and is re-bounded here so a value that slipped that gate
// cannot render control bytes or an unbounded string into an admin surface.
const maintenanceReasonMax = 280

// checkMaintenanceActive warns while instance maintenance mode holds new runs back (PRD
// #3454), with the pause's since/reason and the drain readout counts. A deleted singleton row
// reads as paused (fail closed, as fn_instance_intake_paused does) and says so. A state read
// error is unknown; a readout error keeps the warning (the state is known) without counts.
func (s *Service) checkMaintenanceActive(ctx context.Context) apitypes.HealthCheckDTO {
	c := s.base("maintenance.active")
	missing := false
	st, err := s.cfg.Store.GetInstanceIntakePause(ctx)
	switch {
	case errors.Is(err, pgx.ErrNoRows):
		missing = true
		st = store.InstanceIntakePause{ID: true, Active: true}
	case err != nil:
		return degradeUnknown(c, "maintenance.active", err)
	}
	if !st.Active {
		c.Severity = sevOK
		c.Summary = "uzi is not in maintenance mode."
		return c
	}
	c.Severity = sevWarn
	if missing {
		c.Summary = "The maintenance state row is missing, so new runs are held in the queue (a missing row reads as maintenance mode)."
		c.Action = strPtr("Switch maintenance mode off in Admin Settings to re-create the state row and release the queue.")
	} else {
		c.Summary = "Maintenance mode is on: new runs wait in the queue."
		if st.Reason.Valid {
			if r := termsafe.SanitizeBounded(termsafe.CellText(st.Reason.String), maintenanceReasonMax); r != "" {
				c.Summary += " Reason: " + r
			}
		}
		c.Action = strPtr("Switch maintenance mode off in Admin Settings when the work is done; queued runs then start.")
	}
	if st.Since.Valid {
		c.Since = sincePtr(st.Since.Time)
	}
	if s.cfg.MaintenanceReadout == nil {
		return c
	}
	ro, rerr := s.cfg.MaintenanceReadout(ctx)
	if rerr != nil {
		slog.Warn("healthsvc: maintenance readout failed", "error", rerr)
		c.Evidence = append(c.Evidence, apitypes.HealthEvidenceDTO{Label: "Readout", Value: "unavailable"})
		return c
	}
	clear := "no"
	if ro.Clear() {
		clear = "yes"
	}
	c.Evidence = append(c.Evidence,
		apitypes.HealthEvidenceDTO{Label: "Running", Value: fmt.Sprintf("%d", ro.Active.Count)},
		apitypes.HealthEvidenceDTO{Label: "Held", Value: fmt.Sprintf("%d", ro.Held.Count)},
		apitypes.HealthEvidenceDTO{Label: "Custody holds", Value: fmt.Sprintf("%d", ro.Custody.Count)},
		apitypes.HealthEvidenceDTO{Label: "Queued", Value: fmt.Sprintf("%d", ro.Queued.Count)},
		apitypes.HealthEvidenceDTO{Label: "Clear", Value: clear},
	)
	return c
}

// checkBoardDrift warns when an issue column move has been pending longer than
// boardDriftAfter. It reads two bands with the same now: moves still retrying (pending
// between boardDriftAfter and boardRetryWindow) and moves given up (between boardRetryWindow
// and boardDriftWindow). Only runs that HAVE an issue count (D12: issue_iid IS NOT NULL,
// filtered in Go so the issue-less false positives of #1482 never count). Each band is a
// bounded sample (boardDriftSampleCap raw rows), so a capped band reports "at least". One
// band failing degrades only that band; the check is unknown when nothing actionable was read.
func (s *Service) checkBoardDrift(ctx context.Context, now time.Time) apitypes.HealthCheckDTO {
	c := s.base("board.drift")

	type band struct {
		count  int
		capped bool
		err    error
	}
	read := func(giveup, prior time.Duration) band {
		rows, err := s.cfg.Store.ListGaveUpColumnMoves(ctx, store.ListGaveUpColumnMovesParams{
			GiveupCutoff: pgconv.Time(now.Add(-giveup)),
			PriorCutoff:  pgconv.Time(now.Add(-prior)),
		})
		if err != nil {
			return band{err: err}
		}
		b := band{capped: len(rows) >= boardDriftSampleCap}
		for _, r := range rows {
			if r.IssueIid.Valid {
				b.count++
			}
		}
		return b
	}
	retrying := read(boardDriftAfter, boardRetryWindow)
	gaveUp := read(boardRetryWindow, boardDriftWindow)

	value := func(b band) string {
		switch {
		case b.err != nil:
			return "Unavailable (query failed)"
		case b.capped:
			return fmt.Sprintf("%d (sample capped at %d)", b.count, boardDriftSampleCap)
		default:
			return fmt.Sprintf("%d", b.count)
		}
	}
	evidence := []apitypes.HealthEvidenceDTO{
		{Label: "Still retrying", Value: value(retrying)},
		{Label: "Given up", Value: value(gaveUp)},
	}
	// prefix considers only the bands that were read.
	prefix := ""
	if (retrying.err == nil && retrying.capped) || (gaveUp.err == nil && gaveUp.capped) {
		prefix = "at least "
	}
	const action = "An automation could not move an issue's card; move it by hand or investigate the board sync. " +
		"A move still retrying can heal on a later eligible retry once the forge is reachable (batch limits and the existing guards still apply)."
	warn := func(summary string) apitypes.HealthCheckDTO {
		c.Severity = sevWarn
		c.Summary = summary
		c.Evidence = evidence
		c.Action = strPtr(action)
		return c
	}

	switch {
	case retrying.err == nil && gaveUp.err == nil:
		r, g := retrying.count, gaveUp.count
		if r+g > 0 {
			return warn(prefix + fmt.Sprintf("%d issue column move(s) pending for over 30 minutes (%d still retrying, %d given up)", r+g, r, g))
		}
		c.Severity = sevOK
		c.Summary = "No issue column move pending for over 30 minutes was found in the last 48 hours (bounded sample)."
		if retrying.capped || gaveUp.capped {
			c.Evidence = evidence
		}
		return c
	case gaveUp.err != nil && retrying.err == nil && retrying.count > 0:
		slog.Warn("health board.drift: band query failed", "band", "given_up", "error", gaveUp.err)
		return warn(prefix + fmt.Sprintf("%d issue column move(s) still retrying for over 30 minutes; the given-up band could not be read", retrying.count))
	case retrying.err != nil && gaveUp.err == nil && gaveUp.count > 0:
		slog.Warn("health board.drift: band query failed", "band", "retrying", "error", retrying.err)
		return warn(prefix + fmt.Sprintf("%d issue column move(s) given up after 24 hours; the still-retrying band could not be read", gaveUp.count))
	}
	err := retrying.err
	if err == nil {
		err = gaveUp.err
	}
	return degradeUnknown(c, "board.drift", err)
}

// checkCustodyHolds warns when at least one owner is at the custody-hold admission limit.
// The limit is the custody_hold_limit admin setting (#3150), read once per check through
// Settings so this check keys on the SAME value ClaimRun gates on. `na` only when no
// Settings is wired; an unreadable setting degrades the check to unknown with a summary
// naming the key (never a fallback number, which could hide an owner the claim refuses).
func (s *Service) checkCustodyHolds(ctx context.Context, now time.Time) apitypes.HealthCheckDTO {
	c := s.base("custody.holds")
	if s.cfg.Settings == nil {
		c.Severity = sevNA
		c.Summary = "Custody-hold admission is not configured."
		return c
	}
	custodyLimit, lerr := s.cfg.Settings.CustodyHoldLimit(ctx)
	if lerr != nil {
		c = degradeUnknown(c, "custody.holds", fmt.Errorf("read custody_hold_limit: %w", lerr))
		c.Summary = "The custody_hold_limit setting could not be read, so this signal is unavailable."
		return c
	}
	ctx, cancel := context.WithTimeout(ctx, custodyHoldsReadBudget)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return degradeUnknown(c, "custody.holds", err)
	}
	cutoff := pgconv.Time(now.Add(-s.heartbeatStale()))
	owners, err := s.cfg.Store.ListOwnersOverCustodyLimit(ctx, store.ListOwnersOverCustodyLimitParams{CustodyHoldLimit: custodyLimit, HeartbeatCutoff: cutoff})
	if err != nil {
		return degradeUnknown(c, "custody.holds", err)
	}
	if err := ctx.Err(); err != nil {
		return degradeUnknown(c, "custody.holds", err)
	}
	if len(owners) == 0 {
		c.Severity = sevOK
		c.Summary = "No owner is at the custody-hold admission limit."
		return c
	}
	// Each selected owner has one listing and one aggregate read; the shared deadline bounds both loops.
	// Any failed read aborts classification, so partial counts never become advice.
	withDecisions := 0
	for _, owner := range owners {
		if err := ctx.Err(); err != nil {
			return degradeUnknown(c, "custody.holds", err)
		}
		holds, err := s.cfg.Store.ListCustodyHoldsForOwner(ctx, store.ListCustodyHoldsForOwnerParams{
			UserID: owner,
			State:  pgtype.Text{String: "open", Valid: true},
		})
		if err != nil {
			return degradeUnknown(c, "custody.holds", err)
		}
		for _, hold := range holds {
			if err := ctx.Err(); err != nil {
				return degradeUnknown(c, "custody.holds", err)
			}
			if recovery.OwnerHoldNeedsDecision(hold) {
				withDecisions++
				break
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return degradeUnknown(c, "custody.holds", err)
	}
	withoutDecisions := len(owners) - withDecisions
	c.Severity = sevWarn
	c.Summary = fmt.Sprintf("%d owner(s) are at the custody-hold admission limit.", len(owners))
	var total, counted int64
	for _, owner := range owners {
		if err := ctx.Err(); err != nil {
			return degradeUnknown(c, "custody.holds", err)
		}
		agg, err := s.cfg.Store.GetCustodyAggregateForOwner(ctx, store.GetCustodyAggregateForOwnerParams{UserID: owner, CustodyHoldLimit: custodyLimit, HeartbeatCutoff: cutoff})
		if err != nil {
			return degradeUnknown(c, "custody.holds", err)
		}
		total += agg.OpenHolds
		counted += agg.AdmissionCountedHolds
	}
	if err := ctx.Err(); err != nil {
		return degradeUnknown(c, "custody.holds", err)
	}
	c.Evidence = []apitypes.HealthEvidenceDTO{
		{Label: "Owners", Value: fmt.Sprintf("%d", len(owners))},
		{Label: "Admission units", Value: fmt.Sprint(counted)},
		{Label: "Total open custody", Value: fmt.Sprint(total)},
		{Label: "Owners with decisions", Value: fmt.Sprintf("%d", withDecisions)},
		{Label: "Owners without decisions", Value: fmt.Sprintf("%d", withoutDecisions)},
	}
	switch {
	case withDecisions == 0:
		c.Action = strPtr("No owner decision is currently required; admission resumes when counted holds settle.")
	case withoutDecisions == 0:
		c.Action = strPtr("Owners with decision-bearing holds can discard or resolve those holds as appropriate (uzi run recovery). Admission resumes when counted holds settle.")
	default:
		c.Action = strPtr("Owners with decision-bearing holds can discard or resolve those holds as appropriate (uzi run recovery). Admission resumes when counted holds settle. Other at-limit owners need no decision; admission resumes when their counted holds settle.")
	}
	return c
}

// checkReleaseCheck warns when the upstream release check reports far_behind. `na` when the
// release check is disabled; `unknown` on a settings read error (a missing signal must not
// read green, D6). Zero store involvement.
func (s *Service) checkReleaseCheck(ctx context.Context, now time.Time) apitypes.HealthCheckDTO {
	c := s.base("release.check")
	if s.cfg.Settings == nil {
		c.Severity = sevUnknown
		c.Summary = "Release-check settings are unavailable."
		return c
	}
	enabled, err := s.cfg.Settings.ReleaseCheckEnabled(ctx)
	if err != nil {
		return degradeUnknown(c, "release.check", err)
	}
	if !enabled {
		c.Severity = sevNA
		c.Summary = "The upstream release check is disabled."
		return c
	}
	st, err := s.cfg.Settings.ReleaseStatus(ctx)
	if err != nil {
		return degradeUnknown(c, "release.check", err)
	}
	if releasecheck.FarBehind(s.cfg.RunningVersion, st.LatestTag, st.PublishedAt, now) {
		c.Severity = sevWarn
		c.Summary = fmt.Sprintf("This instance is far behind the latest release (%s).", safe(st.LatestTag))
		c.Evidence = []apitypes.HealthEvidenceDTO{
			{Label: "Latest", Value: orDash(safe(st.LatestTag))},
			{Label: "Running", Value: orDash(safe(s.cfg.RunningVersion))},
		}
		c.Action = strPtr("Plan an upgrade to the latest release.")
		return c
	}
	c.Severity = sevOK
	c.Summary = "This instance is on a recent release."
	return c
}

// -------------------------------------------------------------------------
// shared helpers
// -------------------------------------------------------------------------

// unknownHealthDisabled is the shared `unknown` verdict for the two checks whose signal is
// written only when the run-health detector is enabled.
func unknownHealthDisabled(c apitypes.HealthCheckDTO) apitypes.HealthCheckDTO {
	c.Severity = sevUnknown
	c.Summary = "The run-health detector is disabled, so this signal is unavailable."
	return c
}

// unknownHealthReadFailed is the shared `unknown` verdict for those same two checks when the
// run-health kill switch could not be read: with the detector's state indeterminate we
// cannot tell whether the waiting_worker signal is being written, so the check must not
// query the run tables for a green verdict (D6). Its summary is deliberately distinct from
// the known-disabled one.
func unknownHealthReadFailed(c apitypes.HealthCheckDTO) apitypes.HealthCheckDTO {
	c.Severity = sevUnknown
	c.Summary = "Run-health detection state could not be determined."
	return c
}

// degradeUnknown turns a per-check query failure into `unknown` (never ok, per D6) and logs
// it, so one broken query cannot blank the whole page or read green.
func degradeUnknown(c apitypes.HealthCheckDTO, id string, err error) apitypes.HealthCheckDTO {
	slog.Warn("healthsvc: check query failed", "check", id, "error", err)
	c.Severity = sevUnknown
	c.Summary = "This signal is temporarily unavailable."
	return c
}

// orDash renders an empty value as an em-dash placeholder in evidence.
func orDash(v string) string {
	if v == "" {
		return "—"
	}
	return v
}

func workerNoun(n int) string {
	if n == 1 {
		return "worker"
	}
	return "workers"
}
