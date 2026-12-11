package uzicli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// Client is the read surface the CLI's command stubs depend on. Commands take a
// Client, never a concrete HTTP client, so tests inject FakeClient and the live
// HTTPClient below serves the real requests. Every method returns the stdlib-only
// apitypes DTOs directly (PRD #64 M1/M7): the CLI decodes the exact shapes the
// handlers serialize, without importing internal/handler (which would drag pgx +
// chi into the binary — the go list -deps layering assertion).
type Client interface {
	VaultStatus(ctx context.Context) (VaultStatusResult, error)
	VaultUnlock(ctx context.Context, password string) error
	Whoami(ctx context.Context) (apitypes.UserDTO, error)
	// WhoamiVault reads GET /api/auth/me like Whoami, but decodes the sibling top-level
	// `vault` object the same response carries and returns the viewer's vault-LOCK state
	// (PRD #1251 M2). It returns the viewer identity AND `locked` (false for an
	// unprotected vault, otherwise !vault.unlocked when present), so
	// the TUI can show the tier-1 vault-locked hint without a new endpoint or DTO (D9). An
	// absent `vault` (a pre-vault server) decodes as unlocked, so an older server never
	// shows a spurious lock — mirroring the web client's absent-⇒-unlocked convention. It
	// is additive to Whoami, which stays `{user}`-only so `uzi whoami` is unchanged.
	WhoamiVault(ctx context.Context) (apitypes.UserDTO, bool, error)
	ListRuns(ctx context.Context) ([]apitypes.RunListItemDTO, error)
	CrossCheckHistory(ctx context.Context, opts CrossCheckHistoryOptions) (apitypes.CrossCheckHistoryDTO, error)
	// ListRunSummaries is ListRuns' compact projection (GET /api/runs?view=summary, issue
	// #2661): the same rows without the heavy detail fields (plan_md, repo_agents,
	// issue_description, preserved_patch). The TUI board polls this; `uzi run list --json`
	// keeps ListRuns so its output is unchanged.
	ListRunSummaries(ctx context.Context) ([]apitypes.RunSummaryItemDTO, error)
	GetRun(ctx context.Context, id string) (apitypes.RunDTO, error)
	GetRunWithOptions(ctx context.Context, id string, opts RunReadOptions) (apitypes.RunDTO, error)
	// RunLogs returns a run's persisted messages after seq (0 = from the start);
	// `uzi run logs` polls it with the highest seq seen (Decision: REST polling, not
	// a WebSocket — PRD #64 Out of scope). The live client pages the fetch internally
	// (issue #160), transparently to callers, and is ALL-OR-NOTHING: it returns the
	// complete history or an error, never a partial slice that looks complete.
	RunLogs(ctx context.Context, id string, after int32) ([]apitypes.MessageDTO, error)
	// RunLogsPage fetches ONE page of a run's messages per the query — no loop, unlike
	// RunLogs. It mirrors the server's mutual-exclusion rules client-side, returning
	// *ExitError{ExitUsage} before any request on a forbidden combination.
	RunLogsPage(ctx context.Context, id string, q LogsPageQuery) ([]apitypes.MessageDTO, error)
	// RunReview returns the judge's review for a run, or nil when the run is visible
	// but unjudged (the endpoint answers 200 {"review":null}). A run that is absent
	// or not visible is a real 404 → *ExitError{ExitNotFound}. The two cases are
	// deliberately distinct: nil is exit 0 "not judged", 404 is exit 4.
	//
	// The SECOND return is the active judge run for this target (PRD #119), and it
	// exists because `review == nil` was answering two different questions with one
	// word. A nil review means either "no judge has ever run on this" or "a judge is
	// already in flight and a verdict is seconds away" — auto-judge enqueues one at
	// the terminal transition, so the second case is the COMMON one right after a run
	// finishes. The CLI printed "not judged" for both, which told a user a review was
	// missing at the exact moment one was being written. A non-nil pending judge
	// carries the server-normalized state ("scheduled" | "running") and its enqueue
	// time; it is orthogonal to the review and can accompany a non-nil one too (a
	// re-judge in flight over an existing verdict).
	RunReview(ctx context.Context, id string) (*apitypes.ReviewDTO, *apitypes.PendingJudgeDTO, *apitypes.JudgeSkipDTO, error)
	// RunInputs returns a run's follow_up steer queue (newest-first) with delivery
	// status (PRD #95). Owner-only server-side (GetRunByIDForUser): a non-owner gets a
	// 404 → *ExitError{ExitNotFound}, never another user's steer text. The one exception
	// is admin run debug (server flag UZI_ADMIN_RUN_DEBUG): a live admin's admin_ro (uza_)
	// token may read a foreign non-chat run's queue, read-only and audited.
	RunInputs(ctx context.Context, id string) ([]apitypes.SteerInputDTO, error)
	// RunInputsMeta is RunInputs plus the response's admin_debug_read marker: true only when
	// the server served another user's queue under admin run debug (issue #4198), so a
	// caller can keep the view read-only. A server predating the marker reports false.
	RunInputsMeta(ctx context.Context, id string) ([]apitypes.SteerInputDTO, bool, error)
	// RunLeadConfigHistory returns every recorded lead model/effort row of a run, newest claim
	// generation first (PRD #3244 M3): GET /api/runs/{id}/lead-config. Owner-or-admin server-side;
	// another user's run is a 404 -> *ExitError{ExitNotFound}. A run with no lead agent yields an
	// empty Entries, and Truncated is true when the server capped the list at 256 rows.
	RunLeadConfigHistory(ctx context.Context, id string) (apitypes.LeadConfigHistoryDTO, error)
	// StreamRun subscribes to one run's live events over /api/ws (PRD #112 M2),
	// authenticating with the same Bearer CLI token the REST reads use (M1 opened
	// that route to it). The returned stream reconnects, replays what a drop
	// swallowed, and periodically re-reads authoritative run state — see RunStream
	// for why the last of those is required rather than defensive.
	//
	// It is on this INTERFACE, not only on *HTTPClient, so a consumer can take a
	// Client and still be testable: FakeClient implements it too.
	StreamRun(ctx context.Context, runID string) (*RunStream, error)
	ListWorkers(ctx context.Context) ([]apitypes.WorkerDTO, error)
	CordonWorker(ctx context.Context, id, reason string) (apitypes.WorkerDTO, error)
	UncordonWorker(ctx context.Context, id string) (apitypes.WorkerDTO, error)
	// ListSecrets returns the caller's Anthropic tokens as metadata (labels, ids,
	// default flags — never values): GET /api/me/secrets, RequireUser (PRD #104 D8,
	// a list is safe from a CLI token; creating/rotating/deleting is web-only). Each
	// entry's value appears nowhere — there is no reveal endpoint.
	ListSecrets(ctx context.Context) ([]apitypes.SecretDTO, error)
	TestSecret(ctx context.Context, kind, id string) (apitypes.SecretTestResult, error)
	// Model providers (PRD #4320): /api/me/providers, RequireUser. The key and endpoint routes
	// are cookie-only and deliberately absent here.
	ListProviders(ctx context.Context) (apitypes.ProviderListDTO, error)
	CreateProvider(ctx context.Context, req apitypes.ProviderCreateRequest) (apitypes.ProviderDTO, error)
	EditProvider(ctx context.Context, id string, req apitypes.ProviderPatchRequest) (apitypes.ProviderDTO, error)
	RetireProvider(ctx context.Context, id string) (apitypes.ProviderDTO, error)
	TestProvider(ctx context.Context, id, effort string) (apitypes.ProviderTestResultDTO, error)
	// SetClaudeProviderSource selects (id non-nil) or clears (nil) the caller's Claude model-provider
	// source via PUT /api/me/providers/claude-source and returns the id the server now reports (nil
	// once cleared). An unusable provider (retired, keyless, not allowlisted) is a 409 with reason
	// provider_source_unusable, an unknown or foreign one a 404.
	SetClaudeProviderSource(ctx context.Context, id *string) (*string, error)
	// SetCodexProviderSource selects or clears only the caller's Codex provider source.
	SetCodexProviderSource(ctx context.Context, id *string) (*string, error)
	// SetTokenAutoEligible opts one of the caller's Anthropic tokens into or out of
	// the auto-selection pool (PRD #111 M2, D2): PATCH
	// /api/me/secrets/anthropic_token/{id}/auto-eligible {auto_eligible}.
	//
	// It takes an ID. The label→id resolution happens in the COMMAND, client-side —
	// deliberately NOT the shape SetWorkerBindMode uses, which sends the label for the
	// server to resolve. An earlier version of this comment claimed they were the
	// same; see cmd/uzi/token.go for the two ways they differ (Go vs Postgres case
	// folding, and a missing kind filter) and why this side is accepted for now.
	//
	// This is the ONE secrets write a CLI token can reach, and its own narrow route
	// is why (D13). Every other secrets write is cookie-only, because minting or
	// replacing a credential from a stolen uzc_ is the exposure PRD #104 D8 closes;
	// this one mints nothing and reveals nothing, it only re-points which of the
	// caller's OWN tokens the pool may spend. An unknown label is a usage error
	// resolved client-side (exit 3); an unknown id is a 404 (exit 4).
	SetTokenAutoEligible(ctx context.Context, id string, eligible bool) (apitypes.SecretDTO, error)
	// SetCodexAutoEligible is SetTokenAutoEligible's Codex sibling (issue #3719): PATCH
	// /api/me/secrets/codex_auth/{id}/auto-eligible {auto_eligible}, RequireUser. It opts
	// one of the caller's codex_auth aliases into or out of the Codex auto-selection pool.
	// A foreign id or an id of another kind is a 404 (exit 4); pooling a disabled alias is
	// a 409 (exit 5).
	SetCodexAutoEligible(ctx context.Context, id string, eligible bool) (apitypes.SecretDTO, error)
	// SetCodexAccountMode sets the caller's Codex account mode (issue #3719): PUT
	// /api/me/codex-account-mode {codex_account_mode: "default"|"auto"}, RequireUser.
	// Returns the stored mode.
	SetCodexAccountMode(ctx context.Context, mode string) (string, error)
	// SetHarnessOverflowEnabled sets creation-time cross-harness overflow.
	SetHarnessOverflowEnabled(ctx context.Context, enabled bool) (bool, error)
	// SetRunPriority expedites (expedite=true → priority bumped to the front) or clears
	// (expedite=false → manual override removed, back to the kind default) ONE queued run:
	// PATCH /api/runs/{id}/priority (PRD #320 D6/D7), RequireUser so a CLI token can reach
	// it. A non-queued run is a 409 → ExitConflict (5); a foreign/absent run is 404 → 4.
	SetRunPriority(ctx context.Context, id string, expedite bool) (apitypes.RunDTO, error)
	// ResumeRunNow manually resumes ONE run held in pool_wait (PRD #754 M5): POST
	// /api/runs/{id}/resume-now, RequireUser so a CLI token can reach it. A non-held run
	// is a 409 → ExitConflict (5); a foreign/absent run is 404 → 4. No request body.
	ResumeRunNow(ctx context.Context, id string) (apitypes.RunDTO, error)
	// ResumePolicyHold resumes a Codex policy hold (issue #3607): POST /api/runs/{id}/resume-now
	// {mode, expected_episode_id, guidance}. replay reports an already-applied identical request.
	ResumePolicyHold(ctx context.Context, id, mode, episodeID, guidance string) (apitypes.RunDTO, bool, error)
	// SetRunCredential is the `uzi run set-token` verb (PRD #1247 M4, D4/D12): POST
	// /api/runs/{id}/credential {mode, secret_id?}, RequireUser so a uzc_ CLI Bearer reaches
	// it. Claude supports eligible queued, parked and live token changes. Codex requires
	// an explicit credential on a live worker-held run; claimed is 409, queued and every
	// park are 422. It returns the updated run and an optional warning. Foreign/unknown
	// runs or credentials are 404. Errors use the shared status-to-exit mapping.
	SetRunCredential(ctx context.Context, id string, override SetRunCredentialOverride) (apitypes.RunDTO, string, error)
	// SetRunMrRework sets the per-run MR review-rework override (PRD #841 M3): PUT
	// /api/runs/{id}/mr-rework {enabled: bool|null}, RequireUser so a CLI `uzc_` token can
	// reach it. enabled is tri-state — &true opts the run's MR into auto-rework, &false out,
	// and NIL clears the override back to inherit the account default (sent as `enabled:
	// null`). No status guard: editable on a completed run for as long as its MR is open. A
	// foreign/absent run is 404 → 4.
	SetRunMrRework(ctx context.Context, id string, enabled *bool) (apitypes.RunDTO, error)
	// SetRunCIAutofix sets the per-run CI-autofix override: PUT /api/runs/{id}/ci-autofix
	// {enabled: bool|null}, RequireUser. Tri-state like SetRunMrRework (nil sends null =
	// inherit). The reply also names the run that governs automatic CI fixes on the branch
	// and the caller's in-flight ci_fix runs there. A foreign/unknown run is 404 → 4.
	SetRunCIAutofix(ctx context.Context, id string, enabled *bool) (SetRunCIAutofixResult, error)
	// RunRework starts ONE on-demand MR-rework cycle on a completed run whose MR is open,
	// past the automatic cap (PRD #1202 M1): POST /api/runs/{id}/rework {guidance},
	// RequireUser so a `uzc_` token reaches it. guidance is the optional operator note
	// (empty is a valid trigger as long as there is a new comment). Returns the created
	// `mr_rework` run. A foreign/unknown run is 404 → ExitNotFound (4); a refusal (disabled
	// / not reworkable / already running / nothing new) is 409 → ExitConflict (5); guidance
	// too long is 400 → ExitUsage (2) — all via the shared status→exit mapping.
	RunRework(ctx context.Context, runID, guidance string) (CreatedRunResult, error)
	// ContinueCompletionDecision records the owner's CONTINUE decision on a completion-blocked
	// run and resumes it (PRD #1226 M5, D7): POST /api/runs/{id}/completion/decision
	// {decision:"continue", guidance}, RequireUser so a `uzc_` token reaches it. This client
	// sends ONLY the "continue" decision (the only value the endpoint accepts). guidance is the
	// optional operator note (empty is valid — resume with no note). Returns the resumed run. A
	// foreign/unknown run is 404 → ExitNotFound (4); a run that is NOT completion-blocked is 409
	// → ExitConflict (5); guidance too long is 400 → ExitUsage (2) — via the shared status→exit
	// mapping.
	ContinueCompletionDecision(ctx context.Context, id string, guidance string) (apitypes.RunDTO, error)
	// PartialCompletionDecision records the owner's PARTIAL (scope-reduced) decision on a
	// completion-blocked run (PRD #1227 M5): POST /api/runs/{id}/completion/decision
	// {decision:"partial", keep, reason, contract_revision}, RequireUser so a `uzc_` token reaches
	// it. keep is the milestone-id set to KEEP in scope (the rest are deferred, and the run's PR
	// then does NOT close the issue); reason is the required owner note; contractRevision is the
	// run's CURRENT contract revision, which the server fences. Returns the resumed run. A
	// foreign/unknown run is 404 → ExitNotFound (4); a run NOT completion-blocked or a stale
	// revision is 409 → ExitConflict (5); a missing reason, a non-positive revision or an unknown
	// milestone id is 400 → ExitUsage (2) — via the shared status→exit mapping.
	PartialCompletionDecision(ctx context.Context, id string, keep []string, reason string, contractRevision int) (apitypes.RunDTO, error)
	// AcceptCompletionDecision records the owner's ACCEPT (criteria-waived) decision on a
	// completion-blocked run (PRD #1227 M5): POST /api/runs/{id}/completion/decision
	// {decision:"accept", criteria, reason, contract_revision}, RequireUser so a `uzc_` token
	// reaches it. criteria is the criterion-id set to ACCEPT as met (a closing PR then names them
	// in a warning block); reason is the required owner note; contractRevision is the run's CURRENT
	// contract revision the server fences on. Returns the resumed run. It shares
	// PartialCompletionDecision's status→exit mapping (404/409/400 → 4/5/2).
	AcceptCompletionDecision(ctx context.Context, id string, criteria []string, reason string, contractRevision int) (apitypes.RunDTO, error)
	// SelfRateLimits returns the caller's OWN per-token rate-limit meters, each
	// carrying the server-computed auto-selection status: GET /api/me/rate-limits.
	//
	// RequireUser since PRD #111 D23. Before that this was cookie-only, which left
	// `uzi token pool <label> --on` a silent no-op from a script's point of view: it
	// could opt a token in and had no way to learn the token could never be picked
	// (no gauge reading, or one that aged out) — R7's hazard, reintroduced on the CLI
	// half. The status string is computed server-side by autoselect.Classify and is
	// RENDERED here, never re-derived (D21).
	SelfRateLimits(ctx context.Context) ([]apitypes.TokenRateLimitDTO, error)
	// SelfUsage reads the caller's own usage summary from GET /api/usage.
	SelfUsage(ctx context.Context) (apitypes.SelfUsageDTO, error)
	// SelfCodexRateLimits returns the caller's OWN per-account Codex rate-limit
	// meters (PRD #1209 M3): GET /api/me/codex-rate-limits. RequireUser, so a uzc_
	// CLI token reaches it. Each account carries a NESTED bucket shape (labels,
	// flags and the reading — never a token or raw provider principal), unlike the
	// flat 5h/7d Anthropic pair SelfRateLimits returns.
	SelfCodexRateLimits(ctx context.Context) ([]apitypes.CodexAccountRateLimitDTO, error)
	// GetMySettings returns the caller's own non-secret settings, including
	// sidebar_token_ids: GET /api/me/settings. RequireUser (the GET was split out
	// from the cookie-only /me/settings group so a uzc_ can read it).
	GetMySettings(ctx context.Context) (apitypes.UserSettingsDTO, error)
	// GetEffectiveSettings returns what model, effort and harness a run would use for the
	// caller (PRD #3254): GET /api/me/effective-settings. RequireUser, read-only, owner-scoped;
	// no credential id, label or value is in the body. An older server answers 404.
	GetEffectiveSettings(ctx context.Context) (apitypes.EffectiveSettingsDTO, error)
	// PutModelSettings writes model and effort defaults (PRD #3264): PUT /api/me/model-settings
	// with a patch object whose key is the API field and whose value is the string to set or nil
	// to clear (JSON null). Absent keys are left alone. The result carries the decoded settings
	// and the server's envelope bytes so --json can print them unchanged. A server without the
	// route answers an error-less 404 or 405, mapped to an "upgrade the server" error.
	PutModelSettings(ctx context.Context, patch map[string]*string) (ModelSettingsResult, error)
	// PutCrossCheckPins writes checker pins through the same route (PRD #3264 M2): the body is
	// {"cross_check_pins": cells}. A cell names its stage and harness and carries only the members
	// being changed; a nil member value is JSON null (a clear). The reply and the older-server
	// mapping are PutModelSettings'.
	PutCrossCheckPins(ctx context.Context, cells []CrossCheckPinWire) (ModelSettingsResult, error)
	// ListMyAgentTemplates lists the builtin, global and caller-owned agent templates in the
	// restricted pin view (PRD #3264 M3): GET /api/me/agent-templates. The result carries the
	// server envelope for --json. An error-less 404 or 405 is an older server.
	ListMyAgentTemplates(ctx context.Context) (AgentTemplateListResult, error)
	// PutAgentTemplateModelPins sets or clears (nil value, JSON null) the model and codex_model
	// pins of one of the caller's own templates: PUT /api/me/agent-templates/{id}/model-pins.
	// Absent keys are left alone. Builtin and global templates answer 403 template_not_editable.
	PutAgentTemplateModelPins(ctx context.Context, id string, patch map[string]*string) (AgentTemplatePinsResult, error)
	// PreviewScheduleSettings returns what firing a saved schedule now, and claiming the run,
	// would use (PRD #3254): POST /api/me/effective-settings/schedule-preview with the schedule
	// id. RequireUser, read-only, owner-scoped; the server loads the stored override, so a stored
	// pin is checked with fire semantics. A foreign or missing schedule, and a server that
	// predates the route, answer 404.
	PreviewScheduleSettings(ctx context.Context, scheduleID string) (apitypes.ScheduleSettingsPreviewDTO, error)
	// SetUsageReserve sets the caller's weekly usage reserve (PRD #3522):
	// PUT /api/me/usage-reserve. thresholdPct nil turns the reserve off, else it is the
	// 7-day utilization percent (1..100) at which uzi stops spending the caller's
	// subscription; pauseRunning also pauses running runs. Both are always sent (the
	// server requires both). RequireUser, so a uzc_ token reaches it. Returns the updated user.
	SetUsageReserve(ctx context.Context, thresholdPct *int, pauseRunning bool) (apitypes.UserDTO, error)
	// SetWeeklyWarningMargin sets the caller's weekly-limit early-warning margin (PRD #4123):
	// PUT /api/me/weekly-warning-margin {"margin_pts": 0..50}, 0 = off. RequireUser, so a
	// uzc_ token reaches it. Returns the saved value.
	SetWeeklyWarningMargin(ctx context.Context, marginPts int) (int, error)
	// GetMySlackPrefs reads the caller's Slack notification preferences (PRD #4849):
	// GET /api/me/slack/prefs. RequireUser, so a uzc_ token reaches it. A server that predates the
	// route answers 404 (ExitNotFound).
	// The reply says whether the server sent digest_at (SlackPrefsReply.DigestReported), which a
	// server that predates the daily digest (#4850 M2) does not.
	GetMySlackPrefs(ctx context.Context) (SlackPrefsReply, error)
	// SetMySlackPrefs saves a partial update of the caller's Slack notification preferences:
	// PUT /api/me/slack/prefs. Only the non-nil fields of req are sent; the server keeps the stored
	// value for an omitted class and answers the effective preferences. An admin_ro token gets 403.
	SetMySlackPrefs(ctx context.Context, req SlackPrefsUpdate) (SlackPrefsReply, error)
	ListRepos(ctx context.Context) ([]apitypes.RepoDTO, error)
	// DeleteRepo removes a single repo: DELETE /api/repos/{id}, 204 on success
	// (PRD #357 M3). The server only removes a DISABLED repo and refuses one that
	// is enabled or has an in-flight run with 409 → ExitConflict; a foreign/absent
	// id is 404 → ExitNotFound. It is destructive, so the `uzi repo remove` command
	// gates it behind --force / a confirm prompt.
	DeleteRepo(ctx context.Context, id string) error
	// BuildInfo reads the server's build coordinates from the UNAUTHENTICATED
	// GET /api/version (PRD #175 M4).
	//
	// It goes through newRequest, so credentialSafeBase gates it, and that is
	// REQUIRED rather than merely consistent. The ROUTE needs no credential; the
	// REQUEST carries one anyway, because newRequest attaches
	// `Authorization: Bearer <token>` to every request whose client holds a token
	// and does not special-case this one. So skipping the https-or-loopback guard
	// here — on the reasonable-sounding grounds that the endpoint is public —
	// would put a real uzc_ token in cleartext on the first
	// `uzi version --url http://…`. Measured, not inferred: a loopback server sees
	// `Authorization: Bearer uzc_…` on this call.
	//
	// Pinned by TestBuildInfoIsGatedByCredentialSafeBase, whose third arm asserts
	// the token IS attached — the fact the guard's necessity rests on.
	BuildInfo(ctx context.Context) (apitypes.BuildInfoDTO, error)
	AdminListUsers(ctx context.Context) ([]apitypes.UserDTO, error)
	AdminListRuns(ctx context.Context) ([]apitypes.RunListItemDTO, error)
	// AdminListRunSummaries is AdminListRuns' compact projection
	// (GET /api/admin/runs?view=summary, issue #2661), polled by the admin TUI board.
	AdminListRunSummaries(ctx context.Context) ([]apitypes.RunSummaryItemDTO, error)
	// AdminListRunsDebug is the admin run debug listing (issue #4198): GET
	// /api/admin/runs?state=all[&user=<uuid>][&since=<RFC3339>][&status=a,b], summary rows
	// (of every status, or only the requested statuses), newest first, with Truncated set
	// when the server's row cap cut the list. A server that ignored the status filter is
	// refused (CheckAdminRunsDebugStatusFilter). The
	// server needs UZI_ADMIN_RUN_DEBUG plus an admin_ro (uza_) token, else 403 -> ExitAuth.
	// An older server ignores the query and answers with its active-runs listing, which
	// is refused here with a clear error rather than shown as if it were everything.
	AdminListRunsDebug(ctx context.Context, userID, since string, statuses []string) (apitypes.AdminRunsDebugDTO, error)
	// AdminRunWriters is GET /api/admin/run-writers (issue #4618): active ci_fix / mr_rework
	// writers for repoID and branch, plus mrIID's mr_rework writers when mrIID > 0. Needs the
	// admin run debug prerequisites (403 -> ExitAuth, older server 404 -> ExitNotFound). The
	// reply is decoded strictly; Complete=false means absence proves nothing.
	AdminRunWriters(ctx context.Context, repoID, branch string, mrIID int64) (apitypes.RunWritersDTO, error)
	AdminListWorkers(ctx context.Context) ([]apitypes.AdminWorkerDTO, error)
	// AdminHealth reads the admin health document (PRD #1484 M3): GET
	// /api/admin/health, in the admin READ group (RequireUser + RequireAdminRO), so a
	// uza_ token reads it and a masked uzc_/non-admin session is a 403 (exit 3). The
	// full closed check registry plus an overall verdict; `uzi admin health` exits 8
	// when that verdict is danger (or warn/unknown under --strict), a success-path exit.
	AdminHealth(ctx context.Context) (apitypes.HealthDocDTO, error)
	AdminListCLITokens(ctx context.Context) ([]apitypes.AdminCLITokenDTO, error)
	// AdminListProducts reads the product registry (PRD #1907 M4): GET
	// /api/admin/products, in the admin READ group, so a uza_ token reads it. Every
	// product, soft-deleted ones included, with its active-token count.
	AdminListProducts(ctx context.Context) ([]apitypes.ProductDTO, error)
	// The repo-less job verbs (PRD #1908 M7), over the stable /api/v1/jobs API (a uzc_ token is
	// accepted there). JobCreate posts a job; JobGet/JobResult/JobCancel address one by id (a
	// foreign, absent or malformed id is one 404 → ExitNotFound; cancelling a finished job is a
	// 409 → ExitConflict); JobList is one keyset page, newest first (limit 0 and an empty cursor
	// take the server defaults).
	JobCreate(ctx context.Context, req apitypes.V1JobCreateRequest) (apitypes.V1JobDTO, error)
	JobGet(ctx context.Context, id string) (apitypes.V1JobDTO, error)
	JobResult(ctx context.Context, id string) (apitypes.V1JobResultDTO, error)
	JobCancel(ctx context.Context, id string) (apitypes.V1JobDTO, error)
	JobList(ctx context.Context, limit int, cursor string) (apitypes.V1JobListDTO, error)
	// The job-file verbs (PRD #1909 M7). JobFiles lists a job's input and output files;
	// UploadFile stores one input file (multipart, with the size and sha256 headers the server
	// requires) and returns it; DownloadFile opens a file's bytes (the caller closes Body; an
	// expired file is an ExitNotFound error). AdminProductSkills is the read-only admin view of a
	// product's skill set (GET /api/admin/products/{id}/skills, a uza_ token works).
	JobFiles(ctx context.Context, id string) (apitypes.V1JobFilesDTO, error)
	UploadFile(ctx context.Context, name string, size int64, sha256 string, r io.Reader) (apitypes.V1FileDTO, error)
	DownloadFile(ctx context.Context, id string) (*FileDownload, error)
	AdminProductSkills(ctx context.Context, productID string) (apitypes.ProductSkillsDTO, error)
	// AdminProductEgressProfiles lists the site lists (egress profiles) a product's tokens may
	// name on job create (GET /api/admin/products/{id}/egress-profiles, a uza_ token works; PRD
	// #1976). Granting and revoking stay browser-session only.
	AdminProductEgressProfiles(ctx context.Context, productID string) ([]ProductEgressProfile, error)
	// AdminProductConnections lists a product's live OAuth connections (GET
	// /api/admin/products/{id}/connections, a uza_ token works; PRD #1910 M5). Revoking one stays
	// browser-session only.
	AdminProductConnections(ctx context.Context, productID string) (ProductConnections, error)
	AdminUsage(ctx context.Context) (apitypes.AdminUsageDTO, error)
	AdminRateLimits(ctx context.Context) ([]apitypes.AdminRateLimitRowDTO, error)
	// AdminCodexRateLimits reads the factory-wide per-user Codex rate-limit rows
	// (PRD #1209 M3): GET /api/admin/codex-rate-limits. Requires a uza_ (admin_ro)
	// token; each row carries identity, live vault-lock state, and one Codex meter
	// per linked account — the Codex cousin of AdminRateLimits.
	AdminCodexRateLimits(ctx context.Context) ([]apitypes.CodexAdminRateLimitRowDTO, error)
	// GuardrailImpact reads the live, non-persisting guardrail pre-flight impact
	// count (PRD #66 M3): GET /api/admin/guardrail-impact.
	GuardrailImpact(ctx context.Context) (apitypes.GuardrailImpactDTO, error)
	// AdminBlockedRepos reads the admin cross-user blocked-repos list from the
	// stored privilege report (PRD #66 M9): GET /api/admin/blocked-repos.
	AdminBlockedRepos(ctx context.Context) (apitypes.AdminBlockedReposDTO, error)
	// AdminMaintenance reads the instance maintenance state and drain readout (PRD #3454):
	// GET /api/admin/maintenance. READ-ONLY - the PUT is cookie + CSRF only and stays in the web UI.
	AdminMaintenance(ctx context.Context) (apitypes.MaintenanceAdminDTO, error)
	// AdminSettings reads the instance settings map and per-key sources (issue #2347):
	// GET /api/admin/settings. READ-ONLY — writes are cookie-only and stay in the web UI.
	AdminSettings(ctx context.Context) (AdminSettingsView, error)
	// AdminAgentSource reads the agent-source config + sync status + staged
	// snapshot (PRD #602 M6): GET /api/admin/agent-source. READ-ONLY — the sync/
	// apply writes stay web-only (cookie-only), so the CLI never triggers a fetch.
	AdminAgentSource(ctx context.Context) (apitypes.AgentSourceDTO, error)
	// AdminListEgressProfiles / AdminGetEgressProfile read the admin egress profiles
	// (PRD #1906 M1): GET /api/admin/egress-profiles[/{name}], in the admin READ group,
	// so a uza_ token reads them and a masked uzc_/non-admin is a 403 (exit 3). READ-ONLY:
	// create/edit/delete are cookie-only admin writes, done from the web Admin page. An
	// unknown name is a 404 (exit 4).
	AdminListEgressProfiles(ctx context.Context) ([]apitypes.EgressProfileDTO, error)
	AdminGetEgressProfile(ctx context.Context, name string) (apitypes.EgressProfileDTO, error)
	// AdminListSharedProviders / AdminGetSharedProvider read the admin-shared provider definitions
	// (PRD #4324): GET /api/admin/providers[/{id}], in the admin READ group (a uza_ token reads
	// them). READ-ONLY: admin writes are cookie-only. A personal provider id is a 404 (exit 4).
	AdminListSharedProviders(ctx context.Context) ([]apitypes.AdminSharedProviderDTO, error)
	AdminGetSharedProvider(ctx context.Context, id string) (apitypes.AdminSharedProviderDTO, error)
	// AdminJudgeBacklog reads the admin "All users" aggregate backlog (PRD #1184 M5):
	// GET /api/admin/judge/recommendations. Every user's recommendations deduped by
	// (category, target), attribution hidden — the reply is an unenveloped
	// JudgeAdminBacklogDTO whose groups carry user_count/run_count/open_count and
	// occurrences with NO run id, title or rec id. Mounted in the admin READ group
	// (RequireUser + RequireAdminRO), so a uza_ token reads it and a masked uzc_/
	// non-admin session is a 403 (exit 3).
	//
	// bucket and category are forwarded VERBATIM like the owner JudgeBacklog, empty
	// omits the parameter so the server's default applies (todo / all labels), and the
	// server owns both validators — an unknown value comes back as its own 400 → the
	// usage exit code, never a silently empty list. There is deliberately NO runAnchor
	// parameter: the admin path has no ?run= anchor (an anchor names a run, which is
	// the attribution this view hides).
	AdminJudgeBacklog(ctx context.Context, bucket, category string) (apitypes.JudgeAdminBacklogDTO, error)
	// AdminJudgeStats reads the admin "All users" triage tally (PRD #1184 M5): GET
	// /api/admin/judge/stats. Attribution-free by construction — it is a count. Same
	// admin READ group as AdminJudgeBacklog; the reply is an unenveloped TriageDTO,
	// exactly like the owner JudgeStats.
	AdminJudgeStats(ctx context.Context) (apitypes.TriageDTO, error)

	// StartCLIAuth begins a browser-brokered login: POST /api/auth/cli/start with the
	// PKCE S256 challenge and a client description. UNAUTH by design (the CLI has no
	// credential yet). Returns the request_id, the display user_code, the request
	// lifetime, and the poll cadence to honour.
	StartCLIAuth(ctx context.Context, challenge, clientDesc string) (CLIAuthStartResult, error)
	// PollCLIAuth polls POST /api/auth/cli/poll {request_id, verifier} once and
	// classifies the reply: 202 pending, 200 authorized (Token/User set, once), or 410
	// terminal (Reason set). POST not GET so the verifier never lands in an access log.
	PollCLIAuth(ctx context.Context, requestID, verifier string) (CLIAuthPollResult, error)
	// CreateRun queues an agent run on a repo's PRD issue: POST /api/repos/{id}/runs
	// {issue_iid, wait_on_limit?, plan_md?, agent_selection?}. Returns the created run.
	//
	// waitOnLimit is the PRD #35 usage-limit opt-in and is TRI-STATE, which is why it
	// is a pointer rather than a bool: nil OMITS the key, and the server then stamps
	// the run from the owner's own Settings default. A non-nil false is a different
	// statement — "this run, explicitly, must not park" — and overrides that default.
	// Collapsing the two would make every CLI-created run silently opt OUT the moment
	// this parameter shipped, which is the exact defect the server's own field comment
	// cites for taking a *bool.
	//
	// seed is PRD #209's optional seeded plan: nil OMITS both plan_md and
	// agent_selection (an ordinary run planned from the issue, byte-identical to
	// before), and a non-nil seed always carries a plan (the server rejects a
	// selection with no plan). The plan's size cap and empty-plan rejection are the
	// SERVER's (422) — the client forwards the bytes so those rules live in one place.
	//
	// credOverride is PRD #1247 M2's create-time per-run credential choice (`--token`): nil
	// OMITS the credential_override key (inherit the worker binding); a present override
	// carries {mode, secret_id?}. The label→id resolution for a pinned choice happens
	// CLIENT-SIDE before this call, so the server receives an id, not a label.
	//
	// harness is PRD #1429 M5's create-time explicit harness selection (`--harness`): ""
	// sends no meaningful selection (byte-identical to a pre-#1429 create; the server
	// resolves the effective harness itself, D11), "claude"/"codex" (validated CLIENT-SIDE
	// before this call) rides as an explicit pin.
	//
	// model and effort are PRD #3250's create-time run choice (`--model`, `--effort`), each ""
	// when its flag was omitted (the key is then not sent, byte-identical to before) and
	// otherwise sent verbatim after the CLI's own usage checks. The server checks the model
	// against the run's harness (422) and the shape of both (400).
	CreateRun(ctx context.Context, repoID string, issueIID int64, waitOnLimit *bool, mrReworkEnabled *bool, force bool, seed *CreateRunSeed, agentSource string, credOverride *CreateRunCredentialOverride, harness, model, effort string) (CreatedRunResult, error)
	CreateRunWithProvider(ctx context.Context, repoID string, issueIID int64, waitOnLimit *bool, mrReworkEnabled *bool, force bool, seed *CreateRunSeed, agentSource string, credOverride *CreateRunCredentialOverride, harness, model, effort string, provider *string) (CreatedRunResult, error)
	// CreateTaskRun queues a handoff/task run on a repo (PRD #400 M3). A nil
	// continuedIssueIID omits the optional existing-issue link:
	// POST /api/repos/{id}/task-runs {context, base_branch?, open_mr}. The server
	// names the branch (uzi/task/<run-id>) and the created-run response carries it in
	// Branch — which is what the CLI then pushes local HEAD to. context is the inline
	// instruction (reused as issue_description, so its 256 KiB cap + sanitization are
	// the server's); baseBranch is the source ref to branch from, OMITTED when empty
	// so the worker branches from the caller's seeded HEAD; openMR asks the worker to
	// open an MR at the end (a branch exempt from `uzi handoff rm`); reviewRequested
	// (--review) asks that a diff-review run be auto-created when the task completes,
	// producing structured findings fetched via GetTaskReview; thenFixRequested
	// (--then-fix) asks that, after that review, a chained fix run push fixes for its
	// findings to the same branch (--then-fix implies --review); interactive
	// (--interactive) asks the worker to keep the run alive after signal_done (parking in
	// awaiting_followup to iterate) rather than terminating.
	CreateTaskRun(ctx context.Context, repoID, context, baseBranch string, openMR, reviewRequested, thenFixRequested, interactive bool, continuedIssueIID *int64) (CreatedRunResult, error)
	// GetTaskReview fetches a handoff task's diff-review (PRD #400 M4a): GET
	// /api/runs/{id}/task-review, whose envelope is {"task_review": <dto>|null}. A visible
	// task with no review yet returns a nil DTO (the CLI prints "no review available yet");
	// a run the caller can't see is a 404 (exit 4). id is the TARGET (task) run id.
	GetTaskReview(ctx context.Context, id string) (*apitypes.TaskReviewDTO, error)
	// DispatchTaskRun stamps a task run's dispatch gate (PRD #400 Decision 6): POST
	// /api/runs/{id}/dispatch, empty body. The CLI calls it LAST — after the run is
	// created and local HEAD has been pushed to uzi/task/<id> — which is the moment
	// the worker may claim the run. Owner-scoped server-side: a foreign/absent run, a
	// non-task run, or an already-dispatched one is a 404 (exit 4).
	DispatchTaskRun(ctx context.Context, runID string) (apitypes.RunDTO, error)
	// SubmitRunInput submits a steering input: POST /api/runs/{id}/inputs
	// {kind, body, selection, discard_pending_outcome}. kind ∈ {approve_plan, reject_plan,
	// cancel, follow_up}. sel is legal only with approve_plan; the server validates it against
	// the run's real roster (the client never composes the worker-bound body itself).
	// discardPendingOutcome is the PRD #1391 Run B M3d (D13) confirmation, meaningful only with
	// cancel: it discards a terminal outcome held on the worker (default false → unchanged).
	// expectedGateRevision is the PRD #1795 D5 plan-gate revision a verdict is bound to,
	// meaningful only with approve_plan/reject_plan/revise_plan (the server 400s it on any
	// other kind). nil omits it, keeping today's body; a stale value is a 409 whose
	// *ExitError carries Reason ReasonGateRevisionMismatch and CurrentGateRevision.
	SubmitRunInput(ctx context.Context, runID, kind, body string, sel *apitypes.AgentSelection, discardPendingOutcome bool, expectedGateRevision *int64) (apitypes.RunInputResponse, error)
	SubmitRunInputWithOptions(ctx context.Context, runID string, opts RunInputOptions) (apitypes.RunInputResponse, error)
	// DeleteWorker removes one of the caller's workers: DELETE /api/workers/{id}
	// (204 No Content on success). A worker with active runs is a 409 (exit 5); an
	// unknown/foreign id is a 404 (exit 4). Minting a worker stays a webui action —
	// there is no create counterpart here.
	DeleteWorker(ctx context.Context, id string) error
	// SetWorkerBindMode sets HOW a worker chooses its Anthropic credential:
	// PATCH /api/workers/{id} {anthropic_bind_mode, anthropic_token}.
	//
	//   - "pinned" + a LABEL (the name a human knows, not a secret id) → that token;
	//   - "default" → the caller's default token;
	//   - "auto"    → the selector picks from the caller's opted-in pool per claim.
	//
	// Unlike minting a worker this yields no credential the caller lacks, so it is
	// RequireUser and reachable from a CLI token (PRD #104 D8). An unknown label or
	// an illegal mode is a 400 (exit 3); an unknown/foreign worker is a 404 (exit 4).
	// The change lands on the worker's next claim — no restart, no re-minted join
	// token.
	SetWorkerBindMode(ctx context.Context, id, mode, label string) (apitypes.WorkerDTO, error)
	// ListMemory returns the caller's agent memory across all repos (PRD #90):
	// GET /api/me/memory. Each entry carries its repo + provenance so the owner can
	// see what a future run would read back.
	ListMemory(ctx context.Context) ([]apitypes.AgentMemoryDTO, error)
	// DeleteMemory purges one of the caller's memory entries: DELETE
	// /api/me/memory/{id} (204 on success). An unknown/foreign id is a 404 (exit 4).
	DeleteMemory(ctx context.Context, id string) error
	// SetDisposition records a triage verdict on a judge recommendation (PRD #94
	// Decision 10): PUT /api/runs/{id}/review/recommendations/{recID}/disposition
	// {status, reason?}. status ∈ {done, dismissed}; reason (∈ {wont_do,
	// not_an_issue}) is sent only for a dismissal and omitted otherwise. Owner-only
	// on RequireUser (Decision 5): a uza_ read-only token mutating another user's
	// review gets a 404 (exit 4). 204 → nil.
	SetDisposition(ctx context.Context, runID, recID, status, reason string) error
	// DeleteDisposition undoes a recommendation's disposition (PRD #94 Decision 6):
	// DELETE the same path. A 404 means no disposition existed — returned as the
	// sentinel ErrNoDisposition (a plain error, NOT an *ExitError) so the command
	// can soften it to "already undone" and exit 0. Every other failure propagates
	// as an *ExitError with the documented exit code.
	DeleteDisposition(ctx context.Context, runID, recID string) error
	// JudgeStats returns the caller's all-time triage totals across every run (PRD
	// #94 Decision 8): GET /api/me/judge/stats. Owner-scoped; the reply is an
	// unenveloped TriageDTO.
	JudgeStats(ctx context.Context) (apitypes.TriageDTO, error)
	// JudgeBacklog returns the caller's all-time recommendation backlog deduped by
	// (category, target) (PRD #98 M1): GET /api/me/judge/recommendations. Owner-scoped
	// on RequireUser, read-only, no token spend; the reply is an unenveloped
	// JudgeBacklogDTO carrying the groups, the canonical triage tally and `truncated`.
	//
	// bucket is passed through VERBATIM and an empty bucket OMITS the parameter, so the
	// SERVER's default (todo) applies. The valid set is deliberately not restated on this
	// side: the CLI never compares against a bucket value, it only forwards one, so there
	// is no predicate to fail silently — an unknown bucket comes back as the server's own
	// 400 ("invalid bucket") and maps to the usage exit code. Restating the enum here
	// would add a second definition that could drift from the enforcing one; forwarding
	// keeps the validator the only place the set is written down.
	// runAnchor is the ?run= coordinate semi-join (PRD #98 Decision 1). It is the ONLY
	// predicate pushed into SQL before the row cap — bucket filtering happens in Go on the
	// already-cut rows — so it is the only parameter that can narrow a pull below
	// JudgeBacklogMaxRows and thereby answer a `truncated` warning. Empty omits it.
	// category is the ?category= recommendation-label filter (PRD #235 M3), forwarded
	// VERBATIM as the server's comma-separated `?category=a,b` wire form and validated
	// server-side: the CLI holds no category predicate, so an unknown label comes back as
	// the server's own 400 → the usage exit code, never a silently empty list. Empty omits
	// the parameter, so the server's "all labels" default applies. Restating the enum on
	// this side would add a second definition that could drift from the enforcing one, so
	// (like bucket) the value is only forwarded, never compared.
	JudgeBacklog(ctx context.Context, bucket, runAnchor, category string) (apitypes.JudgeBacklogDTO, error)
	// BulkSetDispositions applies one triage verdict to every member coordinate of the
	// given groups (PRD #98 M2, Decision 3): PUT
	// /api/me/judge/recommendations/disposition. status ∈ {done, dismissed}; reason
	// (∈ {wont_do, not_an_issue}) rides only a dismissal.
	//
	// The request's `scope` is left at its zero value, which the server reads as the
	// default open scope — settle what is open, never re-assert a settled member. The CLI
	// exposes no scope choice, so it names no scope: sending "" is what makes the server's
	// default the single definition of that behaviour.
	//
	// There is NO 404 on this route and none should be expected. It is owner-only by
	// construction (the service resolves members under `user_id = caller`), and
	// coordinates are not ids, so a coordinate that does not exist and one belonging to
	// another user are BOTH a 200 with Updated == 0 — #94 Decision 5's no-existence-oracle
	// rule. A caller learning "0 written" learns only that none of THEIR rows matched, and
	// must render that as "nothing was written" rather than as success.
	BulkSetDispositions(ctx context.Context, items []apitypes.JudgeDispositionCoordDTO, status, reason string) (apitypes.JudgeDispositionResultDTO, error)

	// ListSchedules returns the caller's run schedules, newest first (PRD #241 M6):
	// GET /api/me/schedules. Owner-scoped on RequireUser, so a CLI token works. The
	// reply is a BARE top-level array of ScheduleDTO (no envelope), unlike the run
	// verbs above.
	ListSchedules(ctx context.Context) ([]apitypes.ScheduleDTO, error)
	// CreateSchedule creates a schedule on a repo the caller owns: POST
	// /api/repos/{id}/schedules (201 ScheduleDTO). repoID is passed straight through
	// as the path id, exactly as CreateRun does with --repo. The per-target/timing
	// field invariants are validated SERVER-side (400/422); the CLI validates only the
	// one-of constraints client-side so a bad invocation fails before any request.
	CreateSchedule(ctx context.Context, repoID string, req apitypes.ScheduleRequest) (apitypes.ScheduleDTO, error)
	// GetSchedule returns one owner-scoped schedule: GET /api/schedules/{id}. A
	// foreign/absent id is a 404 → *ExitError{ExitNotFound}.
	GetSchedule(ctx context.Context, id string) (apitypes.ScheduleDTO, error)
	// ListScheduleCIEpisodes returns one page of a ci_watch schedule's episodes: GET
	// /api/schedules/{id}/ci-episodes?cursor=. An empty cursor asks for the first page.
	ListScheduleCIEpisodes(ctx context.Context, id, cursor string) (apitypes.CIEpisodePage, error)
	// SetScheduleEnabled pauses (false) or resumes (true) a schedule: PATCH
	// /api/schedules/{id} with the minimal body {enabled}. Sending ONLY `enabled` hits
	// the handler's pause/resume path (onlyEnabled), which flips the flag without
	// re-validating or recomputing the schedule's config.
	SetScheduleEnabled(ctx context.Context, id string, enabled bool) (apitypes.ScheduleDTO, error)
	// PatchSchedule edits a schedule's mutable config: PATCH /api/schedules/{id} with a
	// full ScheduleRequest (200 ScheduleDTO). Unlike SetScheduleEnabled's minimal body,
	// this restates the whole config, so the caller MUST seed it from the fetched schedule
	// (the server's mergeSchedule takes max_issues/guidance straight from the request —
	// nil clears them — while keeping the rest on empty). Enabled is left nil here so the
	// pause flag is untouched; a config PATCH re-activates a terminal/parked schedule.
	PatchSchedule(ctx context.Context, id string, req apitypes.ScheduleRequest) (apitypes.ScheduleDTO, error)
	PatchScheduleProvider(ctx context.Context, id string, provider apitypes.OptionalText) (apitypes.ScheduleDTO, error)
	// DeleteSchedule removes an owner-scoped schedule: DELETE /api/schedules/{id} (204).
	// A foreign/absent id is a 404 (exit 4). Run history is preserved server-side (the
	// runs.schedule_id FK is ON DELETE SET NULL), so this deletes the schedule only.
	DeleteSchedule(ctx context.Context, id string) error
	// RunScheduleNow fires a schedule immediately through the shared run-creation seam,
	// WITHOUT advancing its cadence: POST /api/schedules/{id}/run-now (202
	// RunNowResponse). A benign dedup skip fires nothing and reports Created:0.
	RunScheduleNow(ctx context.Context, id string) (apitypes.RunNowResponse, error)
	// ListScheduleCatalog returns the builtin default-schedule catalog plus the caller's
	// per-repo enablement state (PRD #589 M3): GET /api/schedule-catalog. Owner-scoped on
	// RequireUser, so a CLI token works; the reply is the unenveloped ScheduleCatalogResponse.
	ListScheduleCatalog(ctx context.Context) (apitypes.ScheduleCatalogResponse, error)
	// EnableCatalogSchedule enables one builtin default job on a repo the caller owns (PRD
	// #589 M3): POST /api/repos/{id}/schedule-catalog/{slug}. Idempotent per (user, repo,
	// slug) server-side — a repeat enable returns the existing row rather than a duplicate.
	// The bool reports whether the row was CREATED (HTTP 201) versus already-enabled (200),
	// so the CLI can render a per-repo created/already-enabled result. This is the per-repo
	// call the CLI's multi-repo `catalog enable` fans out over CLIENT-side (one call per
	// --repo), so a partial retry is safe.
	EnableCatalogSchedule(ctx context.Context, repoID, slug string) (apitypes.ScheduleDTO, bool, error)
	// ResetSchedule restores a default-origin schedule's editable fields to the builtin
	// catalog defaults and clears its customized flag (PRD #589 M3): POST
	// /api/schedules/{id}/reset. A user-origin row is a 409 (nothing to reset to).
	ResetSchedule(ctx context.Context, id string) (apitypes.ScheduleDTO, error)
	// CloneSchedule copies a schedule into a new fully-editable user-origin row (PRD #589
	// M3): POST /api/schedules/{id}/clone. An empty repoID clones into the source's own
	// repo; a non-empty one clones into that (owned) repo — the replication path. Cloning a
	// default schedule lifts the catalog prompt lock (the server bakes the resolved
	// prompt/labels/guidance into the new row).
	CloneSchedule(ctx context.Context, id, repoID string) (apitypes.ScheduleDTO, error)
	// AddScheduleRepo replicates a user-origin schedule's current config onto another repo
	// the caller owns as a new grouped sibling (PRD #636 M4, Decision 5): POST
	// /api/schedules/{id}/add-repo with body {"repo_id"}. The server, in one transaction,
	// ensures the source carries a display-only sibling_group_id (allocated race-safely) and
	// stamps the returned group id on the new sibling row, so source + new render as one
	// group. Owner-scoped (a foreign source or target repo is a 404 → ExitNotFound); a repo
	// that already holds a sibling in the group conflicts on the unique index → 409
	// (ExitConflict), which the CLI treats as an idempotent no-op. Returns the new sibling DTO.
	AddScheduleRepo(ctx context.Context, id, repoID string) (apitypes.ScheduleDTO, error)

	// GetSchedulePause reads the caller's user-level pause-all state (PRD #1093 D7/D8):
	// GET /api/schedules/pause, RequireUser so a uzc_ token reaches it. The reply is a
	// bare SchedulePauseDTO whose Paused is the server-NORMALIZED live decision (an
	// expired Until reads paused:false, until:null), so the CLI renders it as-is and
	// never re-derives expiry client-side.
	GetSchedulePause(ctx context.Context) (apitypes.SchedulePauseDTO, error)
	// SetSchedulePause pauses every schedule the caller owns until `until` (PRD #1093):
	// PUT /api/schedules/pause with body {"until": <RFC3339>|null}. A nil until is the
	// "until I resume" indefinite pause (sent as null); a non-nil one is the auto-resume
	// instant, already resolved to an absolute time client-side (the relative `--until`
	// forms are interpreted in the CLI's local timezone, D8). An until in the past is a
	// 422 → ExitUsage. Returns the resulting (normalized) state.
	SetSchedulePause(ctx context.Context, until *time.Time) (apitypes.SchedulePauseDTO, error)
	// ClearSchedulePause resumes all of the caller's schedules (PRD #1093): DELETE
	// /api/schedules/pause, idempotent (resuming when not paused is a clean no-op).
	// Unlike DeleteSchedule this route RETURNS the resulting state body, so the CLI can
	// confirm the resumed state from the same call.
	ClearSchedulePause(ctx context.Context) (apitypes.SchedulePauseDTO, error)

	// CheckRepoLabels reports which of the given selector labels do NOT exist on a repo the
	// caller owns (PRD #589 M4): POST /api/repos/{id}/labels/check. It is the sweep-label
	// WARN primitive — the caller resolves the selector (a sweep default's catalog labels,
	// or a custom sweep's form labels) and gets back the missing subset so it can warn and
	// offer to create them. Owner-scoped + forge-limited server-side; returns the missing
	// labels (empty = all present).
	CheckRepoLabels(ctx context.Context, repoID string, labels []string) ([]string, error)
	// EnsureRepoLabels creates any of the given labels absent on a repo the caller owns (PRD
	// #589 M4): POST /api/repos/{id}/labels/ensure. It is the sweep-label CONFIRM primitive,
	// paired with CheckRepoLabels — idempotent by name server-side (an existing label is
	// left untouched). Owner-scoped + forge-limited.
	EnsureRepoLabels(ctx context.Context, repoID string, labels []string) error

	// ListFindings returns the caller's owner-scoped incidental-findings backlog, deduped
	// by (repo, location) across every run a coordinate recurs in (PRD #333 M6): GET
	// /api/findings. Owner-scoped on RequireUser (so `uzi findings list` works from a CLI
	// token), read-only, no forge write and no token spend. The reply is the unenveloped
	// IncidentalFindingBacklogDTO carrying the coordinate rows and the open-findings count.
	//
	// bucket/repo/run are forwarded VERBATIM and an empty value OMITS the parameter, so the
	// SERVER's default applies (to_file for bucket, no filter for repo/run). The valid set is
	// deliberately not restated here: the CLI never compares against a value, it only forwards
	// one, so there is no predicate to fail silently — an unknown bucket comes back as the
	// server's own 400 → the usage exit code, and a well-formed but foreign/unknown repo or run
	// is an EMPTY list (no existence oracle), never a 404.
	ListFindings(ctx context.Context, bucket, repo, run string) (apitypes.IncidentalFindingBacklogDTO, error)
	// FileFinding files a forge issue from one finding coordinate (PRD #333 M6): POST
	// /api/findings/{id}/issue with {} unless sendToUzi adds send_to_uzi:true. The server uses the STORED,
	// already-sanitised template and the server-mandated marker label (the CLI is not the rich
	// editor — the web is, D4/D5). Returns the created forge issue (iid/web_url) and any
	// created-with-warning note. An unknown/foreign id is a 404 (exit 4); an already-filed or
	// mid-filing coordinate is a 409 (exit 5) — both come straight from statusError.
	FileFinding(ctx context.Context, id string, sendToUzi bool) (apitypes.IncidentalFindingFileResultDTO, error)
	// FindingIssueDraft reads the issue draft for one finding (GET /api/findings/{id}/issue-draft,
	// keyed on the EVIDENCE id). The CLI uses it only for DispositionID, which resolves any
	// (possibly older) evidence id to its coordinate's disposition so a group file can dedupe.
	// An unknown/foreign id is a 404 (exit 4).
	FindingIssueDraft(ctx context.Context, evidenceID string) (apitypes.IncidentalFindingIssueDraftDTO, error)
	// GetFindingGroupIssueDraft previews one issue for multiple disposition IDs.
	GetFindingGroupIssueDraft(ctx context.Context, dispositionIDs []string) (apitypes.FindingGroupDraftDTO, error)
	// FileFindingGroup files ONE forge issue from several coordinates (issue #1724): POST
	// /api/findings/issue {ids} keyed on DISPOSITION ids, optionally adding send_to_uzi:true,
	// with the server's default text. The returned bool
	// is true on a 202 (the filing has not settled: pre_call/in_flight/returned_uncertain, no
	// Issue), false on a 201. A 409 (a coordinate is not fileable) is exit 5, 400 exit 2, 404
	// exit 4, all straight from statusError.
	FileFindingGroup(ctx context.Context, dispositionIDs []string, sendToUzi bool) (res apitypes.FindingGroupFileResultDTO, accepted bool, err error)
	// ReleaseFindingGroup releases a stuck group filing operation after the owner confirmed no
	// issue exists (POST /api/findings/filing-operations/{op}/release {confirmed_absent:true}).
	// A 409 (cannot be released) is exit 5, an unknown operation exit 4.
	ReleaseFindingGroup(ctx context.Context, operationID string) (apitypes.FindingGroupReleaseResultDTO, error)
	// DismissFinding triages one finding coordinate to `dismissed` with a reason (PRD #333 M6):
	// POST /api/findings/{id}/dismiss {reason}. reason is the wire enum (wont_do|not_an_issue),
	// mapped from the hyphenated flag and validated by the COMMAND before this is reached. An
	// unknown/foreign id is a 404 (exit 4); a non-open coordinate (filed/filing/already
	// dismissed) is a 409 (exit 5). 200 → nil.
	DismissFinding(ctx context.Context, id, reason string) error
	// GetFindingsStats returns the caller's Findings per-status tally, scoped to one repo (PRD
	// #1183 M5): GET /api/findings/stats?repo=<repo>. It is the finding twin of JudgeStats and
	// reuses the SAME apitypes.TriageDTO ({total, todo, filed, done, dismissed, false_positives};
	// todo = open, false_positives = not_an_issue). Owner-scoped on RequireUser (so `uzi findings
	// stats` works from a CLI token), read-only, no forge write and no token spend. repo is
	// forwarded VERBATIM and an empty value OMITS the parameter, so the tally spans all the
	// caller's repos; a well-formed but foreign/unknown repo id returns an all-zero tally (no
	// existence oracle), while an unparseable id is the server's 400 → the usage exit code. Like
	// JudgeStats the reply is an UNENVELOPED TriageDTO, and it ignores ?run= server-side (the run
	// anchor narrows the list, never the counts), so the badge, the tabs and the strip agree.
	GetFindingsStats(ctx context.Context, repo string) (apitypes.TriageDTO, error)
	// MarkFindingDone is the human "Mark done" on one finding coordinate (issue #1723): POST
	// /api/findings/{id}/done with an empty body, keyed on the EVIDENCE id (the finding_id `uzi
	// findings list` prints), like DismissFinding. A local write: no forge call, no spend.
	// Allowed from open, filed (the issue link is kept), dismissed (the reason is cleared) and
	// done. Returns {status:"done", disposition_id}; the disposition id is what UndoFinding keys
	// on. An unknown/foreign id is a 404 (exit 4); a coordinate being filed right now is a 409
	// (exit 5) — both straight from statusError.
	MarkFindingDone(ctx context.Context, id string) (apitypes.MarkFindingDoneResultDTO, error)
	// UndoFinding undoes a human verdict on a finding coordinate (issue #1723): DELETE
	// /api/findings/{id}/disposition, keyed on the disposition id (a dismissed or done coordinate
	// may carry no evidence row, so undo keys on the ALWAYS-present disposition id, not the
	// evidence id the file/dismiss/done POSTs use). A dismissal returns to open; a done returns
	// to filed when an issue link remains, else to open. Returns the undone coordinate, whose
	// status is where it landed. A 404 from /disposition retries once on the legacy DELETE
	// /api/findings/{id}/dismiss (same disposition id, same row shape), because a server built
	// before #1723 has no /disposition route and would otherwise report "already undone" while
	// the dismissal stays. A 404 from both means there is nothing to undo — an unknown/foreign id
	// or one that is not dismissed/done, deliberately indistinguishable — returned as the sentinel
	// ErrFindingNothingToUndo (a plain error, NOT an *ExitError, mirroring ErrNoDisposition) so
	// `uzi findings undo` can soften it to a friendly "already undone" line and exit 0. Every
	// other failure propagates as an *ExitError with the documented exit code.
	UndoFinding(ctx context.Context, id string) (apitypes.IncidentalFindingDTO, error)
	// GetReviewIssueDraft fetches the server-templated issue draft for one judge
	// recommendation (PRD #365 M2): GET
	// /api/runs/{runID}/review/recommendations/{recID}/issue-draft. Owner-or-admin to READ
	// the recommendation, reachable from a CLI token on RequireUser. The reply is the
	// {"draft": IssueDraftDTO} envelope; this returns the unwrapped draft carrying the
	// default repo, title, description and picker note. A foreign/unknown run or rec is a
	// 404 (exit 4).
	GetReviewIssueDraft(ctx context.Context, runID, recID string) (apitypes.IssueDraftDTO, error)
	// FileReviewIssue files a forge issue from one judge recommendation (PRD #365 M2): POST
	// /api/runs/{runID}/review/recommendations/{recID}/issue with {repo_id,title,description}
	// (all three required — unlike FileFinding's default empty body, the CLI sends the draft defaults
	// it just fetched). Owner-or-admin to READ the recommendation, caller-owns-repo to WRITE.
	// Returns the created forge issue (iid/web_url/title) and any created-with-warning note.
	// A foreign/unknown run or rec is a 404 (exit 4); an already-filed or mid-filing
	// recommendation is a 409 (exit 5) — both come straight from statusError.
	FileReviewIssue(ctx context.Context, runID, recID, repoID, title, description string) (ReviewIssueFileResult, error)

	// ListRepoEnv reads a repo's run variables (PRD #4416): GET /api/repos/{id}/env.
	// A secret's value is never in the response; a plain value is withheld while the
	// vault is locked. Read-only: the CLI has no write twin.
	ListRepoEnv(ctx context.Context, repoID string) (apitypes.RunEnvListDTO, error)

	// ListMyEnv reads the caller's user-level run variables, which every repo of theirs
	// inherits (PRD #4416 M4): GET /api/me/env. Same response and withholding as ListRepoEnv;
	// read-only, the CLI has no write twin.
	ListMyEnv(ctx context.Context) (apitypes.RunEnvListDTO, error)

	// GetProjectSyncStatus reads a repo's GitHub Projects v2 sync health (PRD #576
	// M7): GET /api/repos/{id}/github-project-sync. RequireUser since M7 moved the
	// route out of the cookie-only group, so a uzc_ Bearer reaches it (issue #428
	// class). Owner-or-admin server-side (GetRepoForUser preflight) — a
	// foreign/unknown repo is a 404 → *ExitError{ExitNotFound}, which the command
	// softens to "not linked" (a repo with NO link row is the SAME 404, "not sync
	// enabled"): both are the not-linked case for a read the CLI treats as normal
	// output, never an error.
	GetProjectSyncStatus(ctx context.Context, repoID string) (ProjectSyncStatus, error)
	// ListIssueTrackerConnections lists the caller's issue tracker connections:
	// GET /api/issue-trackers/connections (RequireUser, so a CLI bearer reaches it).
	ListIssueTrackerConnections(ctx context.Context) ([]IssueTrackerConnection, error)
	// GetIssueTrackerStates reads a linked repo's State mapping and its project's States:
	// GET /api/repos/{id}/issue-tracker-link/states. A foreign repo is a 404 (exit 4), a repo
	// that is not linked, or whose project's State field is run by a state machine or cannot be read as a
	// plain State field, a 409 (exit 5).
	GetIssueTrackerStates(ctx context.Context, repoID string) (IssueTrackerStates, error)
	// ResyncProjectSync re-seeds an already-linked board, picking up newly-added
	// Status options (PRD #576 M7): POST /api/repos/{id}/github-project-sync/resync.
	// RequireUser (moved with the status read) so the CLI Bearer is accepted. A
	// foreign/unknown repo, or one with no link row, is a 404 (exit 4) straight from
	// statusError.
	ResyncProjectSync(ctx context.Context, repoID string) error

	// ListPulls returns a repo's open PRs/MRs as list rows (PRD #1255 M3, D10): GET
	// /api/repos/{id}/pulls, decoded from the {"pulls":[…]} envelope. Owner-scoped +
	// enabled-gated server-side, so a foreign/unknown/disabled repo is a 404 (exit 4);
	// a forge rate-limit shed is a 429 → ExitUnreachable (6). The list carries no
	// per-PR checks by design — check detail is GetPull's job (D4).
	ListPulls(ctx context.Context, repoID string) ([]apitypes.PullDTO, error)
	// GetPull returns one open PR with its checks, reviews and derived merge state
	// (PRD #1255 M3): GET /api/repos/{id}/pulls/{iid}. A PR the forge 404s, or one no
	// longer open, is a 404 (exit 4); a rate-limit shed is a 429 → ExitUnreachable (6).
	// `uzi pr checks --watch` polls this until no check is pending.
	GetPull(ctx context.Context, repoID string, iid int64) (apitypes.PullDetailDTO, error)
	// ListCIRuns returns a repo's CI runs newest-first (PRD #1255 M3): GET
	// /api/repos/{id}/ci/runs?limit=. It returns the runs AND the "unsupported"
	// sentence the {"runs":[…],"unsupported":s} envelope carries — non-empty only on a
	// forge version without the runs endpoint, where the runs list is empty and the
	// caller prints the sentence and exits 0 rather than erroring. limit ≤ 0 omits the
	// query param, so the server's default (30, capped at 100) applies.
	ListCIRuns(ctx context.Context, repoID string, limit int) ([]apitypes.CIRunDTO, string, error)
	// GetCIRun returns one CI run's jobs and steps (PRD #1255 M3): GET
	// /api/repos/{id}/ci/runs/{run_id}. The returned CIRunDetailDTO carries its own
	// Unsupported sentence (non-empty on the ErrForgeVersionUnsupported degrade path,
	// where Jobs is empty), so unlike ListCIRuns it needs no second return.
	GetCIRun(ctx context.Context, repoID string, runID int64) (apitypes.CIRunDetailDTO, error)
	// CreateCIFixRun queues a ci_fix run for a failed pipeline on a ref (PRD #1255
	// M3/D12): POST /api/repos/{id}/ci-fix-runs {"ref"}. D12 moved this route into the
	// Bearer-reachable RequireUser group so a uzc_ token can trigger it. Returns the
	// created run (201). The server re-validates the Fix-CI preconditions, so a ref
	// whose latest cached pipeline is not failed (or has no cached pipeline) is a 409 →
	// ExitConflict (5); a foreign/unknown repo is a 404 (exit 4).
	CreateCIFixRun(ctx context.Context, repoID, ref string) (CreatedRunResult, error)
	// RecoveryArchives returns a run's owner-scoped durable-recovery summary — metadata
	// ONLY, never raw bytes (PRD #1296 D6/D7): GET /api/runs/{id}/archives. RequireUser
	// and owner-or-404 server-side (an admin viewing a foreign run is refused, mirroring
	// ListRunInputs, unless the admin run debug predicate holds: an admin_ro token with
	// UZI_ADMIN_RUN_DEBUG on), so a uzc_ CLI token reaches its OWN runs and nobody
	// else's. A run with no captures returns a zero-value summary (Supported=false,
	// Archives=[]), which the run-detail summary renders as an honest "none/unsupported"
	// rather than a false claim of an available archive.
	RecoveryArchives(ctx context.Context, runID string) (apitypes.RecoveryArchiveSummaryDTO, error)
	// RunFetches returns ONE page of a profile-bound research run's source log (PRD #1906
	// M3): GET /api/runs/{id}/fetches?after=, fetch attempts allowed or refused, oldest
	// first. after is "" for the first page, else the previous page's NextCursor; the
	// server's default (and largest) page is used. RequireUser and strict owner-or-404
	// server-side, like RecoveryArchives. The URL, final URL, content type and reason are
	// site- or agent-controlled text.
	RunFetches(ctx context.Context, runID, after string) (apitypes.RunFetchesDTO, error)
	// DownloadRecoveryArchive streams ONE owner-owned capture's decrypted bundle bytes to
	// w and returns the number of bytes written (PRD #1296 D4/D7): GET
	// /api/runs/{id}/archives/{captureID}/download. It is deliberately NOT built on the
	// JSON read path (doJSONRead caps at 32 MiB and JSON-decodes — unusable for a 64 MiB
	// binary): it streams straight from the response body through io.Copy, so neither the
	// client nor the caller buffers a whole bundle. A non-2xx status is mapped to the
	// documented exit code BEFORE any byte reaches w (a 409 expired/unavailable → exit 5, a
	// 404 → exit 4); a mid-stream transport failure returns the bytes-so-far and an
	// ExitUnreachable error, so the caller detects the short read and refuses to publish a
	// partial file. The Bearer credential rides through the same credentialSafeBase guard
	// every other request uses, so a plaintext base URL is refused before the token leaves.
	DownloadRecoveryArchive(ctx context.Context, runID, captureID string, w io.Writer) (int64, error)
	// RecoveryHolds returns the caller's owner-wide custody holds + aggregate (PRD #1349 M5,
	// D7): GET /api/recovery/holds. RequireUser and owner-scoped in SQL, so a uzc_/uza_ CLI
	// token reaches its OWN holds and nobody else's. `uzi run recovery <run-id>` narrows the
	// returned list to one run client-side. Holds is always a JSON array (never null).
	RecoveryHolds(ctx context.Context) (apitypes.RecoveryCustodyHoldsDTO, error)
	// RecoveryHoldsScoped reads another user's holds (?user=<uuid>) or the holds of one run
	// (?run=<uuid>) under admin run debug (issue #4198); exactly one of userID and runID must
	// be non-empty. The response's OwnerID names whose holds they are and is empty from a
	// server that predates the feature (which ignores the query and answers owner-wide).
	RecoveryHoldsScoped(ctx context.Context, userID, runID string) (apitypes.RecoveryCustodyHoldsDTO, error)
	// DiscardRecoveryHold discards ONE exact owner-owned open custody hold (PRD #1349 M5,
	// D7/D9): DELETE /api/runs/{runID}/recovery-holds/{holdID}?confirm=discard. The
	// ?confirm=discard field is REQUIRED (the server's only mutating form) and this method
	// always sends it — the CLI's own interactive prompt / --yes gate is the human
	// confirmation, and this is the wire confirmation the server demands. A 404 (foreign,
	// absent, or already-settled hold) maps to ExitNotFound; a 200 means the hold was
	// discarded. Mounted under the same RequireUser /runs group as the archive DELETE.
	DiscardRecoveryHold(ctx context.Context, runID, holdID string) error
	// FreshResumePreview and StartFreshResume are the owner's fresh resume read and confirm
	// (issue #4628). The start's request id is one per confirm action; see StartFreshResume.
	FreshResumePreview(ctx context.Context, runID string) (apitypes.FreshResumePreviewDTO, error)
	StartFreshResume(ctx context.Context, runID string, req apitypes.FreshResumeStartRequest) (apitypes.FreshResumeStartDTO, error)
	// HeldPublications lists a run's held-work publications (issue #2545):
	// GET /api/runs/{runID}/held-publications. RequireUser and owner-or-404, so a uzc_ CLI token
	// reaches its OWN runs only; an admin_ro (uza_) token may also read a foreign run's list when
	// the server's admin run debug flag is on (the response is marked admin_debug_read).
	// Publications is always a JSON array (never null).
	HeldPublications(ctx context.Context, runID string) (apitypes.HeldPublicationsDTO, error)
	// ExpireHeldPublications makes every ACKNOWLEDGED held publication of the run due now
	// (issue #2545): POST /api/runs/{runID}/held-publications/expire. It deletes nothing itself
	// (the server's cleanup pass deletes the refs), and the CLI's own prompt / --yes gate is the
	// human confirmation. A 404 (foreign or absent run) maps to ExitNotFound.
	ExpireHeldPublications(ctx context.Context, runID string) (apitypes.HeldPublicationsExpireDTO, error)
}

