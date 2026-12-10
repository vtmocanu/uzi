package handler

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/schedsvc"
	"github.com/vtmocanu/uzi/api/internal/schedtmpl"
	"github.com/vtmocanu/uzi/api/internal/store"
)

// schedules_catalog.go holds the default-schedule catalog surface: catalog listing,
// enable/reset, the default-config patch path and its DTO/divergence helpers (PRD #1022 file split).

// ScheduleCatalog returns the builtin default-schedule catalog plus the caller's per-repo
// enablement state (GET /api/schedule-catalog, PRD #589 M2). The catalog is the same 6
// shipped entries on every request; the enablement list is owner-scoped.
func (h *Handler) ScheduleCatalog(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	entries := schedtmpl.Catalog()
	out := apitypes.ScheduleCatalogResponse{
		Entries:     make([]apitypes.CatalogEntryDTO, 0, len(entries)),
		Enablements: []apitypes.CatalogEnablementDTO{},
	}
	for _, j := range entries {
		out.Entries = append(out.Entries, catalogEntryDTO(j))
	}
	rows, err := h.q.ListEnabledDefaultsForUser(r.Context(), user.ID)
	if err != nil {
		slog.Error("list enabled defaults", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	for _, row := range rows {
		out.Enablements = append(out.Enablements, apitypes.CatalogEnablementDTO{
			RepoID:     row.RepoID.String(),
			Slug:       row.CatalogSlug.String,
			ScheduleID: row.ID.String(),
			Enabled:    row.Enabled,
		})
	}
	httpx.JSON(w, http.StatusOK, out)
}

// EnableCatalogSchedule enables a builtin default scheduled job on a repo the caller owns
// (POST /api/repos/{id}/schedule-catalog/{slug}, PRD #589 M2). It resolves the catalog job
// by {slug} (404 if unknown), computes next_fire_at from the job's cron+timezone, and
// inserts a default-origin row. The insert is idempotent per (user, repo, slug): a repeat
// enable inserts nothing and returns the existing row with 200 (the partial unique index
// backs the ON CONFLICT DO NOTHING).
func (h *Handler) EnableCatalogSchedule(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.repoForRequest(w, r)
	if !ok {
		return
	}
	// PRD 4173 D13: no schedule on a never-enabled repo.
	if refuseNeverEnabled(w, repo.AwaitingFirstEnable, repo.IssueSourceLocked) {
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	slug := chi.URLParam(r, "slug")
	job, ok := schedtmpl.BySlug(slug)
	if !ok {
		httpx.Error(w, http.StatusNotFound, "unknown catalog slug")
		return
	}
	// Optional body: a timezone override (issue #660). An empty/absent body decodes to
	// io.EOF and keeps the catalog zone (CLI/headless and older clients send none); a
	// present, valid IANA name overrides it so the first fire lands in the caller's detected
	// zone. Any other decode error is a malformed request (400).
	var req apitypes.EnableCatalogRequest
	if derr := httpx.DecodeJSONLimited(w, r, &req); derr != nil && !errors.Is(derr, io.EOF) {
		httpx.RespondDecodeError(w, derr, "invalid request body")
		return
	}
	tz := catalogTimezone(job)
	if override := strings.TrimSpace(req.Timezone); override != "" {
		// Reject the "Local" sentinel: time.LoadLocation("Local") succeeds and resolves to
		// the server's time.Local, which would make the schedule fire in the deployment's
		// zone instead of a real IANA one. Any other invalid name fails LoadLocation below.
		if override == "Local" {
			httpx.Error(w, http.StatusBadRequest, "invalid timezone")
			return
		}
		if _, lerr := time.LoadLocation(override); lerr != nil {
			httpx.Error(w, http.StatusBadRequest, "invalid timezone")
			return
		}
		tz = override
	}
	// Repeat enable returns the stored row before validating a new catalog
	// configuration against settings that may have changed since its creation.
	slugText := pgtype.Text{String: slug, Valid: true}
	existing, err := h.q.GetDefaultScheduleForRepoSlug(r.Context(), store.GetDefaultScheduleForRepoSlugParams{
		UserID: user.ID, RepoID: repo.ID, CatalogSlug: slugText,
	})
	if err == nil {
		httpx.JSON(w, http.StatusOK, h.scheduleDTOWithLabel(r.Context(), existing, repo.PathWithNamespace))
		return
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		slog.Error("enable default schedule: fetch existing", "slug", slug, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if status, msg := h.validateScheduleRemoval(r.Context(), apitypes.ScheduleRequest{Target: job.Target, Timing: "recurring", Labels: job.Labels, RemoveLabelOnDispatch: &job.RemoveLabelOnDispatch}, job.SelectorKind); status != 0 {
		httpx.Error(w, status, msg)
		return
	}
	next, err := schedsvc.NextFire(job.Cron, tz, h.clock())
	if err != nil {
		slog.Error("enable default schedule: next fire", "slug", slug, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "could not compute the next fire time")
		return
	}
	s, err := h.q.CreateDefaultSchedule(r.Context(), store.CreateDefaultScheduleParams{
		UserID:                user.ID,
		RepoID:                repo.ID,
		Target:                job.Target,
		CatalogSlug:           slugText,
		CronExpr:              pgtype.Text{String: job.Cron, Valid: true},
		Timezone:              tz,
		NextFireAt:            pgtype.Timestamptz{Time: next, Valid: true},
		AutoApprove:           job.AutoApprove,
		WaitOnLimit:           schedtmpl.WaitOnLimit,
		MaxIssues:             catalogMaxIssues(job),
		RemoveLabelOnDispatch: job.RemoveLabelOnDispatch,
		CapacityLimit:         catalogCapacity(job.CapacityLimit),
		CapacityRoomNeeded:    catalogCapacity(job.CapacityRoomNeeded),
		Model:                 catalogModel(job),
		OutputMode:            catalogOutputMode(job),
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// ON CONFLICT DO NOTHING inserted nothing: the owner already enabled this job on
			// this repo. Return the existing row (idempotent enable, 200).
			existing, gerr := h.q.GetDefaultScheduleForRepoSlug(r.Context(), store.GetDefaultScheduleForRepoSlugParams{
				UserID:      user.ID,
				RepoID:      repo.ID,
				CatalogSlug: slugText,
			})
			if gerr != nil {
				slog.Error("enable default schedule: fetch existing", "slug", slug, "error", gerr)
				httpx.Error(w, http.StatusInternalServerError, "internal error")
				return
			}
			httpx.JSON(w, http.StatusOK, h.scheduleDTOWithLabel(r.Context(), existing, repo.PathWithNamespace))
			return
		}
		if writeIfNeverEnabled(w, err) {
			return
		}
		slog.Error("enable default schedule", "slug", slug, "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	httpx.JSON(w, http.StatusCreated, h.scheduleDTOWithLabel(r.Context(), s, repo.PathWithNamespace))
}

// ResetSchedule restores a default-origin schedule's editable fields to the builtin
// catalog defaults and clears its customized flag (POST /api/schedules/{id}/reset, PRD
// #589 M2). Owner-scoped; a user-origin row is a 409 (nothing to reset to). A schedule
// whose catalog entry has since been removed is a 422.
func (h *Handler) ResetSchedule(w http.ResponseWriter, r *http.Request) {
	user, id, ok := h.scheduleParam(w, r)
	if !ok {
		return
	}
	cur, err := h.q.GetRunScheduleForUser(r.Context(), store.GetRunScheduleForUserParams{ID: id, UserID: user.ID})
	if err != nil {
		httpx.Error(w, http.StatusNotFound, "schedule not found")
		return
	}
	if cur.Origin != "default" {
		httpx.Error(w, http.StatusConflict, "only a default schedule can be reset")
		return
	}
	job, ok := schedtmpl.BySlug(cur.CatalogSlug.String)
	if !ok {
		httpx.Error(w, http.StatusUnprocessableEntity, "this schedule's catalog entry no longer exists")
		return
	}
	// A reset of a ci_watch default rewrites its selectors and run flags, so it takes the
	// same schedule row lock every fire transition takes, in one transaction (PRD #2865).
	qw := h.q
	var lock *scheduleConfigLock
	if cur.Target == "ci_watch" || job.Target == "ci_watch" {
		var locked store.RunSchedule
		lock, locked, ok = h.lockScheduleForConfig(w, r.Context(), user.ID, id)
		if !ok {
			return
		}
		defer lock.rollback()
		qw = lock.q
		if locked.Origin != "default" || locked.CatalogSlug != cur.CatalogSlug {
			httpx.Error(w, http.StatusConflict, "the schedule changed; retry the reset")
			return
		}
	}
	if status, msg := h.validateScheduleRemoval(r.Context(), apitypes.ScheduleRequest{Target: job.Target, Timing: "recurring", Labels: job.Labels, RemoveLabelOnDispatch: &job.RemoveLabelOnDispatch}, job.SelectorKind); status != 0 {
		httpx.Error(w, status, msg)
		return
	}
	tz := catalogTimezone(job)
	next, err := schedsvc.NextFire(job.Cron, tz, h.clock())
	if err != nil {
		slog.Error("reset default schedule: next fire", "schedule", id.String(), "error", err)
		httpx.Error(w, http.StatusInternalServerError, "could not compute the next fire time")
		return
	}
	s, err := qw.ResetDefaultSchedule(r.Context(), store.ResetDefaultScheduleParams{
		CronExpr:              pgtype.Text{String: job.Cron, Valid: true},
		Timezone:              tz,
		Model:                 catalogModel(job),
		AutoApprove:           job.AutoApprove,
		WaitOnLimit:           schedtmpl.WaitOnLimit,
		MaxIssues:             catalogMaxIssues(job),
		RemoveLabelOnDispatch: job.RemoveLabelOnDispatch,
		CapacityLimit:         catalogCapacity(job.CapacityLimit),
		CapacityRoomNeeded:    catalogCapacity(job.CapacityRoomNeeded),
		OutputMode:            catalogOutputMode(job),
		NextFireAt:            pgtype.Timestamptz{Time: next, Valid: true},
		ID:                    id,
		UserID:                user.ID,
	})
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			httpx.Error(w, http.StatusNotFound, "schedule not found")
			return
		}
		slog.Error("reset default schedule", "schedule", id.String(), "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	if lock != nil {
		if err := lock.commit(r.Context()); err != nil {
			slog.Error("commit schedule reset", "schedule", id.String(), "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
	}
	httpx.JSON(w, http.StatusOK, h.scheduleDTOWithLabel(r.Context(), s, h.repoPathFor(r.Context(), s)))
}

// patchDefaultScheduleConfig applies a config PATCH to a default-origin schedule (PRD #589
// M2). Only the catalog-inherited editable fields (cron_expr, timezone, model, auto_approve,
// wait_on_limit, and — for a sweep — max_issues) may be edited; prompt/labels/target/repo/
// timing are catalog-owned and a request touching them is a 400. Guidance is catalog-owned
// for issue/self_improve defaults but owner-editable for a PROMPT default (issue #662: it
// overlays the catalog prompt at fire time) and for a SWEEP default (issue #675: an owner
// OVERLAY composed onto the baked catalog guidance at fire time — the baked value stays
// catalog-owned and is surfaced read-only as BakedGuidance). The editable overlay takes
// replace-semantics under an 8 KiB cap. It recomputes next_fire_at, recomputes the customized flag (any editable field
// diverging from the catalog default OR the row was already customized), and persists via
// UpdateRunSchedule keeping the catalog-owned columns NULL. It writes the HTTP error itself
// and returns done=false on any failure; on success it returns the updated row and done=true.
func (h *Handler) patchDefaultScheduleConfig(w http.ResponseWriter, r *http.Request, qw *store.Queries, user store.User, id uuid.UUID, cur store.RunSchedule, req apitypes.ScheduleRequest) (store.RunSchedule, bool) {
	// Owner-guidance overlay (issue #662, extended by issue #675): a DEFAULT PROMPT job
	// carries owner-editable guidance appended to the catalog-resolved prompt at fire time,
	// and a DEFAULT SWEEP job carries an owner OVERLAY composed onto the baked catalog
	// guidance at fire time — so guidance is NOT catalog-owned for a prompt or sweep default.
	// Issue/self_improve defaults keep guidance catalog-owned (locked). All the other fields
	// stay catalog-owned for every target.
	guidanceEditable := cur.Target == "prompt" || cur.Target == "sweep" || cur.Target == "ci_watch"
	if req.Prompt != "" || req.Labels != nil || (!guidanceEditable && req.Guidance != nil) || req.Target != "" ||
		req.RepoID != "" || req.IssueIID != nil || req.Timing != "" || req.RunAt != nil {
		locked := "prompt, labels, guidance, target, timing and repo"
		if guidanceEditable {
			locked = "prompt, labels, target, timing and repo"
		}
		httpx.Error(w, http.StatusBadRequest, "a default schedule's "+locked+" are catalog-owned and cannot be edited")
		return store.RunSchedule{}, false
	}
	if guidanceEditable && req.Guidance != nil && len(*req.Guidance) > MaxGuidanceBytes {
		httpx.Error(w, http.StatusUnprocessableEntity, "guidance is too large")
		return store.RunSchedule{}, false
	}

	// ci_workflows (PRD #2865) is an owner-editable selector list on a ci_watch default,
	// not catalog-owned. Absent keeps the stored list; null or [] clears it to "all
	// workflows"; any other target rejects a non-empty list.
	ciWorkflows := cur.CiWorkflows
	if req.CIWorkflows.Present {
		clean, status, msg := normalizeCIWorkflows(req.CIWorkflows.Value)
		if status != 0 {
			httpx.Error(w, status, msg)
			return store.RunSchedule{}, false
		}
		if cur.Target != "ci_watch" && len(clean) > 0 {
			httpx.Error(w, http.StatusBadRequest, "ci_workflows is only valid for a ci_watch schedule")
			return store.RunSchedule{}, false
		}
		ciWorkflows = ciWorkflowsColumn(apitypes.ScheduleRequest{Target: cur.Target, CIWorkflows: apitypes.OptionalCIWorkflows{Present: true, Value: clean}})
	}

	ciArtifacts := cur.CiArtifacts
	if req.CIArtifacts.Present {
		clean, status, msg := normalizeCIArtifacts(req.CIArtifacts.Value)
		if status != 0 {
			httpx.Error(w, status, msg)
			return store.RunSchedule{}, false
		}
		if cur.Target != "ci_watch" && len(clean) > 0 {
			httpx.Error(w, http.StatusBadRequest, "ci_artifacts is only valid for a ci_watch schedule")
			return store.RunSchedule{}, false
		}
		ciArtifacts = ciArtifactsColumn(apitypes.ScheduleRequest{Target: cur.Target, CIArtifacts: apitypes.OptionalCIArtifacts{Present: true, Value: clean}})
	}

	capacityReq := req
	capacityReq.Target, capacityReq.Timing = cur.Target, cur.Timing
	capacityReq.CapacityLimit, capacityReq.CapacityRoomNeeded = mergeScheduleCapacity(cur, req)
	selector := schedtmpl.SelectorLabel
	if job, ok := schedtmpl.BySlug(cur.CatalogSlug.String); ok {
		selector = job.SelectorKind
	}
	if status, msg := validateScheduleCapacity(capacityReq, selector); status != 0 {
		httpx.Error(w, status, msg)
		return store.RunSchedule{}, false
	}
	remove := cur.RemoveLabelOnDispatch
	if req.RemoveLabelOnDispatch != nil {
		remove = *req.RemoveLabelOnDispatch
	}
	removalReq := apitypes.ScheduleRequest{Target: cur.Target, Timing: cur.Timing, RemoveLabelOnDispatch: &remove}
	if job, ok := schedtmpl.BySlug(cur.CatalogSlug.String); ok {
		removalReq.Labels = job.Labels
	}
	if status, msg := h.validateScheduleRemovalOn(r.Context(), qw, removalReq, selector); status != 0 {
		httpx.Error(w, status, msg)
		return store.RunSchedule{}, false
	}
	capacityLimit, capacityRoomNeeded := capacityColumn(capacityReq.CapacityLimit), capacityColumn(capacityReq.CapacityRoomNeeded)
	cron := cur.CronExpr.String
	if req.CronExpr != "" {
		cron = req.CronExpr
	}
	tz := cur.Timezone
	if req.Timezone != "" {
		tz = strings.TrimSpace(req.Timezone)
	}
	if tz == "" {
		tz = "UTC"
	}
	if err := schedsvc.ValidateCron(cron); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid cron expression")
		return store.RunSchedule{}, false
	}
	if _, err := time.LoadLocation(tz); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid timezone")
		return store.RunSchedule{}, false
	}

	model := cur.Model
	if req.Model != nil {
		normalized, err := agenttmpl.ValidateModel(*req.Model)
		if err != nil {
			httpx.Error(w, http.StatusBadRequest, "model: "+err.Error())
			return store.RunSchedule{}, false
		}
		if normalized == "" {
			model = pgtype.Text{}
		} else {
			model = pgtype.Text{String: normalized, Valid: true}
		}
	}

	// output_mode (PRD #929 M1) is an owner-editable run option on a PROMPT default (it is
	// prompt-only), NOT catalog-owned — so it is absent from the reject block above. It uses
	// keep-on-nil like model: an omitted value keeps the stored mode. A set value is enum-checked
	// (mr/issues) and, for a non-prompt default, rejected (422 — output is a proposal channel a
	// sweep/self_improve default does not have). A blank clears it back to NULL = inherit.
	outputMode := cur.OutputMode
	if req.OutputMode != nil {
		if cur.Target != "prompt" {
			httpx.Error(w, http.StatusUnprocessableEntity, "output_mode is only valid for a prompt schedule")
			return store.RunSchedule{}, false
		}
		switch strings.TrimSpace(*req.OutputMode) {
		case "":
			outputMode = pgtype.Text{}
		case schedtmpl.OutputModeMR, schedtmpl.OutputModeIssues:
			outputMode = pgtype.Text{String: strings.TrimSpace(*req.OutputMode), Valid: true}
		default:
			httpx.Error(w, http.StatusBadRequest, "output_mode must be one of: mr, issues")
			return store.RunSchedule{}, false
		}
	}

	autoApprove := cur.AutoApprove
	if req.AutoApprove != nil {
		autoApprove = *req.AutoApprove
	}
	// Item 2 (PRD #590 follow-up): a self_improve run is always auto-approved
	// (CreateSelfImproveRun hardcodes auto_approve=true, selfimprove.sql); force the schedule's
	// stored flag true regardless of the request so the DTO/modal never misrepresent it as
	// manual-approve. The catalog default is auto_approve=true, so this keeps the row from
	// spuriously flagging customized.
	if cur.Target == "self_improve" {
		autoApprove = true
	}
	waitOnLimit := cur.WaitOnLimit
	if req.WaitOnLimit != nil {
		waitOnLimit = *req.WaitOnLimit
	}

	// mr_rework (PRD #841) uses replace-semantics like mergeSchedule's mr_rework and
	// max_issues/guidance/model: the config PATCH rewrites the whole row (enabled-only is
	// short-circuited by onlyEnabled), so a null mr_rework_enabled must reach the DB as
	// NULL = inherit (D5). It is the tri-state *bool, so nil clears to inherit (unlike
	// wait_on_limit, a plain bool that keeps-on-nil). defaultEditableDiverges then
	// recomputes customized = false when the override returns to the nil/inherit baseline.
	mrRework := optBoolToPgtype(req.MrReworkEnabled)

	// max_issues is meaningful only for a sweep default; a prompt default keeps it NULL. For
	// a sweep it takes replace-semantics from the request (the web sends the full editable
	// config), same as the user path — an omitted value clears it to unlimited.
	maxIssues := pgtype.Int4{}
	if cur.Target == "sweep" {
		if req.MaxIssues != nil {
			if *req.MaxIssues <= 0 {
				httpx.Error(w, http.StatusBadRequest, "max_issues must be a positive integer")
				return store.RunSchedule{}, false
			}
			if *req.MaxIssues > MaxSweepIssues {
				httpx.Error(w, http.StatusBadRequest, fmt.Sprintf("max_issues must not exceed %d (leave it unset for unlimited)", MaxSweepIssues))
				return store.RunSchedule{}, false
			}
			maxIssues = pgtype.Int4{Int32: int32(*req.MaxIssues), Valid: true}
		}
	}

	next, err := schedsvc.NextFire(cron, tz, h.clock())
	if err != nil {
		httpx.Error(w, http.StatusBadRequest, "could not compute the next fire time")
		return store.RunSchedule{}, false
	}

	// PRD #1429 M4a: presence-aware harness pin on a DEFAULT-origin config PATCH, the SAME
	// seed-and-keep/enum-validate as the user path. It is an owner-editable run option (not
	// catalog-owned), so it is absent from the catalog-owned reject block above. Resolved
	// BEFORE the credential override below so an explicit harness in the SAME request is what
	// the override's effective-harness read sees.
	harness := cur.Harness
	harnessCols, harnessOK := h.resolveScheduleHarness(w, req)
	if !harnessOK {
		return store.RunSchedule{}, false
	}
	if !harnessCols.keep {
		harness = harnessCols.value
	}
	draft := scheduleWithHarness(cur, harnessCols)
	draft.Model = model
	if req.OverrideSubagentModel != nil {
		draft.OverrideSubagentModel = *req.OverrideSubagentModel
	}
	checkStored := harness != cur.Harness || (req.Model != nil && model != cur.Model) ||
		req.CredentialOverride.Present || draft.OverrideSubagentModel != cur.OverrideSubagentModel
	provider, providerOK := h.resolveScheduleProvider(w, r, qw, draft, req, checkStored)
	if !providerOK {
		return store.RunSchedule{}, false
	}
	draft = applyScheduleProvider(draft, provider)
	if provider.engine != "" {
		draft.Harness = pgtype.Text{String: string(provider.engine), Valid: true}
	}
	// PRD #1247 M6: presence-aware credential override on a DEFAULT-origin config PATCH, the
	// SAME validate/persist as the user path — OMITTED seeds-and-keeps the row's columns (an
	// unrelated retime/model edit must not clear the override), PRESENT validates against the
	// row's lane + effective harness (post this edit's pin, if any) and writes the resolved
	// columns. It is an owner-editable run option (not catalog-owned), so it is absent from
	// the catalog-owned reject block above.
	credMode := cur.CredentialOverrideMode
	credSecret := cur.CredentialOverrideSecretID
	credCols, credOK := h.resolveScheduleCredentialOverride(w, r.Context(), qw, user.ID, draft, cur.Target, req)
	if !credOK {
		return store.RunSchedule{}, false
	}
	if !credCols.keep {
		credMode = credCols.mode
		credSecret = credCols.secretID
	}

	// Guidance replace-semantics (issue #662, #675), scoped to a prompt or sweep default. The
	// persisted column holds the owner OVERLAY (a prompt catalog job carries no guidance; a
	// sweep default's baked guidance stays catalog-owned and is never stored here), so any
	// persisted non-empty owner guidance is a divergence. Empty/whitespace clears it back to
	// NULL (an exact-restore un-customizes). For issue/self_improve defaults guidance stays
	// NULL — catalog-owned.
	guidance := pgtype.Text{}
	if guidanceEditable && req.Guidance != nil && strings.TrimSpace(*req.Guidance) != "" {
		guidance = pgtype.Text{String: *req.Guidance, Valid: true}
	}

	// override_subagent_model is a run option (not a catalog field), owner-editable on a
	// default (issue #691). It takes replace-semantics from the request like the other run
	// options — an omitted value keeps the stored one. Its catalog baseline is always false,
	// so any toggled-on value OR-s into customized (see the recompute below).
	ov := cur.OverrideSubagentModel
	if req.OverrideSubagentModel != nil {
		ov = *req.OverrideSubagentModel
	}

	// customized latches on divergence but the reset endpoint clears it; a patch that puts
	// every editable field back to the catalog default also clears it (recomputed fresh, not
	// OR-ed with a stale true — Reset and an exact-restore patch both un-customize).
	customized := false
	if job, ok := schedtmpl.BySlug(cur.CatalogSlug.String); ok {
		customized = defaultEditableDiverges(job, cron, tz, model, autoApprove, waitOnLimit, mrRework, maxIssues, outputMode, remove, capacityLimit, capacityRoomNeeded)
	} else {
		// Catalog entry gone: cannot compare, so preserve the stored flag rather than guess.
		customized = cur.Customized
	}
	// Owner guidance is not one of defaultEditableDiverges' inputs (its signature is
	// unchanged); OR-in its divergence for a prompt or sweep default. The stored column holds
	// only the owner overlay (the baked value is never compared), so any persisted non-empty
	// overlay diverges — and clearing it back to empty leaves guidance.Valid false, so an
	// exact-restore still un-customizes. A sweep default with a NULL overlay is therefore not
	// falsely "customized".
	if guidanceEditable {
		customized = customized || guidance.Valid
	}
	// override_subagent_model is a run option (not a catalog field, so not in
	// defaultEditableDiverges' inputs); its catalog baseline is always false, so any
	// toggled-on value diverges (issue #691). Mirrors the guidance precedent above.
	customized = customized || ov
	// credential_override (PRD #1247 M6) is a run option, not a catalog field: its catalog
	// baseline is inherit (NULL), so any stored override mode (pinned/auto/default) diverges =
	// customized. A cleared/inherit override (mode NULL) does not, so an exact-restore
	// un-customizes. Mirrors the override_subagent_model / guidance precedents above.
	customized = customized || credMode.Valid
	// harness (PRD #1429 M4a) is likewise a run option, not a catalog field: its catalog
	// baseline is no pin (NULL), so any stored pin diverges = customized. A cleared pin does
	// not, so an exact-restore un-customizes. Mirrors credential_override's precedent above.
	customized = customized || harness.Valid || provider.mode.Valid
	// ci_workflows (PRD #2865): the catalog baseline is "watch every workflow" (NULL), so any
	// stored selector list diverges; clearing it un-customizes.
	customized = customized || len(ciWorkflowsFromColumn(ciWorkflows)) > 0 || len(ciArtifactsFromColumn(ciArtifacts)) > 0

	final, err := qw.UpdateRunSchedule(r.Context(), store.UpdateRunScheduleParams{
		CiWorkflows:                ciWorkflows,
		CiArtifacts:                ciArtifacts,
		Target:                     cur.Target,
		RepoID:                     cur.RepoID,
		IssueIid:                   pgtype.Int8{},
		Labels:                     nil,
		Prompt:                     pgtype.Text{},
		Timing:                     "recurring",
		CronExpr:                   pgtype.Text{String: cron, Valid: true},
		RunAt:                      pgtype.Timestamptz{},
		Timezone:                   tz,
		NextFireAt:                 pgtype.Timestamptz{Time: next, Valid: true},
		AutoApprove:                autoApprove,
		WaitOnLimit:                waitOnLimit,
		MrReworkEnabled:            mrRework,
		MaxIssues:                  maxIssues,
		RemoveLabelOnDispatch:      remove,
		CapacityLimit:              capacityLimit,
		CapacityRoomNeeded:         capacityRoomNeeded,
		Guidance:                   guidance,
		Model:                      model,
		OutputMode:                 outputMode,
		OverrideSubagentModel:      ov,
		Harness:                    harness,
		ProviderChoiceMode:         provider.mode,
		ProviderChoiceID:           provider.id,
		CredentialOverrideMode:     credMode,
		CredentialOverrideSecretID: credSecret,
		Customized:                 customized,
		ID:                         id,
		UserID:                     user.ID,
	})
	if err != nil {
		slog.Error("update default run schedule", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return store.RunSchedule{}, false
	}
	return final, true
}

// catalogEntryDTO maps a builtin default job to its wire view (PRD #589 M2). auto_approve
// is the job's own default (absent frontmatter means true); wait_on_limit is the fixed
// schedtmpl run flag.
func catalogEntryDTO(j schedtmpl.DefaultJob) apitypes.CatalogEntryDTO {
	return apitypes.CatalogEntryDTO{
		Slug:                  j.Slug,
		Name:                  j.Name,
		Description:           j.Description,
		Target:                j.Target,
		Cron:                  j.Cron,
		Timezone:              catalogTimezone(j),
		Model:                 j.Model,
		OutputMode:            catalogEntryOutputMode(j),
		Prompt:                j.Prompt,
		SelectorKind:          j.SelectorKind,
		Labels:                j.Labels,
		Guidance:              j.Guidance,
		MaxIssues:             j.MaxIssues,
		RemoveLabelOnDispatch: j.RemoveLabelOnDispatch,
		CapacityLimit:         catalogCapacityDTO(j.CapacityLimit),
		CapacityRoomNeeded:    catalogCapacityDTO(j.CapacityRoomNeeded),
		AutoApprove:           j.AutoApprove,
		WaitOnLimit:           schedtmpl.WaitOnLimit,
	}
}

// catalogCapacityDTO maps an absent catalog capacity to JSON null.
func catalogCapacityDTO(n int) *int {
	if n == 0 {
		return nil
	}
	return &n
}

func catalogCapacity(n int) pgtype.Int4 {
	if n >= 1 && n <= 50 {
		return pgtype.Int4{Int32: int32(n), Valid: true}
	}
	return pgtype.Int4{}
}

// catalogTimezone returns the catalog default when the job leaves its zone blank.
func catalogTimezone(j schedtmpl.DefaultJob) string {
	if strings.TrimSpace(j.Timezone) == "" {
		return schedtmpl.DefaultTimezone
	}
	return j.Timezone
}

// catalogMaxIssues maps a job's max_issues to the nullable store column: set only for a
// sweep with a positive value, NULL (unlimited) otherwise — mirroring maxIssuesColumn.
func catalogMaxIssues(j schedtmpl.DefaultJob) pgtype.Int4 {
	// MaxIssues is bounded to (0, math.MaxInt32] just above so the int32 narrowing is
	// provably in range for both integer-conversion analyzers (gosec G115 / CodeQL
	// go/incorrect-integer-conversion); no nolint is needed once the bound is explicit.
	if j.Target == "sweep" && j.MaxIssues > 0 && j.MaxIssues <= math.MaxInt32 {
		return pgtype.Int4{Int32: int32(j.MaxIssues), Valid: true}
	}
	return pgtype.Int4{}
}

// catalogModel maps a job's model override to the nullable store column: NULL (inherit the
// owner default) when the catalog leaves it blank.
func catalogModel(j schedtmpl.DefaultJob) pgtype.Text {
	if strings.TrimSpace(j.Model) != "" {
		return pgtype.Text{String: j.Model, Valid: true}
	}
	return pgtype.Text{}
}

// catalogOutputMode maps a job's output mode to the nullable store column for SEEDING a
// default row (PRD #929 M1): the RESOLVED value ("mr"/"issues") for a prompt job — stored
// explicitly like catalogModel seeds model, so Reset and the customized recompute compare
// against a concrete stored value — and NULL for a non-prompt job (output mode is prompt-only).
func catalogOutputMode(j schedtmpl.DefaultJob) pgtype.Text {
	if j.Target == "prompt" {
		return pgtype.Text{String: j.OutputMode(), Valid: true}
	}
	return pgtype.Text{}
}

// catalogEntryOutputMode is the DTO view of a job's output mode (PRD #929 M1): the resolved
// "mr"/"issues" for a prompt entry, "" for a non-prompt entry (which carries no output mode).
func catalogEntryOutputMode(j schedtmpl.DefaultJob) string {
	if j.Target == "prompt" {
		return j.OutputMode()
	}
	return ""
}

// defaultEditableDiverges reports whether a default row's editable fields differ from the
// catalog defaults (PRD #589 M2). It compares the editable run fields; the catalog-owned
// prompt/labels/guidance are excluded (they are never stored on the row). A blank catalog
// model and a NULL row model both mean "inherit", so they compare equal; a 0 catalog
// max_issues and a NULL row max_issues both mean "unlimited".
func defaultEditableDiverges(job schedtmpl.DefaultJob, cron, tz string, model pgtype.Text, autoApprove, waitOnLimit bool, mrRework pgtype.Bool, maxIssues pgtype.Int4, outputMode pgtype.Text, removeLabelOnDispatch bool, capacity ...pgtype.Int4) bool {
	if removeLabelOnDispatch != job.RemoveLabelOnDispatch {
		return true
	}
	baseline := []pgtype.Int4{catalogCapacity(job.CapacityLimit), catalogCapacity(job.CapacityRoomNeeded)}
	for i, c := range capacity {
		if i >= len(baseline) || c != baseline[i] {
			return true
		}
	}
	if cron != job.Cron {
		return true
	}
	jtz := job.Timezone
	if strings.TrimSpace(jtz) == "" {
		jtz = schedtmpl.DefaultTimezone
	}
	if tz != jtz {
		return true
	}
	rModel := ""
	if model.Valid {
		rModel = model.String
	}
	if strings.TrimSpace(rModel) != strings.TrimSpace(job.Model) {
		return true
	}
	if autoApprove != job.AutoApprove || waitOnLimit != schedtmpl.WaitOnLimit {
		return true
	}
	// mr_rework_enabled (PRD #841 M2, D5): the schedtmpl/catalog baseline is inherit
	// (nil), which for a nullable column is Valid=false. Nil-safe *bool comparison — an
	// unset row column equals the nil default, and ANY explicit override (Valid) diverges.
	if mrRework.Valid {
		return true
	}
	jMax := int32(0)
	// Bounded to (0, math.MaxInt32] so the int32 narrowing is provably in range for both
	// integer-conversion analyzers (gosec G115 / CodeQL go/incorrect-integer-conversion).
	if job.Target == "sweep" && job.MaxIssues > 0 && job.MaxIssues <= math.MaxInt32 {
		jMax = int32(job.MaxIssues)
	}
	rMax := int32(0)
	if maxIssues.Valid {
		rMax = maxIssues.Int32
	}
	if rMax != jMax {
		return true
	}
	// output_mode (PRD #929 M1): prompt-only. The catalog baseline is job.OutputMode()
	// ("mr"/"issues"); a NULL row column means "inherit the catalog default" and so equals
	// the baseline, while an explicit value diverges only when it differs from it. A
	// non-prompt default carries a NULL output_mode and job.OutputMode() would resolve a
	// blank Output to "mr", so guard on the prompt target to avoid a false divergence there.
	if job.Target == "prompt" {
		rOut := job.OutputMode()
		if outputMode.Valid && strings.TrimSpace(outputMode.String) != "" {
			rOut = outputMode.String
		}
		if rOut != job.OutputMode() {
			return true
		}
	}
	return false
}

// sparseScheduleCustomized compares the catalog baseline while preserving all
// other columns of a provider-only edit.
func sparseScheduleCustomized(s store.RunSchedule, provider scheduleProviderColumns) bool {
	if s.Origin != "default" {
		return s.Customized
	}
	if provider.mode.Valid || s.Harness.Valid || s.CredentialOverrideMode.Valid || s.OverrideSubagentModel ||
		s.Guidance.Valid || len(ciWorkflowsFromColumn(s.CiWorkflows)) > 0 || len(ciArtifactsFromColumn(s.CiArtifacts)) > 0 {
		return true
	}
	job, ok := schedtmpl.BySlug(s.CatalogSlug.String)
	if !ok {
		return s.Customized
	}
	return defaultEditableDiverges(job, s.CronExpr.String, s.Timezone, s.Model, s.AutoApprove, s.WaitOnLimit, s.MrReworkEnabled,
		s.MaxIssues, s.OutputMode, s.RemoveLabelOnDispatch, s.CapacityLimit, s.CapacityRoomNeeded)
}
