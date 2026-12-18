// Thin API client. All requests are same-origin (nginx proxies /api) and rely
// on the HttpOnly auth cookie, so we always send credentials. Requests echo the
// readable CSRF cookie in X-CSRF-Token, including reads that can restore a vault.
//
// MOCK MODE: when built with VITE_UZI_MOCK=1 the exported `api` object and the
// run socket factory are swapped for fully in-browser implementations
// (src/mocks/*) — no request ever leaves the page. The flag is baked at build
// time, so a mock bundle physically contains no code path to a live backend.

import { mockApi } from "../mocks/mockApi";
import { MockRunSocket } from "../mocks/socket";
// ApiError moved to its own leaf module to break the api → mockApi → api
// runtime import cycle (issue #165); imported here for api.ts's own internal
// uses. TypeScript permits importing a name this module also re-exports below.
import { ApiError } from "./apiError";
import type { SemanticGateApproval } from "./semanticGate";

export const MOCK_MODE = import.meta.env.VITE_UZI_MOCK === "1";

// ── DTO types (moved to ./apiTypes, issue #960) ──────────────────────────────
// Every request/response DTO now lives in ./apiTypes; re-export the whole set so
// the lib/api barrel surface is byte-identical for its importers. The explicit
// type import below names only the DTOs this module's own code (realApi, the
// request helpers, ProjectSyncVisibility) references in its signatures.
import type {
  AgentSource,
  CrossCheckHistoryDTO,
  CrossCheckHistoryAvailabilityDTO,
  CrossCheckHistoryParams,
  AdminBlockedRepos,
  AdminRepoActivity,
  AdminMaintenance,
  MaintenanceState,
  AdminDockerAllowlistRepos,
  AdminWorkerSizes,
  AdminWorkerSizeWrite,
  WorkerSizeSpec,
  AdminCodexRateLimits,
  AdminRateLimits,
  AdminUsage,
  AdminWorker,
  AgentSelectionInput,
  MilestoneResetOptions,
  PolicyHoldResumeRequest,
  PolicyHoldResumeResponse,
  AgentSourceApplyResult,
  AgentSourceView,
  AgentTemplate,
  AgentTemplateInput,
  AllocationsInput,
  AuthConfig,
  BindMode,
  Board,
  BoardPrefs,
  Branding,
  BuildInfo,
  BuiltinDefinition,
  Card,
  ChatListResponse,
  CliAuthRequestMeta,
  AccountResetLink,
  ResetLinkPreview,
  ResetLinkPreviewRequest,
  ResetLinkRedeemRequest,
  OAuthAuthorizeRequest,
  OAuthConnection,
  AdminOAuthConnection,
  OAuthRedirect,
  EffectiveSettings,
  ModelSettingsFieldError,
  ModelSettingsPatch,
  ModelSettingsSaveResponse,
  ScheduleSettingsPreview,
  ScheduleSettingsPreviewRequest,
  StartPreview,
  StartPreviewRequest,
  CliToken,
  CliTokenMint,
  CliTokenScope,
  AdminDeleteProductResponse,
  AdminProductToken,
  MintableProduct,
  Product,
  ProductPatch,
  RotateProductClientSecretResponse,
  ProductSkills,
  ProductEgressProfile,
  ProductToken,
  ProductTokenMint,
  ProductTokenExpiry,
  ProductTokenScope,
  CreatedIssue,
  FindingGroupDraft,
  FileFindingRequest,
  FindingGroupFileRequest,
  FindingGroupFileResult,
  EgressProfile,
  EgressProfileProblem,
  EgressProfileWriteInput,
  ForgeConfig,
  ForgeConnection,
  HealthDoc,
  IssueTrackerConfig,
  IssueTrackerConnection,
  IssueTrackerLinkRequest,
  IssueTrackerLinkResult,
  IssueTrackerProject,
  IssueTrackerStateMapping,
  IssueTrackerStatesView,
  IssueTrackerTag,
  HostedConfig,
  IncidentalFinding,
  IncidentalFindingBacklog,
  IncidentalFindingBucket,
  IncidentalFindingFileResult,
  IncidentalFindingIssueDraft,
  IssueDetail,
  IssueDraft,
  JudgeAdminBacklog,
  JudgeAdminDispositionResult,
  JudgeBacklog,
  JudgeBacklogBucket,
  JudgeCategoryStats,
  JudgeDispositionCoord,
  JudgeDispositionResult,
  JudgeDispositionScope,
  Memory,
  MyCodexRateLimits,
  MyRateLimitsResponse,
  OverrideRequestState,
  JudgeSkip,
  PendingJudge,
  PrivilegeReport,
  ProjectSyncOwnerKind,
  ProjectSyncStatus,
  HeldPublications,
  RecoveryArchiveSummary,
  FreshResumePreview,
  FreshResumeStart,
  FreshResumeStartRequest,
  RecoveryCustodyHolds,
  ReleaseCheckStatus,
  Repo,
  Run,
  RunInputKind,
  RunListItem,
  RunMessage,
  RunStartBody,
  SetRunCiAutofixResponse,
  RunSummaryItem,
  RunNowResponse,
  RunReview,
  RunSocketLike,
  CIEpisodePage,
  Schedule,
  ScheduleCatalog,
  ScheduleInput,
  SchedulePauseDTO,
  SchedulePreviewInput,
  SecretDependents,
  SecretMeta,
  TestSecretResult,
  SelfUsage,
  SessionResponse,
  VaultStatus,
  VaultEnableResponse,
  VaultDisableResponse,
  SettingsResponse,
  Skill,
  SkillCreateInput,
  SkillUpdateInput,
  SlackLink,
  SlackNotifyPrefs,
  SlackNotifyPrefsPatch,
  SteerInput,
  TemplateAllocation,
  TemplateAllocationsInput,
  TemplateSkills,
  RunEnvDeleteResult,
  RunEnvList,
  RunEnvVar,
  RunEnvWriteInput,
  ToolAllowlistEntry,
  ToolAllowlistWriteInput,
  TriageCounts,
  UpdateSettingsPayload,
  User,
  UserSettings,
  UserSettingsPatch,
  Worker,
  CodexAccountMode,
  HibernationResult,
  AdminSharedProvider,
  AdminSharedProviderList,
  AdminSharedProviderCreateInput,
  AdminProviderGrants,
  AdminRevokeRecipients,
  CreateProviderInput,
  ProviderAuthStyle,
  ProviderDTO,
  ProviderModelMap,
  ProvidersList,
  ProviderTestResult,
  EvalConfirmRequest,
  EvalCreateRequest,
  EvalExtendRequest,
  EvalHoldoutMetadata,
  EvalListPage,
  EvalComparison,
  EvalComparisonSelector,
  EvalWeights,
  EvalPublicationCleanupVerification,
  EvalPublicationPolicy,
  EvalPublicationPolicyInput,
  EvalReport,
  EvalView,
  HoldoutImageList,
} from "./apiTypes";
export type * from "./apiTypes";
export { DEFAULT_AUTOPILOT_LABEL, RATE_LIMIT_SOURCES } from "./apiTypes";

// Board visibility of a linked GitHub Project v2 (PRD #557). `public` round-trips
// through the GET/PUT visibility routes — GitHub's `ProjectV2.public` is both
// readable and writable, so the toggle reflects and writes true state.
// Not exported: used only as the internal response type of the visibility client
// methods below (no external consumer imports it by name).
interface ProjectSyncVisibility {
  public: boolean;
}

// TERMINAL_RUN_STATUSES / isTerminalRun moved to the ./runStatus leaf module to
// break the api → mockApi → api runtime import cycle (issue #165). Only
// isTerminalRun is re-exported here — the barrel is its consumers' entry point.
// TERMINAL_RUN_STATUSES was also re-exported for surface parity but nothing
// imported it via the barrel (its only consumer takes it from ./runStatus
// directly), so the dead re-export was dropped (issue #596).
export { isTerminalRun } from "./runStatus";

// runSocketUrl builds the same-origin WebSocket URL for a run. The HttpOnly auth
// cookie rides along automatically (same origin through nginx); Origin==Host is
// enforced server-side against cross-site hijacking.
function runSocketUrl(runId: string): string {
  const proto = window.location.protocol === "https:" ? "wss:" : "ws:";
  return `${proto}//${window.location.host}/api/ws?run=${encodeURIComponent(runId)}`;
}

// createRunSocket is the single place a run socket is constructed, so mock mode
// swaps the transport without touching the streaming hook.
export function createRunSocket(runId: string): RunSocketLike {
  if (MOCK_MODE) return new MockRunSocket(runId);
  // A real WebSocket is runtime-compatible with RunSocketLike (the hook's
  // handlers simply ignore the extra Event arguments); the cast bridges the
  // nominal handler types.
  return new WebSocket(runSocketUrl(runId)) as unknown as RunSocketLike;
}

// isHttpsUrl guards rendering forge-supplied URLs as links: only https URLs are
// turned into anchors, so a hostile or malformed web_url (e.g. javascript:) is
// never made clickable.
export function isHttpsUrl(url: string | null | undefined): boolean {
  return typeof url === "string" && url.startsWith("https://");
}

// preferForgeUrl chooses the forge-supplied persisted MR/PR URL when it is a usable
// https URL (PRD #65 D8 — the forge's own canonical URL), else the caller's
// reconstructed fallback (forgeUrls.mergeRequestUrl builds the per-forge path).
// The persisted value is WORKER-supplied and stored without scheme validation, so
// routing it through isHttpsUrl here is the load-bearing guard: a hostile http: or
// javascript: mr_web_url is rejected and never becomes an anchor href. Shared by
// every MR-link surface so the guard can never be forgotten at one of them.
export function preferForgeUrl(
  persisted: string | null | undefined,
  legacy: string | null,
): string | null {
  return isHttpsUrl(persisted) ? persisted! : legacy;
}

// runArchiveDownloadUrl builds the same-origin attachment URL for one recovery
// capture's bytes (PRD #1296 M5, D6/D7). The download is NOT a request() call:
// request() is JSON-only, and the archive is an opaque binary Git bundle the server
// streams with Content-Disposition: attachment + Cache-Control: private, no-store +
// X-Content-Type-Options: nosniff. An <a href> to this path is a same-origin GET, so
// the browser sends the HttpOnly session cookie automatically and a GET needs no CSRF
// header. No presigned/public URL is ever minted — the RequireUser + owner-only
// GetRun gate on the server is the sole authorization, evaluated per download.
export function runArchiveDownloadUrl(runId: string, captureId: string): string {
  return `/api/runs/${encodeURIComponent(runId)}/archives/${encodeURIComponent(captureId)}/download`;
}

// ApiError moved to the ./apiError leaf module to break the api → mockApi → api
// runtime import cycle (issue #165). Re-exported here so the barrel's public
// surface is unchanged; api.ts's own internal uses come from the top import.
export { ApiError } from "./apiError";

function readCookie(name: string): string | null {
  if (typeof document === "undefined") return null;
  const match = document.cookie.match(
    new RegExp("(?:^|; )" + name + "=([^;]*)"),
  );
  if (!match) return null;
  try {
    const value = decodeURIComponent(match[1]);
    // The server's base64url token is printable ASCII. Ignore cookie corruption
    // that would make fetch reject the header before an ordinary safe read.
    return /^[\x21-\x7e]+$/.test(value) ? value : null;
  } catch {
    // A malformed readable cookie cannot authorize restoration. Safe reads
    // still reach the API and retain its ordinary authentication behavior.
    return null;
  }
}

// ── Global 401 handling ─────────────────────────────────────────────────────
// Every authenticated request funnels its 401s through one app-registered
// handler, so an expired or absent session is handled centrally — AuthContext
// clears the user, and ProtectedRoute then redirects to /login — instead of each
// page inventing its own 401 string. It fires inside request() before the error
// propagates, so even a 401 the caller swallows (the board's background poll)
// still trips it. Clearing the session (not an imperative redirect) is what
// composes safely. The session probe (api.me) opts out and reports its own 401 to
// AuthContext, which applies it only if no login, register or logout happened since.
// The forge-token banner's background read (api.listConnectionsBackground) opts out
// too: its 401 may belong to a previous account's session and must not sign out a
// newer one; a real expiry is still caught by every other request.
type UnauthorizedHandler = () => void;
let unauthorizedHandler: UnauthorizedHandler | null = null;
export function setUnauthorizedHandler(
  handler: UnauthorizedHandler | null,
): void {
  unauthorizedHandler = handler;
}

// ── Global vault-locked handling (PRD #32) ────────────────────────────────────
// A save that races a pod restart comes back 409 with body {code:"vault_locked"}.
// Like the 401 path, one app-registered handler (AuthContext refreshes the
// session, so the SPA learns the vault is locked and shows the unlock banner)
// fires inside request() before the error propagates, so even a caller that
// swallows the 409 still trips the refresh.
type VaultLockedHandler = () => void;
let vaultLockedHandler: VaultLockedHandler | null = null;
export function setVaultLockedHandler(
  handler: VaultLockedHandler | null,
): void {
  vaultLockedHandler = handler;
}

// isVaultLocked reports whether an error is the 409 vault_locked signal, so a
// caller (the secrets form) can show a tailored "unlock first" message.
export function isVaultLocked(err: unknown): boolean {
  return (
    err instanceof ApiError &&
    err.status === 409 &&
    (err.body as { code?: string } | null)?.code === "vault_locked"
  );
}

// isOpenMRConflict reports whether an error is the 409 issue_has_open_mr signal
// (issue #856): a completed prior run still owns an open MR, so a fresh run was
// refused. The board/issue Start flow offers a force-retry on this specific code.
export function isOpenMRConflict(err: unknown): boolean {
  return (
    err instanceof ApiError &&
    err.status === 409 &&
    (err.body as { code?: string } | null)?.code === "issue_has_open_mr"
  );
}

// openMRConflictMRIID returns the MR iid carried by a 409 issue_has_open_mr body
// (issue #856), or null when absent — the web composes its own confirm copy from it.
export function openMRConflictMRIID(err: unknown): number | null {
  if (!(err instanceof ApiError)) return null;
  const n = (err.body as { mr_iid?: unknown } | null)?.mr_iid;
  return typeof n === "number" ? n : null;
}

// isOutcomePendingConfirmation reports whether an error is the 409 the cancel path
// returns when the run's worker is holding a finished-but-unlanded outcome (PRD #1391
// Run B M3d, D13). The server refuses the cancel WITHOUT discard_pending_outcome so a
// completed outcome is never silently discarded; the run page turns this into a
// confirmation modal that names what is lost, then retries the cancel with the discard
// bit. The typed body is {error, reason:"outcome_pending_confirmation_required"} (httpx
// ErrorReason), so the reason is read from `reason`, NOT the `code` that isOpenMRConflict
// reads — a distinct machine-readable field beside the human message.
export function isOutcomePendingConfirmation(err: unknown): boolean {
  return (
    err instanceof ApiError &&
    err.status === 409 &&
    (err.body as { reason?: string } | null)?.reason ===
      "outcome_pending_confirmation_required"
  );
}

// gateRevisionMismatchCurrent reads the 409 a plan-gate verdict gets when it named a gate
// revision the run no longer shows (PRD #1795 D5): the owner acted on plan revision N but the
// run has since re-presented (or left the gate). The typed body is {error, reason:
// "gate_revision_mismatch", current_gate_revision}. Returns the run's current revision, or
// null when the error is anything else, so the caller branches on this one reason and
// surfaces every other failure as before. A non-numeric current revision reads as 0 (the
// run shows no revision) rather than null, since the reason alone already identifies it.
export function gateRevisionMismatchCurrent(err: unknown): number | null {
  if (!(err instanceof ApiError) || err.status !== 409) return null;
  const body = err.body as { reason?: string; current_gate_revision?: unknown } | null;
  if (body?.reason !== "gate_revision_mismatch") return null;
  return typeof body.current_gate_revision === "number" ? body.current_gate_revision : 0;
}

// isPlanExpiredRefusal reports the 409 a plan-gate verdict (approve, revise or reject) gets
// when the run's plan approval already expired and the run was cancelled (issue #5068). The
// typed body is {error, reason: "plan_expired"}; nothing was applied. A late cancel gets the
// plain "run has already finished" 409 instead, which this does not match.
export function isPlanExpiredRefusal(err: unknown): boolean {
  return (
    err instanceof ApiError &&
    err.status === 409 &&
    (err.body as { reason?: string } | null)?.reason === "plan_expired"
  );
}

// egressProfileProblems returns the per-field problems of a 422 `invalid_egress_profile`
// (PRD #1906 M1), or null when the error is anything else, so the site-list editor can pin
// each problem to its field or host entry and surface every other failure as a banner.
// A 422 whose problems list is empty, or holds nothing well-formed, is also null: the
// caller then shows the generic error, so a refused save is never silent.
export function egressProfileProblems(err: unknown): EgressProfileProblem[] | null {
  if (!(err instanceof ApiError) || err.status !== 422) return null;
  const body = err.body as { reason?: string; problems?: unknown } | null;
  if (body?.reason !== "invalid_egress_profile" || !Array.isArray(body.problems)) return null;
  const problems = body.problems.filter(
    (p): p is EgressProfileProblem =>
      typeof p === "object" &&
      p !== null &&
      typeof (p as EgressProfileProblem).field === "string" &&
      typeof (p as EgressProfileProblem).code === "string" &&
      typeof (p as EgressProfileProblem).message === "string",
  );
  return problems.length > 0 ? problems : null;
}

// modelSettingsFieldErrors returns every defect of a PUT /me/model-settings 400 (PRD #3263).
// The additive `errors` array is preferred; a body without it (an older server, or an invalid
// body) falls back to the flat field/error pair, and a 400 naming no field yields one entry with
// an empty field so the caller can still show the message. Anything but a 400 is [].
export function modelSettingsFieldErrors(err: unknown): ModelSettingsFieldError[] {
  if (!(err instanceof ApiError) || err.status !== 400) return [];
  const body = err.body as { errors?: unknown; field?: unknown } | null;
  if (Array.isArray(body?.errors)) {
    const listed = body.errors.filter(
      (e): e is ModelSettingsFieldError =>
        typeof e === "object" && e !== null &&
        typeof (e as ModelSettingsFieldError).field === "string" &&
        typeof (e as ModelSettingsFieldError).message === "string",
    );
    if (listed.length > 0) return listed;
  }
  return [{ field: typeof body?.field === "string" ? body.field : "", message: err.message }];
}

// The two 500 reasons PUT /me/model-settings distinguishes from a plain failure, so the Models
// page can say whether the save may have happened (commit_unknown) or did happen (readback).
export type ModelSettingsFailureReason = "settings_commit_unknown" | "settings_saved_readback_failed";

export function modelSettingsFailureReason(err: unknown): ModelSettingsFailureReason | null {
  if (!(err instanceof ApiError) || err.status !== 500) return null;
  const reason = (err.body as { reason?: unknown } | null)?.reason;
  return reason === "settings_commit_unknown" || reason === "settings_saved_readback_failed" ? reason : null;
}

