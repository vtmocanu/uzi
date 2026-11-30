package evalsvc

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/store"
)

const CostNotice = "Only metered costs count toward the soft spend threshold. Subscription and unreported costs are unknown."

type TrialView struct {
	ID             uuid.UUID    `json:"id"`
	Candidate      string       `json:"candidate"`
	Ordinal        int32        `json:"ordinal"`
	RunID          *uuid.UUID   `json:"run_id,omitempty"`
	Status         string       `json:"status"`
	FailureReason  *string      `json:"failure_reason,omitempty"`
	QueueMS        *int64       `json:"queue_ms,omitempty"`
	ActiveMS       *int64       `json:"active_ms,omitempty"`
	ElapsedMS      *int64       `json:"elapsed_ms,omitempty"`
	LimitWaitCount *int32       `json:"limit_wait_count,omitempty"`
	CostStatus     *string      `json:"cost_status,omitempty"`
	CostUSD        *json.Number `json:"cost_usd,omitempty"`
	PatchSize      *int64       `json:"patch_size,omitempty"`
}

func listTrialViews(ctx context.Context, db store.DBTX, row store.Eval) ([]TrialView, error) {
	const query = `SELECT t.id,c.label,t.ordinal,t.run_id,t.status,t.failure_reason,
		t.queue_ms,t.active_ms,t.elapsed_ms,t.limit_wait_count,t.cost_status,t.cost_usd::text,t.patch_size
		FROM eval_trials t JOIN eval_candidates c ON c.id=t.candidate_id AND c.eval_id=t.eval_id
		WHERE t.eval_id=$1 ORDER BY t.ordinal,c.label`
	rows, err := db.Query(ctx, query, row.ID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (TrialView, error) {
		var t TrialView
		var runID pgtype.UUID
		var cost *string
		err := r.Scan(&t.ID, &t.Candidate, &t.Ordinal, &runID, &t.Status, &t.FailureReason,
			&t.QueueMS, &t.ActiveMS, &t.ElapsedMS, &t.LimitWaitCount, &t.CostStatus, &cost, &t.PatchSize)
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
		return t, err
	})
}

// Trial rows may contain internal diagnostics from claim refusals and older workers.
func publicTrialFailureReason(reason string) string {
	switch reason {
	case "configuration_invalidated", "spend_threshold", "cancelled", ArtifactDiffTooLarge,
		"wall_exceeded", "worker_lost", "needs_human: question", "needs_human: approval_blocked",
		"artifact_capture", "unsupported_base", "eval_usage_unacknowledged", "eval_trial_failed":
		return reason
	default:
		return "eval_trial_failed"
	}
}

type EvalListItem struct {
	ID            uuid.UUID `json:"id"`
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
	const query = `SELECT id,created_at,status,revision,failure_reason FROM evals
		WHERE owner_user_id=$1 AND (created_at,id)<($2,$3)
		ORDER BY created_at DESC,id DESC LIMIT $4`
	rows, err := s.db.Query(ctx, query, owner, last.At, last.ID, limit+1)
	if err != nil {
		return EvalListPage{}, err
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (EvalListItem, error) {
		var item EvalListItem
		err := r.Scan(&item.ID, &item.CreatedAt, &item.Status, &item.Revision, &item.FailureReason)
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
	TimingNotice           string `json:"timing_notice,omitempty"`
}

type PublicationReport struct {
	TrialID        uuid.UUID            `json:"trial_id"`
	Stage          string               `json:"stage"`
	Reason         string               `json:"reason,omitempty"`
	DraftURL       string               `json:"draft_url,omitempty"`
	CIOnLiveTarget *PublicationCIReport `json:"ci_on_live_target,omitempty"`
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
}

type Report struct {
	View
	Publications        []PublicationReport `json:"publications,omitempty"`
	PublicationReason   string              `json:"publication_reason,omitempty"`
	PublicationCINotice string              `json:"publication_ci_notice,omitempty"`
	Counts              []CandidateReport   `json:"candidate_counts"`
	CostNotice          string              `json:"cost_notice"`
	TimingNotice        string              `json:"timing_notice"`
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
		report.Counts = append(report.Counts, count)
	}
	if err := addPublicationReport(ctx, q, owner, &report); err != nil {
		return Report{}, err
	}
	return report, nil
}

func addPublicationReport(ctx context.Context, q *store.Queries, owner uuid.UUID, report *Report) error {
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
			TrialID: row.TrialID, Stage: row.Stage, Reason: strings.TrimPrefix(row.Reason.String, deletePending), DraftURL: publicationReportURL(row),
		}
		if len(expected) != 0 && hasPublicationDraft(row) {
			entry.CIOnLiveTarget = publicationCIReport(row, expected, checksByPublication[row.ID])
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

func publicationCIReport(row store.EvalPublication, expected []ExpectedPublicationCheck, checks map[ExpectedPublicationCheck]store.EvalTrialCheck) *PublicationCIReport {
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

var publicationPullPath = regexp.MustCompile(`^/[a-zA-Z0-9_.-]+/[a-zA-Z0-9_.-]+/pull/[1-9][0-9]*$`)

func publicationReportURL(row store.EvalPublication) string {
	if !hasPublicationDraft(row) {
		return ""
	}
	web, err := url.Parse(row.PrUrl.String)
	if err != nil || web.Scheme != "https" || web.User != nil || web.RawPath != "" ||
		web.ForceQuery || web.RawQuery != "" || web.Fragment != "" || !publicationPullPath.MatchString(web.Path) ||
		!strings.HasSuffix(web.Path, "/pull/"+strconv.FormatInt(row.PrNumber.Int64, 10)) {
		return ""
	}
	for _, segment := range strings.Split(web.Path, "/") {
		if segment == "." || segment == ".." {
			return ""
		}
	}
	host := strings.TrimPrefix(row.ForgeOrigin, "https://")
	switch {
	case host == "api.github.com":
		host = "github.com"
	case strings.HasPrefix(host, "api.") && strings.HasSuffix(web.Hostname(), ".ghe.com"):
		host = strings.TrimPrefix(host, "api.")
	}
	if !strings.EqualFold(host, web.Host) {
		return ""
	}
	return web.String()
}
