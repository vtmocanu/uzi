package evalsvc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/evalgrade"
	"github.com/vtmocanu/uzi/api/internal/providers"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const CostNotice = "Only metered costs count toward the soft spend threshold. Subscription and unreported costs are unknown."

type TrialView struct {
	Holdout        *TrialHoldoutReport `json:"holdout,omitempty"`
	ModelVerdict   *string             `json:"model_verdict,omitempty"`
	JoinedVerdict  *string             `json:"joined_verdict,omitempty"`
	Disagree       *bool               `json:"disagree,omitempty"`
	ID             uuid.UUID           `json:"id"`
	Candidate      string              `json:"candidate"`
	Ordinal        int32               `json:"ordinal"`
	RunID          *uuid.UUID          `json:"run_id,omitempty"`
	Status         string              `json:"status"`
	FailureReason  *string             `json:"failure_reason,omitempty"`
	QueueMS        *int64              `json:"queue_ms,omitempty"`
	ActiveMS       *int64              `json:"active_ms,omitempty"`
	ElapsedMS      *int64              `json:"elapsed_ms,omitempty"`
	LimitWaitCount *int32              `json:"limit_wait_count,omitempty"`
	CostStatus     *string             `json:"cost_status,omitempty"`
	CostUSD        *json.Number        `json:"cost_usd,omitempty"`
	PatchSize      *int64              `json:"patch_size,omitempty"`
	// TimeLimit is set on a running trial whose wall deadline is stamped: its time limit, how much of it is used
	// and, while a worker holds it, whether the worker has been told of the owner's latest extension.
	TimeLimit *TrialTimeLimit `json:"time_limit,omitempty"`
}

// listTrialViews reads the eval's trials with the wall and run state the time limit and the delivery derivation
// need. The wall states come back in the views' order and carry no JSON; loadView attaches the time limit once
// it has the rest of the snapshot.
func listTrialViews(ctx context.Context, db store.DBTX, row store.Eval) ([]TrialView, []trialWallState, error) {
	const query = `SELECT t.id,c.label,t.ordinal,t.run_id,t.status,t.failure_reason,
		t.queue_ms,t.active_ms,t.elapsed_ms,t.limit_wait_count,t.cost_status,t.cost_usd::text,t.patch_size,
		t.wall_deadline_at,t.wall_extension_seconds,
		r.status,r.claim_generation,r.claim_released_at,r.stop_kind,r.first_started_at
		FROM eval_trials t JOIN eval_candidates c ON c.id=t.candidate_id AND c.eval_id=t.eval_id
		LEFT JOIN runs r ON r.id=t.run_id
		WHERE t.eval_id=$1 ORDER BY t.ordinal,c.label`
	rows, err := db.Query(ctx, query, row.ID)
	if err != nil {
		return nil, nil, err
	}
	type listed struct {
		view TrialView
		wall trialWallState
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (listed, error) {
		var item listed
		t := &item.view
		var runID pgtype.UUID
		var cost *string
		var runStatus, stopKind pgtype.Text
		var generation pgtype.Int8
		var released, firstStarted pgtype.Timestamptz
		err := r.Scan(&t.ID, &t.Candidate, &t.Ordinal, &runID, &t.Status, &t.FailureReason,
			&t.QueueMS, &t.ActiveMS, &t.ElapsedMS, &t.LimitWaitCount, &t.CostStatus, &cost, &t.PatchSize,
			&item.wall.deadline, &item.wall.extensionSeconds,
			&runStatus, &generation, &released, &stopKind, &firstStarted)
		if err != nil {
			return item, err
		}
		if t.FailureReason != nil {
			reason := publicTrialFailureReason(*t.FailureReason)
			t.FailureReason = &reason
		}
		if runID.Valid {
			id := uuid.UUID(runID.Bytes)
			t.RunID = &id
		}
		if cost != nil {
			value := json.Number(*cost)
			t.CostUSD = &value
		}
		item.wall.trialID, item.wall.trialStatus = t.ID, t.Status
		item.wall.runStatus, item.wall.generation = runStatus.String, generation.Int64
		item.wall.released, item.wall.stopped, item.wall.started = released.Valid, stopKind.Valid, firstStarted.Valid
		return item, nil
	})
	if err != nil {
		return nil, nil, err
	}
	views := make([]TrialView, len(items))
	walls := make([]trialWallState, len(items))
	for i, item := range items {
		views[i], walls[i] = item.view, item.wall
	}
	return views, walls, nil
}