// ProjectSyncStatus mirrors the handler's getGithubProjectSyncStatusResponse JSON
// (PRD #576 M7): a repo's project link health snapshot. LastSyncedAt/LastError are
// pointers so a never-synced or healthy link decodes them as nil rather than a zero
// value; UnmatchedColumns is always a JSON array (never null) server-side, so `uzi
// project-sync status` can range it unconditionally.
type ProjectSyncStatus struct {
	ProjectNumber    int64      `json:"project_number"`
	OwnedByUzi       bool       `json:"owned_by_uzi"`
	LastSyncedAt     *time.Time `json:"last_synced_at"`
	LastError        *string    `json:"last_error"`
	ItemCount        int        `json:"item_count"`
	UnmatchedColumns []string   `json:"unmatched_columns"`
	NoDoneOption     bool       `json:"no_done_option"`
}

// ErrNoDisposition is returned by DeleteDisposition when the recommendation had
// no disposition to undo (the endpoint answers 404). It is a plain error, NOT an
// *ExitError, so `uzi review undo` can treat it as "already undone" (a friendly
// message, exit 0) instead of a hard not-found failure.
var ErrNoDisposition = errors.New("no disposition to undo")

// ErrFindingNothingToUndo is returned by UndoFinding when the coordinate had no dismissal or
// done to undo (DELETE .../disposition and its legacy DELETE .../dismiss fallback both answer
// 404 — an unknown/foreign id or a coordinate that is open, filed or being filed, deliberately
// indistinguishable, no existence oracle). Like
// ErrNoDisposition it is a plain error, NOT an *ExitError, so `uzi findings undo` can treat it as
// "already undone" (a friendly message, exit 0) instead of a hard not-found failure.
var ErrFindingNothingToUndo = errors.New("no dismissal or done to undo")

