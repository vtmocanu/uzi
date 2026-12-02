package handler

import (
	"context"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// runListItemDTO (apitypes.RunListItemDTO) and adminWorkerDTO
// (apitypes.AdminWorkerDTO) moved to the stdlib-only apitypes leaf (PRD #64 M1);
// the mappers below stay here.

// ListRuns returns the current user's runs, newest first. Optional ?repo_id= and
// ?issue_iid= narrow the list (repo scope for the board attention strip, repo +
// issue for the in-app issue history); a malformed value is a 400. ?view=summary serves
// the compact rows (see writeRunList); any other view value is the full legacy rows.
func (h *Handler) ListRuns(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	var repoID *uuid.UUID
	if s := r.URL.Query().Get("repo_id"); s != "" {
		id, err := uuid.Parse(s)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid repo_id")
			return
		}
		repoID = &id
	}
	var issueIID *int64
	if s := r.URL.Query().Get("issue_iid"); s != "" {
		iid, err := parseInt64(s)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid issue_iid")
			return
		}
		issueIID = &iid
	}
	out, err := h.runListForViewer(r.Context(), user, repoID, issueIID)
	if err != nil {
		// Every failing read already logged its own cause in the core.
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	writeRunList(w, r, out)
}

// RunListForViewer reads viewer's full run list without an HTTP request: the rows and
// decorations ListRuns serves for an unnarrowed request (no repo or issue filter), shared with
// the Slack App Home. The list is the 200-row ListRunsForUser page; a caller that needs a run
// outside it reads that run another way (see OpenDecisionsForViewer).
func (h *Handler) RunListForViewer(ctx context.Context, viewer store.User) ([]apitypes.RunListItemDTO, error) {
	return h.runListForViewer(ctx, viewer, nil, nil)
}

// runListForViewer is ListRuns minus the request: it reads viewer's rows (optionally narrowed
// to a repo and an issue) and decorates them with runListCore. A read that fails is logged
// here, with the message ListRuns has always logged, and returned for the caller to map.
func (h *Handler) runListForViewer(ctx context.Context, viewer store.User, repoID *uuid.UUID, issueIID *int64) ([]apitypes.RunListItemDTO, error) {
	rows, err := h.wsvc.ListRunsForUser(ctx, viewer.ID, repoID, issueIID)
	if err != nil {
		slog.Error("list runs", "error", err)
		return nil, err
	}
	return h.runListCore(ctx, viewer, rows)
}

