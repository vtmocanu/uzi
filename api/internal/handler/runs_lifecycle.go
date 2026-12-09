package handler

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"

	"github.com/vtmocanu/uzi/api/internal/agenttmpl"
	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/httpx"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/notifysvc"
	"github.com/vtmocanu/uzi/api/internal/runkind"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

// runs_lifecycle.go holds the run create/dispatch/get/messages/input HTTP handlers
// and the guard-role-excluded notification glue (PRD #1022 file split).

// runInputKinds is the accepted steering-input set (mirrors the DB CHECK).
var runInputKinds = map[string]bool{
	"follow_up": true, "approve_plan": true, "reject_plan": true, "cancel": true, "revise_plan": true,
	"answer": true, "stop": true, "scope": true, // PRD #634 M2: accept a scope directive (CLI verb is m5)
	"pause": true, "pause_cancel": true, // PRD #1190 M1: owner-only pause request / withdrawal (resume is /resume-now, not an /inputs kind)
	"extend": true, // PRD #1189 M1: owner-only wall-clock extension (server-only; served to the worker via budget_extension_seconds)
}

// -------------------------------------------------------------------------
// Runs (session-authenticated)
// -------------------------------------------------------------------------

// CreateRun queues an agent run from a card. The issue must be a cached PRD
// issue with a PRD link in a repo the user owns. The issue description is
// snapshotted from the forge (the source of truth) at queue time — the board
// never stores descriptions, so the browser has none to send, and fetching it
// here keeps the run self-contained and authoritative.
func (h *Handler) CreateRun(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.repoForRequest(w, r)
	if !ok {
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	var req struct {
		IssueIID int64 `json:"issue_iid"`
		// PRD #35 Decision 7: the per-run usage-limit opt-in, for CLI and API callers.
		// A POINTER, so "the caller said false" and "the caller said nothing" stay
		// distinct — a plain bool would make every existing client silently override
		// the user's own Settings default with false the moment this field shipped.
		// The web omits it and inherits the default: Start run stays one click (the user
		// ruled against a start-run modal on 2026-07-27), and the optional Run options
		// dialog (PRD #3250) carries harness, token, model and effort, not wait-on-limit.
		// The per-run toggle is PUT /api/runs/{id}/wait-on-limit.
		WaitOnLimit *bool `json:"wait_on_limit"`
		// PRD #841 M2: the per-run MR-rework override for CLI and API callers. A POINTER
		// so "the caller said false" and "the caller said nothing" stay distinct — nil
		// leaves the run inheriting the owner default live (D1), true/false stamp an
		// explicit override. The web omits it: Start run stays one click, and the optional
		// Run options dialog (PRD #3250) carries harness, token, model and effort, not MR
		// rework. The per-run toggle is PUT /api/runs/{id}/mr-rework.
		MrReworkEnabled *bool `json:"mr_rework_enabled"`
		// PRD #209 seeded plan: an externally-authored plan and its optional agent
		// roster. A POINTER so absence (an ordinary run planned from the issue) stays
		// distinct from an empty string (a blank plan, which createRun rejects 422). The
		// web board start button omits both; the CLI `uzi run create --plan-file` sets
		// them (M3).
		PlanMd         *string                   `json:"plan_md"`
		AgentSelection *workersvc.AgentSelection `json:"agent_selection"`
		// PRD #209 M4 staleness guard: the commit the plan was written against, and
		// whether a divergence should fail the run rather than warn. PlannedCommit is a
		// POINTER so its absence is distinct from an empty string. Both are meaningful
		// ONLY alongside a plan_md (they describe a seeded run), and RequireBase is
		// meaningful only alongside a PlannedCommit — rejected below otherwise. The web
		// board omits both; the CLI `uzi run create --planned-commit/--require-base` sets
		// them.
		PlannedCommit *string `json:"planned_commit"`
		RequireBase   bool    `json:"require_base"`
		// Force (issue #856): bypass ONLY the create-time open-MR dedup (a completed prior
		// run still owning an OPEN MR for this issue). A plain bool — absence means "do not
		// force" — and it never affects the active-run gate. The CLI `uzi run create --force`
		// sets it (m2); the web board start button omits it.
		Force bool `json:"force"`
		// PRD #1247 M2: the create-time per-run Anthropic credential choice. A POINTER so
		// its ABSENCE (the web board start button, the Slack/web chat start card, and any
		// pre-#1247 client) stays distinct from a present choice: nil ⇒ send no override ⇒
		// the run inherits the worker binding, byte-identical to today. When present, Mode
		// is one of pinned/auto/default/inherit and SecretID (a *string, so it is optional
		// and set only for a pinned choice) names the caller's own anthropic_token. The
		// choice is validated + resolved below through the one validator (D5/D9/D10); the
		// web start-dialog picker is M7 and schedule --token is M6.
		CredentialOverride *struct {
			Mode     string  `json:"mode"`
			SecretID *string `json:"secret_id"`
		} `json:"credential_override"`
		// PRD #1429 M2 (D2): the optional public harness selection, values claude|codex; absent ⇒
		// implicit D11 resolution. An invalid enum is a 400. The web start dialog picker is M4a and
		// the `uzi run create --harness` flag is M5; this handler accepts the field now.
		Harness  string  `json:"harness"`
		Provider *string `json:"provider"`
		// PRD #3250: the optional start-time model and reasoning effort. POINTERS so an absent
		// key stays distinct from a present one; unlike every other surface the values are NOT
		// trimmed (see validateRunStartOptions). Only this handler can produce a run_override.
		Model  *string `json:"model"`
		Effort *string `json:"effort"`
	}
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if req.IssueIID <= 0 {
		httpx.Error(w, http.StatusBadRequest, "issue_iid must be a positive integer")
		return
	}

	var plannedCommit string
	if req.PlannedCommit != nil {
		plannedCommit = *req.PlannedCommit
	}
	var seed *workersvc.SeededPlan
	var requested *workersvc.AgentSelection
	if req.PlanMd != nil {
		seed = &workersvc.SeededPlan{
			PlanMD:    *req.PlanMd,
			Selection: req.AgentSelection,
			// PRD #209 M4: the planned-against commit and the fail-on-divergence toggle.
			// Both ride only with a plan_md (rejected below otherwise).
			PlannedCommit: plannedCommit,
			RequireBase:   req.RequireBase,
		}
	} else if req.PlannedCommit != nil || req.RequireBase {
		// PRD #209 M4: a planned_commit / require_base with no plan_md is a confused
		// request — the staleness guard describes a seeded run, and there is none here.
		httpx.Error(w, http.StatusBadRequest, "planned_commit and require_base require plan_md")
		return
	} else {
		requested = req.AgentSelection
	}
	// require_base is meaningful only with a planned_commit to compare against — without
	// one the flag can never fire. Reject it rather than silently persist a guard that is
	// inert by construction (the CLI raises the same usage error before it gets here).
	if seed != nil && req.RequireBase && strings.TrimSpace(seed.PlannedCommit) == "" {
		httpx.Error(w, http.StatusBadRequest, "require_base requires planned_commit")
		return
	}

	// PRD #1429 M2 (D2): the optional harness enum. Absent ⇒ nil ⇒ implicit D11; an invalid enum is
	// a 400 before any forge round-trip or insert.
	explicit, harnessOK := parseHarnessParam(req.Harness)
	if !harnessOK {
		httpx.Error(w, http.StatusBadRequest, "harness must be one of claude, codex")
		return
	}

	// PRD #1429 M2 (D5): thread the RAW credential override (mode + optional secret id) down into
	// the create path. It is validated through the one validator against the D11-RESOLVED harness
	// INSIDE the create transaction (createRunAtomic) — not against a pre-transaction guess — so an
	// explicit-Claude request with a Codex default keeps a valid Anthropic override, and an
	// effective-Codex harness refuses it (422) with no run row and no forge write after the invalid
	// fact is known. The old pre-transaction createRunEffectiveHarness guesser is gone. Absent ⇒
	// nil ⇒ inherit the worker binding (the web board / chat start card path, unchanged).
	var rawOverride *workersvc.RawCredentialOverride
	if req.CredentialOverride != nil {
		var secretID *uuid.UUID
		if req.CredentialOverride.SecretID != nil {
			id, perr := uuid.Parse(strings.TrimSpace(*req.CredentialOverride.SecretID))
			if perr != nil {
				httpx.Error(w, http.StatusBadRequest, "credential_override.secret_id must be a valid uuid")
				return
			}
			secretID = &id
		}
		rawOverride = &workersvc.RawCredentialOverride{Mode: req.CredentialOverride.Mode, SecretID: secretID}
	}

	// PRD #3250: shape-check the start-time model/effort before any forge read (after the
	// credential-override parse above, so its malformed-secret_id 400 keeps precedence), then fast-fail an
	// explicit harness that cannot serve the model (D11 cannot fall back from an explicit one). The
	// authoritative check, on the harness the create resolves to, runs inside the create transaction.
	if msg := validateRunStartOptions(req.Model, req.Effort); msg != "" {
		httpx.Error(w, http.StatusBadRequest, msg)
		return
	}
	if req.Model != nil && explicit != nil && !workersvc.RunOverrideModelHonorable(*explicit, *req.Model) {
		h.writeModelIncompatible(w, &workersvc.ModelIncompatibleError{Model: *req.Model, Harness: *explicit})
		return
	}

	// The forge GetIssue snapshot, the uzi-label eligibility gate and the description
	// cap all live inside StartRunForUser (PRD #191 M1), shared with the Slack/web chat
	// start-run card.
	run, err := h.wsvc.StartRunForUser(r.Context(), user.ID, repo.ID, req.IssueIID, req.WaitOnLimit, req.MrReworkEnabled, req.Force, seed, requested, explicit, rawOverride, req.Model, req.Effort, req.Provider)
	if err != nil {
		h.writeStartRunError(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, h.createdRunBody(r.Context(), h.runDTO(r.Context(), run)))
}

// validateRunStartOptions is the pure shape step for the start-time model and effort (PRD #3250).
// Inputs are NOT trimmed: a present value is refused if empty, if it contains any whitespace
// (leading, trailing or interior), or if agenttmpl's validators reject the exact string. The
// validators trim, so a changed result also means whitespace. It returns the 400 message, or ""
// when both are well formed. Every other surface keeps trim-then-blank.
func validateRunStartOptions(model, effort *string) string {
	if model != nil {
		const blank = "model must not contain whitespace; omit it to use your default"
		if *model == "" || strings.IndexFunc(*model, unicode.IsSpace) >= 0 {
			return blank
		}
		m, err := agenttmpl.ValidateModel(*model)
		if err != nil {
			return err.Error()
		}
		if m != *model {
			return blank
		}
	}
	if effort != nil {
		const bad = "effort must be one of low, medium, high, xhigh, max"
		e, err := agenttmpl.ValidateEffort(*effort)
		if err != nil || e == "" || e != *effort {
			return bad
		}
	}
	return ""
}

// writeModelIncompatible writes the 422 for a run_override model the run's harness cannot serve,
// following the issue_has_open_mr / no_credential_for_harness precedent: a stable code and the
// resolved harness beside the complete, surface-neutral error text.
func (h *Handler) writeModelIncompatible(w http.ResponseWriter, e *workersvc.ModelIncompatibleError) {
	httpx.JSON(w, http.StatusUnprocessableEntity, map[string]any{
		"error":   e.Error(),
		"code":    "model_incompatible_with_harness",
		"harness": string(e.Harness),
	})
}

// parseHarnessParam parses the optional public harness enum (PRD #1429 M2, D2), shared by the
// manual issue-create handler and the chat start_run card. An empty/whitespace value means "no
// selection" ⇒ nil ⇒ implicit D11 resolution. A "claude"/"codex" value returns the typed harness.
// Anything else returns ok=false so the caller maps it to a 400. It does NOT resolve availability
// — an explicit-but-unusable harness is refused later (ErrNoCredentialForHarness → 422) so the
// enum-shape 400 and the credential 422 stay distinct.
func parseHarnessParam(raw string) (*workersvc.Harness, bool) {
	switch strings.TrimSpace(raw) {
	case "":
		return nil, true
	case string(workersvc.HarnessClaude):
		h := workersvc.HarnessClaude
		return &h, true
	case string(workersvc.HarnessCodex):
		h := workersvc.HarnessCodex
		return &h, true
	default:
		return nil, false
	}
}

// writeCredentialOverrideError maps the one validator's typed refusals to HTTP statuses
// (PRD #1247, D6/D9/D10). Shared by the create path (M2) and reused by run set-token (M4)
// and schedule create/edit (M6): the mapping lives in one place so the four override write
// surfaces cannot drift in how they classify the same refusal.
//
//   - ErrCredentialOverrideSecretNotFound     → 404 (foreign / deleted / wrong-kind id)
//   - ErrCredentialOverrideLaneNotSwitchable  → 409 (chat/judge/self_improve lane, D10)
//   - ErrCredentialOverrideHarnessUnsupported → 422 (codex effective harness, D9)
//   - ErrCredentialOverridePinnedNeedsSecret  → 400 (pinned with no id)
//   - ErrCredentialOverrideInvalidMode        → 400 (mode outside the closed set)
//   - ErrCredentialDisabled                   → 409 (a disabled token, PRD #1732 D5)
func (h *Handler) writeCredentialOverrideError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, workersvc.ErrCredentialDisabled):
		httpx.Error(w, http.StatusConflict, workersvc.ErrCredentialDisabled.Error())
	case errors.Is(err, workersvc.ErrCredentialOverrideSecretNotFound):
		httpx.Error(w, http.StatusNotFound, "credential override token not found")
	case errors.Is(err, workersvc.ErrCredentialOverrideLaneNotSwitchable):
		httpx.Error(w, http.StatusConflict, "this run's lane does not support a credential override")
	case errors.Is(err, workersvc.ErrCredentialOverrideProviderSource):
		// PRD #4320 D8: checked before the codex wording below, which it wraps.
		httpx.Error(w, http.StatusUnprocessableEntity, "a credential override is not supported while your source is a model provider")
	case errors.Is(err, workersvc.ErrCredentialOverrideHarnessUnsupported):
		httpx.Error(w, http.StatusUnprocessableEntity, "a credential override is not supported on the codex harness")
	case errors.Is(err, workersvc.ErrCredentialOverridePinnedNeedsSecret):
		httpx.Error(w, http.StatusBadRequest, "a pinned credential override requires a token")
	case errors.Is(err, workersvc.ErrCredentialOverrideInvalidMode):
		httpx.Error(w, http.StatusBadRequest, "credential override mode must be one of pinned, auto, default or inherit")
	default:
		slog.Error("resolve credential override", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
	}
}