// Trial rows may contain internal diagnostics from claim refusals and older workers.
func publicTrialFailureReason(reason string) string {
	switch reason {
	case "configuration_invalidated", "spend_threshold", "cancelled", ArtifactDiffTooLarge,
		"wall_exceeded", "worker_lost", "needs_human: question", "needs_human: approval_blocked",
		"artifact_capture", "unsupported_base", "eval_usage_unacknowledged", "eval_trial_failed",
		"wall_extension_unapplied":
		return reason
	default:
		return "eval_trial_failed"
	}
}

type EvalListItem struct {
	ID            uuid.UUID `json:"id"`
	RepoID        uuid.UUID `json:"repo_id"`
	IssueIID      int64     `json:"issue_iid"`
	CreatedAt     time.Time `json:"created_at"`
	Status        string    `json:"status"`
	Revision      int32     `json:"revision"`
	FailureReason *string   `json:"failure_reason,omitempty"`
}

type EvalListPage struct {
	Evals      []EvalListItem `json:"evals"`
	NextCursor string         `json:"next_cursor,omitempty"`
}

type evalListCursor struct {
	At time.Time `json:"at"`
	ID uuid.UUID `json:"id"`
}

func (s *Service) List(ctx context.Context, owner uuid.UUID, cursor string) (EvalListPage, error) {
	last := evalListCursor{At: time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC)}
	if cursor != "" {
		if len(cursor) > 256 {
			return EvalListPage{}, ErrInvalidRequest
		}
		raw, err := base64.RawURLEncoding.DecodeString(cursor)
		if err != nil || json.Unmarshal(raw, &last) != nil || last.At.IsZero() || last.ID == uuid.Nil {
			return EvalListPage{}, ErrInvalidRequest
		}
	}
	const limit = 50
	const query = `SELECT id,created_at,status,revision,failure_reason,repo_id,issue_iid FROM evals
		WHERE owner_user_id=$1 AND (created_at,id)<($2,$3)
		ORDER BY created_at DESC,id DESC LIMIT $4`
	rows, err := s.db.Query(ctx, query, owner, last.At, last.ID, limit+1)
	if err != nil {
		return EvalListPage{}, err
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (EvalListItem, error) {
		var item EvalListItem
		err := r.Scan(&item.ID, &item.CreatedAt, &item.Status, &item.Revision, &item.FailureReason, &item.RepoID, &item.IssueIID)
		return item, err
	})
	if err != nil {
		return EvalListPage{}, err
	}
	page := EvalListPage{Evals: items}
	if len(items) > limit {
		page.Evals = items[:limit]
		tail := page.Evals[limit-1]
		raw, err := json.Marshal(evalListCursor{At: tail.CreatedAt, ID: tail.ID})
		if err != nil {
			return EvalListPage{}, err
		}
		page.NextCursor = base64.RawURLEncoding.EncodeToString(raw)
	}
	return page, nil
}

type CandidateReport struct {
	Label                  string `json:"label"`
	Passes                 int    `json:"passes"`
	Denominator            int    `json:"denominator"`
	InfrastructureFailures int    `json:"infrastructure_failures"`
	Ungraded               int    `json:"ungraded,omitempty"`
	Pending                int    `json:"pending,omitempty"`
	AllTrialsPassed        string `json:"all_trials_passed,omitempty"`
	TimingNotice           string `json:"timing_notice,omitempty"`
}

type PublicationReport struct {
	TrialID        uuid.UUID                 `json:"trial_id"`
	Stage          string                    `json:"stage"`
	Reason         string                    `json:"reason,omitempty"`
	RenameCleanup  *PublicationRenameCleanup `json:"rename_cleanup,omitempty"`
	CIOnLiveTarget *PublicationCIReport      `json:"ci_on_live_target,omitempty"`
}