// runListCore decorates run-list rows into list items: usage, judge badge, plan-revising flag, the
// "now" line, the pending question, the harness comparison, the batched overlays and the weekly
// limit. The rows are the viewer's own (ListRunsForUser, or ListRunsForUserByIDs converted with
// store.ListRunsForUserRow), which is what the owner-only decorations rely on.
//
// The viewer is bound into ctx: the overlays (account cooldown, forge-origin cooldown, publication
// intent, queue reason) read the authenticated user from it, and a caller with no request has none.
// Only the usage read can fail the list; every other decoration is best-effort (it logs and
// leaves its field empty), so one flaky read never blanks the page.
func (h *Handler) runListCore(ctx context.Context, viewer store.User, rows []store.ListRunsForUserRow) ([]apitypes.RunListItemDTO, error) {
	ctx = mw.ContextWithUser(ctx, viewer)
	runIDs := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		runIDs = append(runIDs, row.Run.ID)
	}
	// Usage totals for the runs ON THIS PAGE (issue #1620): a second query rather than a
	// join, because a LEFT JOIN of run_usage_totals inside ListRunsForUser nested-looped the
	// whole view per run row under pgx's generic plan. NOT best-effort like the decoration
	// below: dropping the map would render every run as "no usage", a fake answer.
	usage, err := h.wsvc.RunUsageTotalsForRuns(ctx, runIDs)
	if err != nil {
		slog.Error("run usage totals", "error", err)
		return nil, err
	}
	// Judge to-triage counts for the runs ON THIS PAGE (PRD #98 M4). Deliberately a
	// second query bucketed in Go rather than a join: see queries/runtime.sql. Best
	// effort — the judge badge is decoration, so a failure here logs and leaves every
	// count at 0 rather than failing the whole run list.
	todo, err := h.wsvc.JudgeTodoCountsForRuns(ctx, viewer.ID, runIDs)
	if err != nil {
		slog.Error("judge todo counts", "error", err)
		todo = nil
	}
	// Plan-revise display flag for the runs on this page (issue #750). Same best-effort
	// contract as the judge badge above: it is decoration, so a failure logs and leaves
	// every flag false (nil map indexes to false) rather than failing the run list.
	revising, err := h.wsvc.PlanRevisingForRuns(ctx, runIDs)
	if err != nil {
		slog.Error("plan revising states", "error", err)
		revising = nil
	}
	// PRD #1064 M2: the server-derived "now" line for the NON-TERMINAL runs on this
	// page (a finished run has no "now"). Same best-effort contract as the
	// judge/revising decoration above — a failure logs and leaves every current_activity
	// null rather than failing the run list.
	activeIDs := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		if !apitypes.IsTerminalRunStatus(row.Run.Status) {
			activeIDs = append(activeIDs, row.Run.ID)
		}
	}
	activity, err := h.wsvc.CurrentActivityForRuns(ctx, activeIDs)
	if err != nil {
		slog.Error("current activity", "error", err)
		activity = nil
	}
	// PRD #4040: the pending-question excerpt for the awaiting_input runs on this page. Lives
	// here, not in overlayListDecorations/writeRunList, which AdminListRuns shares: the rows are
	// already owner-scoped (ListRunsForUser), so no other user's question can reach this map.
	// One batched read, skipped when the page has no awaiting_input row (the summary view is
	// polled by many surfaces). Best-effort like the decorations above.
	awaitingIDs := make([]uuid.UUID, 0)
	for _, row := range rows {
		if row.Run.Status == "awaiting_input" {
			awaitingIDs = append(awaitingIDs, row.Run.ID)
		}
	}
	// An empty id list reads nothing: PendingQuestionsForRuns returns before the store.
	pendingQuestions, err := h.wsvc.PendingQuestionsForRuns(ctx, awaitingIDs)
	if err != nil {
		slog.Error("pending questions", "error", err)
		pendingQuestions = nil
	}

	// PRD #1189: read the extension cap and the clock ONCE per list response so every row's
	// budget_extension_cap_seconds and budget_used_seconds share one cap and one "now".
	extCap := h.runExtensionCapSeconds(ctx)
	now := h.clock()
	out := make([]apitypes.RunListItemDTO, 0, len(rows))
	for _, row := range rows {
		item := apitypes.RunListItemDTO{
			RunDTO:     runToDTO(row.Run, row.PriorityClass, h.cfg.RunTimeout, extCap, h.cfg.RunForgeUnreachableMaxParks, now, h.cfg.RunMaxRequeues),
			RepoPath:   row.RepoPath.String, // "" for a repo-less job run (PRD #1908)
			WorkerName: textPtrValue(row.WorkerName.Valid, row.WorkerName.String),
		}
		stampRunIssueKey(&item.RunDTO, row.IssueTrackerProjectShort)
		item.HarnessDecision = harnessDecisionForViewer(row.Run, viewer)
		item.ForgeType = row.ForgeType.String // "" for a repo-less job run; per-run MR/PR noun (PRD #65 D2)
		// PRD #411: the joined forge issue web URL, nil for issue-less/uncached runs.
		item.IssueWebURL = textPtrValue(row.IssueWebUrl.Valid, row.IssueWebUrl.String)
		usageRow, hasUsage := usage[row.Run.ID]
		item.Usage = usageFromTotals(usageRow, hasUsage) // nil when the run has no usage rows (PRD #40)
		// nil stays nil for an unjudged run — absent, not a neutral verdict.
		item.JudgeVerdict = textPtrValue(row.JudgeVerdict.Valid, row.JudgeVerdict.String)
		item.JudgeTodoCount = todo[row.Run.ID]
		applyRevising(&item.RunDTO, revising[row.Run.ID])   // nil map ⇒ false (issue #750)
		item.CurrentActivity = activity[row.Run.ID]         // nil map ⇒ null (PRD #1064)
		item.PendingQuestion = pendingQuestions[row.Run.ID] // nil map ⇒ "" ⇒ omitted (PRD #4040)
		item.CrossCheckActive = crossCheckActive(row.HasLivePlanCrossCheck, row.HasLiveCodeCrossCheck)
		setProgressPhase(&item.RunDTO)
		// issue #1418: override runToDTO's capture-unaware landing_state with the
		// capture-aware value from the query's has_available_capture column, so the list
		// read distinguishes needs_landing (a capture exists) from unrecoverable.
		item.LandingState = workersvc.DeriveLandingState(textPtrValue(row.Run.FailOrigin.Valid, row.Run.FailOrigin.String), row.Run.PreservedPatch.Valid, row.HasAvailableCapture)
		out = append(out, item)
	}
	h.overlayListDecorations(ctx, out)
	// Owner-only: the rows are this user's own (ListRunsForUser), and overlayWeeklyLimit re-checks it.
	runRows := make([]store.Run, 0, len(rows))
	for _, row := range rows {
		runRows = append(runRows, row.Run)
	}
	h.overlayWeeklyLimit(ctx, viewer, runRows, out)
	return out, nil
}