async function request<T>(
  method: string,
  path: string,
  body?: unknown,
  extraHeaders?: Record<string, string>,
  // false keeps a 401 out of the global unauthorized handler. Two callers pass it: the
  // session probe (AuthContext handles its own 401 behind a generation check, so a probe
  // that started before a login cannot sign that login out, #1991) and the forge-token
  // banner's background read (a background read's 401 must not sign out a possibly
  // different, newer session; any other request still catches a real expiry, #4817).
  notifyUnauthorized = true,
  // Forwarded to fetch so a polling view can abort its in-flight read on a route change.
  signal?: AbortSignal,
): Promise<T> {
  const res = await fetchApi(method, path, body, extraHeaders, signal);
  return readApiJson<T>(res, notifyUnauthorized);
}

function fetchApi(
  method: string,
  path: string,
  body?: unknown,
  extraHeaders?: Record<string, string>,
  signal?: AbortSignal,
): Promise<Response> {
  const headers: Record<string, string> = {};
  if (body !== undefined) {
    headers["Content-Type"] = "application/json";
  }
  if (extraHeaders) Object.assign(headers, extraHeaders);
  // Re-read the JWT-bound readable cookie at dispatch, including foreground reads.
  const csrf = readCookie("uzi_csrf");
  if (csrf) headers["X-CSRF-Token"] = csrf;
  // Hidden traffic must never restore a vault, regardless of caller headers.
  if (typeof document !== "undefined" && document.hidden) headers["X-Uzi-Passive"] = "1";

  return fetch(`/api${path}`, {
    method,
    headers,
    credentials: "same-origin",
    body: body !== undefined ? JSON.stringify(body) : undefined,
    signal,
  });
}

async function readApiJson<T>(res: Response, notifyUnauthorized = true, parse = JSON.parse): Promise<T> {
  let payload: unknown = null;
  const text = await res.text();
  if (text) {
    try {
      payload = parse(text);
    } catch {
      payload = null;
    }
  }

  if (!res.ok) {
    if (res.status === 401 && notifyUnauthorized) unauthorizedHandler?.();
    if (
      res.status === 409 &&
      (payload as { code?: string } | null)?.code === "vault_locked"
    ) {
      vaultLockedHandler?.();
    }
    const message =
      (payload as { error?: string } | null)?.error ??
      `request failed (${res.status})`;
    throw new ApiError(res.status, message, payload);
  }
  return payload as T;
}

const evalReportIdentifierFields = new Set(["app_id", "pr_id", "pr_number", "repository_id", "check_run_id"]);

function parseEvalReport(text: string): EvalReport {
  // Consume full JSON string tokens so digits inside quoted evidence or names are untouched.
  const exactIDs = text.replace(/("(?:[^"\\]|\\[\s\S])*")(?:([\t\n\r ]*:[\t\n\r ]*)([0-9]{16,})(?=[\t\n\r ]*[,}]))?/g,
    (match, key: string, separator?: string, digits?: string) =>
      digits && evalReportIdentifierFields.has(key.slice(1, -1)) && !Number.isSafeInteger(Number(digits))
        ? `${key}${separator}"${digits}"`
        : match,
  );
  const report: EvalReport = JSON.parse(text);
  if (exactIDs === text || !report.publications) return report;

  // Keep the embedded frozen view on the same DTO as the light endpoint.
  const exactReport: EvalReport = JSON.parse(exactIDs);
  for (const [index, publication] of report.publications.entries()) {
    const ci = exactReport.publications?.[index]?.ci_on_live_target;
    if (ci) publication.ci_on_live_target = ci;
  }
  return report;
}

// moduleApiRequest is the transport behind a runtime web module's `sdk.api.request`
// (PRD #4686). `path` is relative to /api and must start with "/". It rejects, with a
// 400 ApiError and no fetch, anything that could leave /api/: a method outside
// GET/POST/PUT/PATCH/DELETE; in the whole string, backslashes, whitespace and C0/C1
// control characters; and in the path part only (before the first "?" or "#", so query
// values such as `branch=a%2Fb` or `next=//x` stay legal), "//" empty segments, encoded
// separators or dots (%2f, %5c, %2e, any case) and "." / ".." segments. It then checks
// the normalized URL still sits under /api/. A passing path goes to the private
// request() unchanged, so the session cookie, CSRF header, passive handling, the 401
// logout path and vault-lock handling all apply. Mock (demo) builds never touch the network.
const MODULE_API_METHODS = new Set(["GET", "POST", "PUT", "PATCH", "DELETE"]);