// maxRespBytes caps how much of a response body the client reads, so a broken or
// hostile endpoint cannot make the CLI allocate without bound. 32 MiB is far above
// any real run-detail or message-history payload.
const maxRespBytes = 32 << 20

// logsPageSize bounds each /messages request RunLogs makes, so a large run's
// history is fetched in fixed-size pages instead of one unbounded response that
// could die mid-body (issue #160). Paging is transparent to callers: RunLogs
// reassembles the full slice before returning, so the Client interface and every
// caller see the same all-or-nothing "complete history or an error" contract.
const logsPageSize = 200

// LogsPageQuery is one page request for RunLogsPage (PRD #1137). Exactly one of the
// three window forms is used: After (ascending from seq, the legacy page), Tail (the
// newest n, ascending), or Before+Limit (the newest <=Limit with seq < Before,
// ascending). PayloadMax (when > 0) trims the two bulky payload fields server-side and
// is combinable with any form. Zero fields are omitted from the request.
type LogsPageQuery struct {
	After      int32
	Before     int32
	Tail       int32
	Limit      int32
	PayloadMax int32
}

// maxLogsMessages is a hostile/compromised-server backstop for RunLogs: the loop
// stops on an EMPTY page, so a server that always returns a full page with
// strictly-increasing seqs never terminates and would grow the accumulator until
// OOM. This caps the aggregate — the per-page 32 MiB LimitReader and 30s timeout
// already bound each request, this bounds the whole fetch. It is sized ~1000x above
// any real run (the largest observed in issue #160 was 887 messages), so it never
// truncates a legitimate history — only a misbehaving server hits it. A var, not a
// const, purely so the backstop test can lower it and restore it in a defer.
var maxLogsMessages = 1_000_000