// adminRunDebugMaxRows is the most runs the all-states admin listing serves; the query asks
// for one more so the response can say whether the list was cut.
const adminRunDebugMaxRows = 500

// adminRunDebugRefusal is the 403 body of a debug-mode /admin/runs request that may not take
// the debug path. It names the prerequisites; it never echoes request input.
const adminRunDebugRefusal = "admin run debug reads require the server flag UZI_ADMIN_RUN_DEBUG (chart api.adminRunDebug.enabled) and an admin_ro (uza_) Bearer token"

// adminRunRow is the common shape of one /admin/runs row, mapped explicitly from both list
// queries (ListActiveRunsAll and ListRunsAdminDebug) so one builder decorates either.
type adminRunRow struct {
	Run                  store.Run
	RepoPath, WorkerName pgtype.Text
	OwnerEmail           string
	ForgeType            pgtype.Text
	IssueWebURL          pgtype.Text
	// IssueTrackerProjectShort is the project short name of a linked repo, "" otherwise; it feeds issue_key.
	IssueTrackerProjectShort string
	PriorityClass            string
	HasLivePlanCrossCheck    bool
	HasLiveCodeCrossCheck    bool
	HasAvailableCapture      bool
}

// AdminListRuns returns the newest 500 non-terminal runs across all users, excluding
// chat, judge, and cross-check runs (admin-only, gated by RequireAdmin on the route).
// Powers the Agents-status overview. ?view=summary serves the compact rows exactly
// as ListRuns does.
//
// Issue #4198: a request that carries any of the query keys state, user, since or status (even with
// an empty value) is a debug request and takes adminRunDebugListRuns instead.
func (h *Handler) AdminListRuns(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if q.Has("state") || q.Has("user") || q.Has("since") || q.Has("status") {
		h.adminRunDebugListRuns(w, r)
		return
	}
	rows, err := h.wsvc.ListActiveRunsAll(r.Context())
	if err != nil {
		slog.Error("admin list runs", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	common := make([]adminRunRow, 0, len(rows))
	for _, row := range rows {
		common = append(common, adminRunRow{
			Run: row.Run, RepoPath: row.RepoPath, WorkerName: row.WorkerName, OwnerEmail: row.OwnerEmail,
			ForgeType: row.ForgeType, IssueWebURL: row.IssueWebUrl, IssueTrackerProjectShort: row.IssueTrackerProjectShort, PriorityClass: row.PriorityClass,
			HasLivePlanCrossCheck: row.HasLivePlanCrossCheck, HasLiveCodeCrossCheck: row.HasLiveCodeCrossCheck,
		})
	}
	out := h.buildAdminRunList(r, common, false)
	h.overlayListDecorations(r.Context(), out)
	writeRunList(w, r, out)
}

// adminRunDebugListRuns serves GET /api/admin/runs with ?state=all[&user=<uuid>][&since=<RFC3339>][&status=a,b]
// (issue #4198): runs of every status, newest first, capped at adminRunDebugMaxRows with a
// truncated flag. It always serves the summary projection in a {runs, truncated} envelope,
// whatever ?view says. The predicate is checked before any validation, so a caller who may
// not debug learns nothing about which parameters were acceptable.
func (h *Handler) adminRunDebugListRuns(w http.ResponseWriter, r *http.Request) {
	actor, tokenID, ok := h.adminRunDebugActor(r)
	if !ok {
		httpx.Error(w, http.StatusForbidden, adminRunDebugRefusal)
		return
	}
	q := r.URL.Query()
	if q.Get("state") != "all" {
		httpx.Error(w, http.StatusBadRequest, "state must be 'all'")
		return
	}
	var ownerFilter *uuid.UUID
	if q.Has("user") {
		id, err := uuid.Parse(q.Get("user"))
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid user id")
			return
		}
		ownerFilter = &id
	}
	var since *time.Time
	if q.Has("since") {
		ts, err := time.Parse(time.RFC3339Nano, q.Get("since")) // also accepts plain RFC3339
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid since; use RFC3339")
			return
		}
		since = &ts
	}
	var statuses []string // nil = unfiltered
	if q.Has("status") {
		seen := map[string]bool{}
		for _, s := range strings.Split(q.Get("status"), ",") {
			if !apitypes.IsRunStatus(s) { // also rejects an empty element
				httpx.Error(w, http.StatusBadRequest, "invalid status")
				return
			}
			if !seen[s] {
				seen[s] = true
				statuses = append(statuses, s)
			}
		}
	}
	rows, err := h.wsvc.ListRunsAdminDebug(r.Context(), ownerFilter, since, statuses, adminRunDebugMaxRows+1)
	if err != nil {
		slog.Error("admin debug list runs", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	truncated := len(rows) > adminRunDebugMaxRows
	if truncated {
		rows = rows[:adminRunDebugMaxRows]
	}
	common := make([]adminRunRow, 0, len(rows))
	for _, row := range rows {
		common = append(common, adminRunRow{
			Run: row.Run, RepoPath: row.RepoPath, WorkerName: row.WorkerName, OwnerEmail: row.OwnerEmail,
			ForgeType: row.ForgeType, IssueWebURL: row.IssueWebUrl, IssueTrackerProjectShort: row.IssueTrackerProjectShort, PriorityClass: row.PriorityClass,
			HasLivePlanCrossCheck: row.HasLivePlanCrossCheck, HasLiveCodeCrossCheck: row.HasLiveCodeCrossCheck,
			HasAvailableCapture: row.HasAvailableCapture,
		})
	}
	items := h.buildAdminRunList(r, common, true)
	h.overlayListDecorations(r.Context(), items)
	summaries := make([]apitypes.RunSummaryItemDTO, 0, len(items))
	for _, item := range items {
		s := apitypes.RunSummaryOf(item)
		// The summary projection drops plan_md and preserved_patch; the debug listing also
		// withholds the lead's report text (report_md stays a null key, the summary shape).
		// Job is detail-only (runs_lifecycle.go), so no job result report rides a list row.
		s.ReportMd = nil
		summaries = append(summaries, s)
	}
	auditRunsListDebugRead(r, actor, tokenID, ownerFilter, since, statuses, len(summaries))
	httpx.JSON(w, http.StatusOK, apitypes.AdminRunsDebugDTO{Runs: summaries, Truncated: truncated, StatusFilter: statuses})
}

// buildAdminRunList decorates the admin rows into list items: plan-revising flag, the "now"
// line for non-terminal runs, extension cap and clock read once, owner email, forge type,
// issue URL, live cross-check presence and progress phase. withLanding also applies the
// capture-aware landing_state (issue #1418), as ListRuns does; the Agents-status path leaves
// it off so its output is unchanged.
func (h *Handler) buildAdminRunList(r *http.Request, rows []adminRunRow, withLanding bool) []apitypes.RunListItemDTO {
	runIDs := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		runIDs = append(runIDs, row.Run.ID)
	}
	// Plan-revise display flag, same best-effort contract as ListRuns (issue #750): the admin CLI
	// renders status through effectiveRunStatus(..., IsRevising), so without this a revising run
	// would show as awaiting_approval here while the owner's own list says "revising". Decoration
	// only: a failure logs and leaves every flag false.
	revising, err := h.wsvc.PlanRevisingForRuns(r.Context(), runIDs)
	if err != nil {
		slog.Error("plan revising states", "error", err)
		revising = nil
	}
	// PRD #1064 M2: the "now" line for the non-terminal runs on this page. Best-effort like the
	// revising decoration above.
	activeIDs := make([]uuid.UUID, 0, len(rows))
	for _, row := range rows {
		if !apitypes.IsTerminalRunStatus(row.Run.Status) {
			activeIDs = append(activeIDs, row.Run.ID)
		}
	}
	activity, err := h.wsvc.CurrentActivityForRuns(r.Context(), activeIDs)
	if err != nil {
		slog.Error("current activity", "error", err)
		activity = nil
	}

	// PRD #1189: read the extension cap and the clock ONCE per list response so every row's
	// budget_extension_cap_seconds and budget_used_seconds share one cap and one "now".
	extCap := h.runExtensionCapSeconds(r.Context())
	now := h.clock()
	out := make([]apitypes.RunListItemDTO, 0, len(rows))
	for _, row := range rows {
		email := row.OwnerEmail
		item := apitypes.RunListItemDTO{
			RunDTO:     runToDTO(row.Run, row.PriorityClass, h.cfg.RunTimeout, extCap, h.cfg.RunForgeUnreachableMaxParks, now, h.cfg.RunMaxRequeues),
			RepoPath:   row.RepoPath.String, // "" for a repo-less job run (PRD #1908)
			WorkerName: textPtrValue(row.WorkerName.Valid, row.WorkerName.String),
			OwnerEmail: &email,
		}
		// Admin overview carries no private harness comparison, even for an admin-owned run.
		item.ForgeType = row.ForgeType.String // "" for a repo-less job run; per-run MR/PR noun (PRD #65 D2)
		// PRD #411: the joined forge issue web URL, nil for issue-less/uncached runs.
		item.IssueWebURL = textPtrValue(row.IssueWebURL.Valid, row.IssueWebURL.String)
		stampRunIssueKey(&item.RunDTO, row.IssueTrackerProjectShort)
		applyRevising(&item.RunDTO, revising[row.Run.ID]) // nil map => false (issue #750)
		item.CurrentActivity = activity[row.Run.ID]       // nil map => null (PRD #1064)
		item.CrossCheckActive = crossCheckActive(row.HasLivePlanCrossCheck, row.HasLiveCodeCrossCheck)
		setProgressPhase(&item.RunDTO)
		if withLanding {
			item.LandingState = workersvc.DeriveLandingState(textPtrValue(row.Run.FailOrigin.Valid, row.Run.FailOrigin.String), row.Run.PreservedPatch.Valid, row.HasAvailableCapture)
		}
		out = append(out, item)
	}
	return out
}

// crossCheckActive maps the list query's two live-cross-check flags onto the list-only
// cross_check_active value (issue #4082): "plan" first, then "code", else nil (JSON null).
func crossCheckActive(plan, code bool) *string {
	var s string
	switch {
	case plan:
		s = "plan"
	case code:
		s = "code"
	default:
		return nil
	}
	return &s
}

// writeRunList writes the decorated run list. With ?view=summary (issue #2661) each row is
// projected through apitypes.RunSummaryOf, which drops plan_md, repo_agents,
// issue_description and preserved_patch; every other view value serves the full rows. Both
// handlers call it after all reads and decoration, so the two views cannot differ in rows
// or order, only in the keys per row.
func writeRunList(w http.ResponseWriter, r *http.Request, out []apitypes.RunListItemDTO) {
	if r.URL.Query().Get("view") == "summary" {
		summaries := make([]apitypes.RunSummaryItemDTO, 0, len(out))
		for _, item := range out {
			summaries = append(summaries, apitypes.RunSummaryOf(item))
		}
		httpx.JSON(w, http.StatusOK, map[string]any{"runs": summaries})
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"runs": out})
}

// overlayListDecorations applies the batched list decorations to a run list page: codex_account_action
// (PRD #1590 D6; one read covering only the page's codex_account_unavailable holds, none when the
// page has no such run) and queue_reason (PRD #3454; one read covering the page's queued runs).
// Best-effort like the other list decorations.
func (h *Handler) overlayListDecorations(ctx context.Context, items []apitypes.RunListItemDTO) {
	dtos := make([]*apitypes.RunDTO, 0, len(items))
	for i := range items {
		dtos = append(dtos, &items[i].RunDTO)
	}
	h.overlayCodexAccountActions(ctx, dtos...)
	h.overlayProviderNames(ctx, dtos...)
	h.overlayQueueReasons(ctx, dtos...)
	h.overlayRunForgeOriginCooldowns(ctx, dtos...)
	h.overlayRunPublicationIntents(ctx, dtos...)
}