// CreateTaskRunRequest is the POST /repos/{id}/task-runs body (PRD #400): the inline
// handoff context (reused as the run's issue_description), an optional source ref to
// branch from, and whether the worker should open an MR at the end. Context is
// required; the other two default to "branch from local HEAD" and "no MR".
type CreateTaskRunRequest struct {
	ContinuedIssueIID *int64 `json:"continued_issue_iid"`
	Context           string `json:"context"`
	BaseBranch        string `json:"base_branch"`
	OpenMr            bool   `json:"open_mr"`
	// Interactive asks that the worker keep the run alive after signal_done (--interactive,
	// PRD #517 M1), parking it in awaiting_followup to iterate conversationally rather than
	// terminating; wound down with 'uzi run stop'. Defaults false (a plain handoff).
	Interactive bool `json:"interactive"`
	// ReviewRequested asks that a diff-review run be auto-created when this task completes
	// (--review, PRD #400 M4a): the review clones the finished branch, diffs it, and posts
	// structured findings the CLI fetches. Defaults false (a plain handoff).
	ReviewRequested bool `json:"review_requested"`
	// ThenFixRequested asks that, after the auto-review completes with findings, a chained
	// fix run push fixes to the same branch (--then-fix, PRD #400 M5). It implies a review;
	// the CLI sends both flags. Defaults false.
	ThenFixRequested bool `json:"then_fix_requested"`
}