// HTTPClient is the live API client. It talks only to leaf packages (apitypes +
// net/http + stdlib), keeping cmd/uzi off the server stack.
type HTTPClient struct {
	BaseURL string
	Token   string
	HTTP    *http.Client

	// StreamRun tuning, zero = the package defaults. Unexported so they are not part
	// of the CLI's configuration surface: they exist so the stream tests can drive
	// the reconnect/reconcile timing deterministically instead of sleeping for real
	// seconds, which is the difference between pinning the recovery contract and
	// hoping for it.
	streamReconcile   time.Duration
	streamBackoffBase time.Duration
	streamBackoffMax  time.Duration
	// streamAfter, when set, replaces time.After for the reconnect backoff wait so
	// a test can observe how often the redial deadline is armed and fire it on cue.
	streamAfter func(time.Duration) <-chan time.Time
}

// NewHTTPClient builds the live client from resolved settings.
func NewHTTPClient(s Settings) *HTTPClient {
	return &HTTPClient{
		BaseURL: s.URL,
		Token:   s.Token,
		HTTP: &http.Client{
			Timeout: 30 * time.Second,
			// Refuse every redirect. The https guard in newRequest only vets the
			// INITIAL URL; without this, Go's default policy would follow a 3xx
			// and replay `Authorization: Bearer <uzc_/uza_>` across a same-host
			// scheme downgrade (https→http), handing the token to a cleartext
			// endpoint. A legitimate uzi /api/* endpoint never redirects, so a
			// redirect is refused (surfaces as a clean transport failure, exit 6),
			// never followed — mirroring the worker's redirect:"error" posture.
			CheckRedirect: refuseRedirect,
		},
	}
}