type PublicationRenameCleanup struct {
	PublicationID uuid.UUID `json:"publication_id"`
	SourceRef     string    `json:"source_ref"`
	RepositoryID  string    `json:"repository_id"`
	ForgeOrigin   string    `json:"forge_origin"`
}

const publicationCINotice = "CI on live target records observed check evidence. A target move and return between polls can go undetected. The tested merge SHA is unknown."

type PublicationCIReport struct {
	PRID         int64                    `json:"pr_id"`
	PRNumber     int64                    `json:"pr_number"`
	RepositoryID int64                    `json:"repository_id"`
	SourceRef    string                   `json:"source_ref,omitempty"`
	TargetRef    string                   `json:"target_ref,omitempty"`
	HeadSHA      string                   `json:"head_sha,omitempty"`
	BaselineSHA  string                   `json:"published_base_sha,omitempty"`
	Checks       []PublicationCheckReport `json:"checks"`
}

type PublicationCheckReport struct {
	ExpectedPublicationCheck
	Status          string     `json:"status"`
	CheckRunID      int64      `json:"check_run_id,omitempty"`
	ObservedAt      *time.Time `json:"observed_at,omitempty"`
	ObservedBaseSHA string     `json:"observed_base_sha,omitempty"`
	// AwaitingObservation is a hint: no check run is attributed yet and the
	// CI poller may still attribute one before the report-hint cutoff.
	AwaitingObservation bool `json:"awaiting_observation,omitempty"`
}

type Report struct {
	View
	Publications      []PublicationReport `json:"publications,omitempty"`
	PublicationReason string              `json:"publication_reason,omitempty"`
	// PublicationReservationPending is true while the publication scheduler
	// will still try to reserve this eval's batch.
	PublicationReservationPending bool               `json:"publication_reservation_pending,omitempty"`
	PublicationCINotice           string             `json:"publication_ci_notice,omitempty"`
	Preferences                   []PreferenceReport `json:"preferences,omitempty"`
	PreferenceTallies             []PreferenceTally  `json:"preference_tallies,omitempty"`
	Grades                        []GradeReport      `json:"grades,omitempty"`
	Counts                        []CandidateReport  `json:"candidate_counts"`
	CostNotice                    string             `json:"cost_notice"`
	TimingNotice                  string             `json:"timing_notice"`
}

type GradeReport struct {
	ReviewerSharesModel   *bool           `json:"reviewer_shares_model,omitempty"`
	ReviewerModelIdentity string          `json:"reviewer_model_identity,omitempty"`
	Usage                 json.RawMessage `json:"usage"`
	TrialID               uuid.UUID       `json:"trial_id"`
	Reviewer              string          `json:"reviewer"`
	Result                json.RawMessage `json:"result,omitempty"`
	CostUSD               *json.Number    `json:"cost_usd,omitempty"`
}