// CreateTaskRun queues a task/handoff run (PRD #400). Unlike CreateRun it takes no
// forge issue: a task is issue-less and repo-ful, carrying its inline instruction
// directly. The server names the branch (uzi/task/<run-id>) and the created-run
// response carries it (runToDTO maps Branch), which is exactly what the CLI needs to
// push local HEAD to the seeded branch.
func (h *Handler) CreateTaskRun(w http.ResponseWriter, r *http.Request) {
	repo, ok := h.repoForRequest(w, r)
	if !ok {
		return
	}
	user, _ := mw.UserFromContext(r.Context())
	var req CreateTaskRunRequest
	if err := httpx.DecodeJSON(r, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if strings.TrimSpace(req.Context) == "" {
		httpx.Error(w, http.StatusBadRequest, "context is required")
		return
	}
	run, err := h.wsvc.CreateTaskRun(r.Context(), user.ID, repo.ID, req.Context, req.BaseBranch, req.OpenMr, req.ReviewRequested, req.ThenFixRequested, req.Interactive, req.ContinuedIssueIID)
	if err != nil {
		h.writeStartRunError(w, r, err)
		return
	}
	httpx.JSON(w, http.StatusCreated, h.createdRunBody(r.Context(), h.runDTO(r.Context(), run)))
}

// DispatchTaskRun stamps a task run's dispatch gate (PRD #400 Decision 6): the CLI
// calls this AFTER it has pushed local HEAD to the run's uzi/task/<id> branch, which is
// the moment the run becomes claimable (ClaimRun gates task claimability on
// dispatched_at). Owner-scoped in the service; a run the caller does not own, a
// non-task run, or an already-dispatched run all map to 404 rather than confirming the
// run exists or re-broadcasting a claimable signal.
func (h *Handler) DispatchTaskRun(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	run, err := h.wsvc.DispatchTaskRun(r.Context(), user.ID, id)
	if err != nil {
		if errors.Is(err, workersvc.ErrRunNotFound) {
			httpx.Error(w, http.StatusNotFound, "run not found")
			return
		}
		slog.Error("dispatch task run", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"run": h.runDTO(r.Context(), run)})
}

// writeStartRunError maps the StartRunForUser* sentinels to an HTTP status + message.
// Shared by the board start button (CreateRun) and the chat start-run card
// (StartChatRun, PRD #191 M5) so both surfaces refuse an issue for the SAME reason with
// the SAME words — the PRD-gate hint especially, which names the instance's own labels.
func (h *Handler) writeStartRunError(w http.ResponseWriter, r *http.Request, err error) {
	// #66 D1 layer 2: the service-layer guardrail refused. 422 with the forge.go:191
	// body shape (error + violations) so the existing web 422 handling applies. Checked
	// before the switch because it carries a typed payload (the block-finding messages),
	// not just a status.
	var ge *workersvc.GuardrailBlockedError
	if errors.As(err, &ge) {
		httpx.JSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error":      "this run was refused: the bot can push or merge to the repo's default branch, or that could not be verified (main is never touched). Fix branch protection on the forge, then retry.",
			"violations": ge.Findings,
		})
		return
	}
	if writeProviderCreateRefusal(w, err) {
		return // PRD #4320: provider_source_unusable, provider_model_unmapped, provider_lane_unsupported, ...
	}
	if writeTerminalConsumerGateRefusal(w, err) {
		return // issue #4488: 503 + Retry-After (busy, retryable) or 409 (target run identity)
	}
	switch {
	case errors.Is(err, workersvc.ErrIssueProviderNotFound):
		httpx.ErrorReason(w, http.StatusNotFound, "provider not found", err.Error())
	case errors.Is(err, workersvc.ErrIssueProviderAmbiguous):
		httpx.ErrorReason(w, http.StatusConflict, "multiple visible providers have that name; use the provider UUID", err.Error())
	case errors.Is(err, workersvc.ErrIssueProviderModeUnsupported):
		httpx.ErrorReason(w, http.StatusConflict, "this provider uses an operator key", err.Error())
	case errors.Is(err, workersvc.ErrIssueProviderTokenConflict):
		httpx.ErrorReason(w, http.StatusUnprocessableEntity, "a vendor token cannot be used with a chosen provider", "credential_override_provider_source")
	case errors.Is(err, workersvc.ErrIssueProviderHarnessConflict):
		httpx.ErrorReason(w, http.StatusConflict, "the provider engine conflicts with the requested harness", err.Error())
	case errors.Is(err, workersvc.ErrHarnessLabelInvalid):
		httpx.ErrorReason(w, http.StatusConflict, "the issue has invalid or conflicting harness labels", err.Error())
	case errors.Is(err, workersvc.ErrHarnessLabelConflict):
		httpx.ErrorReason(w, http.StatusConflict, "the issue harness label conflicts with the provider engine", err.Error())
	case errors.Is(err, workersvc.ErrContinuedIssueNotFound):
		httpx.Error(w, http.StatusNotFound, err.Error())
	case errors.Is(err, workersvc.ErrContinuedIssueInvalid):
		httpx.Error(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, workersvc.ErrForgeBuild):
		slog.Error("start run: build forge for connection", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
	case errors.Is(err, workersvc.ErrForgeIssueRead):
		// err wraps the driver's already-redacted message.
		httpx.Error(w, http.StatusBadGateway, err.Error())
	case errors.Is(err, workersvc.ErrRepoNotFound):
		httpx.Error(w, http.StatusNotFound, "repo not found")
	case errors.Is(store.MapNeverEnabled(err), store.ErrRepoNeverEnabled):
		// PRD 4173 D13: the service gate, or the database guard's UZ413.
		writeNeverEnabled(w, err)
	case errors.Is(err, workersvc.ErrIssueNotFound):
		httpx.Error(w, http.StatusNotFound, "issue not found on this repo's board")
	case errors.Is(err, workersvc.ErrDescriptionTooLarge):
		httpx.Error(w, http.StatusUnprocessableEntity, "issue description is too large to run")
	case errors.Is(err, workersvc.ErrPlanTooLarge):
		httpx.Error(w, http.StatusUnprocessableEntity, "seeded plan is too large to run")
	case errors.Is(err, workersvc.ErrPlanEmpty):
		httpx.Error(w, http.StatusUnprocessableEntity, "seeded plan is empty")
	case errors.Is(err, workersvc.ErrPlanUnsafe):
		// issue #280: a seeded plan naming a bright-line recon target is refused
		// the ungated seeded fast-path. err.Error() carries the matched category
		// (a fixed planpolicy string, never plan text or a secret). Redirect to
		// the ordinary run flow, where the plan is reviewed at the approval gate.
		httpx.Error(w, http.StatusUnprocessableEntity, err.Error()+
			"; create it as an ordinary run so the plan is reviewed at the approval gate")
	case errors.Is(err, workersvc.ErrInvalidPlannedCommit):
		httpx.Error(w, http.StatusBadRequest, "planned_commit must be a hex commit sha of 7-64 characters")
	case errors.Is(err, workersvc.ErrInvalidSelection):
		httpx.Error(w, http.StatusBadRequest, "invalid agent selection: "+err.Error())
	case errors.Is(err, workersvc.ErrCreateExclusionsNeedPlan):
		httpx.Error(w, http.StatusBadRequest, err.Error())
	case errors.Is(err, workersvc.ErrNotPRDIssue):
		// PRD #764, widened by PRD #767: the single run-eligibility gate. An issue is
		// uzi's to run if it carries the uzi_label OR is assigned to the uzi-bot account
		// (assignment is the second eligibility signal). Tell the user either way to make
		// it eligible. A PRD link is no longer required, so this is the only eligibility
		// refusal.
		uziLabel, _ := h.settings.UziLabel(r.Context())
		httpx.Error(w, http.StatusUnprocessableEntity,
			fmt.Sprintf("this issue is not marked as uzi's work; add the %s label or assign it to uzi, then start the run", uziLabel))
	case errors.Is(err, workersvc.ErrTaskBaseBranchTooLong):
		// PRD #400: the optional base_branch exceeded its dedicated cap. A caller error
		// (a git ref cannot legitimately be this long) → 400.
		httpx.Error(w, http.StatusBadRequest, "base branch is too long")
	case errors.Is(err, workersvc.ErrTaskBranchUnsafe):
		// PRD #400 Decision 8: the create-time namespace/default-branch assertion
		// failed. The server names the branch uzi/task/<uuid> itself, so this is an
		// internal invariant violation, never a caller error — 500, logged.
		slog.Error("create task run: branch-safety assertion failed", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
	case errors.Is(err, workersvc.ErrOpenMRExists):
		// issue #856: distinct from the active-run 409. A machine-readable `code` +
		// structured `mr_iid` let the web compose its own confirm; `error` keeps the
		// full message (incl. the --force hint the CLI surfaces).
		body := map[string]any{"error": err.Error(), "code": "issue_has_open_mr"}
		var omErr *workersvc.OpenMRExistsError
		if errors.As(err, &omErr) {
			body["mr_iid"] = omErr.MRIID
		}
		httpx.JSON(w, http.StatusConflict, body)
	case errors.Is(err, workersvc.ErrActiveRunExists):
		httpx.Error(w, http.StatusConflict, "a run is already in progress for this issue")
	case errors.Is(err, workersvc.ErrBranchInUse):
		// Issue #1626: an active ci_fix OR mr_rework on agent/issue-<iid> holds the branch.
		httpx.Error(w, http.StatusConflict, "a CI-fix or MR-rework run is already working this issue's branch; cancel it before starting an issue run")
	case errors.Is(err, workersvc.ErrInvalidRunEffort):
		httpx.Error(w, http.StatusBadRequest, "effort must be one of low, medium, high, xhigh, max")
	case errors.Is(err, workersvc.ErrModelIncompatibleWithHarness):
		// PRD #3250: the run's resolved harness cannot serve the chosen run_override model.
		var mie *workersvc.ModelIncompatibleError
		if errors.As(err, &mie) {
			h.writeModelIncompatible(w, mie)
			return
		}
		slog.Error("start run: model incompatibility without detail", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
	case errors.Is(err, workersvc.ErrHarnessCredentialDisabled):
		// PRD #1732 D15: an explicit harness whose credentials are all disabled. Still the
		// stable no_credential_for_harness refusal (no run, no fallback), naming Settings.
		httpx.JSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": "the selected harness's credentials are all disabled; enable one in Settings",
			"code":  "no_credential_for_harness",
		})
	case errors.Is(err, workersvc.ErrCodexPoolUnavailable):
		httpx.JSON(w, http.StatusUnprocessableEntity, codexPoolUnavailableBody())
	case errors.Is(err, workersvc.ErrNoCredentialForHarness):
		// PRD #1429 M2 (D2): an EXPLICIT harness (request or pin) whose credential is unusable —
		// 422 with the stable no_credential_for_harness classification. Never falls back.
		httpx.JSON(w, http.StatusUnprocessableEntity, map[string]any{
			"error": "the selected harness has no usable credential",
			"code":  "no_credential_for_harness",
		})
	case errors.Is(err, workersvc.ErrNoUsableCredential):
		// D11 rule 5: neither harness has a usable credential and no explicit selection forces one.
		httpx.Error(w, http.StatusUnprocessableEntity, "no usable harness credential; add an Anthropic token or a Codex credential to run")
	case errors.Is(err, workersvc.ErrCredentialOverrideSecretNotFound),
		errors.Is(err, workersvc.ErrCredentialOverrideLaneNotSwitchable),
		errors.Is(err, workersvc.ErrCredentialOverrideHarnessUnsupported),
		errors.Is(err, workersvc.ErrCredentialOverridePinnedNeedsSecret),
		errors.Is(err, workersvc.ErrCredentialOverrideInvalidMode),
		errors.Is(err, workersvc.ErrCredentialDisabled):
		// PRD #1429 M2 (D5): the #1247 credential override is now validated INSIDE the create
		// transaction (StartRunForUser → createRunAtomic), so its typed refusals surface here.
		// Reuse the one mapping so the four override write surfaces stay consistent (422 for a
		// codex effective harness, 409/404/400 for the rest).
		h.writeCredentialOverrideError(w, err)
	default:
		slog.Error("start run", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
	}
}

// detailCrossCheckActive reuses the live probes mirrored by the list query. It is
// called only after GetRun's viewer gate, so the unscoped probes disclose nothing.
func (h *Handler) detailCrossCheckActive(ctx context.Context, run store.Run) (*string, error) {
	if h.q == nil { // unit handlers without a store have no live-check rows to read
		return nil, nil
	}
	if run.Status != "claimed" && run.Status != "running" {
		return nil, nil
	}
	if runkind.PlanCrossCheckable(run.Kind) && (run.PlanCrossCheckRequired || run.PlanCrossCheckGated) {
		plan, err := h.q.HasLivePlanCrossCheck(ctx, run.ID)
		if err != nil {
			return nil, err
		}
		if plan {
			return crossCheckActive(true, false), nil
		}
	}
	if run.Status != "running" || !run.CodeCrossCheckRequired || run.ReportOnly {
		return nil, nil
	}
	_, err := h.q.GetLiveCodeCrossCheckDeadline(ctx, store.GetLiveCodeCrossCheckDeadlineParams{
		LeadRunID: run.ID,
		ServerNow: pgtype.Timestamptz{Time: h.clock(), Valid: true},
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return crossCheckActive(false, true), nil
}

// GetRun returns one run visible to the viewer (owner, or any run for an admin).
func (h *Handler) GetRun(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	values, present := r.URL.Query()["reconciliation_before_gate_revision"]
	dto, _, err := h.RunDetail(r.Context(), user, id, RunDetailOptions{
		ReconciliationBeforeGateRevision: values,
		HasReconciliationParam:           present,
	})
	if err != nil {
		var bad ErrRunDetailBadRequest
		var internal ErrRunDetailInternal
		switch {
		case errors.Is(err, ErrRunNotFound):
			httpx.Error(w, http.StatusNotFound, "run not found")
		case errors.As(err, &bad):
			httpx.Error(w, http.StatusBadRequest, bad.Msg)
		case errors.As(err, &internal):
			httpx.Error(w, http.StatusInternalServerError, internal.Msg)
		default:
			httpx.Error(w, http.StatusInternalServerError, "internal error")
		}
		return
	}
	writeOwnerRun(w, dto)
}

// RunDetail reads one run's detail DTO for viewer without an HTTP request: the body GetRun
// serves, shared with the Slack live run card. It returns ErrRunNotFound, ErrRunDetailBadRequest
// or ErrRunDetailInternal; GetRun maps each to its status and text.
func (h *Handler) RunDetail(ctx context.Context, viewer store.User, runID uuid.UUID, opt RunDetailOptions) (apitypes.RunDTO, RunDetailMeta, error) {
	// The overlays below (queue reasons, account cooldowns, publication intents) read the viewer
	// from ctx, so bind the explicit viewer for a caller whose ctx carries no user.
	ctx = mw.ContextWithUser(ctx, viewer)
	now := h.clock()
	meta := RunDetailMeta{ReadAt: now}
	isAdmin := viewer.IsAdmin && !opt.OwnerOnly
	run, err := h.wsvc.GetRunForViewer(ctx, viewer.ID, isAdmin, runID)
	if err != nil {
		if errors.Is(err, workersvc.ErrRunNotFound) {
			return apitypes.RunDTO{}, meta, ErrRunNotFound
		}
		slog.Error("get run", "error", err)
		return apitypes.RunDTO{}, meta, ErrRunDetailInternal{Msg: "internal error", Cause: err}
	}
	meta.Run = run
	dto := h.runDTO(ctx, run)
	dto.HarnessDecision = harnessDecisionForViewer(run, viewer)
	dto.WeeklyLimit = h.weeklyLimitForViewer(ctx, viewer, []store.Run{run})[run.ID]
	h.overlayCreatedIssues(ctx, run, &dto)
	dto.CapabilityProvenance = workersvc.CapabilityProvenanceForRun(run)
	if viewer.ID == run.UserID && !opt.ForCard {
		dto.CompletionPending, err = workersvc.CompletionPending(run)
		if err != nil {
			return apitypes.RunDTO{}, meta, ErrRunDetailInternal{Msg: "semantic completion authority unavailable", Cause: err}
		}
		if presentation, _ := workersvc.SemanticGateBindingFromRun(run); presentation != nil {
			dto.SemanticGate, err = h.wsvc.SemanticGateForOwner(ctx, viewer.ID, run)
			if err != nil {
				return apitypes.RunDTO{}, meta, ErrRunDetailInternal{Msg: "semantic presentation unavailable", Cause: err}
			}
		}
		// PRD #1230 D5: the drift detector is advisory; a projection failure omits it and never
		// blocks the owner's run view.
		if drift, driftErr := h.wsvc.SemanticDriftForOwner(ctx, viewer.ID, run); driftErr != nil {
			slog.Error("semantic drift projection", "run_id", run.ID, "error", driftErr)
		} else {
			dto.SemanticDrift = drift
		}
		// Issue #4918: diagnostics-only park evidence, owner detail only; best-effort.
		h.overlayRecoveryWaitEvidence(ctx, viewer.ID, run, &dto)
		if run.Status == "awaiting_approval" {
			if digest, err := workersvc.ResetStateDigest(run); err == nil {
				dto.ResetStateDigest = digest
			}
		}
		var before int64
		if opt.HasReconciliationParam {
			values := opt.ReconciliationBeforeGateRevision
			if len(values) != 1 {
				return apitypes.RunDTO{}, meta, ErrRunDetailBadRequest{Msg: "reconciliation_before_gate_revision must be a positive int64"}
			}
			before, err = strconv.ParseInt(values[0], 10, 64)
			if err != nil || before <= 0 {
				return apitypes.RunDTO{}, meta, ErrRunDetailBadRequest{Msg: "reconciliation_before_gate_revision must be a positive int64"}
			}
		}
		audit, err := h.wsvc.MilestoneReconciliationAuditBefore(ctx, viewer.ID, run.ID, before)
		if err != nil {
			slog.Error("get milestone reconciliation history", "run_id", run.ID, "error", err)
			return apitypes.RunDTO{}, meta, ErrRunDetailInternal{Msg: "internal error", Cause: err}
		}
		dto.MilestoneReconciliations = audit.Records
		dto.MilestoneReconciliationsNextBeforeGateRevision = audit.NextBeforeGateRevision
	}
	// Issues #750/#2760: the derived is_revising flag (and the Progress it changes), same
	// unconditional lookup as the lists. A lookup error leaves it false.
	if revising, err := h.wsvc.PlanRevisingForRuns(ctx, []uuid.UUID{run.ID}); err != nil {
		slog.Error("plan revising state", "run_id", run.ID, "error", err)
	} else {
		applyRevising(&dto, revising[run.ID])
	}
	h.overlayPlanCrossCheckSummary(ctx, viewer.ID, run, &dto)
	h.overlayInjectedEnv(ctx, viewer.ID, run, &dto)
	// The detail read needs the same live presence signal as the run lists. Reuse the
	// health probes that the list SQL mirrors, after the viewer gate above, so direct
	// TUI entry and its metadata refresh do not depend on an older board row.
	if active, activeErr := h.detailCrossCheckActive(ctx, run); activeErr != nil {
		slog.Error("get run cross-check state", "run_id", run.ID, "error", activeErr)
	} else {
		dto.CrossCheckActive = active
	}
	// PRD #1064 M2: the server-derived "now" line. runToDTO stays pure, so the field is
	// set here in the caller from the batched lookup (one run this time). null for a
	// terminal run (no "now") and, via the batched query, for a run with no tool_use
	// frame. Best-effort: a lookup error leaves current_activity null rather than failing
	// the read of an otherwise-fine run.
	if !apitypes.IsTerminalRunStatus(run.Status) {
		if activity, err := h.wsvc.CurrentActivityForRuns(ctx, []uuid.UUID{run.ID}); err != nil {
			slog.Error("current activity", "run_id", run.ID, "error", err)
		} else {
			dto.CurrentActivity = activity[run.ID]
			setProgressPhase(&dto)
		}
	}
	// PRD #2602: the "may be blocked by" hint, GetRun only (a list read never runs it).
	// Best-effort: an error is logged and the field stays absent. Owner scoping lives in
	// MaybeBlockedByRun (the run's owner, not this viewer).
	if dto.Progress != nil {
		if blocker, err := h.wsvc.MaybeBlockedByRun(ctx, run); err != nil {
			slog.Error("maybe blocked by run", "run_id", run.ID, "error", err)
		} else if blocker != nil {
			id := blocker.String()
			dto.Progress.MaybeBlockedByRunID = &id
		}
	}
	// PRD #2603: the model-written Now line, GetRun only (a list read never runs it). Best-effort.
	h.overlayNowNote(ctx, run, &dto)
	// PRD #3244: the lead agent's recorded model and effort, GetRun only. Best-effort.
	h.overlayLeadConfig(ctx, run, &dto)
	// PRD #1590 D6: the derived owner action of a run held on its Codex account (null
	// otherwise). Best-effort, and queried only for such a held run.
	if !opt.ForCard {
		h.overlayCodexAccountActions(ctx, &dto)
	}
	h.overlayProviderNames(ctx, &dto)
	// PRD #3454: queue_reason "maintenance" for a queued run the intake pause holds back.
	h.overlayQueueReasons(ctx, &dto)
	if !opt.ForCard {
		h.overlayRunForgeOriginCooldowns(ctx, &dto)
	}
	h.overlayRunPublicationIntents(ctx, &dto)
	// PRD #1798: the run's PR's published description and last write outcome. runToDTO stays
	// pure, so this detail-only overlay sets both here. Best-effort: a lookup error leaves both
	// null rather than failing the read of an otherwise-fine run.
	if desc, outcome, err := h.wsvc.RunPrDescription(ctx, run); err != nil {
		slog.Error("run pr description", "run_id", run.ID, "error", err)
	} else {
		dto.PrDescription = desc
		dto.PrDescriptionOutcome = outcome
	}
	// PRD #1908 D-D: the job block, for a kind='job' run only. GetRunForViewer above already
	// applied the owner-or-admin read rule, so the block is exactly as visible as the run.
	// Best-effort: a lookup error leaves job absent rather than failing the run read.
	if run.Kind == runkind.Job {
		if detail, err := h.wsvc.RunJobDetail(ctx, run); err != nil {
			slog.Error("run job detail", "run_id", run.ID, "error", err)
		} else {
			dto.Job = runJobDTO(detail)
		}
	}
	// PRD #1353: the server-derived per-in-progress-milestone LIVE LANES, additive to
	// milestones_agents and populated ONLY on this run-detail read for a non-terminal run
	// (D9 — the board/list stay a single now-line). Best-effort: a derivation error leaves
	// milestones_live null rather than failing the read of an otherwise-fine run.
	if !opt.ForCard && !apitypes.IsTerminalRunStatus(run.Status) {
		if lanes, err := h.wsvc.MilestonesLiveForRun(ctx, run.ID, dto.Milestones, dto.MilestonesInProgress, now); err != nil {
			slog.Error("milestones live", "run_id", run.ID, "error", err)
		} else {
			dto.MilestonesLive = lanes
		}
	}
	// PRD #65 D2: stamp the run's forge for the run-view MR/PR noun. Best-effort and
	// only for a repo-ful run (chat runs have no repo, hence no MR affordance): a
	// lookup error leaves forge_type "" (the web defaults to GitLab's noun), never
	// failing the read of an otherwise-fine run.
	if run.RepoID.Valid {
		// Display context follows the run owner's connection, including for an admin
		// viewer. A deleted or unreadable repo leaves the breadcrumb's Board fallback.
		if repo, err := h.q.GetRepoForUser(ctx, store.GetRepoForUserParams{ID: uuid.UUID(run.RepoID.Bytes), UserID: run.UserID}); err != nil {
			slog.Debug("resolve run repo path", "run_id", run.ID, "error", err)
		} else {
			dto.RepoPath = repo.PathWithNamespace
		}
		if ft, err := h.q.GetForgeTypeForRepo(ctx, uuid.UUID(run.RepoID.Bytes)); err != nil {
			slog.Error("resolve run forge type", "run_id", run.ID, "error", err)
		} else {
			dto.ForgeType = ft
		}
	}
	// PRD #1497 M1: the run's worker display name for the run-detail wall-park panel. runToDTO is
	// pure and carries only worker_id, so the name is resolved here through the service (which owns
	// the store). Best-effort: a lookup error (or a run with no worker — a server-side park nulled
	// worker_id) leaves worker_name null rather than failing the read of an otherwise-fine run.
	if name, err := h.wsvc.WorkerNameForRun(ctx, run); err != nil {
		slog.Error("resolve run worker name", "run_id", run.ID, "error", err)
	} else {
		dto.WorkerName = name
	}
	// PRD #1809 M6 (D8): the run's HOME / cache size from its worker's run_disk report. Best-effort
	// like the worker name: no fresh report leaves the fields absent, and a lookup error never fails
	// the read.
	if !opt.ForCard {
		h.overlayRunDiskSize(ctx, run, &dto)
	}
	// issue #1418: overlay the capture-aware landing_state on the single-run detail read.
	// runToDTO seeded it capture-unaware (preserved_patch only); only a human-landable
	// fail_origin can ever reach needs_landing/unrecoverable, so the extra capture query
	// runs ONLY then. Best-effort: a lookup error never fails the read of an otherwise-fine
	// run — landingStateOverlay degrades it safely rather than leaving the seed's definitive
	// "unrecoverable" (issue #1418).
	if !opt.ForCard && dto.FailOrigin != nil && workersvc.IsHumanLandableFailOrigin(*dto.FailOrigin) {
		hasCap, err := h.q.RunHasAvailableCapture(ctx, store.RunHasAvailableCaptureParams{RunID: run.ID, UserID: run.UserID})
		if err != nil {
			slog.Error("resolve run available capture", "run_id", run.ID, "error", err)
		}
		dto.LandingState = landingStateOverlay(dto.FailOrigin, run.PreservedPatch.Valid, hasCap, err)
	}
	// PRD #1867 M4: the failed-run checkpoint salvage fields, beside landing_state (which they
	// leave unchanged). Detail read only, failed runs only; best-effort like the overlay above.
	if !opt.ForCard {
		h.overlayRunSalvage(ctx, run, &dto)
	}
	// PRD #411: stamp the run's originating forge issue web URL for the run-view #<iid>
	// link, resolved best-effort from the cached issues row — a join on GetRunByID* would
	// flip its return type and ripple through ~15 callers (Design Decision 2). Guarded on
	// BOTH a repo AND an issue: issue-less runs (task/ci_fix/prompt/chat) carry a NULL
	// issue_iid. A lookup miss (issue no longer cached) leaves issue_web_url nil, never
	// failing the read of an otherwise-fine run.
	if run.RepoID.Valid && run.IssueIid.Valid {
		if issue, err := h.q.GetIssueByIID(ctx, store.GetIssueByIIDParams{
			RepoID:        uuid.UUID(run.RepoID.Bytes),
			ForgeIssueIid: run.IssueIid.Int64,
		}); err != nil {
			slog.Debug("resolve run issue web url", "run_id", run.ID, "error", err)
		} else {
			webURL := issue.WebUrl
			dto.IssueWebURL = &webURL
		}
	}
	// PRD #1202 D11: the OWNER-ONLY automatic-rework loop-guard view (why the watcher
	// stopped), enriched here because runToDTO stays pure. Populated ONLY when the viewer
	// is the run's OWNER (GetRun reads through GetRunForViewer, so an admin sees any run —
	// an owner-only field needs this explicit check), the run is a completed
	// issue/prompt/self_improve run, and its MR is open; null otherwise, so the pair never
	// leaks another user's MR state. Best-effort: a settings or ledger read error leaves
	// both nil rather than failing the read of an otherwise-fine run.
	if run.UserID == viewer.ID && h.settings != nil &&
		(run.Kind == runkind.Issue || run.Kind == runkind.Prompt || run.Kind == runkind.SelfImprove) &&
		run.Status == "completed" && run.MrState.String == "opened" && run.Branch.Valid {
		capVal, capErr := h.settings.MrReworkCap(ctx)
		led, ledErr := h.q.GetMRReworkLedger(ctx, store.GetMRReworkLedgerParams{
			RepoID: uuid.UUID(run.RepoID.Bytes),
			Ref:    run.Branch.String,
		})
		switch {
		case capErr != nil:
			slog.Warn("mr-rework cap read for run dto", "run_id", run.ID, "error", capErr)
		case ledErr != nil && !errors.Is(ledErr, pgx.ErrNoRows):
			slog.Error("mr-rework ledger read for run dto", "run_id", run.ID, "error", ledErr)
		default:
			// No ledger row (pgx.ErrNoRows) means the MR was never reworked: the zero-value
			// row reads attempt_count 0, which is the correct "0 of N used".
			cycles := int(led.AttemptCount)
			capUsed := capVal
			dto.MrReworkAutoCycles = &cycles
			dto.MrReworkAutoCap = &capUsed
		}
	}
	// PRD #1247 M1: attach the run's credential attribution journal (D7) and, for a pinned
	// override, resolve the token label — both need the store, which runToDTO (pure) does
	// not have. runToDTO already seeded credential_epochs to [] and set the override mode
	// from the run row. Best-effort like the enrichments below: a lookup error leaves the
	// journal empty / the label null rather than failing the read of an otherwise-fine run.
	if epochs, err := h.wsvc.RunCredentialEpochs(ctx, run.ID, run.UserID); err != nil {
		slog.Error("list run credential epochs", "run_id", run.ID, "error", err)
	} else {
		// Issue #4201: the in-place switch epochs and the per-epoch usage legs. Best-effort like the
		// journal itself: a failed read degrades to the base epochs without usage.
		switches, swErr := h.wsvc.RunCredentialSwitchEpochs(ctx, run.ID, run.UserID)
		if swErr != nil {
			slog.Error("list run credential switch epochs", "run_id", run.ID, "error", swErr)
			switches = nil
		}
		legs, legErr := h.wsvc.RunUsageByCredentialEpoch(ctx, run.ID)
		if legErr != nil {
			slog.Error("list run usage by credential epoch", "run_id", run.ID, "error", legErr)
			legs = nil
		}
		dto.CredentialEpochs = credentialEpochsToDTO(epochs, switches, legs)
		// PRD #1247 Step A (D14): credentialSwitchState derives credential_switch purely from
		// the run row. Since issue #1422 the reclaimed generation's epoch write clears the
		// switch stamp in the DB, so a switch applied after that landed already reads null.
		// This suppression is belt-and-braces for rows stamped and reclaimed BEFORE it landed
		// (there is no backfill): such a row still carries credential_switch_requested_at/
		// credential_switch_generation and the derived field would read a KNOWN-STALE
		// "requested"/"released". Suppress the stale DERIVED field here, where the epochs are
		// in reach; the DB stays untouched and credentialSwitchState is unchanged.
		//
		// The stamp targets the CURRENT claim generation G, and recordRunCredential already
		// wrote a run_credential_epochs row at that SAME generation G when the current claim
		// opened — so an epoch AT G does NOT prove the switch was applied. Only an applied
		// epoch at a LATER generation (STRICTLY > G), written after the release+reclaim,
		// does. Use strict > (never >=): an epoch at == credential_switch_generation is the
		// pre-request epoch of the current claim and must NOT suppress.
		if dto.CredentialSwitch != nil && run.CredentialSwitchGeneration.Valid {
			for _, e := range epochs {
				if e.AppliedAt.Valid && e.ClaimGeneration > run.CredentialSwitchGeneration.Int64 {
					dto.CredentialSwitch = nil
					break
				}
			}
		}
	}
	if dto.CredentialOverride != nil && run.CredentialOverrideSecretID.Valid {
		if meta, err := h.q.GetUserSecretMetaByID(ctx, store.GetUserSecretMetaByIDParams{
			ID:     uuid.UUID(run.CredentialOverrideSecretID.Bytes),
			UserID: run.UserID,
		}); err != nil {
			if !errors.Is(err, pgx.ErrNoRows) {
				slog.Error("resolve credential override label", "run_id", run.ID, "error", err)
			}
		} else {
			label := meta.Label
			dto.CredentialOverride.Label = &label
		}
	}
	// PRD #1391 M3 (D13): surface a finished outcome the run's OWNING worker is holding
	// because its api permanently refused the terminal report (a completion-permit
	// mismatch, an unrecoverable message gap, or an exhausted terminal reserve), so the
	// owner can see it and resolve it with a discarding cancel. Non-pure telemetry from
	// the outbox tracker (not the run row), so it is overlaid here rather than in the pure
	// runToDTO builder, and ONLY on this single-run detail path — the list/board never
	// carries it. RunBlockedOutcome already dropped any unrecognised (untrusted) reason;
	// OWNER-GATE on the reporting worker (the outbox runIndex is "last reporter wins" with
	// no ownership check, so trust the depth only when the reporter IS the run's current
	// owning worker, exactly as the health detector does).
	if reason, reporter, ok := h.wsvc.RunBlockedOutcome(run.ID); ok &&
		run.WorkerID.Valid && uuid.UUID(run.WorkerID.Bytes) == reporter {
		dto.OutcomePending = &apitypes.OutcomePendingDTO{Reason: reason}
	}
	if dto.OutcomePending == nil && h.wsvc.RunPolicyOutcomePending(run) {
		dto.OutcomePending = &apitypes.OutcomePendingDTO{Reason: apitypes.OutcomePendingPolicyHold}
	}
	// PRD #37 M4-fix: resolve the owner's OWN-source roster here, on the detail read,
	// so the plan-gate picker sources its "My agent templates" chips from exactly the
	// roster the approve validator + worker use (allocation-resolved, lead stripped).
	// Best-effort: a lookup error leaves own_agents null (the picker degrades to no own
	// chips) rather than failing the read of an otherwise-fine run.
	if own, err := h.wsvc.OwnAgentRoster(ctx, run.UserID); err != nil {
		slog.Error("resolve own agent roster", "run_id", run.ID, "error", err)
	} else {
		dto.OwnAgents = own
	}
	// Attach the run's usage totals (PRD #40). No row → no usage: leave dto.Usage nil
	// (a pre-feature run shows nothing). Best-effort like OwnAgents above: a lookup
	// error must not fail the read of an otherwise-fine run.
	if u, err := h.wsvc.RunUsageTotal(ctx, run.ID); err == nil {
		dto.Usage = &apitypes.UsageDTO{
			InputTokens:         u.InputTokens,
			CacheReadTokens:     u.CacheReadTokens,
			CacheCreationTokens: u.CacheCreationTokens,
			OutputTokens:        u.OutputTokens,
			CostUSD:             numericToFloat(u.CostUsd),
			// PRD #1429 M1 (D7): the run's folded cost_status, so the run-detail usage strip
			// can distinguish a real metered dollar total from a subscription/unreported one.
			CostStatus: u.CostStatus,
		}
	} else if !errors.Is(err, pgx.ErrNoRows) {
		slog.Error("get run usage total", "run_id", run.ID, "error", err)
	}
	// Issue #2014 (ADR-2014): the ESTIMATED usage tail of an interrupted Claude session, a separate
	// figure that is never added to the metered Usage above. nil (no recorded legs) leaves the
	// field omitted. Best-effort like Usage: a lookup error must not fail the read.
	if tail, err := h.wsvc.RunUsageTail(ctx, run.ID); err != nil {
		slog.Error("get run usage tail", "run_id", run.ID, "error", err)
	} else if tail != nil {
		dto.UsageEstimatedTail = tail
	}
	// issue #403 F1/F6: stamp the branch-wide `uzi handoff rm` preconditions for a task run so
	// the CLI can refuse rm when the branch still has a live run (a running original or an
	// in-flight review/fix child) or belongs to a task that opened an MR. Owner-scoped query.
	// FAIL-CLOSED: on a lookup error leave BranchHasActiveRun=true so rm refuses rather than
	// deletes a branch under uncertainty.
	if run.Kind == runkind.Task && run.Branch.Valid && run.Branch.String != "" {
		if stats, err := h.q.TaskBranchRmStats(ctx, store.TaskBranchRmStatsParams{
			UserID: run.UserID,
			Branch: run.Branch,
		}); err != nil {
			slog.Error("task branch rm stats", "run_id", run.ID, "error", err)
			dto.BranchHasActiveRun = true // fail closed
		} else {
			dto.BranchHasActiveRun = stats.ActiveCount > 0
			dto.BranchHasOpenMr = stats.MrCount > 0
		}
	}
	return dto, meta, nil
}

// maxRunMessagesPage caps the ?limit= page size on ListRunMessages so a single
// bounded response can never be unbounded; a caller asking for more is clamped
// down to this. Unset limit keeps the legacy unbounded path (non-breaking).
const maxRunMessagesPage = 1000

// ListRunMessages returns a run's persisted messages. The legacy forms are
// ?after=<seq> (default 0; ascending, unbounded — the replay source a reconnecting
// browser reads) and ?after + ?limit=<n> (a bounded page of at most n, clamped to
// maxRunMessagesPage, for the CLI). PRD #1137 adds two tail-first paging forms:
// ?tail=<n> (the newest n, ascending) and ?before=<seq> + ?limit=<n> (the newest
// <= n with seq < before, ascending). The four params are mutually constrained
// (validated below, before any store call); a violation is a 400. Visible to the
// run's owner or an admin.
func (h *Handler) ListRunMessages(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}

	q := r.URL.Query()
	afterRaw := strings.TrimSpace(q.Get("after"))
	limitRaw := strings.TrimSpace(q.Get("limit"))
	tailRaw := strings.TrimSpace(q.Get("tail"))
	beforeRaw := strings.TrimSpace(q.Get("before"))
	payloadMaxRaw := strings.TrimSpace(q.Get("payload_max"))
	hasAfter := afterRaw != ""
	hasLimit := limitRaw != ""
	hasTail := tailRaw != ""
	hasBefore := beforeRaw != ""
	hasPayloadMax := payloadMaxRaw != ""

	// Parse each present value into a 400 on malformed input before enforcing the
	// exclusivity matrix, so no store call happens on any bad request.
	after := int32(0)
	if hasAfter {
		n, err := strconv.ParseInt(afterRaw, 10, 32)
		if err != nil || n < 0 {
			httpx.Error(w, http.StatusBadRequest, "after must be a non-negative integer")
			return
		}
		after = int32(n)
	}
	limit := int32(0)
	if hasLimit {
		n, err := strconv.ParseInt(limitRaw, 10, 32)
		if err != nil || n < 1 {
			httpx.Error(w, http.StatusBadRequest, "limit must be a positive integer")
			return
		}
		if n > maxRunMessagesPage {
			n = maxRunMessagesPage
		}
		limit = int32(n)
	}
	tail := int32(0)
	if hasTail {
		n, err := strconv.ParseInt(tailRaw, 10, 32)
		if err != nil || n < 1 {
			httpx.Error(w, http.StatusBadRequest, "tail must be a positive integer")
			return
		}
		if n > maxRunMessagesPage {
			n = maxRunMessagesPage
		}
		tail = int32(n)
	}
	before := int32(0)
	if hasBefore {
		n, err := strconv.ParseInt(beforeRaw, 10, 32)
		if err != nil || n < 1 {
			httpx.Error(w, http.StatusBadRequest, "before must be a positive integer")
			return
		}
		before = int32(n)
	}
	// payload_max is combinable with every form (it never changes which rows are
	// returned, only trims the payload of the rows returned), so it is NOT part of the
	// exclusivity matrix below — just parsed here.
	payloadMax := 0
	if hasPayloadMax {
		n, err := strconv.ParseInt(payloadMaxRaw, 10, 32)
		if err != nil || n < 1 {
			httpx.Error(w, http.StatusBadRequest, "payload_max must be a positive integer")
			return
		}
		payloadMax = int(n)
	}

	// Exclusivity matrix (all 400s, zero store calls on violation).
	if hasTail && (hasAfter || hasBefore || hasLimit) {
		httpx.Error(w, http.StatusBadRequest, "tail cannot be combined with after, before or limit")
		return
	}
	if hasBefore {
		if hasAfter || hasTail {
			httpx.Error(w, http.StatusBadRequest, "before cannot be combined with after or tail")
			return
		}
		if !hasLimit {
			httpx.Error(w, http.StatusBadRequest, "before requires limit")
			return
		}
	}

	var msgs []store.RunMessage
	var err error
	switch {
	case hasTail:
		// tail is before_seq = MaxInt32 with limit = tail (seq is int32).
		msgs, err = h.wsvc.ListRunMessagesForViewerBefore(r.Context(), user.ID, user.IsAdmin, id, math.MaxInt32, tail)
	case hasBefore:
		msgs, err = h.wsvc.ListRunMessagesForViewerBefore(r.Context(), user.ID, user.IsAdmin, id, before, limit)
	case hasLimit:
		msgs, err = h.wsvc.ListRunMessagesForViewerPage(r.Context(), user.ID, user.IsAdmin, id, after, limit)
	default:
		msgs, err = h.wsvc.ListRunMessagesForViewer(r.Context(), user.ID, user.IsAdmin, id, after)
	}
	if err != nil {
		if errors.Is(err, workersvc.ErrRunNotFound) {
			httpx.Error(w, http.StatusNotFound, "run not found")
			return
		}
		slog.Error("list run messages", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	out := make([]apitypes.MessageDTO, 0, len(msgs))
	for _, m := range msgs {
		dto := messageToDTO(m)
		if hasPayloadMax && len(dto.Payload) > payloadMax {
			// Skip the call when the payload already fits (nothing can exceed the cap);
			// trimPayload is still correct if called on an under-cap payload.
			dto.Payload, dto.PayloadTruncated = trimPayload(dto.Payload, dto.Kind, payloadMax)
		}
		out = append(out, dto)
	}
	httpx.JSON(w, http.StatusOK, map[string]any{"messages": out})
}

// CreateRunInput submits a steering input (approve/reject/follow-up/cancel). A
// cancel or plan rejection against a run with no live poller is applied
// server-side; anything else is queued for the worker.
func (h *Handler) CreateRunInput(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	var req apitypes.RunInputRequest
	if err := h.decodeOwnerRunInput(r, user.ID, id, &req); err != nil {
		httpx.Error(w, http.StatusBadRequest, "invalid request body")
		return
	}
	if !runInputKinds[req.Kind] {
		httpx.Error(w, http.StatusBadRequest, "kind must be one of follow_up, approve_plan, reject_plan, cancel, revise_plan, answer, stop, scope, pause, pause_cancel")
		return
	}

	// Issue #4628: pause, pause_cancel, extend, scope and a milestone stop (a scope-ceiling write) can
	// write runs columns the fresh resume guard does not watch, so an active transfer is read here and
	// refused before the write. Cancel stays allowed (the guard admits it).
	if (req.Kind == "pause" || req.Kind == "pause_cancel" || req.Kind == "extend" || req.Kind == "scope" || req.Kind == "stop") &&
		h.refuseIfFreshResumeActive(w, r, user.ID, id) {
		return
	}

	// PRD #84 M4 4c: the "run without the capability" user override (Decision 12). When the
	// owner approves WITH override_capabilities, the override entry point BYPASSES the
	// capability approval gate and clears the run's inferred/hinted required_capabilities —
	// but ATOMICALLY with a successful approve: the clear runs only AFTER the approve's own
	// validation and enqueue succeed, so a failed approve (e.g. an invalid selection) leaves
	// the requirement INTACT and the retry stays gated. Owner- and awaiting_approval-scoped in
	// SQL, and inert for any kind other than approve_plan (the gate only runs for approve_plan).
	// PRD #1391 Run B M3d (D13): discard_pending_outcome rides alongside override_capabilities as
	// an owner-authorized bypass, so route both through SubmitInputWithOptions. Both default false,
	// so an approve without the capability override and a cancel of a run with no pending outcome
	// behave exactly as before.
	res, err := h.wsvc.SubmitInputWithOptions(r.Context(), user.ID, id, req.Kind, req.Body, req.Selection, workersvc.SubmitInputOptions{
		OverrideCapabilities:     req.OverrideCapabilities,
		DiscardPendingOutcome:    req.DiscardPendingOutcome,
		SemanticApproval:         req.SemanticApproval,
		ExpectedGateRevision:     req.ExpectedGateRevision,
		Reconciliation:           req.Reconciliation,
		ExpectedResetStateDigest: req.ExpectedResetStateDigest,
	})
	if err != nil {
		var mismatch *workersvc.GateRevisionMismatchError
		switch {
		case errors.Is(err, workersvc.ErrPlanRevisionPending):
			httpx.ErrorReason(w, http.StatusConflict, "Pending plan feedback must finish or be replaced by a new revision before approval. You can cancel, reject, or request another revision (within the revision limit). Approval cannot resume an expired revision.", "plan_revision_pending")
		case errors.Is(err, workersvc.ErrReconciliationRequired):
			httpx.ErrorReason(w, http.StatusConflict, err.Error(), "milestone_reconciliation_required")
		case errors.Is(err, workersvc.ErrReconciliationConflict):
			httpx.ErrorReason(w, http.StatusConflict, err.Error(), "milestone_reconciliation_conflict")
		case errors.Is(err, workersvc.ErrReconciliationNotReady):
			httpx.ErrorReason(w, http.StatusConflict, err.Error()+". Request a plan revision so the worker can attempt to capture and publish a fresh checkpoint. If the plan revision limit is exhausted, cancel this run and start a new run. Retrying approval cannot create a missing witness.", "milestone_reconciliation_not_ready")
		case errors.As(err, &mismatch):
			// PRD #1795 M2 (D5): the verdict named a plan-gate revision the run no longer shows
			// (a newer gate, or no gate at all). Nothing was written. The typed reason and the
			// current revision let the web/CLI/Slack refetch and ask the owner to review the
			// plan that is actually on screen now.
			httpx.JSON(w, http.StatusConflict, map[string]any{
				"error":                 err.Error(),
				"reason":                "gate_revision_mismatch",
				"current_gate_revision": mismatch.Current,
			})
		case errors.Is(err, workersvc.ErrPlanExpired), store.IsPlanExpired(err):
			// Issue #5068: the plan approval expired and the run was cancelled before this verdict
			// was written (the worker's plan_approval_expired terminal won the run row lock). Nothing
			// was written; distinct from gate_revision_mismatch, which the client could refetch past.
			httpx.ErrorReason(w, http.StatusConflict, workersvc.ErrPlanExpired.Error(), "plan_expired")
		case errors.Is(err, workersvc.ErrApprovalMilestonesMoved):
			// Issue #2680: an unbound approve kept racing a republished milestone list (or the run
			// left the plan gate while it retried). Nothing was written; distinct from
			// gate_revision_mismatch, which names a revision the client sent.
			httpx.ErrorReason(w, http.StatusConflict, err.Error(), "approval_milestones_moved")
		case errors.Is(err, workersvc.ErrSemanticResetUnsupported):
			httpx.ErrorReason(w, http.StatusConflict, err.Error(), "semantic_reset_unsupported")
		case errors.Is(err, workersvc.ErrSemanticGateMismatch):
			httpx.ErrorReason(w, http.StatusConflict, "semantic gate changed; read and approve the exact presentation", "semantic_gate_mismatch")
		case errors.Is(err, workersvc.ErrExpectedGateRevisionNotApplicable):
			httpx.Error(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, workersvc.ErrRunNotFound):
			httpx.Error(w, http.StatusNotFound, "run not found")
		case errors.Is(err, workersvc.ErrRunTerminal):
			httpx.Error(w, http.StatusConflict, "run has already finished")
		case errors.Is(err, workersvc.ErrOutcomePendingConfirmationRequired):
			// PRD #1391 Run B M3d (D13): the cancel targets a run whose executor journaled a
			// terminal (esp. blocked) outcome on its worker, and the request did not carry
			// discard_pending_outcome. A typed 409 with a machine-readable `reason` beside the
			// message so the web modal / CLI can detect exactly this case and retry with the bit,
			// rather than string-matching the prose. Owner-only: a foreign/admin-ro caller resolves
			// 0 rows upstream and 404s, never reaching here.
			httpx.ErrorReason(w, http.StatusConflict, err.Error(), "outcome_pending_confirmation_required")
		case errors.Is(err, workersvc.ErrOutcomePendingCancelRaced):
			// The confirmed discard lost the pending-lease race while the run stayed active.
			// Nothing was cancelled; surface a retryable state conflict rather than false success.
			httpx.ErrorReason(w, http.StatusConflict, err.Error(), "outcome_pending_changed")
		case errors.Is(err, workersvc.ErrFollowUpFinalizing):
			// Issue #4479: the interactive task's worker is finalizing the run (its followup_finalize
			// admission is live), so the follow-up would never be delivered. 409 with a typed reason.
			httpx.ErrorReason(w, http.StatusConflict, "run is finishing; your follow-up was not delivered", "follow_up_finalizing")
		case errors.Is(err, workersvc.ErrStopNotInteractive):
			// 409: a run-state conflict. Only an interactive task run's park honors a
			// graceful stop; on any other run nothing would wind it down.
			httpx.Error(w, http.StatusConflict, "run stop applies only to interactive task runs")
		case errors.Is(err, workersvc.ErrScopeNotMilestoneRun):
			// 409: a run-state conflict. A scope ceiling is meaningful only on a
			// milestone-structured issue run (PRD #634 M2).
			httpx.Error(w, http.StatusConflict, "scope applies only to milestone-structured issue runs")
		case errors.Is(err, workersvc.ErrPauseNotRunning), errors.Is(err, workersvc.ErrPauseNotSupported):
			// PRD #1190 M1: a pause refused because the run is not running (its clock is
			// already stopped) or its kind/interactivity is outside the allowlist → 409. The
			// service built the run-specific sentence (PauseRefusedError.Msg), so surface it
			// verbatim rather than a static string.
			httpx.Error(w, http.StatusConflict, err.Error())
		case errors.Is(err, workersvc.ErrNoPausePending):
			// PRD #1190 M1: pause_cancel with nothing pending → 409.
			httpx.Error(w, http.StatusConflict, "no pause is pending")
		case errors.Is(err, workersvc.ErrReservePausePending):
			// PRD #3522 M4a: the pending pause is the weekly reserve's own → 409 naming the levers.
			httpx.Error(w, http.StatusConflict, err.Error())
		case errors.Is(err, workersvc.ErrInvalidPauseMode):
			// PRD #1190 M1: the pause body was neither 'milestone' nor 'now' → 400 (a caller
			// error). The service built the reason clause, so surface it verbatim.
			httpx.Error(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, workersvc.ErrInvalidScopeCeiling):
			// 400: the scope body did not parse as an integer ceiling. Out-of-range
			// values are clamped, not rejected — only a non-integer is a caller error.
			httpx.Error(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, workersvc.ErrInvalidExtension):
			// PRD #1189 M1: the extend body was not a whole number of seconds >= 60 → 400
			// (a caller error).
			httpx.Error(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, workersvc.ErrExtendDisabled),
			errors.Is(err, workersvc.ErrExtensionCapExceeded),
			errors.Is(err, workersvc.ErrExtensionLimitReached),
			errors.Is(err, workersvc.ErrExtendNotTimed),
			errors.Is(err, workersvc.ErrWallParkChanged),
			errors.Is(err, workersvc.ErrWallParkCrossCheckIneligible),
			errors.Is(err, workersvc.ErrWallParkStopUnavailable),
			errors.Is(err, workersvc.ErrProviderHoldStopUnavailable),
			errors.Is(err, workersvc.ErrBaseAttestationHeld):
			// PRD #1189 M1: extending is off instance-wide, the request exceeds the per-request
			// maximum or would pass the total run-time limit, or the run's kind never times out; a
			// wall-park extend whose park changed or whose cross-check can no longer resume (nothing
			// extended), or a wall-park/provider-hold stop with nothing to finalize (issue #2750) → 409. The service
			// built the run-specific sentence (cap-exceeded names the per-extension maximum,
			// limit-reached the room left), so surface it verbatim.
			httpx.Error(w, http.StatusConflict, err.Error())
		case writeFreshResumeInProgress(w, err):
			// Issue #4628: a fresh resume transfer owns the run's status, worker and generation, so a
			// pause, extend, answer or other guarded owner write is a 409, never a 500.
		case errors.Is(err, workersvc.ErrReviseCapReached):
			httpx.Error(w, http.StatusConflict, "plan revision limit reached")
		case errors.Is(err, workersvc.ErrEvalInputNotAllowed):
			httpx.ErrorReason(w, http.StatusConflict, err.Error(), "eval_input_not_allowed")
		case errors.Is(err, workersvc.ErrChatInputNotAllowed):
			// 409: a chat run must steer through the chat message endpoint, which
			// enforces the turn cap. The generic /inputs follow_up path would bypass it.
			httpx.Error(w, http.StatusConflict, "chat runs accept messages only through the chat endpoint")
		case errors.Is(err, workersvc.ErrRunNotAwaitingInput):
			httpx.Error(w, http.StatusConflict, "run is not waiting for an answer")
		case errors.Is(err, workersvc.ErrStaleAnswer):
			// 409, not 400: the request was well-formed and the caller did nothing
			// wrong — the question simply moved on (typically a Slack reply to
			// question N landing after the lead asked N+1).
			httpx.Error(w, http.StatusConflict, "that question has already been answered or replaced")
		case errors.Is(err, workersvc.ErrInvalidAnswer):
			httpx.Error(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, workersvc.ErrInvalidSelection):
			httpx.Error(w, http.StatusBadRequest, err.Error())
		case errors.Is(err, workersvc.ErrCapabilityUnmet):
			// PRD #84 M4 4c: the server-side capability approval gate blocked — the run's
			// owning worker cannot satisfy an inferred/hinted required capability → 409, with
			// the unmet names and a remediation hint in the error body (same {"error": ...}
			// envelope as the sibling cases). The web/CLI (4d) can also derive the mismatch
			// from the run DTO's required_capabilities + the worker caps it already fetches;
			// this 409 is the authoritative enforcement, and its message names the fix.
			var unmet *workersvc.CapabilityUnmetError
			names := "the required capabilities"
			if errors.As(err, &unmet) {
				names = strings.Join(unmet.Unmet, ", ")
			}
			httpx.Error(w, http.StatusConflict, "the plan requires capabilities the assigned worker cannot satisfy: "+names+
				". Provision or start a worker with: "+names+"; or approve without it: \"Run without "+names+"\" in the web UI, or uzi run approve "+id.String()+" --override-capabilities")
		default:
			slog.Error("submit run input", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
		}
		return
	}
	// PRD #319 M3: when the just-approved selection EXPLICITLY excluded a guard role
	// (spec-keeper today), emit exactly one best-effort owner heads-up — a notifications
	// event-log row plus an optional Slack DM. A non-guard exclusion (or any non-approve path) leaves the
	// slice empty and emits nothing. Best-effort: it never fails the approve, which is
	// already durably recorded by SubmitInput.
	if len(res.ExcludedGuardRoles) > 0 {
		h.notifyGuardRoleExcluded(r.Context(), user.ID, id, res.ExcludedGuardRoles)
	}
	resp := apitypes.RunInputResponse{ServerSide: res.ServerSide}
	// A follow_up write returns the created row (PRD #95 S2) so the web's optimistic
	// queue entry adopts the real id + timestamp. follow_up is never server-side (only
	// cancel/reject are), so res.ID/CreatedAt are the freshly-inserted row here.
	if req.Kind == "follow_up" {
		id := res.ID
		createdAt := res.CreatedAt
		resp.ID = &id
		resp.CreatedAt = &createdAt
	}
	// PRD #1189 M1: a successful `extend` carries the new total extension and the projected
	// deadline back so the CLI/web can print the outcome without a read-back.
	if req.Kind == "extend" {
		resp.ExtensionSeconds = res.ExtensionSeconds
		resp.DeadlineAt = res.DeadlineAt
	}
	// PRD #1497 M1: an owner action on a wall park (extend-and-resume, or stop) resumes the run in
	// one step; surface it so the CLI/web can say the run resumed, not merely that time was added.
	resp.Resumed = res.Resumed
	httpx.JSON(w, http.StatusAccepted, resp)
}

// guardRoleExcludedNotificationKind is the notification kind emitted when a run owner
// approves a plan whose agent selection EXPLICITLY excludes a guard role (PRD #319 M3).
// Like every other kind it is a plain literal — notifications.kind is a generic text
// column with no CHECK, so a new kind needs no migration. The row follows the { title,
// body } payload convention of the pruned, write-only event log (nothing renders it as
// an inbox, PRD #1650 D1); the Slack DM is what the owner sees.
const guardRoleExcludedNotificationKind = "guard_role_excluded"

// notifyGuardRoleExcluded fires the "guard role excluded" heads-up for a just-approved
// run whose selection dropped one or more guard roles (PRD #319 M3). Best-effort and
// nil-safe, mirroring notifyReviewReady: no notifier wired ⇒ no-op; a delivery error is
// logged, never returned (the approve already succeeded durably). The deep link's base is
// the operator-set public base URL (server-side, never LLM text); a lookup failure simply
// drops the link. The notification goes only to the run's OWNER (userID), never cross-user.
func (h *Handler) notifyGuardRoleExcluded(ctx context.Context, userID, runID uuid.UUID, roles []string) {
	if h.notifier == nil {
		return
	}
	base := ""
	if h.settings != nil {
		if b, err := h.settings.PublicBaseURL(ctx); err == nil {
			base = b
		}
	}
	if _, err := h.notifier.Notify(ctx, buildGuardRoleExcludedNotification(base, userID, runID, roles)); err != nil {
		slog.Error("notify guard role excluded", "error", err)
	}
}

// buildGuardRoleExcludedNotification assembles the "guard role excluded" notification
// (PRD #319 M3). It is PURE (no I/O) so its shape is unit-testable. The role names come
// from the CLOSED workersvc guard-role set (never free user text), so the body is trusted
// plain text — no untrusted plan/agent text is interpolated. The deep link is server-built
// from the operator-set base URL + the run UUID (never any LLM-supplied text); an
// empty/unset base yields no link. The notification is anchored to the run and goes only
// to its owner.
func buildGuardRoleExcludedNotification(baseURL string, userID, runID uuid.UUID, roles []string) notifysvc.Notification {
	const title = "Guard role excluded from run"
	body := guardRoleExcludedBody(roles)
	rid := runID
	return notifysvc.Notification{
		UserID: userID,
		Kind:   guardRoleExcludedNotificationKind,
		Payload: map[string]any{
			"title": title,
			"body":  body,
			"roles": roles,
		},
		RunID: &rid,
		Slack: &notifysvc.SlackRender{
			Emoji: "🛡️",
			Title: title,
			Body:  body,
			Link:  runDeepLink(baseURL, runID),
		},
	}
}

// guardRoleExcludedBody renders the notification body: it names the dropped guard role(s)
// and why the exclusion matters. The role names are drawn from the closed guard-role set,
// so this is trusted plain text. spec-keeper gets a bespoke sentence naming the specs it
// guards; any other guard role degrades to a generic sentence keyed on its name.
func guardRoleExcludedBody(roles []string) string {
	if len(roles) == 1 && roles[0] == "spec-keeper" {
		return "You approved this run with the spec-keeper guard role excluded — the role that guards specs/human.md from silent drift."
	}
	return "You approved this run with " + strings.Join(roles, ", ") + " excluded — a guard role whose exclusion leaves the specs it protects unwatched for this run."
}

// runDeepLink builds a Slack DM deep link to the run page from the operator-set public
// base URL and the run UUID. Both are server-controlled; no LLM text is interpolated. An
// empty base (unset, or the settings lookup failed) yields "" so the notification simply
// carries no link. Mirrors reviewDeepLink, but points at /runs/:id (where the web routes
// this kind) rather than the Judge workbench.
func runDeepLink(baseURL string, runID uuid.UUID) string {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		return ""
	}
	return baseURL + "/runs/" + runID.String()
}

// ListRunInputs returns a run's follow_up steer queue (newest-first) with delivery
// status (PRD #95). RequireUser (so a CLI token works — Decision 8) and OWNER-ONLY:
// the run is resolved via GetRunByIDForUser, so a non-owner gets 404, never an error
// banner. This closes a real read leak (follow-ups are never mirrored into
// run_messages). A non-owner viewer's queue card therefore renders empty/silent.
// The one exception is admin run debug (UZI_ADMIN_RUN_DEBUG): a live admin's admin_ro
// CLI token may read a foreign non-chat run's queue, audited once; any other caller,
// a cookie session included, still gets 404.
func (h *Handler) ListRunInputs(w http.ResponseWriter, r *http.Request) {
	user, ok := mw.UserFromContext(r.Context())
	if !ok {
		httpx.Error(w, http.StatusUnauthorized, "authentication required")
		return
	}
	id, ok := httpx.PathUUID(w, r, "id", "run")
	if !ok {
		return
	}
	rows, err := h.wsvc.ListFollowUpInputs(r.Context(), user.ID, id)
	debug := false
	if errors.Is(err, workersvc.ErrRunNotFound) {
		run, actor, tokenID, ok := h.adminRunDebugForeignRun(w, r, id, "list run inputs")
		if !ok {
			return
		}
		if run.Kind == "chat" {
			httpx.Error(w, http.StatusNotFound, "run not found")
			return
		}
		rows, err = h.wsvc.ListFollowUpInputs(r.Context(), run.UserID, id)
		if err != nil {
			if errors.Is(err, workersvc.ErrRunNotFound) {
				httpx.Error(w, http.StatusNotFound, "run not found")
				return
			}
			slog.Error("list run inputs: admin debug", "error", err)
			httpx.Error(w, http.StatusInternalServerError, "internal error")
			return
		}
		debug = true
		auditRunDebugRead(r, actor, tokenID, adminRunDebugRouteInputs, id, run.UserID)
	} else if err != nil {
		slog.Error("list run inputs", "error", err)
		httpx.Error(w, http.StatusInternalServerError, "internal error")
		return
	}
	out := make([]apitypes.SteerInputDTO, 0, len(rows))
	for _, i := range rows {
		out = append(out, steerInputToDTO(i))
	}
	httpx.JSON(w, http.StatusOK, apitypes.RunInputsEnvelopeDTO{Inputs: out, AdminDebugRead: debug})
}

// codexPoolUnavailableCode is the typed, nonsecret reason a refused Codex start carries beside the
// stable no_credential_for_harness code (issue #3719): the user runs Codex account mode 'auto' and
// no pooled account can be bound. It equals the schedule skip reason of the same refusal.
const codexPoolUnavailableCode = "codex_pool_unavailable"

// codexPoolUnavailableBody is the 422 body for workersvc.ErrCodexPoolUnavailable. The code stays
// the stable no_credential_for_harness (existing clients keep working); reason says why, and the
// message points at the Codex accounts in Settings.
func codexPoolUnavailableBody() map[string]any {
	return map[string]any{
		"error":  "no pooled Codex account is available; link, re-authenticate or pool a Codex account in Settings",
		"code":   "no_credential_for_harness",
		"reason": codexPoolUnavailableCode,
	}
}