// refuseRedirect is the CheckRedirect policy for the live client: it rejects any
// redirect hop rather than let net/http forward the bearer token to the redirect
// target. Returning a non-nil error makes Client.Do fail (and, per net/http, the
// intermediate response body is already closed) instead of following the hop.
func refuseRedirect(req *http.Request, _ []*http.Request) error {
	return fmt.Errorf("refusing to follow redirect to %s: uzi API endpoints never redirect", req.URL.Redacted())
}

var _ Client = (*HTTPClient)(nil)

// newRequest builds a request to base+path with an optional JSON body, rejecting a
// non-https base URL before any credential is attached. This is a credential-leak
// guard, not a nicety: --url / $UZI_URL / config flow verbatim into BaseURL, and
// every authenticated method attaches `Authorization: Bearer <uzc_/uza_>` — so a
// plaintext or attacker-controlled URL would leak the token in the clear (and the
// login flow's PKCE verifier rides these requests too). https everywhere, with an
// http exception ONLY for the loopback compose stack (127.0.0.1/localhost). Mirrors
// the server's https-only FORGE_ALLOWED_BASE_URLS.
func (c *HTTPClient) newRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	u, err := c.credentialSafeBase()
	if err != nil {
		return nil, err
	}
	full := strings.TrimRight(u.String(), "/") + path
	req, err := http.NewRequestWithContext(ctx, method, full, body)
	if err != nil {
		return nil, Exitf(ExitGeneric, "build request: %v", err)
	}
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	return req, nil
}