export function moduleApiRequest<T>(method: string, path: string, body?: unknown): Promise<T> {
  if (MOCK_MODE) return Promise.reject(new ApiError(503, "not available in demo mode"));
  const reject = (why: string) => Promise.reject(new ApiError(400, `invalid module api path: ${why}`));
  if (typeof method !== "string" || !MODULE_API_METHODS.has(method)) {
    return Promise.reject(new ApiError(400, "invalid module api method"));
  }
  if (typeof path !== "string" || !path.startsWith("/")) return reject("must start with /");
  if (path.includes("\\")) return reject("backslash");
  for (const ch of path) {
    const code = ch.charCodeAt(0);
    if (code <= 0x1f || (code >= 0x7f && code <= 0x9f) || /\s/.test(ch)) {
      return reject("control or whitespace character");
    }
  }
  const pathname = path.split(/[?#]/)[0];
  if (pathname.includes("//")) return reject("empty segment");
  if (/%(2f|5c|2e)/i.test(pathname)) return reject("encoded separator or dot");
  if (pathname.split("/").some((seg) => seg === "." || seg === "..")) return reject("dot segment");
  try {
    if (!new URL(`/api${path}`, window.location.origin).pathname.startsWith("/api/")) return reject("leaves /api/");
  } catch {
    return reject("unparseable");
  }
  return request<T>(method, path, body);
}

// uploadBrandingLogo PUTs a RAW image body to the admin logo endpoint (PRD #685).
// It cannot use request(), which force-sets Content-Type: application/json and
// JSON.stringifies the body — the backend PutBrandingLogo reads the raw bytes with
// io.ReadAll and parses the Content-Type header for the type allowlist. So this
// sends the File directly with its own MIME type, mirroring request()'s CSRF-cookie
// echo and its non-ok → ApiError handling.
async function uploadBrandingLogo(slot: string, file: File): Promise<void> {
  const headers: Record<string, string> = { "Content-Type": file.type };
  const csrf = readCookie("uzi_csrf");
  if (csrf) headers["X-CSRF-Token"] = csrf;
  if (typeof document !== "undefined" && document.hidden) headers["X-Uzi-Passive"] = "1";
  const res = await fetch(`/api/admin/branding/logo/${slot}`, {
    method: "PUT",
    headers,
    credentials: "same-origin",
    body: file,
  });
  if (!res.ok) {
    let payload: unknown = null;
    const text = await res.text();
    if (text) {
      try {
        payload = JSON.parse(text);
      } catch {
        payload = null;
      }
    }
    if (res.status === 401) unauthorizedHandler?.();
    const message =
      (payload as { error?: string } | null)?.error ??
      `request failed (${res.status})`;
    throw new ApiError(res.status, message, payload);
  }
}

// The holdout bundle cap the server enforces (evalholdout.MaxBundleBytes). putEvalHoldout
// refuses a larger file before any bytes leave the page.
const EVAL_HOLDOUT_MAX_BYTES = 2 * 1024 * 1024;

// putEvalHoldout PUTs the holdout manifest as a RAW body (PRD #4814), the same shape as
// uploadBrandingLogo: request() would JSON-stringify the File. The body is always sent as
// application/json whatever the File's own type says, because the server parses the bytes as
// the JSON manifest. A file over the cap fails here as a 413 with the server's own reason code
// (holdout_too_large) and no fetch. Any non-ok answer becomes an ApiError carrying the parsed
// payload, and a 401 reaches the unauthorized handler, as request() does.
async function putEvalHoldout(id: string, file: File): Promise<EvalHoldoutMetadata> {
  if (file.size > EVAL_HOLDOUT_MAX_BYTES) {
    throw new ApiError(413, "holdout manifest is too large", {
      error: "holdout manifest is too large",
      reason: "holdout_too_large",
    });
  }
  const headers: Record<string, string> = { "Content-Type": "application/json" };
  const csrf = readCookie("uzi_csrf");
  if (csrf) headers["X-CSRF-Token"] = csrf;
  if (typeof document !== "undefined" && document.hidden) headers["X-Uzi-Passive"] = "1";
  const res = await fetch(`/api/evals/${encodeURIComponent(id)}/holdout`, {
    method: "PUT",
    headers,
    credentials: "same-origin",
    body: file,
  });
  let payload: unknown = null;
  const text = await res.text();
  if (text) {
    try {
      payload = JSON.parse(text);
    } catch {
      payload = null;
    }
  }
  if (!res.ok) {
    if (res.status === 401) unauthorizedHandler?.();
    const message = (payload as { error?: string } | null)?.error ?? `request failed (${res.status})`;
    throw new ApiError(res.status, message, payload);
  }
  return payload as EvalHoldoutMetadata;
}

// An approved holdout image is a sha256 digest. The admin routes carry it in the path and chi
// matches the RAW path, so the colon must NOT be percent-encoded (`%3A` would miss the server's
// pattern). The strict pattern makes that safe: nothing in a valid digest needs escaping, and
// anything else is refused here with the server's own 400 reason, without a fetch.
const HOLDOUT_IMAGE_DIGEST = /^sha256:[0-9a-f]{64}$/;

function holdoutImagePath(digest: string): string {
  if (!HOLDOUT_IMAGE_DIGEST.test(digest)) {
    throw new ApiError(400, "invalid holdout image digest", {
      error: "invalid holdout image digest",
      reason: "invalid_digest",
    });
  }
  return `/admin/holdout-images/${digest}`;
}

// GET /api/runs. `view: "summary"` asks for the compact projection (RunSummaryItem:
// no plan_md / repo_agents / issue_description / preserved_patch). Overload order is
// load-bearing: the summary signature is first and the legacy one LAST, so
// Awaited<ReturnType<typeof api.listRuns>> resolves to the legacy RunListItem[] shape.
function listRuns(params: {
  repoId?: string;
  issueIid?: number;
  passive?: boolean;
  view: "summary";
}): Promise<{ runs: RunSummaryItem[] }>;
function listRuns(params?: {
  repoId?: string;
  issueIid?: number;
  passive?: boolean;
}): Promise<{ runs: RunListItem[] }>;
function listRuns(params?: {
  repoId?: string;
  issueIid?: number;
  passive?: boolean;
  view?: "summary";
}): Promise<{ runs: RunListItem[] | RunSummaryItem[] }> {
  const q = new URLSearchParams();
  if (params?.repoId) q.set("repo_id", params.repoId);
  if (params?.issueIid != null) q.set("issue_iid", String(params.issueIid));
  if (params?.view) q.set("view", params.view);
  const qs = q.toString();
  // A passive poll (the hidden-tab favicon poll, #331) carries X-Uzi-Passive so
  // the server authenticates it but does NOT slide the session forward on it.
  return request<{ runs: RunListItem[] | RunSummaryItem[] }>(
    "GET",
    qs ? `/runs?${qs}` : "/runs",
    undefined,
    params?.passive ? { "X-Uzi-Passive": "1" } : undefined,
  );
}

// GET /api/admin/runs, with the same opt-in summary projection as listRuns.
function adminListRuns(params: { view: "summary" }): Promise<{ runs: RunSummaryItem[] }>;
function adminListRuns(): Promise<{ runs: RunListItem[] }>;
function adminListRuns(params?: {
  view?: "summary";
}): Promise<{ runs: RunListItem[] | RunSummaryItem[] }> {
  return request<{ runs: RunListItem[] | RunSummaryItem[] }>(
    "GET",
    params?.view ? `/admin/runs?view=${params.view}` : "/admin/runs",
  );
}

const realApi = {
  register: (email: string, password: string, displayName: string) =>
    request<SessionResponse>("POST", "/auth/register", {
      email,
      password,
      display_name: displayName,
    }),
  login: (email: string, password: string) =>
    request<SessionResponse>("POST", "/auth/login", { email, password }),
  authConfig: () => request<AuthConfig>("GET", "/auth/config"),
  // Server build info (PRD #175). Unauthenticated, like /health — the shell footer
  // reads it for the version badge and its popover. Widened from {version} to
  // BuildInfo; the `version` key did not move, rename or nest, because it also
  // feeds PRD #113's worker upgrade classification.
  version: () => request<BuildInfo>("GET", "/version"),
  // Public instance branding (PRD #685). Unauthenticated like /version — the chrome
  // reads it (signed-in and out) to decide the app mark and POWERED BY block. Returns
  // the typed (bool) shape; logo bytes load separately from /api/branding/logo/{slot}.
  branding: () => request<Branding>("GET", "/branding"),
  // Admin logo upload (raw image body) / delete for a slot ∈ {app, brand} (PRD #685).
  // Upload bypasses request() for the raw-body reason documented on uploadBrandingLogo;
  // delete is an ordinary admin DELETE.
  uploadBrandingLogo: (slot: string, file: File) => uploadBrandingLogo(slot, file),
  deleteBrandingLogo: (slot: string) =>
    request<{ status: string }>("DELETE", `/admin/branding/logo/${slot}`),
  // The Workers nav badge's count (PRD #113 M6). Its own endpoint rather than a fold over
  // listWorkers: the Workers page's poll is page-local and visibility-gated, so a badge
  // fed from it would be stale or absent exactly when the operator is not on that page,
  // which is the only situation a nav badge exists for.
  workerUpgradeSummary: () =>
    request<{ attention: number; target_release: string }>(
      "GET",
      "/me/workers/upgrade-summary",
      undefined, { "X-Uzi-Passive": "1" },
    ),
  logout: () => request<{ status: string }>("POST", "/auth/logout"),
  me: () => request<SessionResponse>("GET", "/auth/me", undefined, undefined, false),
  listUsers: () => request<{ users: User[] }>("GET", "/admin/users"),
  setUserActive: (id: string, isActive: boolean) =>
    request<{ user: User }>("PATCH", `/admin/users/${id}`, {
      is_active: isActive,
    }),
  // Admin per-user run-judge toggle (PRD #46): force any user's opt-in. Actor is
  // admin (route-gated); target is the path id, never the body. Returns the user.
  setUserJudgeEnabled: (id: string, enabled: boolean) =>
    request<{ user: User }>("PUT", `/admin/users/${id}/judge`, { enabled }),
  // Admin per-user CI-autofix toggle (PRD #71): force any user's opt-in. Actor is
  // admin (route-gated); target is the path id, never the body. Returns the user.
  setUserCIAutofixEnabled: (id: string, enabled: boolean | null) =>
    request<{ user: User }>("PUT", `/admin/users/${id}/ci-autofix`, { enabled }),
  getSettings: () => request<SettingsResponse>("GET", "/admin/settings"),
  updateSettings: (settings: UpdateSettingsPayload) =>
    request<SettingsResponse>("PUT", "/admin/settings", { settings }),
  // Vault migration progress (PRD #32): count of stored secrets still master-sealed
  // (owners who have not unlocked since the vault rolled out). Admin-only.
  vaultMigration: () =>
    request<{ master_sealed: number }>("GET", "/admin/vault-migration"),
  // Agent-source admin surface (PRD #602 M5). getAgentSource is the read (config +
  // status + staged review); syncAgentSource runs "Sync now" (the same reconcile the
  // interval loop calls) and returns the refreshed view; applyAgentSource approves
  // and applies the staged snapshot. expectedSha is REQUIRED and binds the exact
  // snapshot the admin reviewed — the server 409s (ApiError.status 409) if it changed
  // since. Config edits reuse updateSettings (the agent_source_* keys above).
  getAgentSource: () =>
    request<{ agent_source: AgentSourceView }>("GET", "/admin/agent-source"),
  syncAgentSource: () =>
    request<{ agent_source: AgentSourceView }>("POST", "/admin/agent-source/sync"),
  applyAgentSource: (expectedSha: string) =>
    request<{ result: AgentSourceApplyResult }>("POST", "/admin/agent-source/apply", {
      expected_sha: expectedSha,
    }),
  // Trigger an update check against the CONFIGURED, saved source (PRD #702 M4): the
  // server ls-remotes it with the sealed credential, persists the fresh remote facts,
  // and returns the refreshed view whose derived `status.update_available`/`latest_ref`
  // reflect them. Cookie-only admin. The check reuses the last_sync_error slot for its
  // own error message, so read `status.last_sync_status`/`last_sync_error` after it.
  updateCheckAgentSource: () =>
    request<{ agent_source: AgentSourceView }>("POST", "/admin/agent-source/update-check"),
  // Resolve the latest semver tag for a supplied (possibly unsaved) source URL, via
  // M2's ls-remote endpoint (PRD #702 M3). Anonymous — it works only against a public
  // source, and the URL host is SSRF-rechecked against the deployment allowlist. The
  // Preset button uses it to fill the ref at click time (never a hardcoded version);
  // `latest_ref` is empty when the source publishes no semver tag yet.
  resolveAgentSourceLatest: (url: string) =>
    request<{ latest_ref: string }>("POST", "/admin/agent-source/resolve-latest", { url }),
  // Upstream release-check admin surface (PRD #836 M3/M5). getReleaseCheck is the read
  // (RequireAdminRO) that backs the admin Updates card — the full status incl. the raw
  // admin-only `body`. checkReleaseNow is the "Check now" write (RequireAdmin): it
  // triggers one poll against the GitHub Releases API and returns the refreshed status.
  // The two runtime toggles are edited through updateSettings (the release_check_*
  // keys above), never here. Both return the same envelope shape.
  getReleaseCheck: () =>
    request<{ release_check: ReleaseCheckStatus }>("GET", "/admin/release-check"),
  // Admin-health document (PRD #1484 M1): the closed registry of checks with the overall
  // verdict, tally and evidence, backing the Admin > Health tab and the Overview HealthChip.
  // RequireAdminRO (a uza_ CLI token or an admin session); unlike release-check it returns
  // the document unwrapped. The endpoint caches one evaluation for 5s server-side.
  getAdminHealth: () => request<HealthDoc>("GET", "/admin/health"),
  // Instance maintenance mode (PRD #3454). getMaintenance is the all-user read behind the
  // app-wide banner; getAdminMaintenance/setMaintenance back the admin card (state + drain
  // readout). setMaintenance is a PUT through request(), so CSRF rides along (admin, cookie
  // session only). Reason is plain text, at most 280 characters.
  getMaintenance: () => request<MaintenanceState>("GET", "/maintenance"),
  getAdminMaintenance: () => request<AdminMaintenance>("GET", "/admin/maintenance"),
  setMaintenance: (active: boolean, reason: string) =>
    request<AdminMaintenance>("PUT", "/admin/maintenance", { active, reason }),
  // Snooze the caller's admin Danger banner for the current health episode (PRD #1484 M5,
  // D2). A POST through the request wrapper so the CSRF header rides along — RequireAdmin
  // (cookie + CSRF), no CLI verb, matching "no admin write verbs" in the CLI. Returns the
  // open episode id and the new snoozed_until; 409 when no episode is open. Called by the
  // HealthDangerBanner's "Snooze 1 h" action; a new episode re-shows the banner because the
  // snooze is keyed to episode_id.
  snoozeAdminHealth: () =>
    request<{ episode_id: string; snoozed_until: string }>("POST", "/admin/health/snooze"),
  checkReleaseNow: () =>
    request<{ release_check: ReleaseCheckStatus }>("POST", "/admin/release-check"),
  // Snooze the admin escalation banner (PRD #836 M6) for the current release: upserts
  // the snooze tag = latest_tag server-side and returns the refreshed status (now with
  // banner_snoozed:true). Keyed to the release tag, so a newer release auto-clears it.
  // RequireAdmin (cookie-only), no egress. Called by UpdateEscalationBanner's Dismiss.
  snoozeReleaseBanner: () =>
    request<{ release_check: ReleaseCheckStatus }>("POST", "/admin/release-check/snooze"),
  // Flip the current user's autopilot opt-in (PRD #19 M3). Returns the updated user.
  setAutopilotEnabled: (enabled: boolean) =>
    request<{ user: User }>("PUT", "/me/autopilot", { enabled }),
  setCodeCrossCheckEnabled: (code: boolean) =>
    request<{ user: User; warning?: string }>("PUT", "/me/cross-check", { code }),
  setPlanCrossCheckEnabled: (plan: boolean) =>
    request<{ user: User; warning?: string }>("PUT", "/me/cross-check", { plan }),
  // Flip the current user's CI-autofix opt-in (PRD #71). Session identity only —
  // the body carries no user id. Returns the updated user.
  setCIAutofixEnabled: (enabled: boolean | null) =>
    request<{ user: User }>("PUT", "/me/ci-autofix", { enabled }),
  // Flip the current user's AI-attribution opt-out (issue #916). Session identity only —
  // the body carries no user id. Returns the updated user.
  setAttributionEnabled: (enabled: boolean) =>
    request<{ user: User }>("PUT", "/me/attribution", { enabled }),
  // Flip the current user's ephemeral-workers opt-in (PRD #649). Session identity
  // only — the body carries no user id. Returns the updated user.
  setEphemeralWorkersEnabled: (prefs: boolean | { enabled?: boolean; docker?: boolean }) =>
    request<{ user: User }>("PUT", "/me/ephemeral-workers",
      typeof prefs === "boolean" ? { enabled: prefs } : prefs),
  /**
   * PRD #35: flip the current user's DEFAULT for the usage-limit park. Returns the
   * updated user.
   *
   * 🔴 IT DOES NOT REACH RUNS THAT ALREADY EXIST — not even queued ones, and not the
   * one the user is looking at. The flag is copied onto each run at creation, so this
   * changes what the NEXT run inherits and nothing else. The per-run control is
   * setRunWaitOnLimit below; the two are separate endpoints because they answer
   * different questions, and a single "sync everything" write would silently undo
   * every per-run override the user had made.
   *
   * The reason this default is load-bearing rather than a convenience: autopilot,
   * ci_fix and self_improve runs have NO start affordance at all, so for two of the
   * three kinds that park, this setting is the only way the opt-in can ever be
   * expressed.
   */
  setWaitOnLimit: (enabled: boolean) =>
    request<{ user: User }>("PUT", "/me/wait-on-limit", { enabled }),
  // Set the current user's weekly usage reserve (PRD #3522). Both fields are always sent
  // (the server 400s an absent one): thresholdPct is an integer 1..100, or null to turn
  // the reserve off; pauseRunning also pauses running runs after their current milestone.
  // Session identity only. Returns the updated user.
  setUsageReserve: (thresholdPct: number | null, pauseRunning: boolean) =>
    request<{ user: User }>("PUT", "/me/usage-reserve", {
      threshold_pct: thresholdPct,
      pause_running: pauseRunning,
    }),
  // Set the current user's weekly-limit warning margin (PRD #4123), an integer 0..50 with
  // 0 = off. Session identity only. Returns the stored value; GET /me/settings reads it back.
  setWeeklyWarningMargin: (marginPts: number) =>
    request<{ weekly_warning_margin_pts: number }>("PUT", "/me/weekly-warning-margin", {
      margin_pts: marginPts,
    }),
  // Flip the current user's early-limit-reset Slack alert opt-in (PRD #1020 M4/M5).
  // Session identity only — the body carries no user id. Returns the updated user.
  setNotifyEarlyReset: (enabled: boolean) =>
    request<{ user: User }>("PUT", "/me/notify-early-reset", { enabled }),
  // Flip the current user's run-judge opt-in (PRD #46). Session identity only —
  // the body carries no user id. Returns the updated user.
  // enabled is required; anthropicToken is the three-way token field (PRD #104 M4):
  // omitted leaves the binding alone, null clears it back to the default, a label
  // binds it. Omitting it is what every pre-#104 caller did, and must stay a no-op
  // on the binding. judgeBindMode (PRD #1140 M3) is the three-valued bind mode
  // (default / pinned / auto), sent as judge_bind_mode only when provided, so every
  // existing caller's body shape is unchanged.
  setJudgeEnabled: (enabled: boolean, anthropicToken?: string | null, judgeBindMode?: BindMode) => {
    const body: Record<string, unknown> = { enabled };
    if (anthropicToken !== undefined) body.anthropic_token = anthropicToken;
    if (judgeBindMode !== undefined) body.judge_bind_mode = judgeBindMode;
    return request<{ user: User }>("PUT", "/me/judge", body);
  },
  listSecrets: () => request<{ secrets: SecretMeta[] }>("GET", "/me/secrets"),
  // Custom providers (PRD #4320 M3). Cookie session like the secrets routes; the key
  // is write-only (PUT /key) and never comes back in any response.
  listProviders: () => request<ProvidersList>("GET", "/me/providers"),
  createProvider: (input: CreateProviderInput) =>
    request<{ provider: ProviderDTO }>("POST", "/me/providers", {
      ...input,
      engine: input.engine ?? "claude",
      protocol: input.protocol ?? (input.engine === "codex" ? "openai_responses" : "anthropic_messages"),
    }),
  patchProvider: (id: string, body: { name?: string; model_map?: ProviderModelMap }) =>
    request<{ provider: ProviderDTO }>("PATCH", `/me/providers/${id}`, body),
  patchProviderEndpoint: (id: string, body: { base_url?: string; auth_style?: ProviderAuthStyle }) =>
    request<{ provider: ProviderDTO }>("PATCH", `/me/providers/${id}/endpoint`, body),
  // Save and Test also carry key_shape_warning when up-to-date workers would refuse cross-checks
  // with this key (PRD #4322 D38); the member is omitted otherwise.
  putProviderKey: (id: string, key: string) =>
    request<{ provider: ProviderDTO } & Pick<ProviderTestResult, "key_shape_warning">>("PUT", `/me/providers/${id}/key`, { key }),
  deleteProviderKey: (id: string) => request<null>("DELETE", `/me/providers/${id}/key`),
  setProviderKeyEnabled: (id: string, enabled: boolean) =>
    request<{ provider: ProviderDTO }>("PATCH", `/me/providers/${id}/key/enabled`, { enabled }),
  retireProvider: (id: string) => request<{ provider: ProviderDTO }>("POST", `/me/providers/${id}/retire`),
  deleteProvider: (id: string) => request<null>("DELETE", `/me/providers/${id}`),
  // PUT /me/providers/claude-source: select a provider as the Claude source, or null to
  // return to Anthropic. A 409 reason provider_source_unusable names why it cannot serve.
  setClaudeProviderSource: (providerId: string | null) =>
    request<{ claude_provider_id: string | null }>("PUT", "/me/providers/claude-source", { provider_id: providerId }),
  setCodexProviderSource: (providerId: string | null) =>
    request<{ codex_provider_id: string | null }>("PUT", "/me/providers/codex-source", { provider_id: providerId }),
  // Issue #5112: effort is the level the effort check sends. Without one the request carries no
  // body and the server checks the caller's own effort preference for the provider's engine.
  testProvider: (id: string, effort?: string) =>
    request<ProviderTestResult>("POST", `/me/providers/${id}/test`, effort ? { effort } : undefined),
  testSecret: (kind: "anthropic_token" | "codex_auth" | "openai_api_key", id: string) =>
    request<TestSecretResult>("POST", `/me/secrets/${kind}/${id}/test`),
  // PRD #104 M2 token CRUD. create/rename/set-default/rotate/delete are all
  // cookie-only (D8) — the SPA is the only client that can reach them.
  createAnthropicToken: (token: string, label: string, isDefault: boolean) =>
    request<{ secret: SecretMeta }>("POST", "/me/secrets/anthropic_token", {
      token,
      label,
      default: isDefault,
    }),
  // PATCH carries only the fields being changed: label renames, default promotes
  // (false is refused server-side — promote another instead), token rotates.
  patchAnthropicToken: (
    id: string,
    body: { label?: string; default?: boolean; token?: string },
  ) =>
    request<{ secret: SecretMeta }>(
      "PATCH",
      `/me/secrets/anthropic_token/${id}`,
      body,
    ),
  // The auto-selection pool toggle (PRD #111 M2, D13). Its OWN narrow route, not a
  // field on the PATCH above: every other secrets write is cookie-only because a
  // Bearer-reachable mint would let a stolen CLI token replace a user's credentials,
  // and moving that PATCH to reach this toggle would have taken rename, rotate and
  // set-default along with it.
  setTokenAutoEligible: (id: string, autoEligible: boolean) =>
    request<{ secret: SecretMeta }>(
      "PATCH",
      `/me/secrets/anthropic_token/${id}/auto-eligible`,
      {
        auto_eligible: autoEligible,
      },
    ),
  deleteAnthropicTokenById: (id: string) =>
    request<null>("DELETE", `/me/secrets/anthropic_token/${id}`),
  putAnthropicToken: (token: string) =>
    request<{ secret: SecretMeta }>("PUT", "/me/secrets/anthropic_token", {
      token,
    }),
  deleteAnthropicToken: () =>
    request<null>("DELETE", "/me/secrets/anthropic_token"),

  // PRD #1732 D11: disable / enable one credential of any kind. Cookie-only like the other
  // credential writes. Disabling a slot's default while another enabled credential exists
  // REQUIRES `newDefaultId` (409 otherwise), applied atomically with the disable; disabling
  // the last enabled credential clears the default; enabling into a slot with no default
  // makes it the default. Idempotent: a repeat keeps the original disabled_at.
  setSecretEnabled: (kind: string, id: string, enabled: boolean, newDefaultId?: string) =>
    request<{ secret: SecretMeta }>(
      "PATCH",
      `/me/secrets/${kind}/${id}/enabled`,
      newDefaultId ? { enabled, new_default_id: newDefaultId } : { enabled },
    ),
  // What currently relies on a credential (the Disable dialog's "Uses right now" list).
  getSecretDependents: (kind: string, id: string) =>
    request<SecretDependents>("GET", `/me/secrets/${kind}/${id}/dependents`),

  // PRD #1147 M3 Codex/OpenAI credential CRUD. Body shapes mirror Anthropic exactly
  // (create {token,label,default} → {secret}; patch {label?,default?,token?} → {secret};
  // delete → empty). All cookie-only (D8), like the Anthropic writes. The Codex pool
  // toggle is its own narrow route below (setCodexAliasAutoEligible, issue #3719); an
  // `auto` WORKER still never spends a Codex credential — Codex auto-selection happens at
  // run creation, under the user's codex_account_mode.
  //
  // Two kinds share one card and one default: `codex_auth` (a `claude`-style Codex
  // login, status "staging" → resolver → "linked"/"failed") and `openai_api_key`
  // (a static Console key, status "static"). The server force-defaults a user's FIRST
  // codex credential across BOTH kinds.
  createCodexAuth: (token: string, label: string, isDefault: boolean) =>
    request<{ secret: SecretMeta }>("POST", "/me/secrets/codex_auth", {
      token,
      label,
      default: isDefault,
    }),
  patchCodexAuth: (
    id: string,
    body: { label?: string; default?: boolean; token?: string },
  ) =>
    request<{ secret: SecretMeta }>(
      "PATCH",
      `/me/secrets/codex_auth/${id}`,
      body,
    ),
  deleteCodexAuthById: (id: string) =>
    request<null>("DELETE", `/me/secrets/codex_auth/${id}`),
  // The Codex auto-selection pool toggle (issue #3719), setTokenAutoEligible's sibling:
  // its own narrow route for the same reason (the PATCH above stays cookie-only). Only a
  // codex_auth alias can be pooled; an openai_api_key id is a 404. Pooling a DISABLED
  // alias is a 409. The response's secret OMITS codex_status, so a caller refetches the
  // list rather than replacing its cached row with it.
  setCodexAliasAutoEligible: (id: string, autoEligible: boolean) =>
    request<{ secret: SecretMeta }>(
      "PATCH",
      `/me/secrets/codex_auth/${id}/auto-eligible`,
      { auto_eligible: autoEligible },
    ),
  // How a new Codex run chooses its login (issue #3719): "default" always binds the default
  // Codex credential; "auto" picks a login from the pool (by the server's auto-select order)
  // at run creation. Read back through getMySettings().settings.codex_account_mode.
  setCodexAccountMode: (mode: CodexAccountMode) =>
    request<{ codex_account_mode: CodexAccountMode }>("PUT", "/me/codex-account-mode", {
      codex_account_mode: mode,
    }),
  createOpenAIApiKey: (token: string, label: string, isDefault: boolean) =>
    request<{ secret: SecretMeta }>("POST", "/me/secrets/openai_api_key", {
      token,
      label,
      default: isDefault,
    }),
  patchOpenAIApiKey: (
    id: string,
    body: { label?: string; default?: boolean; token?: string },
  ) =>
    request<{ secret: SecretMeta }>(
      "PATCH",
      `/me/secrets/openai_api_key/${id}`,
      body,
    ),
  deleteOpenAIApiKeyById: (id: string) =>
    request<null>("DELETE", `/me/secrets/openai_api_key/${id}`),

  // Vault (PRD #32): unlock re-derives the DEK from the login password (204, or
  // 403 on a wrong password); lock evicts it; status is a lightweight poll. Unlock
  // and lock return no body.
  vaultUnlock: (password: string) =>
    request<null>("POST", "/vault/unlock", { password }),
  // Create a passwordless (OIDC) user's vault from a chosen passphrase (PRD #45).
  // Create-only: 409 if a vault already exists; 204 on success (vault then unlocked).
  vaultCreatePassphrase: (passphrase: string) =>
    request<null>("POST", "/vault/passphrase", { passphrase }),
  vaultLock: () => request<null>("POST", "/vault/lock"),
  vaultStatus: () => request<VaultStatus>("GET", "/vault/status"),
  // Both login-password verification and OIDC passphrase enrollment use password.
  vaultEnable: (password: string) =>
    request<VaultEnableResponse>("POST", "/vault/enable", { password }),
  vaultDisable: () => request<VaultDisableResponse>("POST", "/vault/disable"),
  getMySettings: (passive = false) =>
    request<{ settings: UserSettings }>("GET", "/me/settings", undefined, passive ? { "X-Uzi-Passive": "1" } : undefined),
  // PRD #3254: what model, effort and harness a run would use, and what a start choice resolves to.
  getEffectiveSettings: () => request<EffectiveSettings>("GET", "/me/effective-settings"),
  previewStartSettings: (body: StartPreviewRequest) =>
    request<StartPreview>("POST", "/me/effective-settings/start-preview", body),
  previewScheduleSettings: (body: ScheduleSettingsPreviewRequest, signal?: AbortSignal) =>
    request<ScheduleSettingsPreview>("POST", "/me/effective-settings/schedule-preview", body, undefined, true, signal),
  setHarnessOverflow: (enabled: boolean) =>
    request<{ harness_overflow_enabled: boolean }>("PUT", "/me/harness-overflow", {
      harness_overflow_enabled: enabled,
    }),
  putMySettings: (patch: UserSettingsPatch) =>
    request<{ settings: UserSettings }>("PUT", "/me/settings", patch),
  // PRD #3263: the Models tab's one atomic save. A 400 lists every defect; read them with
  // modelSettingsFieldErrors. A 500 reason distinguishes an unknown commit outcome from a
  // committed save whose readback failed (modelSettingsFailureReason).
  putMyModelSettings: (patch: ModelSettingsPatch) =>
    request<ModelSettingsSaveResponse>("PUT", "/me/model-settings", patch),
  // Slack linking (PRD #25 M3), own-user only. member_id null clears the override
  // (falls back to email auto-match). A 409 from setMySlackOverride means the id is
  // already linked to another account.
  getMySlack: () => request<{ slack: SlackLink }>("GET", "/me/slack"),
  setMySlackNotify: (notify: boolean) =>
    request<{ slack: SlackLink }>("PUT", "/me/slack/notify", { notify }),
  setMySlackOverride: (memberId: string | null) =>
    request<{ slack: SlackLink }>("PUT", "/me/slack/override", {
      member_id: memberId,
    }),
  // Per-event-class Slack ping preferences (PRD #4849). The PUT body is a partial: send
  // only the keys that changed; the response is the full effective object.
  getMySlackPrefs: () => request<SlackNotifyPrefs>("GET", "/me/slack/prefs"),
  setMySlackPrefs: (patch: SlackNotifyPrefsPatch) =>
    request<SlackNotifyPrefs>("PUT", "/me/slack/prefs", patch),
  testMySlackDM: () => request<{ status: string }>("POST", "/me/slack/test-dm"),
  // Just the live Slack socket state, for the admin chip's poll (PRD #25 M3).
  getSlackStatus: () =>
    request<{ slack_status: string }>("GET", "/admin/slack/status", undefined, { "X-Uzi-Passive": "1" }),
  listAgentTemplates: () =>
    request<{ templates: AgentTemplate[] }>("GET", "/agent-templates"),
  getTemplateAllocations: () =>
    request<{ templates: TemplateAllocation[] }>(
      "GET",
      "/agent-templates/allocations",
    ),
  setTemplateAllocations: (input: TemplateAllocationsInput) =>
    request<{ templates: TemplateAllocation[] }>(
      "PUT",
      "/agent-templates/allocations",
      input,
    ),
  getAgentTemplate: (id: string) =>
    request<{ template: AgentTemplate }>("GET", `/agent-templates/${id}`),
  // The shipped definition behind a builtin row. 400 when the row is not a
  // builtin, 409 when this release no longer ships one (the state
  // differs_from_builtin reports as false, and the signal that Reset would 409).
  getBuiltinAgentTemplate: (id: string) =>
    request<{ builtin: BuiltinDefinition }>(
      "GET",
      `/agent-templates/${id}/builtin`,
    ),
  createAgentTemplate: (input: AgentTemplateInput) =>
    request<{ template: AgentTemplate }>("POST", "/agent-templates", input),
  updateAgentTemplate: (id: string, input: AgentTemplateInput) =>
    request<{ template: AgentTemplate }>(
      "PUT",
      `/agent-templates/${id}`,
      input,
    ),
  deleteAgentTemplate: (id: string) =>
    request<null>("DELETE", `/agent-templates/${id}`),
  resetAgentTemplate: (id: string) =>
    request<{ template: AgentTemplate }>(
      "POST",
      `/agent-templates/${id}/reset`,
    ),

  // Agent skills (PRD #16).
  listSkills: () => request<{ skills: Skill[] }>("GET", "/skills"),
  getSkill: (id: string) => request<{ skill: Skill }>("GET", `/skills/${id}`),
  createSkill: (input: SkillCreateInput) =>
    request<{ skill: Skill }>("POST", "/skills", input),
  updateSkill: (id: string, input: SkillUpdateInput) =>
    request<{ skill: Skill }>("PUT", `/skills/${id}`, input),
  deleteSkill: (id: string) => request<null>("DELETE", `/skills/${id}`),
  resetSkill: (id: string) =>
    request<{ skill: Skill }>("POST", `/skills/${id}/reset`),
  getTemplateSkills: (id: string) =>
    request<{ allocations: TemplateSkills }>(
      "GET",
      `/agent-templates/${id}/skills`,
    ),
  setTemplateSkills: (id: string, input: AllocationsInput) =>
    request<{ allocations: TemplateSkills }>(
      "PUT",
      `/agent-templates/${id}/skills`,
      input,
    ),

  // Tool allowlist + per-repo tool profiles (PRD #18 M4). The allowlist is readable
  // by any user (the repo picker needs it); writes are admin-only. A repo's profile
  // is owner-only.
  listToolAllowlist: () =>
    request<{ allowlist: ToolAllowlistEntry[] }>("GET", "/tool-allowlist"),
  createToolAllowlistEntry: (input: ToolAllowlistWriteInput) =>
    request<{ entry: ToolAllowlistEntry }>("POST", "/tool-allowlist", input),
  updateToolAllowlistEntry: (id: string, input: ToolAllowlistWriteInput) =>
    request<{ entry: ToolAllowlistEntry }>(
      "PUT",
      `/tool-allowlist/${id}`,
      input,
    ),
  deleteToolAllowlistEntry: (id: string) =>
    request<null>("DELETE", `/tool-allowlist/${id}`),
  getRepoToolProfile: (repoId: string) =>
    request<{ packages: string[] }>("GET", `/repos/${repoId}/tool-profile`),
  setRepoToolProfile: (repoId: string, packages: string[]) =>
    request<{ packages: string[] }>("PUT", `/repos/${repoId}/tool-profile`, {
      packages,
    }),

  // Per-repo run environment variables (PRD #4416 M1). Owner-only; writes carry the
  // CSRF header through request(). A secret's value is write-only.
  listRepoEnv: (repoId: string) =>
    request<RunEnvList>("GET", `/repos/${repoId}/env`),
  putRepoEnv: (repoId: string, name: string, input: RunEnvWriteInput) =>
    request<{ variable: RunEnvVar }>(
      "PUT",
      `/repos/${repoId}/env/${encodeURIComponent(name)}`,
      input,
    ),
  disableRepoEnv: (repoId: string, name: string) =>
    request<{ variable: RunEnvVar }>(
      "POST",
      `/repos/${repoId}/env/${encodeURIComponent(name)}/disable`,
    ),
  enableRepoEnv: (repoId: string, name: string) =>
    request<{ variable: RunEnvVar }>(
      "POST",
      `/repos/${repoId}/env/${encodeURIComponent(name)}/enable`,
    ),
  deleteRepoEnv: (repoId: string, name: string) =>
    request<RunEnvDeleteResult>(
      "DELETE",
      `/repos/${repoId}/env/${encodeURIComponent(name)}`,
    ),

  // User-level run environment variables (PRD #4416 M4): same contract as the repo
  // calls above, applied to every repo the user owns.
  listMyEnv: () => request<RunEnvList>("GET", "/me/env"),
  putMyEnv: (name: string, input: RunEnvWriteInput) =>
    request<{ variable: RunEnvVar }>(
      "PUT",
      `/me/env/${encodeURIComponent(name)}`,
      input,
    ),
  disableMyEnv: (name: string) =>
    request<{ variable: RunEnvVar }>(
      "POST",
      `/me/env/${encodeURIComponent(name)}/disable`,
    ),
  enableMyEnv: (name: string) =>
    request<{ variable: RunEnvVar }>(
      "POST",
      `/me/env/${encodeURIComponent(name)}/enable`,
    ),
  deleteMyEnv: (name: string) =>
    request<RunEnvDeleteResult>(
      "DELETE",
      `/me/env/${encodeURIComponent(name)}`,
    ),

  // Forge integration.
  forgeConfig: () => request<ForgeConfig>("GET", "/forge/config"),
  listConnections: () =>
    request<{ connections: ForgeConnection[] }>("GET", "/forge/connections"),
  // The forge-token banner's background read: same data, but a 401 stays out of the
  // global unauthorized handler (see request's notifyUnauthorized).
  listConnectionsBackground: () =>
    request<{ connections: ForgeConnection[] }>("GET", "/forge/connections", undefined, undefined, false),
  // replace=true is the explicit opt-in to rotate an EXISTING connection's
  // credential. Without it the API refuses a create that targets an already
  // connected user + forge type + base URL with 409 forge_connection_exists, so a
  // user who re-submits the same host cannot silently destroy the token they
  // already had.
  //
  // authMode "github_app" posts to a distinct route: an App credential envelope is
  // a PEM-bearing JSON document, and an older API would treat that whole string as
  // a PAT if it arrived on the plain connection route.
  createConnection: (baseUrl: string, token: string, forgeType = "gitlab", replace = false, authMode?: "github_app") =>
    request<{ connection: ForgeConnection }>("POST", authMode === "github_app" ? "/forge/connections/github-app" : "/forge/connections", {
      base_url: baseUrl,
      token,
      forge_type: forgeType,
      ...(replace ? { replace: true } : {}),
    }),
  verifyConnection: (id: string) =>
    request<{ connection: ForgeConnection }>(
      "POST",
      `/forge/connections/${id}/verify`,
    ),
  // Set (or clear, with "") the connecting user's own forge username for autopilot
  // attribution. The API best-effort-verifies it and may return a `warning` while
  // still saving (verified-or-warned, PRD #19 M3).
  updateConnection: (id: string, humanUsername: string) =>
    request<{ connection: ForgeConnection; warning?: string }>(
      "PUT",
      `/forge/connections/${id}`,
      {
        human_username: humanUsername,
      },
    ),
  privilegeCheck: (id: string) =>
    request<{ report: PrivilegeReport }>(
      "POST",
      `/forge/connections/${id}/privilege-check`,
    ),
  deleteConnection: (id: string) =>
    request<null>("DELETE", `/forge/connections/${id}`),
  listProjects: (connectionId: string) =>
    request<{ repos: Repo[] }>(
      "GET",
      `/forge/connections/${connectionId}/projects`,
    ),

  // Issue tracker connections (PRD #4173 M6). Session-only, except the list, which a
  // CLI token can read too. The token is write-only: it travels only in the create
  // body and no response carries it. Reconnecting with the same base URL replaces it.
  issueTrackerConfig: () =>
    request<IssueTrackerConfig>("GET", "/issue-trackers/config"),
  listIssueTrackerConnections: () =>
    request<{ connections: IssueTrackerConnection[] }>(
      "GET",
      "/issue-trackers/connections",
    ),
  createIssueTrackerConnection: (kind: string, baseUrl: string, token: string, workspaceId?: string) =>
    request<{ connection: IssueTrackerConnection }>(
      "POST",
      "/issue-trackers/connections",
      { kind, base_url: baseUrl, token, workspace_id: workspaceId },
    ),
  deleteIssueTrackerConnection: (id: string) =>
    request<null>(
      "DELETE",
      `/issue-trackers/connections/${encodeURIComponent(id)}`,
    ),
  listIssueTrackerProjects: (id: string) =>
    request<{ projects: IssueTrackerProject[] }>(
      "GET",
      `/issue-trackers/connections/${encodeURIComponent(id)}/projects`,
    ),
  listIssueTrackerTags: (id: string) =>
    request<{ tags: IssueTrackerTag[] }>(
      "GET",
      `/issue-trackers/connections/${encodeURIComponent(id)}/tags`,
    ),
  // Link a never-enabled repo to one issue tracker project and eligibility tag. Session
  // only; the link is permanent (no unlink or relink).
  linkRepoToIssueTracker: (repoId: string, body: IssueTrackerLinkRequest) =>
    request<{ link: IssueTrackerLinkResult }>(
      "PUT",
      `/repos/${encodeURIComponent(repoId)}/issue-tracker-link`,
      body,
    ),
  // A linked repo's State mapping and its project's States. The GET also takes a CLI
  // token; the PUT is session-only and replaces the whole mapping.
  getIssueTrackerStates: (repoId: string) =>
    request<IssueTrackerStatesView>(
      "GET",
      `/repos/${encodeURIComponent(repoId)}/issue-tracker-link/states`,
    ),
  putIssueTrackerStates: (repoId: string, mapping: IssueTrackerStateMapping) =>
    request<{ mapping: IssueTrackerStateMapping }>(
      "PUT",
      `/repos/${encodeURIComponent(repoId)}/issue-tracker-link/states`,
      mapping,
    ),

  listRepos: () => request<{ repos: Repo[] }>("GET", "/repos"),
  adminListDockerAllowlistRepos: () =>
    request<AdminDockerAllowlistRepos>("GET", "/admin/docker-allowlist-repos"),
  setRepoEnabled: (id: string, enabled: boolean) =>
    request<{ repo: Repo }>("PUT", `/repos/${id}`, { enabled }),
  // Explicit per-repo remove (PRD #357). Owner-scoped; the server permits it only
  // on a DISABLED repo with no in-flight run (409 otherwise), then deletes the
  // repos row and cascades its board/run history. Empty 204 body.
  deleteRepo: (id: string) => request<null>("DELETE", `/repos/${id}`),
  setRepoSkillsEnabled: (id: string, enabled: boolean) =>
    request<{ repo: Repo }>("PATCH", `/repos/${id}`, {
      repo_skills_enabled: enabled,
    }),
  // Repo-instructions opt-in (PRD #246). Owner or admin. The second capability
  // behind the "Trusted repo" affordance; toggled independently of repo skills.
  setRepoClaudemdEnabled: (id: string, enabled: boolean) =>
    request<{ repo: Repo }>("PATCH", `/repos/${id}`, {
      repo_claudemd_enabled: enabled,
    }),
  // Set both trust capabilities in ONE request (PRD #246). Used by the "Trusted
  // repo" master control: enabling turns both on, disabling turns both off. The
  // server accepts the two trust flags together (still atomic, devbox untouched).
  setRepoTrustFlags: (
    id: string,
    flags: { repo_skills_enabled?: boolean; repo_claudemd_enabled?: boolean },
  ) => request<{ repo: Repo }>("PATCH", `/repos/${id}`, flags),
  // Code cross-check owner inputs (PRD #2170 M3). Owner or admin. Mutually exclusive
  // in one request with the trust/devbox/caps/fold groups, so it is sent alone.
  // A null guidance clears it; the server caps it at 8192 UTF-8 bytes.
  setRepoCodeCrossCheckInputs: (
    id: string,
    inputs: { code_cross_check_guidance?: string | null; cross_check_repo_instructions_enabled?: boolean },
  ) => request<{ repo: Repo }>("PATCH", `/repos/${id}`, inputs),
  // Tier-2 repo devbox.json opt-in (PRD #18 M5). Owner or admin.
  setRepoDevboxOptIn: (id: string, enabled: boolean) =>
    request<{ repo: Repo }>("PATCH", `/repos/${id}`, {
      repo_devbox_opt_in: enabled,
    }),
  // Per-repo self-improve dogfooding capability (PRD #686). Owner or admin.
  // Mutually exclusive in one request with the devbox/trust/caps groups, so it
  // is sent alone.
  setRepoFoldImproveUziBacklog: (id: string, enabled: boolean) =>
    request<{ repo: Repo }>("PATCH", `/repos/${id}`, {
      repo_fold_improve_uzi_backlog: enabled,
    }),
  setRepoAgentSourceDefault: (id: string, value: AgentSource | null) =>
    request<{ repo: Repo }>("PATCH", `/repos/${id}`, {
      agent_source_default: value,
    }),
  // Static per-repo capability hint (PRD #84 M2). Owner or admin. Mutually
  // exclusive in one request with repo_devbox_opt_in and the trust flags, so it is
  // sent alone. The server capability.Filters the list to the {docker, jvm}
  // vocabulary, so only valid names persist.
  setRepoRequiredCapabilities: (id: string, caps: string[]) =>
    request<{ repo: Repo }>("PATCH", `/repos/${id}`, {
      required_capabilities: caps,
    }),
  setRepoIgnoredInferredCapabilities: (id: string, caps: string[]) =>
    request<{ repo: Repo; warning?: string }>("PATCH", `/repos/${id}`, {
      ignored_inferred_capabilities: caps,
    }),
  // Admin per-repo guardrail override (PRD #66 D8). ADMIN-ONLY, no member path — a
  // dedicated route, not PatchRepo. Requires a non-empty reason; returns the repo.
  setRepoGuardrailOverride: (id: string, reason: string) =>
    request<{ repo: Repo }>("POST", `/admin/repos/${id}/guardrail-override`, {
      reason,
    }),
  // Revoke the override (PRD #66 D8): NULLs it, re-arming the guardrail immediately.
  clearRepoGuardrailOverride: (id: string) =>
    request<{ repo: Repo }>("DELETE", `/admin/repos/${id}/guardrail-override`),

  // Member guardrail-override request (issue #1432): a member whose enable was refused
  // for a WAIVABLE reason asks an admin to allow the repo. 200 { override_request };
  // 409 (not blocked), 422 (not waivable), 400/422 (bad reason). MEMBER path (owner-
  // scoped), distinct from the admin-only setRepoGuardrailOverride above.
  requestGuardrailOverride: (id: string, reason: string) =>
    request<{ override_request: OverrideRequestState }>("POST", `/repos/${id}/override-request`, { reason }),
  // Admin decides a pending override request (issue #1432). The decision_note is
  // optional (rendered back to the requester); an empty note is omitted. Approve sets
  // the override so the owner can retry Enable — it does NOT enable the repo. 409 if the
  // request was already decided, 404 if it does not exist.
  approveGuardrailOverrideRequest: (id: string, decisionNote?: string) =>
    request<{ request: OverrideRequestState }>(
      "POST",
      `/admin/override-requests/${id}/approve`,
      decisionNote ? { decision_note: decisionNote } : {},
    ),
  rejectGuardrailOverrideRequest: (id: string, decisionNote?: string) =>
    request<{ request: OverrideRequestState }>(
      "POST",
      `/admin/override-requests/${id}/reject`,
      decisionNote ? { decision_note: decisionNote } : {},
    ),

  // GitHub Projects v2 sync (PRD #534). Owner-or-admin; the server 404s a
  // non-linked or non-owner repo (existence-hiding). Read the current link
  // status; a 404 is the caller's "not linked yet" signal.
  getProjectSyncStatus: (id: string) =>
    request<ProjectSyncStatus>("GET", `/repos/${id}/github-project-sync`),
  // Provision a brand-new Project v2 for this repo (201 { status: "provisioned" }).
  // An empty title lets the server pick a default.
  provisionProjectSync: (
    id: string,
    body: { owner_kind: ProjectSyncOwnerKind; title?: string },
  ) =>
    request<{ status: string }>(
      "POST",
      `/repos/${id}/github-project-sync/provision`,
      { owner_kind: body.owner_kind, title: body.title ?? "" },
    ),
  // Read the repo owner's GitHub type for the Adopt-first Provision nudge (PRD
  // #576 M1): a live forge round-trip (repositoryOwner __typename), fetched for a
  // not-yet-linked repo. "User" means Provision cannot own a project under a
  // personal account (Adopt instead); "Organization" means Provision is available.
  getProjectSyncOwnerType: (id: string) =>
    request<{ owner_type: "User" | "Organization" }>(
      "GET",
      `/repos/${id}/github-project-sync/owner-type`,
    ),
  // Adopt an EXISTING Project v2 by number (200 { status: "linked" }).
  adoptProjectSync: (
    id: string,
    body: { project_number: number; owner_kind: ProjectSyncOwnerKind },
  ) => request<{ status: string }>("POST", `/repos/${id}/github-project-sync`, body),
  // Re-seed an already-linked board (PRD #576 M3): re-reads the Status field so
  // newly-added options resolve and re-persists the unmatched set. Idempotent (Adopt
  // re-diffs every item); needs no body. 200 { status: "resynced" }; 404 when the repo
  // has no link.
  resyncProjectSync: (id: string) =>
    request<{ status: string }>(
      "POST",
      `/repos/${id}/github-project-sync/resync`,
    ),
  // Safe column auto-create (PRD #576 M6): create a FRESH uzi-owned "uzi Status"
  // field on the adopted board carrying ALL the repo's columns and switch the link to
  // it, turning skipped columns into synced ones with no manual GitHub edit and no
  // destructive field replace. Needs no body. 200 { status: "columns_created" }; 404
  // when the repo has no link. Tradeoff: the board then carries two status-like fields.
  autocreateProjectSyncColumns: (id: string) =>
    request<{ status: string }>(
      "POST",
      `/repos/${id}/github-project-sync/autocreate-columns`,
    ),
  // Unlink the repo from its project (204, empty body). Idempotent server-side.
  disableProjectSync: (id: string) =>
    request<null>("DELETE", `/repos/${id}/github-project-sync`),

  // Board access — visibility + write-only sharing (PRD #557). Owner-or-admin,
  // GitHub-only; the server 404s a non-linked/non-owner repo (existence-hiding),
  // 409s when the instance flag is off, and 422s a bad username / non-GitHub repo.

  // Read the linked board's current public/private flag. A SEPARATE live-forge
  // call (D4), issued lazily when the Board-access section opens — kept off the
  // DB-only status GET so the common status open pays nothing.
  getProjectSyncVisibility: (id: string) =>
    request<ProjectSyncVisibility>(
      "GET",
      `/repos/${id}/github-project-sync/visibility`,
    ),
  // Flip the board's public flag (updateProjectV2). Returns the new state; the
  // JSON key is `public`, matching the Go handler's setVisibilityRequest.
  setProjectSyncVisibility: (id: string, isPublic: boolean) =>
    request<ProjectSyncVisibility>(
      "PUT",
      `/repos/${id}/github-project-sync/visibility`,
      { public: isPublic },
    ),
  // Grant a GitHub user Reader access to the board (204, empty body). WRITE-ONLY
  // by necessity (D2): GitHub exposes no readable collaborator list, so uzi can
  // grant but cannot enumerate current collaborators. A 422 means "no such user".
  shareProjectSync: (id: string, username: string) =>
    request<null>("POST", `/repos/${id}/github-project-sync/collaborators`, {
      username,
    }),
  // Revoke a GitHub user's access (204, empty body). The DELETE carries a body —
  // `request` JSON-stringifies it for any non-GET/HEAD method (D2, write-only).
  unshareProjectSync: (id: string, username: string) =>
    request<null>("DELETE", `/repos/${id}/github-project-sync/collaborators`, {
      username,
    }),

  getBoard: (repoId: string) =>
    request<{ board: Board }>("GET", `/repos/${repoId}/board`),
  configureColumns: (repoId: string, columns: { label_name: string }[]) =>
    request<{ board: Board }>("PUT", `/repos/${repoId}/board/columns`, {
      columns,
    }),
  // Replace the board's manual card order wholesale (PRD #102 M5). `iids` is the
  // board-GLOBAL order of every non-closed card, not just the column that changed:
  // the drop freezes the whole displayed order before it moves anything, so a card
  // sorted by something other than issue number does not re-sort under the user's
  // hand. Returns the authoritative board, which the caller adopts wholesale.
  reorderBoard: (repoId: string, iids: number[]) =>
    request<{ board: Board }>("PUT", `/repos/${repoId}/board/order`, { iids }),
  getIssue: (repoId: string, iid: number) =>
    request<{ issue: IssueDetail }>("GET", `/repos/${repoId}/issues/${iid}`),
  moveIssue: (repoId: string, iid: number, toColumn: string) =>
    request<{ card: Card }>("POST", `/repos/${repoId}/issues/${iid}/move`, {
      to_column: toColumn,
    }),
  // Promote a non-runnable issue by adding the `uzi` label (PRD #102 M6, Decision 15;
  // PRD #764). Forge-first and apply-only — there is no demote, so no boolean. The
  // returned card is authoritative — the caller replaces its card with it.
  promoteIssue: (repoId: string, iid: number) =>
    request<{ card: Card }>("POST", `/repos/${repoId}/issues/${iid}/promote`),
  syncRepo: (repoId: string) =>
    request<{ board: Board }>("POST", `/repos/${repoId}/sync`),
  createIssue: (repoId: string, title: string, description: string) =>
    request<{ card: Card }>("POST", `/repos/${repoId}/issues`, {
      title,
      description,
    }),

  // Per-user, per-repo board view preferences (PRD #196 M3). The stored row is the
  // single source of truth for the board's extras override and the "show all other
  // issues" toggle, replacing the M1 localStorage keys. GET returns the row (or the
  // pristine { extra_labels: null, show_all: false } when none exists); PUT writes it
  // and echoes back the stored row.
  getBoardPrefs: (repoId: string) =>
    request<BoardPrefs>("GET", `/repos/${repoId}/board/prefs`),
  setBoardPrefs: (repoId: string, prefs: BoardPrefs) =>
    request<BoardPrefs>("PUT", `/repos/${repoId}/board/prefs`, prefs),

  // Agent runtime (PRD #4).
  listWorkers: (passive = false) =>
    request<{ workers: Worker[] }>("GET", "/workers", undefined, passive ? { "X-Uzi-Passive": "1" } : undefined),
  createWorker: (name: string, template?: string) =>
    request<{ worker: Worker; token: string }>("POST", "/workers", {
      name,
      template,
    }),
  deleteWorker: (id: string) => request<null>("DELETE", `/workers/${id}`),
  cordonWorker: (id: string, reason?: string) =>
    request<{ worker: Worker }>("POST", `/workers/${id}/cordon`, { reason }),
  uncordonWorker: (id: string) =>
    request<{ worker: Worker }>("DELETE", `/workers/${id}/cordon`),
  // Point a worker at one of the caller's named tokens, or clear the binding with
  // null so it falls back to the default (PRD #104 M3). Takes a LABEL, not an id —
  // the name is what a human picks. Lands on the worker's NEXT claim: no restart,
  // no re-minted join token.
  /** Set HOW a worker chooses its Anthropic credential (PRD #111 M3). The mode and
   *  the label travel together because the server refuses a contradictory pair
   *  (a label with "default"/"auto", or "pinned" with none) rather than silently
   *  reconciling it — either winner would spend a credential the caller did not
   *  ask for. */
  setWorkerBindMode: (id: string, mode: BindMode, label: string | null) =>
    request<{ worker: Worker }>("PATCH", `/workers/${id}`, {
      anthropic_bind_mode: mode,
      anthropic_token: mode === "pinned" ? label : null,
    }),

  // Hosted workers (PRD #58). Deletion rides deleteWorker above — the route is
  // kind-blind on purpose, so there is no hosted delete to add here.
  hostedConfig: () => request<HostedConfig>("GET", "/workers/hosted/config"),
  // Admin worker sizes (PRD #4213). The read is open to every admin; the edit and reset are
  // cookie-only writes the api refuses with 409 (read_only_reason) until a fresh controller
  // report advertises admin-size support, and with 400 { fields } on a value it cannot save.
  getAdminWorkerSizes: () => request<AdminWorkerSizes>("GET", "/admin/worker-sizes"),
  updateAdminWorkerSize: (name: string, spec: WorkerSizeSpec) =>
    request<AdminWorkerSizeWrite>("PUT", `/admin/worker-sizes/${encodeURIComponent(name)}`, spec),
  resetAdminWorkerSize: (name: string) =>
    request<AdminWorkerSizeWrite>("POST", `/admin/worker-sizes/${encodeURIComponent(name)}/reset`),
  // PRD #4213 M3: PUT on an absent name creates the size (201). `If-None-Match: *` makes it
  // create-only: an existing name is refused 412 {reason: "size_exists"} instead of edited,
  // so a stale local list cannot turn an add into a silent overwrite.
  createAdminWorkerSize: (name: string, spec: WorkerSizeSpec) =>
    request<AdminWorkerSizeWrite>("PUT", `/admin/worker-sizes/${encodeURIComponent(name)}`, spec, {
      "If-None-Match": "*",
    }),
  // 409 {reason: "builtin" | "in_use", used_by: {workers, settings}} when the size cannot go.
  deleteAdminWorkerSize: (name: string) =>
    request<{ deleted: string }>("DELETE", `/admin/worker-sizes/${encodeURIComponent(name)}`),
  /**
   * Provision a hosted worker: one the CONTROLLER runs in the cluster.
   *
   * Returns `{ worker }` and NO TOKEN, unlike createWorker above — and the return
   * type says so on purpose. A hosted worker's join token has exactly one consumer,
   * the controller, which collects it from its desired-state poll; the user is never
   * in that path, so there is nothing to show and nothing to copy (Decision 3). The
   * server cannot send one either — provisionHostedWorker's transaction returns no
   * token at all. Reading `.token` off this call is a typecheck failure, which is
   * the point: the sibling createWorker flow twenty lines away renders a prominent
   * one-time-token card, and it must not be copied onto this path.
   *
   * template and size are mandatory (400 otherwise), unlike createWorker's optional
   * template: we run the image, so a silent default would pick it for the user.
   * name is optional — empty means the server derives one from template + size.
   *
   * docker (PRD #83 M3) opts the worker into a rootless Docker-in-Docker sidecar so its
   * agent can run docker/docker compose. It rides ahead of the rarely-used name (the
   * form sets docker, never name) and is always sent as an explicit bool: absent reads
   * as false server-side, but sending it keeps the request self-describing.
   */
  provisionHostedWorker: (
    template: string,
    size: string,
    docker = false,
    name?: string,
  ) =>
    request<{ worker: Worker }>("POST", "/workers/hosted", {
      template,
      size,
      name,
      docker,
    }),

  // PRD #3250 M2: `start` is the object lib/startRun.ts's runStartBody builds (the one
  // builder): it already omits every Default value and every value whose dialog row is
  // hidden, so each key here is sent only when present. An empty object (one-click Start
  // run) yields `{issue_iid}` alone, byte-identical to the pre-#1247 create; the key order
  // (issue_iid, force, credential_override, harness, then model, effort) is kept so a
  // body that predates the dialog serializes exactly as before. `force` (issue #856) is
  // the open-MR overwrite retry, which re-sends the same `start`.
  createRun: (repoId: string, issueIid: number, start: RunStartBody, force?: boolean) =>
    request<{ run: Run }>("POST", `/repos/${repoId}/runs`, {
      issue_iid: issueIid,
      ...(force ? { force: true } : {}),
      ...(start.credential_override ? { credential_override: start.credential_override } : {}),
      ...(start.harness ? { harness: start.harness } : {}),
      ...(start.model !== undefined ? { model: start.model } : {}),
      ...(start.effort !== undefined ? { effort: start.effort } : {}),
      ...(start.provider !== undefined ? { provider: start.provider } : {}),
    }),
  /** Queue a CI-fix run for a failed pipeline on a watched ref (PRD #6). */
  createCIFixRun: (repoId: string, ref: string) =>
    request<{ run: Run }>("POST", `/repos/${repoId}/ci-fix-runs`, { ref }),
  listRuns,
  crossCheckHistoryAvailability: () => request<CrossCheckHistoryAvailabilityDTO>("GET", "/cross-checks/availability"),
  listCrossCheckHistory: (params: CrossCheckHistoryParams = {}) => {
    const query = new URLSearchParams();
    for (const [key, value] of Object.entries(params)) {
      if (Array.isArray(value)) for (const cursor of value) query.append(key, cursor);
      else if (value !== undefined) query.set(key, String(value));
    }
    return request<CrossCheckHistoryDTO>("GET", `/cross-checks?${query}`);
  },
  getRun: (id: string, reconciliationBeforeGateRevision?: number, passive = false) =>
    request<{ run: Run }>("GET", `/runs/${id}${reconciliationBeforeGateRevision === undefined ? "" : `?reconciliation_before_gate_revision=${reconciliationBeforeGateRevision}`}`, undefined, passive ? { "X-Uzi-Passive": "1" } : undefined),
  /** The caller's own token/cost usage (PRD #40): lifetime + last-7-days + run count. */
  getUsage: () => request<SelfUsage>("GET", "/usage"),
  /** Factory-wide usage + per-user breakdown (PRD #40). Admin-only — a non-admin 403s. */
  getAdminUsage: () => request<AdminUsage>("GET", "/admin/usage"),
  /** The caller's own Claude rate-limit reading (PRD #53): the two windows, or a
   *  no_token / unavailable status. Percentages only — the token never leaves the api. */
  getMyRateLimits: () =>
    request<MyRateLimitsResponse>("GET", "/me/rate-limits"),
  /** Every user's rate-limit reading (PRD #53). Admin-only — a non-admin 403s. */
  getAdminRateLimits: () =>
    request<AdminRateLimits>("GET", "/admin/rate-limits"),
  /** The caller's own Codex per-account rate-limit meters (PRD #1209 M3): one per
   *  LINKED subscription account, or an empty array for a user with no subscription.
   *  Percentages/labels only — no token, login blob or raw provider id ever leaves the
   *  api. The Codex sibling of getMyRateLimits. */
  getMyCodexRateLimits: () =>
    request<MyCodexRateLimits>("GET", "/me/codex-rate-limits"),
  /** Every user's Codex account meters (PRD #1209 M3). Admin-only — a non-admin 403s.
   *  The Codex sibling of getAdminRateLimits. */
  getAdminCodexRateLimits: () =>
    request<AdminCodexRateLimits>("GET", "/admin/codex-rate-limits"),
  getRunMessages: (id: string, afterSeq = 0, passive = false) =>
    request<{ messages: RunMessage[] }>(
      "GET",
      afterSeq > 0
        ? `/runs/${id}/messages?after=${afterSeq}`
        : `/runs/${id}/messages`,
      undefined, passive ? { "X-Uzi-Passive": "1" } : undefined,
    ),
  // The run's follow_up steer queue with delivery status (PRD #95). Owner-only: a
  // non-owner (incl. admin_ro) gets 404, which the caller treats as "no queue".
  getRunInputs: (id: string, passive = false) =>
    request<{ inputs: SteerInput[] }>("GET", `/runs/${id}/inputs`, undefined, passive ? { "X-Uzi-Passive": "1" } : undefined),
  // Durable run recovery (PRD #1296 M5, D6/D7): the owner-scoped recovery aggregate for
  // a run — supported/legacy, the open-hold pending signal, per-state counts, and every
  // retained capture's metadata (never raw bytes). Owner-only, like getRunInputs above:
  // a non-owner (incl. admin) gets 404, which the recovery section treats as "no
  // recovery data" and renders nothing. The DOWNLOAD of a capture's bytes does NOT go
  // through request() (which is JSON-only) — it is an authenticated same-origin
  // attachment link, see runArchiveDownloadUrl.
  getRunArchives: (id: string) =>
    request<RecoveryArchiveSummary>("GET", `/runs/${id}/archives`),
  // Fresh resume (issue #4628): the owner's preview and confirm. The preview answers 200 for every
  // status; a start refusal is a 409 whose body `reason` names it.
  getFreshResumePreview: (id: string) =>
    request<FreshResumePreview>("GET", `/runs/${id}/fresh-resume`),
  startFreshResume: (id: string, body: FreshResumeStartRequest) =>
    request<FreshResumeStart>("POST", `/runs/${id}/fresh-resume`, body),
  // A failed run's held-work publications (issue #2545): RequireUser owner route. A server
  // without it answers 404; the run-page panel treats any failure as "nothing to show".
  getRunHeldPublications: (id: string) =>
    request<HeldPublications>("GET", `/runs/${id}/held-publications`),
  // Owner custody holds (PRD #1349 M5/M6, D7/D8; #1371): the owner-wide hold listing plus the
  // aggregate safety-slot/decision/blocked counts that drive the Overview Held work card and the
  // Workers resolution surface. RequireUser (session cookie OR owner CLI Bearer), so it is
  // NOT the per-run getRunArchives strict-owner-404 path — it returns the caller's own
  // holds across every run. Best-effort at the call sites: a fetch failure hides the alert.
  // ?state=open bounds the returned rows to still-open holds (the server validates state as
  // absent|open); released/discarded rows are excluded so the surface reads only live holds.
  // The aggregate stays owner-wide regardless of the filter.
  getRecoveryHolds: () =>
    request<RecoveryCustodyHolds>("GET", "/recovery/holds?state=open"),
  // Delete one owner-owned recovery ARCHIVE artifact (PRD #1296 / #1349 M6, D7/D9). This is
  // artifact cleanup only — it deletes the encrypted archive bytes for one capture and does
  // NOT disposition the parent custody hold (that is discardHold below). Owner-scoped: a
  // non-owner (incl. admin) gets 404. Distinct verb, distinct copy: "Delete archive".
  discardRunArchive: (runId: string, captureId: string) =>
    request<{ discarded: boolean }>(
      "DELETE",
      `/runs/${runId}/archives/${captureId}`,
    ),
  // Discard one exact custody HOLD — the possible-only-copy source disposition (PRD #1349
  // M5/M6, D7/D9). The ?confirm=discard query value is REQUIRED by the server (a missing or
  // different value is a fail-fast 400 BEFORE any SQL), so it is always sent. RequireUser
  // (cookie OR owner Bearer); strict owner-or-404. This settles nonready captures and clears
  // live references but never deletes an available archive. Distinct verb: "Discard held work".
  discardHold: (runId: string, holdId: string) =>
    request<{ discarded: boolean }>(
      "DELETE",
      `/runs/${runId}/recovery-holds/${holdId}?confirm=discard`,
    ),
  // A follow_up write returns the created row's id + created_at (PRD #95 S2) so the
  // web's optimistic queue entry adopts the real id and reconciles; other kinds omit
  // them (they are server-side or own their own UI). Both fields optional on the wire.
  submitRunInput: (
    id: string,
    kind: RunInputKind,
    body = "",
    selection?: AgentSelectionInput,
    // PRD #84 M4 4c: the "run without the capability" override, meaningful ONLY with
    // approve_plan (the server ignores it on any other kind). When true the server clears
    // the run's inferred/hinted required_capabilities before approving, so a plan the
    // capability gate would otherwise 409-BLOCK is approved anyway — the deliberate
    // false-positive-inference correction. Sent only when truthy so an ordinary approve
    // body is unchanged (default false server-side).
    overrideCapabilities?: boolean,
    // PRD #1391 Run B M3d (D13): the explicit "discard the held outcome" confirmation on a
    // `cancel`. Meaningful ONLY with kind "cancel" (the server ignores it elsewhere). A
    // cancel of a run whose worker holds a finished-but-unlanded outcome is refused with a
    // typed 409 (reason "outcome_pending_confirmation_required", see
    // isOutcomePendingConfirmation) UNLESS this is true; with it the server takes the atomic
    // no-live-poller cancel branch and the held outcome is discarded. Sent only when truthy
    // so an ordinary cancel body is unchanged (default false server-side).
    discardPendingOutcome?: boolean,
    // PRD #1795 D5: the plan-gate revision the owner is acting on (the gate_revision of the
    // run whose plan_md is on screen). Meaningful only with approve_plan / reject_plan /
    // revise_plan (the server answers 400 on any other kind). A stale value is refused with
    // a typed 409 (see gateRevisionMismatchCurrent) and nothing is written. Sent only when
    // defined, so a run with no revision (a legacy or pre-gate run) keeps today's body.
    expectedGateRevision?: number,
    reset?: MilestoneResetOptions,
    semanticApproval?: SemanticGateApproval,
  ) =>
    request<{ server_side: boolean; id?: number; created_at?: string }>(
      "POST",
      `/runs/${id}/inputs`,
      {
        kind,
        body,
        // PRD #37: the structured agent selection is legal only on approve_plan; the
        // server ignores/validates it per kind. Omitted entirely when absent so a
        // plain follow-up/cancel body is unchanged.
        ...(selection ? { selection } : {}),
        ...(overrideCapabilities ? { override_capabilities: true } : {}),
        ...(discardPendingOutcome ? { discard_pending_outcome: true } : {}),
        ...(expectedGateRevision !== undefined ? { expected_gate_revision: expectedGateRevision } : {}),
        ...reset,
        ...(semanticApproval !== undefined ? { semantic_approval: semanticApproval } : {}),
      },
      semanticApproval !== undefined ? { "X-Uzi-Candidate-Identity-Version": "semantic_v1" } : undefined,
    ),

  /**
   * PRD #35: flip THIS run's usage-limit opt-in. Owner-scoped; returns the updated run.
   *
   * 🔴 IT CHANGES THE NEXT LIMIT, NOT THE CURRENT STATUS. Sending `false` to a run
   * that is already parked does NOT un-park, cancel or fail it — the park keeps its
   * clock and the run still resumes; only a future limit is affected. Cancelling is
   * `submitRunInput(id, "cancel")`, and conflating the two would be the expensive
   * mistake here, so it is written at the call site rather than left to the name.
   *
   * The server guards it with the same NEGATIVE predicate CancelRunServerSide uses
   * (`status NOT IN ('completed','failed','cancelled')`), so it is a no-op on a
   * terminal run and covers `limit_wait` for free. Callers still gate the control on
   * canToggleWaitOnLimit (lib/limitWait.ts) — that is the UI agreeing with the
   * server, not the enforcement.
   */
  setRunWaitOnLimit: (id: string, enabled: boolean) =>
    request<{ run: Run }>("PUT", `/runs/${id}/wait-on-limit`, { enabled }),

  /**
   * PRD #1247 M7: SWITCH (or set) this run's Anthropic credential — POST
   * /api/runs/{id}/credential with {mode, secret_id?}, mirroring the Go handler's
   * request shape (secret_id rides a pinned mode only). Owner-scoped and RequireUser
   * (cookie OR uzc_ Bearer), like setRunMrRework. For a queued/parked run it writes the
   * override and transitions; for a held/running run it requests the held-state switch,
   * losing at most the in-flight step.
   *
   * On success it returns the updated run DTO plus an OPTIONAL D6 `warning` string — a
   * benign caveat (e.g. an auto choice whose pool has no currently-eligible token) that
   * rides the 200, never a refusal. Refusals are non-2xx the caller surfaces inline; the
   * refused lanes (task_review / chat / judge / self_improve) 409, so callers HIDE the
   * control for them (isCredentialSwitchRefusedLane) rather than render a 409-ing button.
   */
  setRunCredential: (id: string, body: { mode: string; secret_id?: string }) =>
    request<{ run: Run; warning?: string }>("POST", `/runs/${id}/credential`, body),

  /**
   * PRD #841: set (or clear) THIS run's per-run MR-review-rework override. `true`/`false`
   * is an explicit override; `null` clears back to inherit, so the watcher resolves the
   * effective value from the owner's Settings default. Unlike setRunWaitOnLimit this route
   * is RequireUser (cookie OR `uzc_` Bearer) and carries NO status guard — the watcher acts
   * AFTER the run completes, so the toggle stays live on a completed run whose MR is still
   * open. The write is inert once the MR merges/closes (the candidate query excludes a
   * non-`opened` MR), so the web hides the control then rather than the server rejecting it.
   * Returns the updated run.
   */
  setRunMrRework: (id: string, enabled: boolean | null) =>
    request<{ run: Run }>("PUT", `/runs/${id}/mr-rework`, { enabled }),

  /**
   * Issue #4617: set (or clear) THIS run's per-run CI-autofix override. `true`/`false` is an
   * explicit override; `null` clears back to inherit the owner's Settings default. Owner-scoped.
   * The response carries the updated run plus, when another run on the branch governs the
   * setting (ci_autofix_governing_run_id) or CI fixes are already in flight
   * (ci_autofix_inflight_fix_run_ids, which keep their own setting), the ids to tell the owner.
   */
  setRunCiAutofix: (id: string, enabled: boolean | null) =>
    request<SetRunCiAutofixResponse>("PUT", `/runs/${id}/ci-autofix`, { enabled }),

  /**
   * PRD #1202: start an ON-DEMAND MR-review-rework run for THIS run's open MR, right now.
   * Owner-scoped, and it deliberately BYPASSES the automatic loop's cap / debounce /
   * staleness / green-pipeline gates — the owner asked explicitly — while KEEPING the
   * correctness guards. `guidance` is optional extra steering (≤ 8 KiB, server-enforced);
   * omitted sends "".
   *
   * On success the server returns 201 with the freshly-created `mr_rework` run. The
   * failure codes are STATES, not surprises the caller should surface as a page-level
   * error: a 409 is "feature off / run not reworkable / a rework or ci_fix is already
   * running / nothing new with empty guidance", a 404 is a foreign or unknown run, a
   * 400 is a too-long guidance / bad body, a 502 is a forge read failure. Callers gate
   * the affordance on canReworkNow (lib/mrRework.ts) and render any error inline.
   */
  startRunRework: (id: string, guidance?: string) =>
    request<{ run: Run }>("POST", `/runs/${id}/rework`, { guidance: guidance ?? "" }),

  // ── Owner completion decisions (PRD #1227 M1/M4) ───────────────────────────────
  // Three owner/admin decisions on a completion-BLOCKED run (completion_phase ===
  // "blocked"), all POSTing the one endpoint the CLI shares so web + CLI cannot drift.
  // ALL THREE are OWNER-SCOPED: a foreign or unknown run is 404 (a read-only admin_ro
  // uza_ Bearer included — it keeps IsAdmin=true but still 404s, so no admin_ro token can
  // reduce/accept another user's scope), so callers gate the affordance on the owner flag
  // (canSteer) and never render a button that would 404. The two 409 states are RE-READ
  // states, not failures to swallow: ErrCompletionNotBlocked (the run is no longer
  // completion-blocked) and ErrCompletionRevisionConflict (the contract_revision you sent no
  // longer matches — the contract advanced under you, so re-read and re-decide). A 400 is a
  // client-showable validation message. Callers render the 4xx inline at the form.

  /**
   * PRD #1227: CONTINUE a completion-blocked run with optional guidance (#1226's decision,
   * kept beside its M4 siblings). `guidance` is ALWAYS sent ("" is valid and the default) and
   * does NOT revise the contract. Owner-scoped (404); 409 when the run is not
   * completion-blocked; 400 when the guidance exceeds the 8 KiB cap. Returns the updated run.
   */
  continueCompletionDecision: (id: string, guidance?: string) =>
    request<{ run: Run }>("POST", `/runs/${id}/completion/decision`, {
      decision: "continue",
      guidance: guidance ?? "",
    }),

  /**
   * PRD #1227: PARTIAL decision — reduce the contract to the `keep` milestone-id set,
   * deferring the rest out of scope with a required `reason`. `contractRevision` fences the
   * write against a contract that advanced under the owner (send run.completion_revision).
   * The server creates revision N+1, records the removed ids as owner-deferred and invalidates
   * every prior permit; the next PR is visibly partial and never closes the issue. Owner-scoped
   * (404). 409 = the run is not completion-blocked OR the revision no longer matches (re-read
   * and re-decide). 400 = an unknown/duplicate id, an empty keep set (removes no milestone), or
   * an empty/too-long reason. Returns the updated run.
   */
  partialCompletionDecision: (id: string, keep: string[], reason: string, contractRevision: number) =>
    request<{ run: Run }>("POST", `/runs/${id}/completion/decision`, {
      decision: "partial",
      keep,
      reason,
      contract_revision: contractRevision,
    }),

  /**
   * PRD #1227: ACCEPT decision — waive the exact `criteria` criterion-id set with a required
   * `reason`. It marks ONLY the named criteria as owner-accepted, never their siblings; a
   * closing PR names each accepted id/text/reason in a warning block. `contractRevision` fences
   * the write (send run.completion_revision). Owner-scoped (404). 409 = the run is not
   * completion-blocked OR the revision no longer matches (re-read and re-decide). 400 = an
   * unknown criterion id (the server is fail-closed), one already satisfied/out of scope, or an
   * empty/too-long reason. Returns the updated run.
   */
  acceptCompletionDecision: (id: string, criteria: string[], reason: string, contractRevision: number) =>
    request<{ run: Run }>("POST", `/runs/${id}/completion/decision`, {
      decision: "accept",
      criteria,
      reason,
      contract_revision: contractRevision,
    }),

  /**
   * Issue #754: resume an `auto`-lane run parked at `pool_wait` (the owner's
   * Anthropic token pool was empty) right now, without waiting for a token to be
   * opted into the pool. No request body; returns the updated run, which moves to
   * `queued` on success.
   *
   * Owner-scoped (404 when not owned/unknown) and pool_wait-ONLY: the server 409s
   * (`run is not waiting for a pooled token`) when the run is not currently
   * parked at pool_wait — including a run that has already been resumed to
   * `queued`. Callers gate the control on `status === "pool_wait"`; the 409 is the
   * backstop that lets the panel surface "this run is no longer waiting" when the
   * WS/refetch has not yet caught up.
   */
  resumeRunNow: (id: string) =>
    request<{ run: Run }>("POST", `/runs/${id}/resume-now`),

  /**
   * PRD #1190: request a pause of THIS running run. `mode` is "milestone" (park once the
   * milestone in flight completes, or at the next turn boundary on a run without frozen
   * milestones) or "now" (drop the turn in flight and park on the last checkpoint). Posted
   * as a `pause` steering input to /runs/{id}/inputs, owner-scoped.
   *
   * 🔴 A PAUSE REQUEST IS NOT A STATUS CHANGE (D3): the run stays `running` and only
   * `pause_requested_at`/`pause_mode`/`pause_after_count` are set. The actual park to
   * status "paused" lands on the worker's next report (or, for "now", after it aborts the
   * turn and publishes the checkpoint). The server 409s a run that is not `running`
   * (naming the current status) or an unpausable kind (chat/judge/mr_rework/ci_fix and
   * interactive tasks); a 400 rejects an unknown mode. Callers gate the affordance on
   * `status === "running"` + a pausable kind; the 4xx are the backstop.
   */
  pauseRun: (id: string, mode: "milestone" | "now") =>
    request<{ server_side: boolean }>("POST", `/runs/${id}/inputs`, { kind: "pause", body: mode }),

  /**
   * PRD #1190: withdraw a pending pause on THIS run (`pause_cancel`), clearing the three
   * pause columns and leaving the run running with no trace but the audit rows.
   *
   * 🔴 THE SERVER ACCEPTS THIS ONLY WHILE `status === 'running'` (409 "no pause is
   * pending" otherwise). A pending pause that was overtaken by an involuntary park
   * (limit_wait / awaiting_input) keeps its columns but can no longer be cancelled from a
   * parked run, so callers gate the Cancel/Pause-now actions on `status === "running"`.
   */
  cancelPause: (id: string) =>
    request<{ server_side: boolean }>("POST", `/runs/${id}/inputs`, { kind: "pause_cancel", body: "" }),

  /**
   * PRD #1190 (D14): resume THIS paused run, moving `paused → queued` with the worker pin
   * kept and the parked time banked into budget_paused_seconds (the clock stops while
   * paused, the remaining budget is preserved). It hits the SAME widened endpoint as
   * resumeRunNow (POST /runs/{id}/resume-now); the server reads the status and dispatches
   * (pool_wait → promote, paused → resume, anything else → 409 naming the status). This is
   * the paused-verb alias — resumeRunNow keeps its name and pool-hold wording — so the
   * call site reads honestly. Owner-scoped (404 for a foreign/unknown run). Returns the
   * updated run, which moves to `queued` on success.
   */
  resumeRun: (id: string) =>
    request<{ run: Run }>("POST", `/runs/${id}/resume-now`),

  /**
   * Issue #3607: the owner's choice on a Codex policy hold, posted to the same
   * /runs/{id}/resume-now endpoint WITH a body naming the mode and the episode it was
   * chosen for (resumeRun / resumeRunNow stay body-less for every other hold). 200 carries
   * `replay: true` when this exact request was applied before (a lost response). 409 when
   * the hold changed or does not offer the mode, or when the run was already resumed with
   * different guidance; 400 for a bad body. Owner-scoped (404 otherwise).
   */
  resumePolicyHold: (id: string, body: PolicyHoldResumeRequest) =>
    request<PolicyHoldResumeResponse>("POST", `/runs/${id}/resume-now`, body),

  /**
   * PRD #320 M6: bump THIS run to the front of the queue (`expedite: true`) or clear
   * that override (`expedite: false`), returning the updated run with its recomputed
   * `priority` class. Owner-scoped (the server 404s a non-owner) and QUEUED-ONLY (409 on
   * a non-queued run), so callers gate the control on `status === "queued"` + ownership;
   * the 404/409 are the backstop, not the affordance. Clearing the override does NOT
   * cancel or restart the run — it only returns it to its natural rank.
   */
  expediteRun: (id: string, expedite: boolean) =>
    request<{ run: Run }>("PATCH", `/runs/${id}/priority`, { expedite }),

  // ── Run judge review (PRD #46 M4, PRD #119) ────────────────────────────────
  // getRunReview reads the verdict + recommendations for the run page (owner-or-
  // admin scoped server-side) PLUS the active judge run for the target. BOTH keys are
  // always present and either may be null, and they are independent: `review` is null
  // for a visible-but-unjudged run, `pending_judge` is set whenever a judge run for
  // this target is queued/claimed/running — including while a re-judge is in flight
  // over an existing verdict. Callers must read the pair: review:null alone does not
  // mean "nobody is judging this", which is exactly the confusion PRD #119 removes.
  // rerunJudge enqueues a fresh judge for a terminal run (owner-only spend), behind
  // the per-user spend limiter; the new verdict arrives asynchronously once the
  // judge run finishes, so callers re-fetch getRunReview.
  // `skip` (issue #3257) is the third sibling: why the automatic judge was skipped, set only
  // when review and pending_judge are both null. The current api always sends it (null when
  // none); it is typed optional because api and web roll as separate Deployments, so a web pod
  // can meet an api that predates the key. Readers normalize with `skip ?? null`, exactly as
  // JudgePanel already does for pending_judge.
  getRunReview: (id: string) =>
    request<{ review: RunReview | null; pending_judge: PendingJudge | null; skip?: JudgeSkip | null }>(
      "GET",
      `/runs/${id}/review`,
    ),
  rerunJudge: (id: string) =>
    request<{ run: Run }>("POST", `/runs/${id}/rejudge`),

  // ── File a forge issue from a recommendation (PRD #68) ──────────────────────
  // getIssueDraft reads the server-templated draft (owner-or-admin, no write, no token
  // spend). fileIssue is the forge write (cookie+CSRF, per-user forge limiter): 201
  // {issue, warning?} — warning is set when the issue was created but its local link/
  // cache could not be settled (created-with-warning), a success, never a retry signal.
  getIssueDraft: (runId: string, recId: string) =>
    request<{ draft: IssueDraft }>(
      "GET",
      `/runs/${runId}/review/recommendations/${recId}/issue-draft`,
    ),
  fileIssue: (
    runId: string,
    recId: string,
    body: { repo_id: string; title: string; description: string },
  ) =>
    request<{ issue: CreatedIssue; warning?: string }>(
      "POST",
      `/runs/${runId}/review/recommendations/${recId}/issue`,
      body,
    ),

  // ── Triage a recommendation (PRD #94) ───────────────────────────────────────
  // setDisposition upserts the coordinate row (RequireUser, owner-only, no token
  // spend, no forge write): reason is REQUIRED iff dismissed and MUST be omitted for
  // done (the server 400s otherwise), so it is dropped from the body on done.
  // Idempotent — re-clicking is last-writer-wins. Returns 204 (no body).
  setDisposition: (
    runId: string,
    recId: string,
    status: "done" | "dismissed",
    reason?: "wont_do" | "not_an_issue",
  ) =>
    request<null>(
      "PUT",
      `/runs/${runId}/review/recommendations/${recId}/disposition`,
      status === "dismissed" ? { status, reason } : { status },
    ),
  // deleteDisposition is Undo: it clears the coordinate row (204). A 404 means there
  // was nothing to undo (already cleared, or a concurrent undo) — that is a SUCCESS,
  // not a loud error, so it is swallowed to null; any other status propagates.
  deleteDisposition: async (runId: string, recId: string): Promise<null> => {
    try {
      return await request<null>(
        "DELETE",
        `/runs/${runId}/review/recommendations/${recId}/disposition`,
      );
    } catch (e) {
      if (e instanceof ApiError && e.status === 404) return null;
      throw e;
    }
  },
  // getJudgeStats is the global "across all your runs" backlog tally (RequireUser,
  // owner-scoped, all-time). It DELIBERATELY ignores any list filter — it is a global
  // backlog, not the filtered view — and is bucketed by the same Go ladder as `triage`.
  // Feeds the Judge nav badge (via .todo) and the /runs list strip's successor.
  getJudgeStats: () => request<TriageCounts>("GET", "/me/judge/stats"),

  // getJudgeCategoryStats is the canonical per-category GROUP count matrix (RequireUser,
  // owner-scoped, all-time, uncapped) the Judge filter chips render (PRD #270). It is a
  // SEPARATE endpoint from getJudgeStats deliberately: the nav badge reads only
  // TriageCounts.todo from /me/judge/stats, so a per-category payload has no path to it.
  // The matrix is bucket-keyed and triage-variant, so the page refetches it on every
  // disposition/undo/file mutation and on a run-anchor change (NOT once on mount) — but not
  // on a bucket-tab or category toggle, since all buckets arrive in one payload. `run` is
  // the notification deep-link anchor (mirrors getJudgeBacklog): it scopes the matrix to
  // groups recurring in that run while keeping their other-run occurrences.
  getJudgeCategoryStats: (run?: string) =>
    request<JudgeCategoryStats>(
      "GET",
      `/me/judge/category-stats${run ? `?run=${encodeURIComponent(run)}` : ""}`,
    ),

  // ── Judge menu — cross-run backlog + bulk disposition (PRD #98) ─────────────
  // getJudgeBacklog reads the deduped, grouped backlog (RequireUser, owner-scoped, no
  // token spend). bucket filters the group ROLLUP (default todo server-side); run is
  // the notification deep-link anchor (/judge?run={id}) — it keeps groups recurring in
  // that run while preserving their other-run occurrences. `triage` in the response is
  // the canonical count; render it, never re-derive from `groups`.
  getJudgeBacklog: (bucket?: JudgeBacklogBucket, run?: string, categories?: string[]) => {
    const qs = new URLSearchParams();
    if (bucket) qs.set("bucket", bucket);
    if (run) qs.set("run", run);
    // ?category= is a comma-joined list, enforced server-side before the row cap (PRD #235,
    // same shape as ?bucket=/?run=). Empty/absent → no param → all labels. The server does
    // NOT echo it back on the DTO (Decision 9); the page owns its own ?category= URL state.
    if (categories && categories.length) qs.set("category", categories.join(","));
    const suffix = qs.toString();
    return request<JudgeBacklog>(
      "GET",
      `/me/judge/recommendations${suffix ? `?${suffix}` : ""}`,
    );
  },
  // bulkSetJudgeDisposition fans one verdict out to every member coordinate of the
  // given groups (RequireUser, owner-only, idempotent, no token spend, no forge write).
  // reason is REQUIRED iff dismissed and MUST be omitted for done (mirrors the per-rec
  // route). scope defaults to "open" (settle only todo members; leave settled ones).
  // Returns updated count + the acted-on groups re-read at bucket=all + the recomputed
  // triage — enough to update rows AND the badge from one round-trip.
  bulkSetJudgeDisposition: (
    items: JudgeDispositionCoord[],
    status: "done" | "dismissed",
    reason?: "wont_do" | "not_an_issue",
    scope: JudgeDispositionScope = "open",
  ) =>
    request<JudgeDispositionResult>(
      "PUT",
      "/me/judge/recommendations/disposition",
      {
        items,
        status,
        scope,
        ...(status === "dismissed" ? { reason } : {}),
      },
    ),

  // ── Judge menu — admin "All users" aggregate (PRD #1184) ────────────────────
  // The admin-only cross-user surface, mirroring the owner judge functions above but hitting
  // the separate /admin/judge/* routes so the owner path stays byte-identical. The READS
  // (backlog/stats/category-stats/issue-draft) are CLI-reachable with a uza_ token
  // (RequireAdminRO); the WRITES (disposition set/undo, file issue) are cookie-only
  // (RequireAdmin), so a uza_ Bearer 401s before them. A non-admin gets 403 on all of them.
  //
  // getAdminJudgeBacklog has NO ?run= anchor (an anchor names a run — attribution the aggregate
  // hides) and NO run echo on the response. Its groups carry user_count and attribution-hidden
  // occurrences; `triage` is the canonical all-users tally — render it, never re-derive.
  getAdminJudgeBacklog: (bucket?: JudgeBacklogBucket, categories?: string[]) => {
    const qs = new URLSearchParams();
    if (bucket) qs.set("bucket", bucket);
    if (categories && categories.length) qs.set("category", categories.join(","));
    const suffix = qs.toString();
    return request<JudgeAdminBacklog>(
      "GET",
      `/admin/judge/recommendations${suffix ? `?${suffix}` : ""}`,
    );
  },
  // getAdminJudgeCategoryStats is the cross-user filter-chip GROUP-count matrix (the admin twin
  // of getJudgeCategoryStats). No ?run= anchor on the admin path, so it takes no argument.
  getAdminJudgeCategoryStats: () =>
    request<JudgeCategoryStats>("GET", "/admin/judge/category-stats"),
  // adminSetJudgeDisposition is the cross-user Mark done: it marks every user's OPEN member of
  // each (category, target) coordinate done with `set_via='admin'` provenance, never overwriting
  // a human verdict (ON CONFLICT DO NOTHING server-side). Status is fixed "done" — there is no
  // cross-user Dismiss (dismissing another user's recommendation is their judgment). Returns the
  // attribution-hidden result (no `settled` list — the undo is by coordinate, not run address).
  adminSetJudgeDisposition: (items: JudgeDispositionCoord[]) =>
    request<JudgeAdminDispositionResult>(
      "PUT",
      "/admin/judge/recommendations/disposition",
      { items, status: "done" },
    ),
  // adminUndoJudgeDisposition is the admin Undo: it removes ONLY the set_via='admin' rows on
  // each coordinate across every user, leaving any human done/dismissed verdict intact. Same
  // coordinate body as the set; Status is ignored server-side (the undo is coordinate-only).
  adminUndoJudgeDisposition: (items: JudgeDispositionCoord[]) =>
    request<JudgeAdminDispositionResult>(
      "DELETE",
      "/admin/judge/recommendations/disposition",
      { items },
    ),
  // getAdminJudgeIssueDraft reads the #68 draft for a coordinate's NEWEST OPEN occurrence across
  // users (a READ, CLI-reachable). The draft card is the ONE surface that KEEPS attribution
  // (Decision 8): filing publishes a user's worker text, so its `provenance` names whose text it
  // is. Keyed by (category, target), not a run/rec id — the occurrence is resolved server-side.
  getAdminJudgeIssueDraft: (category: string, target: string) => {
    const qs = new URLSearchParams({ category, target });
    return request<{ draft: IssueDraft }>(
      "GET",
      `/admin/judge/recommendations/issue-draft?${qs.toString()}`,
    );
  },
  // adminFileJudgeIssue files a forge issue from a coordinate's newest open occurrence (a cookie-
  // only forge WRITE, per-user forge limiter). The occurrence is resolved AGAIN at file time, so
  // a fresher review moves the link. The issue is filed into the ADMIN's own repo (repo_id).
  // Response is the owner file shape: {issue:{iid,web_url,title}, warning?}.
  adminFileJudgeIssue: (body: {
    category: string;
    target: string;
    repoId: string;
    title: string;
    description: string;
  }) =>
    request<{ issue: CreatedIssue; warning?: string }>(
      "POST",
      "/admin/judge/recommendations/issue",
      {
        category: body.category,
        target: body.target,
        repo_id: body.repoId,
        title: body.title,
        description: body.description,
      },
    ),

  // ── Incidental Findings backlog (PRD #333 M7) ───────────────────────────────
  // listFindings reads the coordinate-deduped, per-repo Findings backlog (RequireUser,
  // owner-scoped, no forge write, no token spend), mirroring getJudgeBacklog's shape.
  // bucket filters by disposition status (default to_file server-side); repo/run narrow by
  // coordinate repo and by a run semi-join (the notification deep-link anchor). `open_count`
  // in the response meta feeds the nav badge — render it, never re-derive from `findings`.
  listFindings: (bucket?: IncidentalFindingBucket, repo?: string, run?: string, passive = false) => {
    const qs = new URLSearchParams();
    if (bucket) qs.set("bucket", bucket);
    if (repo) qs.set("repo", repo);
    if (run) qs.set("run", run);
    const suffix = qs.toString();
    return request<IncidentalFindingBacklog>("GET", `/findings${suffix ? `?${suffix}` : ""}`, undefined,
      passive ? { "X-Uzi-Passive": "1" } : undefined);
  },
  // findingIssueDraft reads the deterministic, human-editable filing draft for one finding
  // (D4). Every field is already sanitised server-side; the Edit-and-file panel seeds from it.
  findingIssueDraft: (id: string) =>
    request<IncidentalFindingIssueDraft>("GET", `/findings/${id}/issue-draft`),
  // fileFinding is the human-gated forge write (M5, D4/D5): claim-first, marker-labelled,
  // on the caller's own connection. The body is OPTIONAL — omitted, the server files the
  // stored (already-sanitised) title/description; supplied, its title/description/labels are
  // user EDITS re-run through the write-boundary sanitisers. A stale card acting on an
  // already-filed coordinate gets a 409 (the guarded claim), which the caller renders as a
  // friendly "already filed" state — the backlog is the source of truth.
  fileFinding: (id: string, body?: FileFindingRequest) =>
    request<IncidentalFindingFileResult>("POST", `/findings/${id}/issue`, body ?? {}),
  // findingGroupIssueDraft reads the deterministic, human-editable draft for filing several
  // findings as ONE issue (issue #1724). Keyed on DISPOSITION ids, sent as one comma-separated
  // `ids` param (1-50, one repo). 400 mixed repositories / invalid ids, 404 unknown id, 409
  // "finding not fileable" (a member is not open, has no evidence, or is already grouped).
  findingGroupIssueDraft: (ids: string[]) =>
    request<FindingGroupDraft>("GET", `/findings/issue-draft?ids=${encodeURIComponent(ids.join(","))}`),
  // fileFindingGroup is the human-gated grouped forge write (issue #1724). `ids` are disposition
  // ids; title/description/labels are optional user EDITS re-sanitised server-side. 201 returns the
  // created issue; 202 returns the same shape WITHOUT `issue` (uncertain or stopped: `warning` says
  // to inspect the forge), which request() decodes like any 2xx. 409 = a member was already filed
  // or is being filed; 502 = the forge rejected the create.
  fileFindingGroup: (body: FindingGroupFileRequest) =>
    request<FindingGroupFileResult>("POST", "/findings/issue", body),
  // dismissFinding triages one coordinate to `dismissed` with a required reason from the
  // closed enum (M5). A LOCAL write — no forge call, no token spend. Keys on the evidence
  // id (finding_id), like fileFinding.
  dismissFinding: (id: string, reason: "wont_do" | "not_an_issue") =>
    request<{ status: string; reason: string }>("POST", `/findings/${id}/dismiss`, { reason }),
  // getFindingsStats is the Findings per-status tally (PRD #1183 M3): the finding twin of
  // getJudgeStats, reusing TriageCounts (`{total, todo, filed, done, dismissed, false_positives}`).
  // Repo-scoped like the nav badge and IGNORES ?run= server-side, so the badge, the counted tabs
  // and the summary strip are one number per repo scope. Render it directly, never re-derive from
  // the rows on screen (the same canonical-count rule the Judge page follows).
  getFindingsStats: (repo?: string) =>
    request<TriageCounts>("GET", `/findings/stats${repo ? `?repo=${encodeURIComponent(repo)}` : ""}`),
  // dismissFindings is the BULK dismiss (PRD #1183 M3): it fans one reason across up to 100
  // owned OPEN coordinates in one statement, SKIPPING non-open/foreign ids silently (so `updated`
  // can be < ids.length). It keys on `disposition_id`, NOT the evidence id — a dismissed/done
  // coordinate always has a disposition_id even when its evidence is gone, which is why undo
  // (undoFinding) keys on it too (the row-level single dismiss routes here as well, so undo stays
  // symmetric). A LOCAL
  // write — no forge call, no token spend. Returns {updated, findings} with the re-read rows.
  dismissFindings: (ids: string[], reason: "wont_do" | "not_an_issue") =>
    request<{ updated: number; findings: IncidentalFinding[] }>("POST", "/findings/dismiss", { ids, reason }),
  // markFindingDone is the human "Mark done" on ONE coordinate (issue #1723), keyed on the EVIDENCE
  // id (finding_id) like fileFinding, for the run-stream card that knows only its evidence id. The
  // judge's disposition semantics: reachable from open, filed, dismissed and done; a human done
  // carries no set_via (a sync done reads set_via "issue_close"). 404 unknown/foreign, 409 while
  // the coordinate is being filed. Returns the disposition_id the card's Undo keys on. A LOCAL write.
  markFindingDone: (findingId: string) =>
    request<{ status: string; disposition_id: string }>("POST", `/findings/${findingId}/done`),
  // markFindingsDone is the BULK Mark done (issue #1723), keyed on `disposition_id` like
  // dismissFindings (up to 100 ids). Owner-scoped; a mid-filing, foreign or unknown id is SKIPPED
  // silently, so `findings` holds ONLY the rows actually applied (`updated` can be < ids.length).
  // The Findings page routes both the single-row and the multi-select Mark done here. A LOCAL write.
  markFindingsDone: (ids: string[]) =>
    request<{ updated: number; findings: IncidentalFinding[] }>("POST", "/findings/done", { ids }),
  // undoFinding reverts a human verdict (done or dismissed) on one coordinate, keyed on the
  // `disposition_id` (issue #1723). A done returns to `filed` when an issue link remains, else to
  // `open`; a dismissal returns to `open`; an undone done never restores an earlier dismissal.
  // Returns the updated coordinate so the caller patches the row in place; a 404 means there was
  // no done or dismissed verdict to undo. A LOCAL write.
  undoFinding: (dispositionId: string) =>
    request<IncidentalFinding>("DELETE", `/findings/${dispositionId}/disposition`),

  // ── Chat (PRD #39) — reconciled to M1's landed wire (Phase 3) ───────────────
  // The live view (messages, WS, replay) reuses getRun/getRunMessages/
  // createRunSocket with the chat's id — only these conversation verbs are new.
  // create/continue return a full runDTO under `run`; the list returns the Chat
  // view shape per item plus the max_turns envelope constant.
  listChats: () => request<ChatListResponse>("GET", "/chats"),
  createChat: (message: string) =>
    request<{ run: Run }>("POST", "/chats", { message }),
  // 202 {server_side}; the reply arrives over the run stream (mirrors submitRunInput).
  sendChatMessage: (id: string, message: string) =>
    request<{ server_side: boolean }>("POST", `/chats/${id}/messages`, {
      message,
    }),
  endChat: (id: string) =>
    request<{ server_side: boolean }>("POST", `/chats/${id}/end`),
  // Continue creates a NEW chat run carrying resume_of_run_id (Decision 11).
  continueChat: (id: string) =>
    request<{ run: Run }>("POST", `/chats/${id}/continue`),
  // The ONLY forge-write path from chat: session + CSRF, forge-first (Decision 8).
  // 200 {issue}: the real created issue (the card renders its link).
  confirmProposal: (chatId: string, proposalId: string) =>
    request<{ issue: CreatedIssue }>(
      "POST",
      `/chats/${chatId}/proposals/${proposalId}/confirm`,
    ),
  // 204 No Content: the card updates its state locally.
  dismissProposal: (chatId: string, proposalId: string) =>
    request<null>("POST", `/chats/${chatId}/proposals/${proposalId}/dismiss`),
  // Start a run from a chat's start-run card (PRD #191 M5). 201 {run}: gated exactly
  // as the board start button (StartRunForUser), so an issue with no PRD is refused
  // with the same message. Keyed by the human repo_path the card shows.
  startRunFromChat: (repoPath: string, issueIid: number) =>
    request<{ run: Run }>("POST", "/chats/run-requests", {
      repo_path: repoPath,
      issue_iid: issueIid,
    }),
  // Cancel a run from a chat's cancel card (PRD #322). 202: SubmitInput(cancel),
  // owner-scoped and terminality-guarded server-side. run_id is untrusted.
  cancelRunFromChat: (runId: string) =>
    request<{ server_side: boolean }>("POST", "/chats/cancel-requests", { run_id: runId }),
  // Steer a run from a chat's steer card (PRD #322). 202: SubmitInput(follow_up),
  // owner-scoped + terminality-guarded server-side; a chat-run target is refused 409.
  steerRunFromChat: (runId: string, message: string) =>
    request<{ server_side: boolean }>("POST", "/chats/steer-requests", { run_id: runId, message }),

  adminListWorkers: () =>
    request<{ workers: AdminWorker[] }>("GET", "/admin/workers"),
  // Worker hibernation (PRD #4205): cookie admin writes. 200 {worker_id, state, op_id}. A
  // refused request is a 409 {error, reason_code}; hibernationErrorMessage maps the code to
  // human text. The reason is optional and server-sanitized.
  adminHibernateWorker: (id: string, reason?: string) =>
    request<HibernationResult>("POST", `/admin/workers/${encodeURIComponent(id)}/hibernate`, reason ? { reason } : {}),
  adminWakeWorker: (id: string, reason?: string) =>
    request<HibernationResult>("POST", `/admin/workers/${encodeURIComponent(id)}/wake`, reason ? { reason } : {}),
  adminListRuns,
  // Admin cross-user blocked-repos list (PRD #66 M9, D8). Returns the envelope with
  // checks_unknown so the page can say "unknown" rather than "none blocked" (R1).
  adminListBlockedRepos: () =>
    request<AdminBlockedRepos>("GET", "/admin/blocked-repos"),
  // Admin repo activity for the Overview Repos chip (issue #4334): every enabled repo plus
  // every disabled repo with a listed non-terminal run, each with its last run time.
  adminRepoActivity: () => request<AdminRepoActivity>("GET", "/admin/repo-activity"),
  // Egress profiles, "site lists" (PRD #1906 M1/M1w). Reads sit in the admin read group;
  // create/replace/delete are cookie-only admin writes (request() echoes the CSRF cookie).
  // A refused write is a 422 whose body carries `problems` (see egressProfileProblems).
  // The name is immutable: PUT/DELETE address it in the path and PUT's body omits it.
  adminListEgressProfiles: () =>
    request<{ egress_profiles: EgressProfile[] }>("GET", "/admin/egress-profiles"),
  adminCreateEgressProfile: (input: EgressProfileWriteInput & { name: string }) =>
    request<{ egress_profile: EgressProfile }>("POST", "/admin/egress-profiles", input),
  adminUpdateEgressProfile: (name: string, input: EgressProfileWriteInput) =>
    request<{ egress_profile: EgressProfile }>(
      "PUT",
      `/admin/egress-profiles/${encodeURIComponent(name)}`,
      input,
    ),
  adminDeleteEgressProfile: (name: string) =>
    request<null>("DELETE", `/admin/egress-profiles/${encodeURIComponent(name)}`),
  // Admin-shared provider definitions (PRD #4324). Reads sit in the admin read group; every
  // write is a cookie-only admin route. Create is keyless (each user attaches their own key)
  // and sends the engine with its matching protocol;
  // PATCH changes the name and/or model map only (base_url/auth_style are a 400); DELETE is a
  // 409 provider_in_use_as_source while any user has the definition selected.
  adminListSharedProviders: () =>
    request<AdminSharedProviderList>("GET", "/admin/providers"),
  adminCreateSharedProvider: (input: AdminSharedProviderCreateInput) =>
    request<{ provider: AdminSharedProvider }>("POST", "/admin/providers", {
      ...input,
      protocol: input.engine === "codex" ? "openai_responses" : "anthropic_messages",
    }),
  // Organization key of an operator_key definition (PRD #4540): cookie-only admin writes. Each
  // answers {provider} (the key itself is never returned); a per_user_key definition is a 409
  // provider_not_operator_key on those, but a 404 on Test (it only looks up operator definitions).
  // Test answers {probe} and is rate limited (429, Retry-After). Save and Test also carry
  // key_shape_warning when up-to-date workers would refuse cross-checks with the key (PRD #4322 D38).
  adminPutOperatorKey: (id: string, key: string) =>
    request<{ provider: AdminSharedProvider } & Pick<ProviderTestResult, "key_shape_warning">>("PUT", `/admin/providers/${encodeURIComponent(id)}/key`, { key }),
  adminSetOperatorKeyEnabled: (id: string, enabled: boolean) =>
    request<{ provider: AdminSharedProvider }>("PATCH", `/admin/providers/${encodeURIComponent(id)}/key/enabled`, { enabled }),
  adminDeleteOperatorKey: (id: string) =>
    request<{ provider: AdminSharedProvider }>("DELETE", `/admin/providers/${encodeURIComponent(id)}/key`),
  // Issue #5112: an organization key's effort check runs only with an explicit level. Without one
  // the request carries no body and effort_check comes back not_run, reason level_required.
  adminTestOperatorKey: (id: string, effort?: string) =>
    request<ProviderTestResult>("POST", `/admin/providers/${encodeURIComponent(id)}/test`, effort ? { effort } : undefined),
  // Recipient grants of an operator_key definition (PRD #4540 M2). The page read sits in the admin
  // read group; the writes are cookie-only admin routes. PUT/DELETE of a grant and the all-users PUT
  // are idempotent 204s; PUT of an unknown user is a 404 user_not_found, a new grant at the cap a
  // 409 provider_grant_cap_reached; a per_user_key definition is a 409 provider_not_operator_key.
  adminListProviderGrants: (id: string, opts: { cursor?: string; limit?: number } = {}) => {
    const q = new URLSearchParams();
    if (opts.cursor) q.set("cursor", opts.cursor);
    if (opts.limit !== undefined) q.set("limit", String(opts.limit));
    const qs = q.toString();
    return request<AdminProviderGrants>("GET", `/admin/providers/${encodeURIComponent(id)}/grants${qs ? `?${qs}` : ""}`);
  },
  adminPutProviderGrant: (id: string, userId: string) =>
    request<null>("PUT", `/admin/providers/${encodeURIComponent(id)}/grants/${encodeURIComponent(userId)}`),
  adminDeleteProviderGrant: (id: string, userId: string) =>
    request<null>("DELETE", `/admin/providers/${encodeURIComponent(id)}/grants/${encodeURIComponent(userId)}`),
  adminSetProviderAllUsers: (id: string, enabled: boolean) =>
    request<null>("PUT", `/admin/providers/${encodeURIComponent(id)}/all-users`, { enabled }),
  adminRevokeProviderRecipients: (id: string) =>
    request<AdminRevokeRecipients>("POST", `/admin/providers/${encodeURIComponent(id)}/revoke-recipients`),
  adminPatchSharedProvider: (id: string, body: { name?: string; model_map?: ProviderModelMap }) =>
    request<{ provider: AdminSharedProvider }>("PATCH", `/admin/providers/${encodeURIComponent(id)}`, body),
  adminRetireSharedProvider: (id: string) =>
    request<{ provider: AdminSharedProvider }>("POST", `/admin/providers/${encodeURIComponent(id)}/retire`),
  adminDeleteSharedProvider: (id: string) =>
    request<{ deleted: boolean; deleted_key_count: number }>("DELETE", `/admin/providers/${encodeURIComponent(id)}`),

  // Runs-in-progress count for the Runs nav badge (PRD #239). Owner-scoped, one
  // indexed count(*): the caller's non-terminal runs, kind NOT IN ('chat','judge')
  // — the same scope predicate the /runs page's ListRunsForUser uses (Decision 4).
  runsInProgressCount: () =>
    request<{ count: number }>("GET", "/me/runs/in-progress-count"),

  // Evals-in-progress count for the Evals nav badge: the caller's running + grading evals.
  // The passive header keeps this poll from re-minting/sliding cookies or changing the
  // browser slot (precedent: /admin/slack/status), and notifyUnauthorized=false keeps a late
  // 401 from signing out a newer owner; the other nav polls still catch a real expiry.
  evalsInProgressCount: () =>
    request<{ count: number }>("GET", "/me/evals/in-progress-count", undefined, { "X-Uzi-Passive": "1" }, false),

  // ── CLI tokens (PRD #64) — cookie-only CRUD ────────────────────────────────
  // A CLI token can never reach these endpoints (deliberate: a stolen token would
  // mint replacements, making revocation whack-a-mole) — they are the webui's own.
  // The mint returns the plaintext once; the list never carries a value.
  listCliTokens: () => request<{ tokens: CliToken[] }>("GET", "/me/cli-tokens"),
  createCliToken: (name: string, scope: CliTokenScope) =>
    request<CliTokenMint>("POST", "/me/cli-tokens", { name, scope }),
  revokeCliToken: (id: string) =>
    request<null>("DELETE", `/me/cli-tokens/${id}`),
  // The panic button for a lost laptop: one query revokes every un-revoked token
  // of the caller. Idempotent (a second call is a no-op 204).
  revokeAllCliTokens: () => request<null>("POST", "/me/cli-tokens/revoke-all"),

  // ── Product tokens (PRD #1907) — cookie-only, owner-scoped ─────────────────
  // uzp_ tokens a user mints for an admin-registered product; they reach /api/v1
  // only. The list carries no value (revoked and expired rows included) and is
  // capped at 200 rows, active first, then newest; `truncated` is true when the
  // server cut it. The mint returns the plaintext once. revokeAllCliTokens above
  // also revokes every product token of the caller (D8), in one transaction.
  listProductTokens: () =>
    request<{ tokens: ProductToken[]; truncated: boolean }>("GET", "/me/product-tokens"),
  listMintableProducts: () =>
    request<{ products: MintableProduct[] }>("GET", "/me/product-tokens/products"),
  createProductToken: (input: {
    product_id: string;
    name: string;
    scopes: ProductTokenScope[];
    expiry: ProductTokenExpiry;
  }) => request<ProductTokenMint>("POST", "/me/product-tokens", input),
  revokeProductToken: (id: string) => request<null>("DELETE", `/me/product-tokens/${id}`),

  // ── Product registry (PRD #1907 M4) — admin, cookie-only writes ────────────
  // Delete is soft (D9): the row stays listed with deleted_at set, disabled, and
  // its tokens' rows stay for the audit trail. Create and update answer
  // {product}, delete the bare {product, stopped_token_count}.
  adminListProducts: () => request<{ products: Product[] }>("GET", "/admin/products"),
  // PRD #1908: allowed_job_types is the product's job-type allow-list. On create an omitted
  // list is the empty (fail-closed) allow-list; on PATCH an omitted field keeps the stored
  // list and [] clears it.
  adminCreateProduct: (name: string, description: string, allowedJobTypes: string[]) =>
    request<{ product: Product }>("POST", "/admin/products", {
      name,
      description,
      allowed_job_types: allowedJobTypes,
    }),
  adminUpdateProduct: (id: string, patch: ProductPatch) =>
    request<{ product: Product }>("PATCH", `/admin/products/${id}`, patch),
  // PRD #1909 M6: a product's skill set. GET is the admin view (the clone token only as
  // set/not set); sync STAGES the repo's skills for review; apply approves the staged set
  // named by its commit sha (a 409 if the staged set moved since the admin reviewed it).
  adminGetProductSkills: (id: string) =>
    request<ProductSkills>("GET", `/admin/products/${id}/skills`),
  adminSyncProductSkills: (id: string) =>
    request<ProductSkills>("POST", `/admin/products/${id}/skills/sync`),
  adminApplyProductSkills: (id: string, expectedSha: string) =>
    request<ProductSkills>("POST", `/admin/products/${id}/skills/apply`, {
      expected_sha: expectedSha,
    }),
  // PRD #1976 M2: the site lists a product's tokens may name on job create. PUT allows one
  // (the response is the whole list); DELETE removes it (204) and only affects jobs created
  // afterwards. A deleted product lists but answers 409 to a write.
  adminListProductEgressProfiles: (id: string) =>
    request<{ egress_profiles: ProductEgressProfile[] }>("GET", `/admin/products/${id}/egress-profiles`),
  adminAllowProductEgressProfile: (id: string, name: string) =>
    request<{ egress_profiles: ProductEgressProfile[] }>(
      "PUT",
      `/admin/products/${id}/egress-profiles/${encodeURIComponent(name)}`,
    ),
  adminDisallowProductEgressProfile: (id: string, name: string) =>
    request<null>("DELETE", `/admin/products/${id}/egress-profiles/${encodeURIComponent(name)}`),
  // PRD #1910 M1: make a product an OAuth client. PUT replaces the redirect URIs and scopes
  // together (both empty clears the registration; non-empty URIs need non-empty scopes) and
  // answers {product}; the POST rotates the client secret and returns the plaintext ONCE.
  adminSetProductOAuth: (id: string, redirectUris: string[], scopes: ProductTokenScope[]) =>
    request<{ product: Product }>("PUT", `/admin/products/${id}/oauth`, {
      redirect_uris: redirectUris,
      scopes,
    }),
  adminRotateProductClientSecret: (id: string) =>
    request<RotateProductClientSecretResponse>("POST", `/admin/products/${id}/oauth/secret`),
  adminDeleteProduct: (id: string) =>
    request<AdminDeleteProductResponse>("DELETE", `/admin/products/${id}`),
  // Capped at 1000 rows, active first, then newest; `truncated` says the cut happened. The
  // optional owner/product filters narrow the set server-side (AND) BEFORE the cap, so a token
  // beyond the unfiltered cap is reachable by filtering.
  adminListProductTokens: (filter?: { ownerId?: string; productId?: string }) => {
    const qs = new URLSearchParams();
    if (filter?.ownerId) qs.set("owner_id", filter.ownerId);
    if (filter?.productId) qs.set("product_id", filter.productId);
    const q = qs.toString();
    return request<{ tokens: AdminProductToken[]; truncated: boolean }>(
      "GET",
      `/admin/product-tokens${q ? `?${q}` : ""}`,
    );
  },
  adminRevokeProductToken: (id: string) =>
    request<null>("POST", `/admin/product-tokens/${id}/revoke`),
  // A product's live OAuth connections (PRD #1910 M5), whatever the state of their access tokens;
  // capped at 1000 rows, `truncated` says the cut happened. The revoke is a cookie-only admin write.
  adminListProductConnections: (productId: string) =>
    request<{ connections: AdminOAuthConnection[]; truncated: boolean }>(
      "GET",
      `/admin/products/${encodeURIComponent(productId)}/connections`,
    ),
  adminRevokeOAuthConnection: (id: string) =>
    request<null>("POST", `/admin/oauth-connections/${encodeURIComponent(id)}/revoke`),

  // ── CLI browser-login consent flow (PRD #64) ───────────────────────────────
  // The `/cli-auth` page's three calls. getCliAuthRequest is a cookie-only read
  // (the human's login happens on the way to it); approve/deny are CSRF writes.
  getCliAuthRequest: (id: string) =>
    request<CliAuthRequestMeta>("GET", `/auth/cli/request/${id}`),
  approveCliAuth: (requestId: string, userCode: string, scope: CliTokenScope) =>
    request<{ status: string }>("POST", "/auth/cli/approve", {
      request_id: requestId,
      user_code: userCode,
      scope,
    }),
  denyCliAuth: (requestId: string) =>
    request<{ status: string }>("POST", "/auth/cli/deny", {
      request_id: requestId,
    }),

  // ── Admin-issued account reset link (PRD #3989) ────────────────────────────
  // Issue is a cookie-only admin CSRF write (201, the plaintext token once). Preview and
  // redeem are unauthenticated and carry the token ONLY in the POST body, never in the
  // path or a query, so it stays out of access logs and Referer (D9). Redeem is a 204.
  createResetLink: (id: string) =>
    request<AccountResetLink>("POST", `/admin/users/${encodeURIComponent(id)}/reset-link`),
  previewReset: (token: string) =>
    request<ResetLinkPreview>("POST", "/auth/reset/preview", { token } satisfies ResetLinkPreviewRequest),
  redeemReset: (token: string, password?: string) =>
    request<null>(
      "POST",
      "/auth/reset/redeem",
      (password === undefined ? { token } : { token, password }) satisfies ResetLinkRedeemRequest,
    ),

  // ── OAuth consent flow (PRD #1910 M2) ──────────────────────────────────────
  // The `/connect` page's three calls, all cookie-session reads/writes (the POSTs carry CSRF)
  // that the server also gates on the browser-binding cookie. approve and deny answer the
  // server-built redirect_url the page navigates to.
  getOAuthRequest: (id: string) =>
    request<OAuthAuthorizeRequest>("GET", `/oauth/requests/${encodeURIComponent(id)}`),
  approveOAuthRequest: (id: string) =>
    request<OAuthRedirect>("POST", `/oauth/requests/${encodeURIComponent(id)}/approve`),
  denyOAuthRequest: (id: string) =>
    request<OAuthRedirect>("POST", `/oauth/requests/${encodeURIComponent(id)}/deny`),

  // ── OAuth connections (PRD #1910 M3) — cookie-only, owner-scoped ───────────
  // The caller's LIVE grants to connected products, whatever the state of their access tokens
  // (a grant whose tokens all expired is still a connection). Revoke all (revokeAllCliTokens
  // above) revokes them too. revokeOAuthConnection (M5) is the owner's disconnect of one: the
  // grant and every token under it, a CSRF write, 204.
  listOAuthConnections: () =>
    request<{ connections: OAuthConnection[] }>("GET", "/me/oauth-connections"),
  revokeOAuthConnection: (id: string) =>
    request<null>("POST", `/me/oauth-connections/${encodeURIComponent(id)}/revoke`),

  // ── Agent memory (PRD #90 M6) — cookie-only, owner-scoped ──────────────────
  // list is newest-first across all the caller's repos (the component groups by
  // repo_name); delete is a single owner-scoped purge. The server derives the
  // owner from the session, so neither call carries a user_id.
  listMemory: () => request<{ memories: Memory[] }>("GET", "/me/memory"),
  deleteMemory: (id: string) => request<null>("DELETE", `/me/memory/${id}`),

  // ── Scheduled runs (PRD #241) — owner-scoped ───────────────────────────────
  // The list is a BARE JSON array (not an envelope); create/get/patch return a
  // bare ScheduleDTO. The scheduler fires each schedule through the same shared
  // seam autopilot uses, so a schedule can do nothing a manual start cannot.
  listSchedules: () => request<Schedule[]>("GET", "/me/schedules"),
  createSchedule: (repoId: string, input: ScheduleInput) =>
    request<Schedule>("POST", `/repos/${repoId}/schedules`, input),
  getSchedule: (id: string) => request<Schedule>("GET", `/schedules/${id}`),
  // PRD #2865: one page of a ci_watch schedule's per-workflow episode state. The detail
  // GET above carries the first page in `ci_episodes`; pass its opaque next_cursor here
  // to read the next one. A null next_cursor in the response means the list is exhausted.
  listScheduleCIEpisodes: (id: string, cursor: string) =>
    request<CIEpisodePage>("GET", `/schedules/${id}/ci-episodes?cursor=${encodeURIComponent(cursor)}`),
  // PATCH merges (field present = apply, absent = keep). The per-row enable toggle
  // sends just { enabled }, which the server flips without re-validating the config.
  updateSchedule: (id: string, input: ScheduleInput) =>
    request<Schedule>("PATCH", `/schedules/${id}`, input),
  deleteSchedule: (id: string) => request<null>("DELETE", `/schedules/${id}`),
  // Fire immediately through the seam WITHOUT advancing the recurring cadence
  // (202). created counts the runs actually started (0 on a benign dedup skip).
  runScheduleNow: (id: string) =>
    request<RunNowResponse>("POST", `/schedules/${id}/run-now`),
  // Live "next fires" preview (RFC3339 UTC), computed from the same cron logic the
  // scheduler fires on, so the modal always matches server truth (Decision 6).
  previewSchedule: (input: SchedulePreviewInput) =>
    request<{ fires: string[] }>("POST", "/schedules/preview", input),

  // ── Pause all schedules (PRD #1093 D7) — the user-level kill switch ─────────
  // A singleton resource under the RequireUser schedules group (CLI-reachable). GET
  // reads the NORMALIZED live state (an expired `until` reads paused:false, until:null);
  // PUT pauses (body { until } — a null until is indefinite, a past until 422s); DELETE
  // resumes idempotently. All three return the state. Per-row `enabled` is never touched.
  getSchedulePause: () =>
    request<SchedulePauseDTO>("GET", "/schedules/pause"),
  putSchedulePause: (until: string | null) =>
    request<SchedulePauseDTO>("PUT", "/schedules/pause", { until }),
  deleteSchedulePause: () =>
    request<SchedulePauseDTO>("DELETE", "/schedules/pause"),

  // ── Default scheduled jobs (PRD #589) — owner-scoped ───────────────────────
  // The catalog view: the builtin default jobs plus the caller's per-repo
  // enablement state (which defaults are already enabled on which repos).
  listScheduleCatalog: () => request<ScheduleCatalog>("GET", "/schedule-catalog"),
  // Enable a catalog default on one repo (idempotent: 201 new / 200 already-enabled,
  // including a paused row returned untouched). Client fans out one call per repo.
  // An optional detected browser timezone (issue #660) seeds the new schedule's zone; it
  // is sent as the body ONLY when non-empty, so the no-tz path sends no body and stays
  // byte-identical to before (the server keeps the catalog/UTC zone on an absent tz, and
  // ignores the override on the idempotent re-enable path).
  enableCatalogSchedule: (repoId: string, slug: string, timezone?: string) =>
    request<Schedule>(
      "POST",
      `/repos/${repoId}/schedule-catalog/${slug}`,
      timezone ? { timezone } : undefined,
    ),
  // Restore a default row's editable fields to the catalog values and clear the
  // customized flag; a no-op-shaped 200 otherwise.
  resetSchedule: (id: string) => request<Schedule>("POST", `/schedules/${id}/reset`),
  // Clone a schedule into a new origin='user' editable row. A cloned default bakes its
  // prompt/labels in with catalog_slug=null; repoId (optional) clones into another repo.
  cloneSchedule: (id: string, repoId?: string) =>
    request<Schedule>("POST", `/schedules/${id}/clone`, repoId ? { repo_id: repoId } : {}),
  // Add another repo to a custom schedule (PRD #636): replicates the source's config onto
  // repoId as a new independent sibling, stamping a shared sibling_group_id on both in one
  // server transaction. Returns the new sibling (carrying the group id). A duplicate repo
  // already in the group is a 409 (idempotent-safe); a foreign source/repo is a 404.
  addScheduleRepo: (id: string, repoId: string) =>
    request<Schedule>("POST", `/schedules/${id}/add-repo`, { repo_id: repoId }),
  // Sweep-label WARN: which of the given selector labels do NOT exist on the repo's forge.
  checkRepoLabels: (repoId: string, labels: string[]) =>
    request<{ missing: string[] }>("POST", `/repos/${repoId}/labels/check`, { labels }),
  // Sweep-label CONFIRM: create the given labels on the repo's forge (idempotent by name).
  ensureRepoLabels: (repoId: string, labels: string[]) =>
    request<{ ensured: string[] }>("POST", `/repos/${repoId}/labels/ensure`, { labels }),

  // ── Evals (PRD #4814) — owner-scoped; a foreign id answers the same 404 as a missing one ──
  // Every read takes an optional AbortSignal so a polling view can cancel on a route change.
  listEvals: (cursor?: string, signal?: AbortSignal) =>
    request<EvalListPage>(
      "GET",
      cursor ? `/evals?cursor=${encodeURIComponent(cursor)}` : "/evals",
      undefined,
      undefined,
      true,
      signal,
    ),
  compareEvals: (selector: EvalComparisonSelector, signal?: AbortSignal) => {
    const query = new URLSearchParams(selector.ids
      ? { ids: selector.ids.join(",") }
      : { fingerprint: selector.fingerprint });
    return request<EvalComparison>("GET", `/evals/compare?${query}`, undefined, undefined, true, signal);
  },
  putEvalWeights: (weights: EvalWeights) => request<void>("PUT", "/evals/weights", weights),
  getEval: (id: string, signal?: AbortSignal) =>
    request<EvalView>("GET", `/evals/${encodeURIComponent(id)}`, undefined, undefined, true, signal),
  getEvalReport: async (id: string, signal?: AbortSignal) =>
    readApiJson<EvalReport>(await fetchApi("GET", `/evals/${encodeURIComponent(id)}/report`, undefined, undefined, signal), true, parseEvalReport),
  verifyEvalPublicationCleanup: (publicationId: string, signal?: AbortSignal) =>
    request<EvalPublicationCleanupVerification>("POST", `/evals/publication/verify-cleanup/${encodeURIComponent(publicationId)}`, undefined, undefined, true, signal),
  getEvalPatch: async (id: string, trialId: string, signal?: AbortSignal): Promise<Blob> => {
    const res = await fetchApi("GET", `/evals/${encodeURIComponent(id)}/trials/${encodeURIComponent(trialId)}/patch`, undefined, undefined, signal);
    return res.ok ? res.blob() : readApiJson<never>(res);
  },

  // A changed form needs a new idempotency_key; a retried submit reuses the same one.
  createEval: (body: EvalCreateRequest) => request<EvalView>("POST", "/evals", body),
  // A 409 that carries a refreshed draft (publication admission changed) arrives as an ApiError
  // whose body is the full EvalView plus `error`; every other refusal carries {error, reason}.
  confirmEval: (id: string, body: EvalConfirmRequest) =>
    request<EvalView>("POST", `/evals/${encodeURIComponent(id)}/confirm`, body),
  cancelEval: (id: string) => request<EvalView>("POST", `/evals/${encodeURIComponent(id)}/cancel`),
  // Issue #5142: adds seconds to every running trial's time limit. The idempotency key makes a retry
  // safe: a repeat of an accepted request answers 200 with the view and extends nothing again.
  extendEval: (id: string, body: EvalExtendRequest) =>
    request<EvalView>("POST", `/evals/${encodeURIComponent(id)}/extend`, body),
  deleteEval: (id: string) => request<void>("DELETE", `/evals/${encodeURIComponent(id)}`),
  // attempt follows the exact verification attempt a verify POST returned.
  getEvalHoldout: (id: string, attempt?: string, signal?: AbortSignal) =>
    request<EvalHoldoutMetadata>(
      "GET",
      `/evals/${encodeURIComponent(id)}/holdout${attempt ? `?attempt=${encodeURIComponent(attempt)}` : ""}`,
      undefined,
      undefined,
      true,
      signal,
    ),
  // Raw-body upload; see putEvalHoldout for why it bypasses request().
  putEvalHoldout: (id: string, file: File) => putEvalHoldout(id, file),
  // Answers 202 with the metadata that names the attempt to poll.
  verifyEvalHoldout: (id: string) =>
    request<EvalHoldoutMetadata>("POST", `/evals/${encodeURIComponent(id)}/holdout/verify`),
  getEvalPublicationPolicy: (repoId: string) =>
    request<EvalPublicationPolicy>("GET", `/evals/publication/${encodeURIComponent(repoId)}`),
  putEvalPublicationPolicy: (repoId: string, body: EvalPublicationPolicyInput) =>
    request<EvalPublicationPolicy>("PUT", `/evals/publication/${encodeURIComponent(repoId)}`, body),
  // Admin-only approved holdout image digests (an owner cannot list them).
  adminListHoldoutImages: () => request<HoldoutImageList>("GET", "/admin/holdout-images"),
  // async so a bad digest rejects (no fetch) instead of throwing synchronously at the call.
  adminPutHoldoutImage: async (digest: string) => request<void>("PUT", holdoutImagePath(digest)),
  adminDeleteHoldoutImage: async (digest: string) => request<void>("DELETE", holdoutImagePath(digest)),
};

// The one client the app talks to. The mock Test method is defined alongside
// the other secret methods so the real and demo clients keep the same surface.
export const api: typeof realApi = MOCK_MODE ? mockApi : realApi;