func (s *Service) Report(ctx context.Context, owner, id uuid.UUID) (Report, error) {
	tx, err := s.beginEvalRead(ctx)
	if err != nil {
		return Report{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	q := s.q.WithTx(tx)
	view, err := s.getView(ctx, tx, q, owner, id)
	if err != nil {
		return Report{}, err
	}
	report := Report{View: view, CostNotice: CostNotice, TimingNotice: "Active time includes any usage-limit waits."}
	var attached, confirmed bool
	if err := tx.QueryRow(ctx, `SELECT holdout_version IS NOT NULL, confirmed_at IS NOT NULL FROM evals WHERE id=$1 AND owner_user_id=$2`,
		id, owner).Scan(&attached, &confirmed); err != nil {
		return Report{}, err
	}
	grading := view.AdmissionSummary.Grading != nil
	results := make(map[uuid.UUID]trialGradeResults)
	if grading {
		grades, err := q.ListEvalGradings(ctx, store.ListEvalGradingsParams{EvalID: id, OwnerID: owner})
		if err != nil {
			return Report{}, err
		}
		identities, err := q.ListEvalGradeIdentities(ctx, store.ListEvalGradeIdentitiesParams{EvalID: id, OwnerID: owner})
		if err != nil {
			return Report{}, err
		}
		identityByGrade := make(map[gradeIdentityKey]providers.IdentityOutcome, len(identities))
		for _, identity := range identities {
			identityByGrade[gradeIdentityKey{trialID: identity.TrialID, reviewer: identity.Reviewer}] = evaluateGradeIdentity(identity)
		}
		for _, grade := range grades {
			entry := GradeReport{TrialID: grade.TrialID, Reviewer: grade.Reviewer, Result: grade.Result, Usage: grade.UsageSnapshot}
			if grade.CostUsd.Valid {
				value, err := grade.CostUsd.MarshalJSON()
				if err != nil {
					return Report{}, err
				}
				cost := json.Number(value)
				entry.CostUSD = &cost
			}
			switch identityByGrade[gradeIdentityKey{trialID: grade.TrialID, reviewer: grade.Reviewer}] {
			case providers.SameModel, providers.Independent:
				shares := identityByGrade[gradeIdentityKey{trialID: grade.TrialID, reviewer: grade.Reviewer}] == providers.SameModel
				entry.ReviewerSharesModel = &shares
			default:
				entry.ReviewerModelIdentity = "unresolved"
			}
			report.Grades = append(report.Grades, entry)
			if grade.Result != nil {
				var result evalgrade.Result
				if err := json.Unmarshal(grade.Result, &result); err != nil {
					return Report{}, err
				}
				pair := results[grade.TrialID]
				if grade.Reviewer == "lead" {
					pair.lead = result
				} else {
					pair.cross = result
				}
				results[grade.TrialID] = pair
			}
		}
	}
	if grading && view.AdmissionSummary.Grading.MaxPairwiseRuns > 0 {
		if err := reportPreferences(ctx, q, owner, &report); err != nil {
			return Report{}, err
		}
	}
	crossEnabled := grading && view.AdmissionSummary.Grading.CrossReviewer != nil
	if crossEnabled {
		for i := range report.Trials {
			pair := results[report.Trials[i].ID]
			if pair.lead.Verdict != "" && pair.cross.Verdict != "" {
				disagree := pair.disagree()
				report.Trials[i].Disagree = &disagree
			}
		}
	}
	if attached {
		if err := attachTrialHoldoutReport(ctx, tx, owner, id, crossEnabled, grading && (view.Status == "running" || view.Status == "grading"), results, report.Trials); err != nil {
			return Report{}, err
		}
	}
	candidates := view.AdmissionSummary.Candidates
	if len(candidates) == 0 && view.AdmissionSummary.Candidate != nil {
		candidates = []AdmissionCandidate{{Candidate: *view.AdmissionSummary.Candidate}}
	}
	for _, c := range candidates {
		count := CandidateReport{Label: c.Label}
		if c.ProviderID != nil {
			count.TimingNotice = "Duration includes the selected provider's response time."
		}
		for _, t := range view.Trials {
			if t.Candidate != c.Label {
				continue
			}
			if attached {
				countJoinedHoldoutTrial(&count, t)
				continue
			}
			if grading {
				verdict := results[t.ID].verdict(crossEnabled)
				if verdict == "" && (view.Status == "completed" || view.Status == "cancelled" || view.Status == "failed") {
					verdict = "unknown"
				}
				countGradedTrial(&count, t, verdict)
				continue
			}
			switch t.Status {
			case "infra_failure":
				count.InfrastructureFailures++
			case "completed":
				count.Denominator++
				if t.PatchSize != nil && *t.PatchSize > 0 {
					count.Passes++
				}
			case "failed":
				count.Denominator++
			}
		}
		if grading || attached {
			count.AllTrialsPassed = allTrialsPassed(count)
		}
		report.Counts = append(report.Counts, count)
	}
	if err := addPublicationReport(ctx, q, owner, &report, confirmed, time.Now()); err != nil {
		return Report{}, err
	}
	return report, nil
}

func allTrialsPassed(count CandidateReport) string {
	switch {
	case count.Passes < count.Denominator:
		return "no"
	case count.Ungraded != 0 || count.Pending != 0 || count.Denominator == 0:
		return "unavailable"
	default:
		return "yes"
	}
}

func addPublicationReport(ctx context.Context, q *store.Queries, owner uuid.UUID, report *Report, confirmed bool, now time.Time) error {
	settings, err := q.GetEvalPublicationSettings(ctx, store.GetEvalPublicationSettingsParams{EvalID: report.ID, OwnerUserID: owner})
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return err
	}
	if settings.CancelledAt.Valid {
		report.PublicationReason = "authority_revoked"
	} else {
		report.PublicationReason = settings.ReservationReason.String
	}
	rows, err := q.ListEvalPublicationsForOwner(ctx, store.ListEvalPublicationsForOwnerParams{EvalID: report.ID, OwnerUserID: owner})
	if err != nil {
		return err
	}
	retry := settings.ReservationRetryAt
	report.PublicationReservationPending = settings.EvalID != uuid.Nil && !settings.CancelledAt.Valid && confirmed &&
		report.Status != "draft" && report.Status != "cancelled" && len(rows) == 0 &&
		retry.Valid && retry.InfinityModifier == pgtype.Finite && retry.Time.Before(publicationReservationSettled)
	if len(rows) == 0 {
		return nil
	}
	var expected []ExpectedPublicationCheck
	if len(settings.ExpectedChecks) != 0 {
		expected, err = readExpectedPublicationChecks(settings.ExpectedChecks)
		if err != nil {
			return err
		}
	}
	checksByPublication := make(map[uuid.UUID]map[ExpectedPublicationCheck]store.EvalTrialCheck)
	if len(expected) != 0 {
		checks, err := q.ListEvalTrialChecksForOwner(ctx, store.ListEvalTrialChecksForOwnerParams{EvalID: report.ID, OwnerUserID: owner})
		if err != nil {
			return err
		}
		for _, check := range checks {
			if checksByPublication[check.PublicationID] == nil {
				checksByPublication[check.PublicationID] = make(map[ExpectedPublicationCheck]store.EvalTrialCheck)
			}
			checksByPublication[check.PublicationID][ExpectedPublicationCheck{AppID: check.AppID, Name: check.CheckName}] = check
		}
	}
	for _, row := range rows {
		entry := PublicationReport{
			TrialID: row.TrialID, Stage: row.Stage, Reason: strings.TrimPrefix(row.Reason.String, deletePending),
		}
		if heldForDraftRename(row) {
			entry.RenameCleanup = &PublicationRenameCleanup{
				PublicationID: row.ID, SourceRef: row.SourceRef,
				RepositoryID: strconv.FormatInt(row.ForgeProjectID, 10), ForgeOrigin: row.ForgeOrigin,
			}
		}
		if len(expected) != 0 && hasPublicationDraft(row) {
			entry.CIOnLiveTarget = publicationCIReport(row, expected, checksByPublication[row.ID], now, settings.CancelledAt.Valid)
			report.PublicationCINotice = publicationCINotice
		}
		report.Publications = append(report.Publications, entry)
	}
	return nil
}

func hasPublicationDraft(row store.EvalPublication) bool {
	return row.Stage != pubDraftPending &&
		row.PrNumber.Valid && row.PrNumber.Int64 > 0 && row.PrID.Valid && row.PrID.Int64 > 0 &&
		row.PrNodeID.Valid && row.PrNodeID.String != "" && row.ForgeProjectID > 0
}

// publicationCIObservationGrace is ONLY a report-hint cutoff. It keeps
// awaiting_observation true briefly after the CI deadline so a reader keeps
// polling while a timely read may still be saved (the snapshot.prRead branch
// of pollCI) or the expired pass has not yet settled the row. It does NOT
// bound commit visibility or expiry settlement. At the cutoff the hint clears
// while the status may stay ungraded; a later manual Refresh shows the final
// state.
const publicationCIObservationGrace = publicationCIPollLimit + publicationPoll

// publicationCIAwaiting reports whether the CI poller still has or will
// create a poll schedule for row and the report-hint cutoff has not passed.
// all holds every stored check row of the publication, expected or not.
func publicationCIAwaiting(row store.EvalPublication, expected []ExpectedPublicationCheck, all map[ExpectedPublicationCheck]store.EvalTrialCheck, now time.Time, revoked bool) bool {
	if row.Stage != pubPublished || row.AuthorityRevokedAt.Valid || revoked || row.CiBaseDrift {
		return false
	}
	var deadline time.Time
	switch {
	case row.CiNextPollAt.Valid:
		if !row.CiDeadlineAt.Valid {
			return false
		}
		deadline = row.CiDeadlineAt.Time
	case !row.CiDeadlineAt.Valid && row.ReviewExpiresAt.Valid && len(expected) > 0:
		// Legacy row: pollCI seeds and schedules it on its next pass, but only
		// when a pending row exists or a missing expected row can be seeded
		// (SeedEvalPublicationChecks plus ScheduleEvalPublicationCI).
		schedules := false
		for _, check := range all {
			if check.State == "pending" {
				schedules = true
				break
			}
		}
		if !schedules && row.PublishedBaseSha.Valid {
			for _, identity := range expected {
				if _, ok := all[identity]; !ok {
					schedules = true
					break
				}
			}
		}
		if !schedules {
			return false
		}
		created := row.ReviewExpiresAt.Time.Add(-time.Duration(row.ReviewLifetimeSeconds) * time.Second)
		deadline = created.Add(publicationCIWindow)
	default:
		return false
	}
	return now.Before(deadline.Add(publicationCIObservationGrace))
}

func publicationCIReport(row store.EvalPublication, expected []ExpectedPublicationCheck, checks map[ExpectedPublicationCheck]store.EvalTrialCheck, now time.Time, revoked bool) *PublicationCIReport {
	awaiting := publicationCIAwaiting(row, expected, checks, now, revoked)
	ci := &PublicationCIReport{
		PRID: row.PrID.Int64, PRNumber: row.PrNumber.Int64, RepositoryID: row.ForgeProjectID,
		HeadSHA: observedCICommit(row.NeutralSha).String,
		Checks:  make([]PublicationCheckReport, 0, len(expected)),
	}
	if row.PublishedBaseSha.Valid {
		ci.BaselineSHA = observedCICommit(row.PublishedBaseSha.String).String
	}
	if tail, ok := strings.CutPrefix(row.SourceRef, "refs/heads/uzi/eval/"+row.EvalID.String()+"/"); ok && publicationSourceTail.MatchString(tail) {
		ci.SourceRef = row.SourceRef
	}
	if validPublicationTargetRef(row.TargetRef) {
		ci.TargetRef = row.TargetRef
	}
	for _, identity := range expected {
		check := checks[identity]
		result := PublicationCheckReport{ExpectedPublicationCheck: identity, Status: "ungraded"}
		coordinatesMatch := ci.SourceRef != "" && ci.TargetRef != "" && ci.HeadSHA != "" &&
			check.ObservedPrID == row.PrID && check.ObservedPrNumber == row.PrNumber &&
			check.ObservedSourceRepositoryID == positiveID(row.ForgeProjectID) &&
			check.ObservedTargetRepositoryID == positiveID(row.ForgeProjectID) &&
			check.ObservedSourceRef.Valid && check.ObservedSourceRef.String == ci.SourceRef &&
			check.ObservedTargetRef.Valid && check.ObservedTargetRef.String == ci.TargetRef &&
			check.ObservedHeadSha.Valid && check.ObservedHeadSha.String == ci.HeadSHA
		if coordinatesMatch && check.ObservedBaseSha.Valid {
			result.ObservedBaseSHA = observedCICommit(check.ObservedBaseSha.String).String
		}
		if result.ObservedBaseSHA != "" && check.ObservedAt.Valid {
			at := check.ObservedAt.Time
			result.ObservedAt = &at
		}
		if !row.CiBaseDrift && result.ObservedAt != nil && result.ObservedBaseSHA == ci.BaselineSHA &&
			check.CheckRunID.Valid && check.CheckRunID.Int64 > 0 {
			switch check.State {
			case "pending", "passed", "failed":
				result.Status = check.State
				result.CheckRunID = check.CheckRunID.Int64
			}
		}
		result.AwaitingObservation = awaiting && result.Status == "ungraded"
		ci.Checks = append(ci.Checks, result)
	}
	return ci
}

var publicationSourceTail = regexp.MustCompile(`^[0-9a-f]{32}$`)
var publicationRepoSegment = regexp.MustCompile(`^[a-zA-Z0-9_.-]+$`)

func validPublicationRepoPath(path string) bool {
	if len(path) > 1024 {
		return false
	}
	for part := range strings.SplitSeq(path, "/") {
		if !publicationRepoSegment.MatchString(part) || part == "." || part == ".." {
			return false
		}
	}
	return true
}

func validPublicationTargetRef(ref string) bool {
	return len(ref) <= 1024 && strings.HasPrefix(ref, "refs/heads/") &&
		safePublicationText(ref) && plumbing.ReferenceName(ref).Validate() == nil
}

func countGradedTrial(count *CandidateReport, t TrialView, verdict string) {
	switch {
	case t.Status == "infra_failure":
		count.InfrastructureFailures++
	case t.Status == "running" || t.Status == "not_started" && t.FailureReason == nil:
		count.Pending++
	case t.Status != "completed" || t.PatchSize == nil || *t.PatchSize <= 0:
		count.Denominator++
	case verdict == "":
		count.Pending++
	case verdict == "unknown":
		count.Ungraded++
	default:
		count.Denominator++
		if verdict == "pass" {
			count.Passes++
		}
	}
}

type trialGradeResults struct {
	lead, cross evalgrade.Result
}

func (p trialGradeResults) verdict(crossEnabled bool) string {
	if !crossEnabled {
		return p.lead.Verdict
	}
	switch {
	case p.lead.Verdict == "" || p.cross.Verdict == "":
		return ""
	case p.lead.Verdict == "unknown" || p.cross.Verdict == "unknown":
		return "unknown"
	case p.lead.Verdict == "pass" && p.cross.Verdict == "pass":
		return "pass"
	default:
		return "fail"
	}
}

func (p trialGradeResults) disagree() bool {
	if p.lead.Verdict != p.cross.Verdict {
		return true
	}
	for name, lead := range p.lead.Criteria {
		cross := p.cross.Criteria[name]
		if len(lead.Score) == 1 && len(cross.Score) == 1 {
			delta := int(lead.Score[0]) - int(cross.Score[0])
			if delta >= 2 || delta <= -2 {
				return true
			}
		}
	}
	return false
}

type gradeIdentityKey struct {
	trialID  uuid.UUID
	reviewer string
}

func evaluateGradeIdentity(row store.ListEvalGradeIdentitiesRow) providers.IdentityOutcome {
	trial := gradeIdentitySide(row.TrialHarness, row.TrialProviderBound, row.TrialRequestedModel, row.TrialObservedModel, row.TrialProviderUrl, row.TrialProviderModels, false)
	grade := gradeIdentitySide(row.GradeHarness, row.GradeProviderBound, row.GradeRequestedModel, row.GradeObservedModel, row.GradeProviderUrl, row.GradeProviderModels, true)
	if outcome := providers.CompareCheckerIdentity(trial, grade); outcome != providers.NotEvaluated {
		return outcome
	}
	if !trial.Resolved || !grade.Resolved {
		return providers.Unresolved
	}
	if row.TrialHarness == row.GradeHarness && trial.ModelID == grade.ModelID {
		return providers.SameModel
	}
	return providers.Independent
}

func gradeIdentitySide(harness string, providerBound bool, requested, observed, endpoint pgtype.Text, rawMap []byte, reviewer bool) providers.IdentitySide {
	resolved := observed.Valid && observed.String != "" && observed.String != "inherit" && observed.String != "default" &&
		!slices.Contains(providers.ModelAliases, observed.String)
	if !providerBound {
		return providers.IdentitySide{ModelID: observed.String, Resolved: resolved}
	}
	side := providers.IdentitySide{ProviderBound: true}
	if !endpoint.Valid {
		return side
	}
	host, err := providers.NormalizedHost(endpoint.String)
	if err != nil {
		return side
	}
	side.Host = host
	if resolved {
		side.ModelID, side.Resolved = observed.String, true
		return side
	}
	var models providers.ModelMap
	if !reviewer || !requested.Valid || requested.String == "" || json.Unmarshal(rawMap, &models) != nil {
		return side
	}
	side.ModelID, side.Resolved = providers.ResolveModelID(harness, models, requested.String, true)
	return side
}