// credentialSafeBase parses and vets BaseURL, returning it only when it is safe to
// attach a credential to. It is the SINGLE gate for that decision: newRequest uses
// it for every REST call and StreamRun uses it for the WebSocket dial (PRD #112 M2),
// because the socket carries the same `Authorization: Bearer <uzc_/uza_>` header and
// a second copy of this check is a second thing that can drift. A transport added
// later must call this before it sends the token, not re-derive the rule.
func (c *HTTPClient) credentialSafeBase() (*url.URL, error) {
	base := strings.TrimSpace(c.BaseURL)
	if base == "" {
		return nil, Exitf(ExitUsage, "no uzi API URL configured: pass --url or set $UZI_URL")
	}
	u, err := url.Parse(base)
	if err != nil || u.Host == "" || u.Scheme == "" {
		return nil, Exitf(ExitUsage, "invalid uzi API URL %q", base)
	}
	if u.Scheme != "https" && !isLoopbackURL(u) {
		return nil, Exitf(ExitUsage,
			"refusing to send credentials to %q: only https (or http on 127.0.0.1/localhost) is allowed — a plaintext URL leaks your token",
			base)
	}
	return u, nil
}

// isLoopbackURL reports whether the URL's host is loopback (127.0.0.0/8, ::1) or
// the literal "localhost" — the only hosts the http scheme is permitted for.
func isLoopbackURL(u *url.URL) bool {
	host := u.Hostname()
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// doJSONRead performs one request with an optional JSON body and returns the
// response plus its (capped) body, already drained and closed. Every transport
// failure is returned as an *ExitError (ExitUnreachable): a raw error leaking to
// main would be misclassified as a usage error (see ExitCodeFor). The caller owns
// HTTP-status classification, since some callers (the poll loop) branch on
// non-error statuses like 202/410 that others treat as failures.
func (c *HTTPClient) doJSONRead(ctx context.Context, method, path string, reqBody any) (*http.Response, []byte, error) {
	return c.doJSONReadOwner(ctx, method, path, reqBody, false)
}

func (c *HTTPClient) doJSONReadOwner(ctx context.Context, method, path string, reqBody any, ownerRun bool) (*http.Response, []byte, error) {
	return c.doJSONReadWith(ctx, c.HTTP, method, path, reqBody, ownerRun)
}

// doJSONReadWith is doJSONRead over an explicit *http.Client: the request is still built by
// newRequest (the https and destination guards run before any credential is attached), and only
// the transport-level client differs. A caller that needs a different Timeout passes a shallow
// copy of c.HTTP, which keeps Transport and CheckRedirect (refuseRedirect).
func (c *HTTPClient) doJSONReadWith(ctx context.Context, hc *http.Client, method, path string, reqBody any, ownerRun bool) (*http.Response, []byte, error) {
	var body io.Reader
	if reqBody != nil {
		b, err := json.Marshal(reqBody)
		if err != nil {
			return nil, nil, Exitf(ExitGeneric, "encode request: %v", err)
		}
		body = bytes.NewReader(b)
	}
	req, err := c.newRequest(ctx, method, path, body)
	if err != nil {
		return nil, nil, err
	}
	if input, ok := reqBody.(apitypes.RunInputRequest); ok && input.SemanticApproval != nil {
		req.Header.Set(apitypes.SemanticIdentityHeader, apitypes.SemanticIdentityVersion)
	}
	resp, err := hc.Do(req)
	if err != nil {
		// Any error from Do is a transport failure (dial refused, DNS, TLS,
		// timeout, context deadline): exit ExitUnreachable either way, but
		// transportExit words any timeout (including a connect/TLS/DNS timeout)
		// differently from a non-timeout connection failure.
		return nil, nil, transportExit(c.BaseURL, err)
	}
	defer func() { _ = resp.Body.Close() }()
	limit := int64(maxRespBytes)
	if ownerRun && resp.StatusCode >= 200 && resp.StatusCode < 300 && resp.Header.Get(apitypes.SemanticIdentityHeader) == apitypes.SemanticIdentityVersion {
		limit = apitypes.OwnerRunMaxBytes
	}
	var respBody []byte
	if ownerRun && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		respBody, err = readOwnerResponse(resp.Body, limit)
	} else {
		respBody, err = io.ReadAll(io.LimitReader(resp.Body, maxRespBytes))
	}
	if err != nil {
		return nil, nil, Exitf(ExitUnreachable, "reading response from uzi: %v", err)
	}
	return resp, respBody, nil
}

// get executes a GET and, on a 2xx, decodes the body into out (out may be nil to
// discard). Every failure — transport, HTTP status, or decode — is returned as an
// *ExitError carrying the right process exit code.
func (c *HTTPClient) get(ctx context.Context, path string, out any) error {
	resp, body, err := c.doJSONRead(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	return decode2xx(resp, body, path, out)
}

// postJSON executes a POST with a JSON body and, on a 2xx, decodes the reply into
// out (out may be nil). Non-2xx maps to the documented exit code via statusError.
func (c *HTTPClient) postJSON(ctx context.Context, path string, reqBody, out any) error {
	resp, body, err := c.doJSONRead(ctx, http.MethodPost, path, reqBody)
	if err != nil {
		return err
	}
	return decode2xx(resp, body, path, out)
}

// put executes a PUT with a JSON body and, on a 2xx, decodes the reply into out
// (out may be nil — the disposition endpoint answers 204). Non-2xx maps to the
// documented exit code via statusError. Mirrors postJSON with http.MethodPut.
func (c *HTTPClient) put(ctx context.Context, path string, reqBody, out any) error {
	resp, body, err := c.doJSONRead(ctx, http.MethodPut, path, reqBody)
	if err != nil {
		return err
	}
	return decode2xx(resp, body, path, out)
}

// patch executes a PATCH with a JSON body and, on a 2xx, decodes the reply into
// out. Mirrors put with http.MethodPatch — PATCH is the verb for a partial update
// whose absent fields mean "leave alone" (PRD #104 M3's worker rebind).
func (c *HTTPClient) patch(ctx context.Context, path string, reqBody, out any) error {
	resp, body, err := c.doJSONRead(ctx, http.MethodPatch, path, reqBody)
	if err != nil {
		return err
	}
	return decode2xx(resp, body, path, out)
}

// del executes a DELETE and treats any 2xx (the endpoint answers 204) as success,
// discarding the (empty) body. Non-2xx maps to the documented exit code.
func (c *HTTPClient) del(ctx context.Context, path string) error {
	resp, body, err := c.doJSONRead(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	return decode2xx(resp, body, path, nil)
}

// delRead executes a DELETE and, on a 2xx, decodes the response body into out
// (out may be nil to discard). It mirrors del but is for a DELETE that RETURNS a
// body — the schedules pause-all resume route answers 200 with the resulting state,
// where the ordinary del discards it. Non-2xx maps to the documented exit code.
func (c *HTTPClient) delRead(ctx context.Context, path string, out any) error {
	resp, body, err := c.doJSONRead(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	return decode2xx(resp, body, path, out)
}

// decode2xx maps a non-2xx status to an *ExitError and otherwise decodes the body
// into out (nil to discard). Shared by get and postJSON so success/error handling
// is identical across verbs.
func decode2xx(resp *http.Response, body []byte, path string, out any) error {
	if resp.StatusCode/100 != 2 {
		return statusError(resp.StatusCode, body, resp.Header.Get("Retry-After"))
	}
	if out != nil {
		if err := json.Unmarshal(body, out); err != nil {
			return Exitf(ExitGeneric, "malformed response from uzi (%s): %v", path, err)
		}
	}
	return nil
}

// transportExit maps an error from http.Client.Do to the ExitUnreachable
// *ExitError. Any timeout (see isTimeout) is worded as "did not respond in time
// (the server may be slow or unreachable)" rather than "cannot reach": the server
// may be reachable but slow, and the old wording pointed an investigation at the
// network first. That includes a connect, TLS-handshake or DNS timeout, which is
// why the wording still names "unreachable". A refused connection, a DNS
// no-such-host, a TLS verification failure, context.Canceled or any other
// non-timeout error keeps the "cannot reach" wording.
func transportExit(baseURL string, err error) *ExitError {
	if isTimeout(err) {
		return Exitf(ExitUnreachable, "uzi at %s did not respond in time (the server may be slow or unreachable): %v", baseURL, transportMsg(err))
	}
	return Exitf(ExitUnreachable, "cannot reach uzi at %s: %v", baseURL, transportMsg(err))
}

// isTimeout reports whether err is a deadline/timeout: context.DeadlineExceeded
// anywhere in the chain, or a net.Error (which *url.Error implements) whose
// Timeout() is true. On current Go the caller's context deadline, the
// http.Client Timeout and a dial timeout all match BOTH checks; the net.Error
// check catches a timeout that does not wrap context.DeadlineExceeded, notably
// net/http's TLS handshake timeout (the default transport's TLSHandshakeTimeout).
func isTimeout(err error) bool {
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

// transportMsg unwraps a *url.Error so the message reads as the underlying cause
// (dial/DNS/TLS/timeout) rather than repeating the request URL.
func transportMsg(err error) string {
	var ue *url.Error
	if errors.As(err, &ue) && ue.Err != nil {
		return ue.Err.Error()
	}
	return err.Error()
}

// ReasonOutcomePendingConfirmationRequired is the server's typed-409 reason code (PRD #1391 Run B
// M3d, D13) for a cancel of a run whose executor journaled a terminal outcome held on its worker:
// the cancel needs the explicit --discard-pending-outcome flag. Matched on the *ExitError.Reason
// field so the CLI branches on the exact condition rather than the human message text.
const ReasonOutcomePendingConfirmationRequired = "outcome_pending_confirmation_required"

// ReasonGateRevisionMismatch is the server's typed-409 reason code (PRD #1795 D5) for a plan-gate
// verdict sent with an expected_gate_revision the run no longer shows: a newer plan was presented,
// or the run is no longer at the gate. Nothing was written. The body's current_gate_revision is
// carried on *ExitError.CurrentGateRevision.
const ReasonGateRevisionMismatch = "gate_revision_mismatch"

// ReasonPlanExpired is the server's typed-409 reason code (issue #5068) for a plan-gate verdict
// (approve, revise or reject; a late cancel gets the plain run-finished 409) that lost the race to the plan-approval expiry: the run was
// cancelled with stop_reason "plan approval timed out" and the decision was not applied. Unlike
// ReasonGateRevisionMismatch there is nothing to refetch and retry: the run is finished.
const ReasonPlanExpired = "plan_expired"

// ReasonCodexPoolUnavailable is the typed 422 reason (issue #3719) beside the stable
// no_credential_for_harness code when a run start or MR rework is refused because the user's
// Codex account mode is auto and no pooled account can be bound. The CLI names it in the
// message so the cause is visible without --json.
const ReasonCodexPoolUnavailable = "codex_pool_unavailable"

// Reasons of the two 500s PUT /api/me/model-settings answers beyond a plain internal error
// (PRD #3264): the write's outcome is unknown, or it is durable but could not be read back.
const (
	ReasonSettingsCommitUnknown       = "settings_commit_unknown"
	ReasonSettingsSavedReadbackFailed = "settings_saved_readback_failed"
)

// Reasons of PUT /api/me/agent-templates/{id}/model-pins beyond a plain error (PRD #3264 M3): a
// builtin or global template, and the same two post-write 500s as the model-settings write.
const (
	ReasonTemplateNotEditable         = "template_not_editable"
	ReasonTemplateCommitUnknown       = "template_commit_unknown"
	ReasonTemplateSavedReadbackFailed = "template_saved_readback_failed"
)

// Typed owner-reset refusals never authorize rebinding or retrying consent.
const (
	ReasonMilestoneReconciliationRequired = "milestone_reconciliation_required"
	ReasonMilestoneReconciliationConflict = "milestone_reconciliation_conflict"
	ReasonMilestoneReconciliationNotReady = "milestone_reconciliation_not_ready"
)

// statusError maps a non-2xx status to an *ExitError with the documented exit
// code, folding in the server's {"error": "..."} message when present. retryAfter
// is the response's Retry-After header (empty when absent), read only for a 429. A
// typed error body's machine-readable `reason` is carried on the *ExitError.Reason so a
// caller can branch on the exact server condition (PRD #1391 Run B M3d's cancel gate).
func statusError(status int, body []byte, retryAfter string) *ExitError {
	msg := serverErrMsg(body)
	reason := serverErrReason(body)
	e := buildStatusError(status, msg, reason, retryAfter)
	e.Reason = reason
	switch reason {
	case ReasonPlanExpired:
		e = Exitf(ExitConflict, "the plan approval expired and the run was cancelled; this decision was not applied")
	case ReasonMilestoneReconciliationRequired:
		e = Exitf(ExitConflict, "milestone contract changed; review uzi run get, then explicitly approve with --reset-milestones --reason --expected-gate-revision --expected-reset-state-digest --expected-completion-revision (positive revision or null)")
	case ReasonMilestoneReconciliationConflict:
		e = Exitf(ExitConflict, "reset consent is stale or conflicts with the current gate; review uzi run get again and make a new explicit decision with its bindings; consent was not retried")
	case ReasonMilestoneReconciliationNotReady:
		e = Exitf(ExitConflict, "milestone reset is not ready; request a plan revision to attempt a fresh published checkpoint; if revisions are exhausted, cancel and start a new run")
	}
	// The model-settings write's two 500s are worded here, not from the server text, so the
	// message never implies a rollback the client cannot prove.
	switch reason {
	case ReasonSettingsCommitUnknown:
		e = Exitf(ExitUnreachable, "the save may or may not have been applied; check with `uzi settings get`")
	case ReasonSettingsSavedReadbackFailed:
		e = Exitf(ExitUnreachable, "settings saved; reading them back failed")
	case ReasonTemplateCommitUnknown:
		e = Exitf(ExitUnreachable, "the save may or may not have been applied; check with `uzi agent-template show`")
	case ReasonTemplateSavedReadbackFailed:
		e = Exitf(ExitUnreachable, "template pins saved; reading them back failed")
	}
	// A builtin or global template is not an auth-scope problem, so the generic admin-scope hint
	// of a 403 is replaced by the web-UI pointer.
	if status == http.StatusForbidden && reason == ReasonTemplateNotEditable {
		e = Exitf(ExitAuth, "builtin and global templates are edited in the web UI by an admin")
	}
	e.Reason = reason
	if reason == ReasonGateRevisionMismatch {
		e.CurrentGateRevision = serverErrCurrentGateRevision(body)
	}
	return e
}

func buildStatusError(status int, msg, reason, retryAfter string) *ExitError {
	switch {
	case status == http.StatusTooManyRequests:
		// A 429 is a rate-limit shed, not a bad request: the server (or the forge it
		// proxies) is temporarily unwilling to serve, so it exits ExitUnreachable (6)
		// like a 5xx — transient, back off and retry — NOT ExitGeneric, which a 429
		// fell through to before this case existed. The Retry-After hint is folded
		// into the message AND carried structurally on the *ExitError so a polling
		// caller (`uzi pr checks --watch`) backs off for exactly that window.
		d := parseRetryAfter(retryAfter)
		if msg == "" {
			msg = "the server rate-limited this request; back off and retry"
		}
		if d > 0 {
			msg = fmt.Sprintf("%s (retry after %s)", msg, d)
		}
		e := Exitf(ExitUnreachable, "%s", msg)
		e.RetryAfter = d
		return e
	case status == http.StatusBadRequest:
		if msg == "" {
			msg = "bad request"
		}
		return Exitf(ExitUsage, "%s", msg)
	case status == http.StatusUnprocessableEntity:
		// A 422 is the server rejecting the request's CONTENT (a past `until`, an
		// issue-target schedule repointed to another repo): a usage error like a 400,
		// so it exits 2 and the message names the offending value.
		if msg == "" {
			msg = "unprocessable request"
		}
		if reason == ReasonCodexPoolUnavailable {
			msg += " (reason: " + reason + ")"
		}
		return Exitf(ExitUsage, "%s", msg)
	case status == http.StatusUnauthorized:
		if msg == "" {
			msg = "authentication required or token invalid — run `uzi auth token` or set $UZI_TOKEN"
		}
		return Exitf(ExitAuth, "%s", msg)
	case status == http.StatusForbidden:
		// Two 403 families reach the CLI: the admin_ro scope gate on admin views, and the jobs
		// API's typed reasons for a uzp_ product token. Owner-scoped reads 404 a foreign
		// resource, never 403. Branch on the typed reason so each gets the right hint.
		if msg == "" {
			msg = "forbidden"
		}
		switch reason {
		case "insufficient_scope":
			return Exitf(ExitAuth, "%s: this token's scope does not allow that; the jobs API needs a token with the jobs:run scope (create, cancel) or jobs:read scope (reads)", msg)
		case "job_type_not_allowed":
			return Exitf(ExitAuth, "%s: this product token is not allowed to create jobs of that type", msg)
		}
		return Exitf(ExitAuth, "%s: your token lacks the required scope (admin views need an admin-scoped token)", msg)
	case status == http.StatusNotFound:
		if msg == "" {
			msg = "not found"
		}
		return Exitf(ExitNotFound, "%s", msg)
	case status == http.StatusConflict:
		if msg == "" {
			msg = "conflict"
		}
		return Exitf(ExitConflict, "%s", msg)
	case status == http.StatusRequestEntityTooLarge:
		if msg == "" {
			msg = "request too large"
		}
		return Exitf(ExitUsage, "%s", msg)
	case status >= 500:
		if msg == "" {
			msg = fmt.Sprintf("server error (%d)", status)
		}
		return Exitf(ExitUnreachable, "%s", msg)
	default:
		if msg == "" {
			msg = fmt.Sprintf("request failed (%d)", status)
		}
		return Exitf(ExitGeneric, "%s", msg)
	}
}

// serverErrMsg extracts the message from the API's {"error": "..."} body, or ""
// when the body is not that shape.
func serverErrMsg(body []byte) string {
	var e struct {
		Error string `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil {
		return strings.TrimSpace(e.Error)
	}
	return ""
}

// serverErrReason extracts the machine-readable `reason` from a typed error body
// ({"error", "reason"}), or "" when the body carries none (the plain {"error"} shape).
func serverErrReason(body []byte) string {
	var e struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(body, &e) == nil {
		return strings.TrimSpace(e.Reason)
	}
	return ""
}

// serverErrCurrentGateRevision extracts current_gate_revision from a gate_revision_mismatch
// body (PRD #1795 D5), or 0 when the body carries none (the run shows no revision).
func serverErrCurrentGateRevision(body []byte) int64 {
	var e struct {
		Current int64 `json:"current_gate_revision"`
	}
	if json.Unmarshal(body, &e) == nil {
		return e.Current
	}
	return 0
}

// parseRetryAfter parses a Retry-After header into a backoff duration. The api's
// forge-view routes send whole seconds (strconv.Itoa on a rounded-up count), which
// is the common form; the HTTP-date form is also accepted so a proxy that rewrites
// it does not silently zero the hint. An unparseable or non-positive value is 0
// (no hint), so the caller falls back to its own default interval.
func parseRetryAfter(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		if secs <= 0 {
			return 0
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d
		}
	}
	return 0
}
