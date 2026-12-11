import {
  type AppSettings,
  type BindMode,
  type ReleaseCheckStatus,
  type SettingSource,
  type SettingsResponse,
  type SlackLink,
  type SlackNotifyPrefs,
  type SlackNotifyPrefsPatch,
  type UpdateSettingsPayload,
  type UserSettings,
  type UserSettingsPatch,
  type VaultStatus,
  type VaultDisableResponse,
} from "../../lib/api";
import { ApiError } from "../../lib/apiError";
import { trimAllowlistToken, uuidIdentity } from "../../lib/dockerAllowlist";
import {
  isAppearanceMode,
  DEFAULT_SIDEBAR_MOTION,
  isDarkTheme,
  isLightTheme,
  isTheme,
  isTypeface,
  resolveAppearance,
  THEME_POLARITY,
  type Theme,
} from "../../lib/theme";
import { daysAgo, mockBuildInfo, MOCK_WEEKLY_WARNING_MARGIN_PTS } from "../data";
import { hasAnthropicToken, isCodexUsable } from "../../lib/hasToken";
import { trustedBotsValueError } from "../../lib/trustedReviewBots";
import { mockVaultMaterial, state } from "../store";
import { mockClaudeProviderId, mockCodexProviderId, mockIssueProviderCandidates, mockSelectedSourceState } from "./providers";
import { delay, mockScenario, oidcDemo, requireSession, users } from "./shared";
import { agentSource, mockAllowedAgentSourceHosts } from "./agentSource";
import { secrets } from "./secrets";
import { checkerModelWarning, normalizeCheckerValue } from "../../lib/crossCheckSettings";
import type { CatalogDefault, CodexAccountMode, CrossCheckPinDTO, EffectiveSettings, EffortSettingCell, Harness, ModelSettingCell, ModelSettingsFieldError, ModelSettingsPatch, ModelSettingsSaveResponse, ScheduleSettingsPreview, ScheduleSettingsPreviewRequest, StartPreview, StartPreviewRequest } from "../../lib/apiTypes";
import { RECORDED_EFFECTIVE_SCENARIOS, type RecordedEffectiveScenario } from "../data/effectiveSettings";
import { CODEX_CURATED_MODELS, CODEX_ROLE_MODELS } from "../../lib/codexModels";
import { MOCK_JUDGE_BUILTINS, mockJudgeModelCells, resolveMockJudgeModel } from "./judgeModels";
import { MOCK_SUMMARY_BUILTINS, mockSummaryModelCells } from "./summaryModels";
import { claudeReviewModelError, mockTaskReviewEffort, mockTaskReviewEffortCells, mockTaskReviewModelCells } from "./taskReviewModels";
import { mockDefaultClaudeModel, mockLeadTemplateEfforts } from "./agents";
import { workersApi } from "./workers";
import { mockSizeSpec } from "./workerSizes";

// PRD #1551 D3: the two closed cross-vocabulary sets, mirroring the server's lane
// validation: CODEX_CURATED_MODELS (lib/codexModels.ts, PRD #3245) and the Claude
// aliases below. A curated Codex id may not be saved into the Claude lane; a known
// Claude alias may not be saved into the Codex lane (which otherwise accepts a custom
// id, D5). Kept module-local so knip does not flag it.
const KNOWN_CLAUDE_ALIASES = ["opus", "sonnet", "haiku", "fable"];

// ── Settings persistence (demo build) ────────────────────────────────────────
// The mock persists ONLY the settings maps to localStorage so a hard reload of
// the demo keeps the picked theme (and labels / worker model) instead of snapping
// back to seed — making no-flash + persistence witnessable end to end in the
// sanctioned preview vehicle. Runs, issues, workers, secrets etc. are
// deliberately NOT persisted. Versioned + shape-checked: a blob from an older
// seed schema (or a corrupt one) is discarded and re-seeded, never served, so
// stale demo state can't outlive a seed-schema change.
// Bumped to v2 for PRD #47 (the six health_* keys joined AppSettings): a stale v1
// blob lacks them, so discarding it re-seeds a complete shape.
// Bumped to v3 for PRD #69 M4 (judge_enforce_all / judge_cooldown_seconds /
// judge_daily_budget joined AppSettings, judge_model joined UserSettings): a stale v2
// blob lacks them, so discarding it re-seeds a complete shape.
// Bumped to v4 for PRD #1167 "Lights on" m2 (the four appearance override fields joined
// UserSettings, the four default_* appearance fields joined AppSettings): a stale v3
// blob lacks them, so discarding it re-seeds a complete shape.
// PRD #1429 M1 (default_harness joined UserSettings) does NOT bump the key: default_harness
// is validated tolerantly (undefined/null/string, like default_effort/judge_model) and
// merged over the SEED on load, so a stale v4 blob stays valid and reads default_harness=null.
// PRD #1551 M1 (default_claude_model / default_codex_model joined UserSettings) does NOT
// bump the key: like default_harness, both are validated tolerantly (undefined/null/string)
// and merged over the SEED on load, so a stale v4 blob stays valid and reads them as null.
const MOCK_SETTINGS_KEY = "uzi.mock.v4";
// PRD #1906: the fetch-cap bounds, copied from api/internal/settings/settings_fetch_caps.go.
const FETCH_CAP_BOUNDS: Record<string, [number, number]> = {
  fetch_max_file_bytes: [1, 1 << 30],
  fetch_max_run_bytes: [1, 10 * 2 ** 30],
  fetch_max_run_files: [1, 10000],
  fetch_max_concurrent_per_run: [1, 32],
  fetch_max_run_attempts: [1, 100000],
};
const SEED_USER_SETTINGS: UserSettings = {
  vault_auto_reunlock: true,
  cross_check_pins: [],
  default_model: null,
  // PRD #1551 M1/D2: the two explicit per-harness worker-model lanes; null = inherit.
  // The legacy default_model above stays as a server-projected compatibility field.
  default_claude_model: null,
  default_codex_model: null,
  default_effort: null,
  default_codex_effort: null,
  // Planning fields stay absent until saved: undefined preserves the recording,
  // while an explicit null resets that field to "Same as the run".
  judge_model: null,
  // PRD #3245: the Codex judge lane; null = inherit. Resolved per harness into
  // judge_models (mockJudgeModelCells) and edited on Models.
  codex_judge_model: null,
  summary_model: null,
  // PRD #3248: the Codex summary lane; null = inherit. Resolved per harness into
  // summary_models (mockSummaryModelCells) and edited on Models.
  codex_summary_model: null,
  // PRD #1570: the task-review lanes; null = the built-in. Resolved into task_review_models.
  task_review_model: null,
  codex_task_review_model: null,
  // PRD #1570 M2: the task-review efforts; null = inherit the worker effort.
  task_review_effort: null,
  codex_task_review_effort: null,
  theme: null,
  // PRD #1167 "Lights on" m2: the four raw appearance overrides, all null = inherit
  // the instance defaults.
  appearance_mode: null,
  light_theme: null,
  dark_theme: null,
  typeface: null,
  // Animated sidebar icons are on by default; null follows that default.
  sidebar_motion: null,
  sidebar_token_ids: [],
  // PRD #1209 M3: LINKED Codex subscription accounts surfaced on the sidebar rail — the
  // Codex sibling of sidebar_token_ids. Default-only (empty).
  sidebar_codex_account_ids: [],
  // PRD #700 M6: MR review watcher per-user opt-in. null = the default-ON state;
  // an explicit false opts the account out.
  mr_rework_enabled: null,
  // PRD #2603: the per-user Now-line switch; null reads as ON.
  now_summary_enabled: null,
  // PRD #1429 M1 (D3): per-user default harness; null = no preference (falls through D11).
  default_harness: null,
  // PRD #3257: per-user "Judge runs on"; null = same as the run being reviewed.
  judge_runs_on: null,
  // PRD #4320: provider the Claude lane runs on; null = vendor Claude ladder.
  claude_provider_id: null,
  harness_overflow_enabled: false,
  // Issue #3719: how a new Codex run chooses its login. Seeded "auto" so the demo shows the
  // pool at work (a pooled login sits in mocks/data/secrets.ts); the server's own default is
  // "default". Tolerantly validated like default_harness, so no storage-key bump.
  codex_account_mode: "auto",
  // PRD #4123: the weekly-limit warning margin, at the server's column default.
  weekly_warning_margin_pts: MOCK_WEEKLY_WARNING_MARGIN_PTS,
};
// Persisted pins override these fresh-demo seeds on reload.
if (mockScenario() === "cross-check-mixed") {
  SEED_USER_SETTINGS.cross_check_pins = [
    { stage: "plan", harness: "codex", model: "gpt-6-sol", effort: null,
      worker_default_model: null, resolved_model: null, resolved_effort: "high", model_source: "pin", effort_source: "cross-check default", active: true },
  ];
}
if (mockScenario() === "cross-check-dormant-claude") {
  SEED_USER_SETTINGS.cross_check_pins = [
    { stage: "plan", harness: "claude", model: "sonnet", effort: "max",
      worker_default_model: null, resolved_model: null, resolved_effort: "medium", model_source: "pin", effort_source: "pin", active: true },
  ];
}

const SEED_APP_SETTINGS: AppSettings = {
  vault_policy: "required",
  vault_reunlock_days: "7",
  autopilot_label: "autopilot",
  // PRD #764: the single run-eligibility label.
  uzi_label: "uzi",
  default_theme: "ember",
  // PRD #1167 "Lights on" m2: the compiled instance appearance defaults. default_dark_theme
  // mirrors the legacy default_theme ("ember"); the mode defaults to dark, the light-slot
  // default is "hall", and the typeface default is the platform "system" — matching the
  // theme.ts DEFAULT_* fallbacks.
  default_appearance_mode: "dark",
  default_light_theme: "hall",
  default_dark_theme: "ember",
  default_typeface: "system",
  slack_enabled: "false",
  public_base_url: "http://127.0.0.1:8080",
  judge_enabled: "false",
  // PRD #3245: "" = the built-in, like a fresh install with no stored row; the response
  // reports each judge built-in as the effective value with source "default".
  judge_model: "",
  codex_judge_model: "",
  // PRD #69: enforced mode off, spend guards at their server defaults (cooldown 60s,
  // budget 0 = unlimited).
  judge_enforce_all: "false",
  judge_cooldown_seconds: "60",
  judge_daily_budget: "0",
  // PRD #914: instance-wide CI-autofix kill-switch, default ON.
  ci_autofix_enabled: "true",
  // PRD #2603: instance kill-switch for the model-written Now line, default ON.
  now_summary_enabled: "true",
  // PRD #529 / #649 M1: ephemeral worker auto-provisioning instance kill-switch, default OFF.
  ephemeral_workers_enabled: "false",
  // PRD #4205: worker hibernation instance switch, default OFF.
  worker_hibernation_enabled: "false",
  // PRD #4207: automatic hibernation of idle workers, default OFF, 14-day threshold.
  worker_hibernation_auto: "false",
  worker_hibernation_idle_after: "336h",
  // PRD #4395: keep one warm worker per pool and hibernate the surplus, default OFF, 2h.
  worker_hibernation_surplus: "false",
  worker_hibernation_surplus_idle_after: "2h",
  hosted_worker_quota: "2",
  // PRD #4212: ephemeral cap/size/lease and the persistent-worker default size.
  ephemeral_max_per_user: "2",
  ephemeral_default_size: "m",
  hosted_default_size: "l",
  ephemeral_lease: "2h",
  custody_hold_limit: "8",
  // PRD #836: upstream release-check toggles, both default ON (the master air-gap
  // switch and the escalation-banner switch). The Updates card reads the live values
  // off getReleaseCheck and writes them back here through updateSettings.
  release_check_enabled: "true",
  release_check_banner_enabled: "true",
  // PRD #362 Decision 8: the run-summary generator model. PRD #3248: "" = the built-in
  // (haiku / gpt-6-luna), reported as source "default" like the judge keys.
  summary_model: "",
  codex_summary_model: "",
  health_enabled: "true",
  health_stall_seconds: "300",
  // issue #2046: a single open lead tool call flags a quiet run stalled after 20 minutes.
  health_tool_call_seconds: "1200",
  // PRD #1170: near-timeout at 85% of the run's wall-clock budget (replaces the old
  // wall-clock "slow after seconds" default of 2700).
  health_near_timeout_pct: "85",
  health_queued_seconds: "600",
  health_approval_seconds: "3600",
  health_nudge_cooldown_seconds: "1800",
  // PRD #1189: per-request wall-clock extension cap, default 16h (matching the server's
  // DefaultRunExtensionCapSeconds). 0 would turn extending off instance-wide.
  run_extension_cap_seconds: "57600",
  docker_repo_allowlist: "",
  // Issue #2347: trusted review-bot allowlist, default empty (no bot trusted, fail closed).
  mr_review_trusted_bots: "",
  // PRD #84 M2: capability-aware scheduling kill-switch, default ON.
  capability_aware_scheduling: "true",
  // Issue #1626: completion interlock kill-switch, default ON (Claude issue runs only).
  completion_interlock_rollout: "true",
  // Issue #534 M2: GitHub Projects v2 sync instance kill-switch, default OFF.
  github_project_sync_enabled: "false",
  // PRD #1906: research fetch caps at the server defaults (25 MiB per file, 200 MiB and
  // 100 files per run, 4 concurrent fetches per run, 500 fetch attempts per run).
  fetch_max_file_bytes: "26214400",
  fetch_max_run_bytes: "209715200",
  fetch_max_run_files: "100",
  fetch_max_concurrent_per_run: "4",
  fetch_max_run_attempts: "500",
  // PRD #685: instance branding config, all string-space. Fresh installs are
  // unbranded (app_logo_mode "default", brand_mode "none").
  app_logo_mode: "default",
  app_logo_preset: "",
  app_logo_keep_name: "true",
  brand_mode: "none",
  brand_company: "",
  brand_placement: "below",
  brand_plaque: "false",
};

interface EphemeralPreferences {
  ephemeral_workers_enabled: boolean;
  ephemeral_docker_enabled: boolean;
}

interface PersistedSettings {
  v: 1;
  userSettings: UserSettings;
  appSettings: AppSettings;
  // Optional for old blobs; keyed by user ID without persisting user/auth records.
  ephemeralPreferences?: Record<string, EphemeralPreferences>;
}

// Ignore malformed pairs atomically and copy only the two preferences.
function loadEphemeralPreferences(value: unknown): Record<string, EphemeralPreferences> {
  if (typeof value !== "object" || value === null || Array.isArray(value)) return {};
  return Object.fromEntries(Object.entries(value).flatMap(([id, prefs]) => {
    if (typeof prefs !== "object" || prefs === null || Array.isArray(prefs)) return [];
    const p = prefs as Record<string, unknown>;
    if (typeof p.ephemeral_workers_enabled !== "boolean" || typeof p.ephemeral_docker_enabled !== "boolean") return [];
    return [[id, {
      ephemeral_workers_enabled: p.ephemeral_workers_enabled,
      ephemeral_docker_enabled: p.ephemeral_docker_enabled,
    }]];
  }));
}

// isPersistedSettings validates the version AND the shape (key presence + value
// types) so only a blob matching the current schema is trusted; anything else
// falls through to a fresh seed.
function isPersistedSettings(p: unknown): p is PersistedSettings {
  if (typeof p !== "object" || p === null) return false;
  const o = p as Record<string, unknown>;
  if (o.v !== 1) return false;
  const us = o.userSettings;
  const as = o.appSettings;
  if (typeof us !== "object" || us === null || typeof as !== "object" || as === null) return false;
  const u = us as Record<string, unknown>;
  const a = as as Record<string, unknown>;
  const validPins = u.cross_check_pins === undefined ||
    (Array.isArray(u.cross_check_pins) && u.cross_check_pins.length <= 4 &&
      new Set(u.cross_check_pins.map((p: unknown) => p && typeof p === "object" ? `${(p as Record<string, unknown>).stage}/${(p as Record<string, unknown>).harness}` : null)).size === u.cross_check_pins.length &&
      u.cross_check_pins.every((p: unknown) => {
        if (!p || typeof p !== "object") return false;
        const pin = p as Record<string, unknown>;
        if ((pin.stage !== "plan" && pin.stage !== "code") || (pin.harness !== "claude" && pin.harness !== "codex")) return false;
        return (pin.model === null || (typeof pin.model === "string" && !checkerModelWarning(pin.model, pin.harness))) &&
          (pin.effort === null || (typeof pin.effort === "string" && ["low", "medium", "high", "xhigh", "max"].includes(pin.effort)));
      }));
  const okUser = validPins &&
    (u.vault_auto_reunlock === undefined || typeof u.vault_auto_reunlock === "boolean") &&
    (u.default_model === null || typeof u.default_model === "string") &&
    // PRD #1551 M1: optional so a pre-split blob stays valid; absent/null reads as
    // inherit (treated as null), and the SEED fills them going forward — the same
    // tolerance default_harness uses, so no storage-key bump is needed.
    (u.default_claude_model === undefined || u.default_claude_model === null || typeof u.default_claude_model === "string") &&
    (u.default_codex_model === undefined || u.default_codex_model === null || typeof u.default_codex_model === "string") &&
    // Optional so a pre-#617 blob stays valid; absent reads as inherit, and the SEED
    // provides it going forward (like judge_model).
    (u.default_effort === undefined || u.default_effort === null || typeof u.default_effort === "string") &&
    (u.default_codex_effort === undefined || u.default_codex_effort === null || typeof u.default_codex_effort === "string") &&
    // Optional so a pre-#3252 blob stays valid; preserve absent versus explicit null
    // for withPlanning, while mySettingsResponse projects either as null.
    (u.planning_claude_model === undefined || u.planning_claude_model === null || typeof u.planning_claude_model === "string") &&
    (u.planning_codex_model === undefined || u.planning_codex_model === null || typeof u.planning_codex_model === "string") &&
    (u.planning_codex_effort === undefined || u.planning_codex_effort === null || typeof u.planning_codex_effort === "string") &&
    (u.planning_claude_effort === undefined || u.planning_claude_effort === null || typeof u.planning_claude_effort === "string") &&
    // Optional so a pre-#69 blob stays valid; absent reads as inherit.
    (u.judge_model === undefined || u.judge_model === null || typeof u.judge_model === "string") &&
    // Optional so a pre-#3245 blob stays valid; absent reads as inherit.
    (u.codex_judge_model === undefined || u.codex_judge_model === null || typeof u.codex_judge_model === "string") &&
    // Optional so a pre-#362 blob stays valid; absent reads as inherit.
    (u.now_summary_enabled === undefined || u.now_summary_enabled === null || typeof u.now_summary_enabled === "boolean") &&
    (u.summary_model === undefined || u.summary_model === null || typeof u.summary_model === "string") &&
    // Optional so a pre-#3248 blob stays valid; absent reads as inherit.
    (u.codex_summary_model === undefined || u.codex_summary_model === null || typeof u.codex_summary_model === "string") &&
    (u.theme === null || typeof u.theme === "string") &&
    // PRD #1167 "Lights on" m2: the four raw appearance overrides, each null-or-string
    // (the SEED provides them going forward; the v4 key bump discards any older blob).
    (u.appearance_mode === null || typeof u.appearance_mode === "string") &&
    (u.light_theme === null || typeof u.light_theme === "string") &&
    (u.dark_theme === null || typeof u.dark_theme === "string") &&
    (u.typeface === null || typeof u.typeface === "string") &&
    // Optional so a pre-feature blob stays valid; absent reads as inherit (off).
    (u.sidebar_motion === undefined || u.sidebar_motion === null || typeof u.sidebar_motion === "boolean") &&
    // Optional so a pre-#700 blob stays valid; absent/null reads as the default-ON state.
    (u.mr_rework_enabled === undefined ||
      u.mr_rework_enabled === null ||
      typeof u.mr_rework_enabled === "boolean") &&
    // PRD #1429 M1: optional so a pre-feature blob stays valid; absent/null reads as "no
    // preference" and the SEED fills default_harness=null on load (no key bump needed).
    (u.default_harness === undefined || u.default_harness === null || typeof u.default_harness === "string") &&
    // PRD #3257: optional so a pre-feature blob stays valid; the SEED fills judge_runs_on=null.
    (u.judge_runs_on === undefined || u.judge_runs_on === null || typeof u.judge_runs_on === "string") &&
    // Optional for older blobs; the seed fills the default-off overflow setting.
    (u.harness_overflow_enabled === undefined || typeof u.harness_overflow_enabled === "boolean") &&
    // Issue #3719: optional so a pre-feature blob stays valid; the SEED fills it on load.
    (u.codex_account_mode === undefined || u.codex_account_mode === "default" || u.codex_account_mode === "auto") &&
    // Optional so a pre-feature blob stays valid; absent reads as default-only.
    (u.sidebar_token_ids === undefined ||
      (Array.isArray(u.sidebar_token_ids) &&
        u.sidebar_token_ids.every((id) => typeof id === "string"))) &&
    // PRD #1209 M3: optional so a pre-feature blob stays valid; absent reads as default-only.
    (u.sidebar_codex_account_ids === undefined ||
      (Array.isArray(u.sidebar_codex_account_ids) &&
        u.sidebar_codex_account_ids.every((id) => typeof id === "string")));
  const okApp =
    (a.vault_reunlock_days === undefined || (typeof a.vault_reunlock_days === "string" && /^(?:[1-9]|[12][0-9]|30)$/.test(a.vault_reunlock_days))) &&
    (a.vault_policy === undefined || a.vault_policy === "optional" || a.vault_policy === "required") &&
    typeof a.autopilot_label === "string" &&
    // PRD #764: accept legacy blobs that predate this field (undefined) — it is filled
    // from the seed default ("uzi") on load — but reject a malformed non-string.
    (a.uzi_label === undefined || typeof a.uzi_label === "string") &&
    typeof a.default_theme === "string" &&
    // PRD #1167 "Lights on" m2: the four instance appearance defaults, each a string
    // (the SEED provides them; the v4 key bump discards any older blob that lacked them).
    typeof a.default_appearance_mode === "string" &&
    typeof a.default_light_theme === "string" &&
    typeof a.default_dark_theme === "string" &&
    typeof a.default_typeface === "string" &&
    // Legacy demo settings inherit the quota seed; reject malformed non-string values.
    (a.hosted_worker_quota === undefined || typeof a.hosted_worker_quota === "string") &&
    (a.custody_hold_limit === undefined || typeof a.custody_hold_limit === "string") &&
    (a.ephemeral_max_per_user === undefined || typeof a.ephemeral_max_per_user === "string") &&
    (a.ephemeral_default_size === undefined || typeof a.ephemeral_default_size === "string") &&
    (a.hosted_default_size === undefined || typeof a.hosted_default_size === "string") &&
    (a.ephemeral_lease === undefined || typeof a.ephemeral_lease === "string") &&
    // PRD #649: accept legacy blobs that predate this field (undefined), but reject a
    // malformed non-string so a bad localStorage blob can't violate the AppSettings contract.
    (a.ephemeral_workers_enabled === undefined || typeof a.ephemeral_workers_enabled === "string") &&
    typeof a.slack_enabled === "string" &&
    typeof a.public_base_url === "string" &&
    typeof a.judge_enabled === "string" &&
    typeof a.judge_model === "string" &&
    // PRD #3245: tolerant, so a blob that predates the Codex lane stays valid (filled from the seed).
    (a.codex_judge_model === undefined || typeof a.codex_judge_model === "string") &&
    typeof a.judge_enforce_all === "string" &&
    typeof a.judge_cooldown_seconds === "string" &&
    typeof a.judge_daily_budget === "string" &&
    // Optional so a pre-#362 blob stays valid; a missing summary_model is filled
    // from the seed ("", the built-in) on load.
    (a.summary_model === undefined || typeof a.summary_model === "string") &&
    // PRD #3248: a blob that predates the Codex summary lane is filled from the seed.
    (a.codex_summary_model === undefined || typeof a.codex_summary_model === "string") &&
    // PRD #2603: a blob that predates now_summary_enabled (undefined) is filled from the
    // seed ("true") on load; a malformed non-string is refused.
    (a.now_summary_enabled === undefined || typeof a.now_summary_enabled === "string") &&
    typeof a.health_enabled === "string" &&
    typeof a.health_stall_seconds === "string" &&
    // issue #2046: accept a legacy blob that predates health_tool_call_seconds (undefined);
    // the seed default ("1200") fills it on load. A malformed non-string is refused.
    (a.health_tool_call_seconds === undefined || typeof a.health_tool_call_seconds === "string") &&
    // PRD #1170 replaced health_slow_seconds with this key WITHOUT bumping the v3
    // storage key, so accept a legacy blob that predates it (undefined) — a missing
    // value is filled from the seed default ("85") on load — but reject a malformed
    // non-string. This preserves a developer's saved config instead of discarding the
    // whole blob and reseeding.
    (a.health_near_timeout_pct === undefined || typeof a.health_near_timeout_pct === "string") &&
    typeof a.health_queued_seconds === "string" &&
    typeof a.health_approval_seconds === "string" &&
    typeof a.health_nudge_cooldown_seconds === "string" &&
    // PRD #1189: accept a legacy blob that predates run_extension_cap_seconds (undefined) — the
    // seed default ("57600") fills it on load — but reject a malformed non-string, so a bad blob
    // can't violate the AppSettings contract. Mirrors the health_near_timeout_pct tolerance.
    (a.run_extension_cap_seconds === undefined || typeof a.run_extension_cap_seconds === "string") &&
    // PRD #1906: the five fetch caps joined without a key bump; a blob that predates them
    // (undefined) is filled from the seed on load, a malformed non-string is refused.
    Object.keys(FETCH_CAP_BOUNDS).every((k) => a[k] === undefined || typeof a[k] === "string") &&
    typeof a.docker_repo_allowlist === "string" &&
    // Issue #2347: a blob that predates the trusted review-bot allowlist (undefined) is
    // filled from the seed on load; a malformed non-string is refused.
    (a.mr_review_trusted_bots === undefined || typeof a.mr_review_trusted_bots === "string");
  return okUser && okApp;
}

function loadSettings(): { userSettings: UserSettings; appSettings: AppSettings; ephemeralPreferences: Record<string, EphemeralPreferences> } {
  try {
    const raw = localStorage.getItem(MOCK_SETTINGS_KEY);
    if (raw) {
      const parsed: unknown = JSON.parse(raw);
      if (isPersistedSettings(parsed)) {
        // Merge over the seed so a pre-#362 blob (no summary_model on either
        // side) still yields a complete shape; the persisted values win where present.
        const appSettings = { ...SEED_APP_SETTINGS, ...parsed.appSettings };
        // PRD #1170: drop the retired health_slow_seconds key a pre-migration v3 blob
        // carries, so it doesn't ride along into the served settings / get re-persisted.
        delete (appSettings as Record<string, unknown>).health_slow_seconds;
        const userSettings = { ...SEED_USER_SETTINGS, ...parsed.userSettings };
        // PRD #1551 D2 migration parity: a pre-split blob carries only default_model
        // with null lanes. Backfill the curated Codex ids into the Codex lane and every
        // other non-null legacy value into the Claude lane — exactly the additive
        // migration — so a persisted pre-#1551 demo default keeps working under the new
        // lanes (and the projected legacy field stays coherent). Only when both lanes are
        // still empty, so a post-split blob's explicit lanes are never overwritten.
        if (
          userSettings.default_claude_model == null &&
          userSettings.default_codex_model == null &&
          userSettings.default_model
        ) {
          if (CODEX_CURATED_MODELS.includes(userSettings.default_model)) {
            userSettings.default_codex_model = userSettings.default_model;
          } else {
            userSettings.default_claude_model = userSettings.default_model;
          }
        }
        return { userSettings, appSettings, ephemeralPreferences: loadEphemeralPreferences(parsed.ephemeralPreferences) };
      }
    }
  } catch {
    // Storage unavailable (private mode) or a corrupt/legacy blob: re-seed.
  }
  return { userSettings: { ...SEED_USER_SETTINGS }, appSettings: { ...SEED_APP_SETTINGS }, ephemeralPreferences: {} };
}

// persistSettings write-throughs the settings maps and per-user ephemeral preferences
// after putMySettings, updateSettings or setEphemeralWorkersEnabled mutate them.
function persistSettings(): void {
  try {
    const blob: PersistedSettings = { v: 1, userSettings, appSettings, ephemeralPreferences };
    localStorage.setItem(MOCK_SETTINGS_KEY, JSON.stringify(blob));
  } catch {
    // Storage unavailable: the demo still works in-memory for this session.
  }
}

const loadedSettings = loadSettings();
const ephemeralPreferences = loadedSettings.ephemeralPreferences;
// Restore both the seeded session and login's backing roster on module/browser reload.
// Iterate the finite seeded roster; a missing or malformed pair retains seed defaults.
for (const user of users) {
  const prefs = Object.prototype.hasOwnProperty.call(ephemeralPreferences, user.id) ? ephemeralPreferences[user.id] : undefined;
  if (prefs) Object.assign(user, prefs);
}
if (state.session && Object.prototype.hasOwnProperty.call(ephemeralPreferences, state.session.id)) {
  Object.assign(state.session, ephemeralPreferences[state.session.id]);
}

// ── Upstream release check (PRD #836) ────────────────────────────────────────
// Persisted remote facts from the last release poll, consistent with mockBuildInfo
// (running 0.4.2, latest v0.5.0, update_available). The body carries a couple of
// markdown bullets so the Updates card's plain-text notes excerpt renders, and NO
// `### Security` heading — the `security` derivation is therefore false, matching
// mockBuildInfo.latest.security. checkReleaseNow refreshes checked_at to simulate a
// successful re-check. The two toggles live in appSettings (release_check_*), so the
// derived status/enabled fields are read from there at build time — flipping a toggle
// in the card and re-reading getReleaseCheck stays coherent.
const releaseCheckFacts = {
  latest_tag: "v0.5.0",
  latest_name: "Hosted worker drain controls",
  body:
    "### Added\n" +
    "- Worker drain deadline controls on the fleet page (#812)\n" +
    "- Per-run cost roll-up in the board column footer (#799)\n\n" +
    "### Fixed\n" +
    "- Changelog drawer marker fixed on pre-release builds (#821)\n",
  notes_url: "https://github.com/vtmocanu/uzi/releases/tag/v0.5.0",
  published_at: daysAgo(3),
  checked_at: daysAgo(0),
};

// Mock server-side banner snooze tag (PRD #836 M6): the release tag the escalation
// banner was snoozed for, or null when never snoozed. `banner_snoozed` is DERIVED true
// iff this equals the current latest_tag, so snoozeReleaseBanner setting it to the
// latest_tag makes subsequent getReleaseCheck reads return banner_snoozed:true — and it
// would auto-clear if the fixture's latest_tag advanced, mirroring the server.
let releaseBannerSnoozeTag: string | null = null;

// releaseCheckStatus builds the admin DTO from the persisted facts + the live
// toggles. Master toggle off → status "disabled" and no derivation, mirroring the
// server. With facts present and the toggle on it reports "ok"; the derivations are
// consistent with mockBuildInfo (update available, not far-behind, not security).
function releaseCheckStatus(): ReleaseCheckStatus {
  const enabled = appSettings.release_check_enabled === "true";
  const bannerEnabled = appSettings.release_check_banner_enabled === "true";
  const running = mockBuildInfo.version; // "0.4.2", bare
  if (!enabled) {
    return {
      release_check_enabled: false,
      release_check_banner_enabled: bannerEnabled,
      interval: "6h",
      running_version: running,
      update_available: false,
      far_behind: false,
      security: false,
      banner_snoozed: false,
      status: "disabled",
    };
  }
  const security = /(^|\n)###\s+Security\b/i.test(releaseCheckFacts.body);
  return {
    release_check_enabled: true,
    release_check_banner_enabled: bannerEnabled,
    interval: "6h",
    running_version: running,
    latest_tag: releaseCheckFacts.latest_tag,
    latest_name: releaseCheckFacts.latest_name,
    body: releaseCheckFacts.body,
    notes_url: releaseCheckFacts.notes_url,
    published_at: releaseCheckFacts.published_at,
    checked_at: releaseCheckFacts.checked_at,
    update_available: true,
    // Demo choice (PRD #836 M6): far_behind is forced true so mock mode exercises the
    // escalation banner (surface 4). The real server derives this from the version gap +
    // age heuristic (D4) — a 0.4.2 → v0.5.0 delta would NOT trip it — but the mock has no
    // upstream to poll, so it hard-sets the state the banner needs to be demonstrable.
    far_behind: true,
    security,
    banner_snoozed:
      releaseBannerSnoozeTag !== null && releaseBannerSnoozeTag === releaseCheckFacts.latest_tag,
    status: "ok",
  };
}

let userSettings: UserSettings = loadedSettings.userSettings;

// PRD #4123: the stored weekly-limit warning margin; the run mocks read it so margin 0 hides
// the near-limit blocks exactly as the server does (park explanations stay).
export function mockWeeklyWarningMarginPts(): number {
  return userSettings.weekly_warning_margin_pts ?? MOCK_WEEKLY_WARNING_MARGIN_PTS;
}

// Issue #5112: the demo user's stored ordinary effort preference for one engine (null = unset), which
// a provider Test without a level checks, as the server's user route does.
export function mockOrdinaryEffortPreference(engine: "claude" | "codex"): string | null {
  return (engine === "codex" ? userSettings.default_codex_effort : userSettings.default_effort) ?? null;
}

// PRD #1551 D3: the effective-harness lane the deprecated default_model projects to and
// bridges through. A codex pin resolves to Codex, a claude pin to Claude; with no pin it
// follows D11 — Codex only when it is the SOLE usable harness — and falls back to Claude
// when no harness is usable at all. The Models tab never sends or reads
// default_model, so this serves only the bounded stale-client bridge and the response
// projection, mirroring the server.
function effectiveLegacyLane(harness: UserSettings["default_harness"]): "claude" | "codex" {
  if (harness === "codex") return "codex";
  if (harness === "claude") return "claude";
  const claudeUsable = hasAnthropicToken(secrets);
  const codexUsable = isCodexUsable(secrets, userSettings.codex_account_mode);
  return codexUsable && !claudeUsable ? "codex" : "claude";
}

// PRD #3247: the user effort preference validator, mirroring Go validateDefaultEffort:
// blank/whitespace clears to null; otherwise one of the five levels or the
// preference-only "runtime" token, stored trimmed and case-sensitive.
function mockDefaultEffort(raw: string | null | undefined): string | null {
  const trimmed = raw?.trim() ?? "";
  if (trimmed === "") return null;
  if (!["low", "medium", "high", "xhigh", "max", "runtime"].includes(trimmed)) {
    throw new ApiError(400, "effort must be one of low, medium, high, xhigh, max or runtime");
  }
  return trimmed;
}

// PRD #3247: one harness's ordinary reasoning-effort cell, mirroring Go
// effortSettingCell/agenttmpl.ResolveHarnessEffort (pinned by
// fixtures/effort-defaults/cases.json). The stored token is "runtime", a level, or
// null; a blank/whitespace value reads as null and any other (corrupt) value resolves
// to the medium builtin, so the cell keeps the stored value but never trusts it.
function mockEffortCell(harness: Harness, stored: string | null | undefined): EffortSettingCell {
  const token = (stored ?? "").trim();
  const base = { harness, effort: stored ?? null, default_effort: "medium", default_source: "builtin" };
  if (token === "runtime") {
    return { ...base, resolved_effort: null, source: "user_default", mode: "runtime_default" };
  }
  if (["low", "medium", "high", "xhigh", "max"].includes(token)) {
    return { ...base, resolved_effort: token, source: "user_default", mode: "explicit" };
  }
  return { ...base, resolved_effort: "medium", source: "builtin", mode: "explicit" };
}

// Planning validators mirror the server; the preference-only runtime token is refused.
function mockPlanningEffort(raw: string | null | undefined, harness: Harness = "claude"): string | null {
  if (raw != null && typeof raw !== "string") throw new ApiError(400, `planning_${harness}_effort: must be a string or null`);
  const trimmed = raw?.trim() ?? "";
  if (trimmed === "") return null;
  if (!["low", "medium", "high", "xhigh", "max"].includes(trimmed)) {
    throw new ApiError(400, `planning_${harness}_effort: effort must be one of low, medium, high, xhigh, max`);
  }
  return trimmed;
}

function mockPlanningModel(raw: string | null | undefined, harness: Harness = "claude"): string | null {
  const field = `planning_${harness}_model`;
  if (raw != null && typeof raw !== "string") throw new ApiError(400, `${field}: must be a string or null`);
  const trimmed = raw?.trim() ?? "";
  if (trimmed === "") return null;
  if (new TextEncoder().encode(trimmed).length > 100) throw new ApiError(400, `${field}: model must be at most 100 characters`);
  for (const ch of trimmed) {
    if (ch === "�" || /[\p{Cc}\p{Cf}]/u.test(ch)) throw new ApiError(400, `${field}: model must not contain newlines or control characters`);
    if (/\s/.test(ch)) throw new ApiError(400, `${field}: model must be a single token with no spaces`);
  }
  if (harness === "claude" && CODEX_ROLE_MODELS.includes(trimmed)) throw new ApiError(400, `${field}: model is a Codex model id`);
  if (harness === "codex" && KNOWN_CLAUDE_ALIASES.includes(trimmed)) throw new ApiError(400, `${field}: a Claude model is not valid for the Codex lane`);
  return trimmed;
}

// Each default uses the order the server's planningModelCells composes: the worker lane
// (user_default), else the given lead pin for the harness (template), else the built-in. The pin
// comes from mockLeadModelPins, which only approximates the server's lead pins (see there).
function mockPlanningModelCells(planning: string | null | undefined, lane: string | null | undefined, harness: Harness = "claude", leadPin: string | null = null): (ModelSettingCell & { source: "builtin" | "user_default" | "user_planning_default" | "template" })[] {
  const valid = (m: string) => harness === "codex" ? !KNOWN_CLAUDE_ALIASES.includes(m) : !CODEX_ROLE_MODELS.includes(m);
  const laneModel = lane?.trim() ?? "";
  const pin = leadPin?.trim() ?? "";
  const def = laneModel !== "" && valid(laneModel)
    ? { model: laneModel, source: "user_default" as const }
    : pin !== "" && valid(pin)
      ? { model: pin, source: "template" as const }
      : { model: harness === "codex" ? "gpt-6.2-sol" : "", source: "builtin" as const };
  const stored = planning?.trim() ?? "";
  const set = stored !== "" && valid(stored);
  return [{ harness, model: planning ?? null,
    default_model: def.model, default_source: def.source,
    resolved_model: set ? stored : def.model, source: set ? "user_planning_default" : def.source }];
}

// A mock stand-in for the lead template's per-harness model pin the planning Defaults resolve
// through; it does not reproduce the server's leadClaudePin / leadCodexPin. Claude: a delivered
// mock lead template's non-null Claude model, else the active recording's template-sourced worker
// default. Codex: only that recorded fallback. Not modelled: a delivered lead template whose model
// is null (the mock still falls back to the recording, where the server would have no pin) and a
// lead template's Codex model.
function mockLeadModelPins(): Record<Harness, string | null> {
  const recorded = (h: Harness) => {
    const c = recordedEffectiveScenario().get.models?.find(m => m.setting === "worker_model" && m.harness === h);
    return c?.default_source === "template" ? c.default_model : null;
  };
  return { claude: (state.session ? mockDefaultClaudeModel() : null) ?? recorded("claude"), codex: recorded("codex") };
}

function mockPlanningEffortCells(
  planning: string | null | undefined,
  effort: string | null | undefined,
  harness: Harness = "claude",
  leadEffort: string | null = null,
): (EffortSettingCell & { source: "builtin" | "user_default" | "user_planning_default" | "template" })[] {
  let ordinary = mockEffortCell(harness, effort);
  if (leadEffort && (effort ?? "").trim() === "") {
    ordinary = { ...ordinary, resolved_effort: leadEffort, source: "template", mode: "explicit" };
  }
  const level = (planning ?? "").trim();
  const set = ["low", "medium", "high", "xhigh", "max"].includes(level);
  return [{ harness, effort: planning ?? null,
    default_effort: ordinary.resolved_effort ?? "runtime", default_source: ordinary.source,
    resolved_effort: set ? level : ordinary.resolved_effort,
    source: set ? "user_planning_default" : ordinary.source === "template" ? "template" : ordinary.source === "user_default" ? "user_default" : "builtin",
    mode: set ? "explicit" : ordinary.mode }];
}

// Issue #3251: the Codex cell's catalog_default as the mock serves it. The mock returns
// STATIC samples (the server's selection rule is not reimplemented here); a test
// picks one with setMockCodexCatalogSample, and a module reload restores "known".
const MOCK_CODEX_CATALOG_SAMPLES = {
  known: { state: "known", effort: "medium", model: "gpt-6.1-sol", runtime_version: "0.164.0", observed_at: "2026-11-05T09:30:00Z" },
  none: { state: "known", effort: "none", model: "gpt-6.1-sol", runtime_version: "0.164.0", observed_at: "2026-11-05T09:30:00Z" },
  varies: { state: "varies", effort: "medium", model: "gpt-6.1-sol", runtime_version: "0.164.0", observed_at: "2026-11-05T09:30:00Z" },
  unknown: { state: "unknown", effort: null, model: null, runtime_version: null, observed_at: null },
} as const satisfies Record<string, CatalogDefault>;
export type MockCodexCatalogSample = keyof typeof MOCK_CODEX_CATALOG_SAMPLES;
let mockCodexCatalogSample: MockCodexCatalogSample = "known";
export function setMockCodexCatalogSample(sample: MockCodexCatalogSample): void {
  mockCodexCatalogSample = sample;
}

// mySettingsResponse projects the deprecated default_model from the effective-harness
// lane so a stale client still reads a coherent single model, while the two explicit
// lanes remain the stored source of truth.
function mySettingsResponse(): { settings: UserSettings } {
  const lane = effectiveLegacyLane(userSettings.default_harness);
  const projected =
    lane === "codex" ? userSettings.default_codex_model : userSettings.default_claude_model;
  const cross_check_pins: CrossCheckPinDTO[] = (["plan", "code"] as const).flatMap(stage => (["claude", "codex"] as const).map(harness => {
    const pin = userSettings.cross_check_pins?.find(p => p.stage === stage && p.harness === harness);
    const model = pin?.model ?? null, effort = pin?.effort ?? null;
    const workerModel = harness === "claude" ? userSettings.default_claude_model ?? mockDefaultClaudeModel()
      : userSettings.default_codex_model ?? "gpt-6.2-sol";
    // An unpinned checker effort is the server's cross-check default, never the worker effort.
    return { stage, harness, model, effort, worker_default_model: workerModel, resolved_model: model ?? workerModel,
      resolved_effort: effort ?? "high", model_source: model === null ? "worker default" : "pin",
      effort_source: effort === null ? "cross-check default" : "pin", active: true };
  }));
  // PRD #3245: both judge cells through the one mock resolver (pinned to the server's by
  // fixtures/model-settings/judge.json), from the stored user lanes and instance values.
  const judge_models = mockJudgeModelCells(
    { claude: userSettings.judge_model, codex: userSettings.codex_judge_model },
    { claude: appSettings.judge_model, codex: appSettings.codex_judge_model },
  );
  // PRD #3248: both summary cells through the mock summary resolver (pinned by
  // fixtures/model-settings/summary.json). The instance Codex tier is read only if the
  // mock's admin settings carry it; otherwise it is unset.
  const summary_models = mockSummaryModelCells(
    { claude: userSettings.summary_model, codex: userSettings.codex_summary_model },
    { claude: appSettings.summary_model, codex: appSettings.codex_summary_model },
  );
  const task_review_models = mockTaskReviewModelCells(userSettings.task_review_model, userSettings.codex_task_review_model);
  const effort_settings = [
    mockEffortCell("claude", userSettings.default_effort),
    { ...mockEffortCell("codex", userSettings.default_codex_effort), catalog_default: { ...MOCK_CODEX_CATALOG_SAMPLES[mockCodexCatalogSample] } },
  ];
  const leadEfforts = state.session ? mockLeadTemplateEfforts() : { claude: null, codex: null };
  const leadPins = mockLeadModelPins();
  const planning_models = [...mockPlanningModelCells(userSettings.planning_claude_model, userSettings.default_claude_model, "claude", leadPins.claude), ...mockPlanningModelCells(userSettings.planning_codex_model, userSettings.default_codex_model, "codex", leadPins.codex)];
  const planning_efforts = [...mockPlanningEffortCells(userSettings.planning_claude_effort, userSettings.default_effort, "claude", leadEfforts.claude), ...mockPlanningEffortCells(userSettings.planning_codex_effort, userSettings.default_codex_effort, "codex", leadEfforts.codex)];
  const task_review_efforts = mockTaskReviewEffortCells(
    { claude: userSettings.task_review_effort, codex: userSettings.codex_task_review_effort },
    { claude: effort_settings[0], codex: effort_settings[1] },
  );
  // PRD #3522: the reserve lives on the user row (written by setUsageReserve), and the
  // server's GET /me/settings reads it from there, so project it from the session user.
  const me = state.session;
  const reserve = me
    ? { weekly_reserve_pct: me.weekly_reserve_pct ?? null, weekly_reserve_pause_running: me.weekly_reserve_pause_running ?? true }
    : {};
  // PRD #4320: the Claude source selection lives with the mock providers (not the persisted
  // settings blob) so it can never outlive the in-memory provider list it points into.
  const claude_provider_id = mockClaudeProviderId();
  const codex_provider_id = mockCodexProviderId();
  const effective_sidebar_motion = userSettings.sidebar_motion ?? DEFAULT_SIDEBAR_MOTION;
  return { settings: { ...userSettings, ...reserve, claude_provider_id, codex_provider_id, effective_sidebar_motion, cross_check_pins, judge_models, summary_models, task_review_models, task_review_efforts, effort_settings, planning_models, planning_efforts,
    planning_claude_model: userSettings.planning_claude_model ?? null,
    planning_claude_effort: userSettings.planning_claude_effort ?? null,
    planning_codex_model: userSettings.planning_codex_model ?? null,
    planning_codex_effort: userSettings.planning_codex_effort ?? null,
    default_model: projected ?? null } };
}

export let appSettings: AppSettings = loadedSettings.appSettings;
// PRD #685: whether a logo asset exists for each slot. The demo tracks only
// presence (a bool), never bytes — mirroring how the public /api/branding read
// exposes app_logo_present/brand_logo_present. Fresh install: neither uploaded.
const brandingAssets: { app: boolean; brand: boolean } = { app: false, brand: false };
// Slack secret tokens (PRD #25) are write-only: the demo tracks only whether one
// is configured, never a value, mirroring the real API's `secrets` map. There is
// no ENV overlay in the demo, so every key's source is db/default.
const slackSecrets: Record<string, boolean> = { slack_bot_token: false, slack_app_token: false };

// The `slack-linked` demo scenario (`/settings?mock=slack-linked`, PRD #4850) gives the
// member a confirmed Slack link on a connected workspace, so Settings → Notifications has
// live controls (class pings, quiet hours) in the demo. It models only the member's own
// view: the admin slack_status below stays "disabled".
const slackLinkedDemo = mockScenario() === "slack-linked";

// The current user's Slack linking state (PRD #25 M3). The demo starts unlinked;
// setting an override moves it to "pending" (a real deployment would then DM the
// target a Confirm card), and there is no inbound socket here to confirm it.
let slackLink: Omit<SlackLink, "state" | "workspace"> = slackLinkedDemo
  ? { member_id: null, notify: true, resolved_id: "U0DEMO4850", confirmed: true }
  : { member_id: null, notify: true, resolved_id: null, confirmed: false };

// slackLinkResponse derives the state field the real API returns, so the mock and
// the server never disagree on how member_id/resolved_id/confirmed map to a state.
// workspace mirrors the admin slack_status: the demo has no real socket, so Slack
// is always "disabled" (see settingsResponse), which maps to "unconfigured" here,
// except in the slack-linked scenario above.
function slackLinkResponse(): { slack: SlackLink } {
  const state: SlackLink["state"] = !slackLink.resolved_id
    ? "unlinked"
    : slackLink.confirmed
      ? "confirmed"
      : "pending";
  return { slack: { ...slackLink, state, workspace: slackLinkedDemo ? "connected" : "unconfigured" } };
}

// The demo member's Slack time zone, reported by Slack once the link is confirmed. Like the
// server's fence, the zone counts only for a confirmed link; otherwise quiet hours are read
// in UTC and the prefs say so (tz_source "utc_fallback").
const MOCK_SLACK_TZ = "Europe/Bucharest";
function slackPrefsZone(): Pick<SlackNotifyPrefs, "tz" | "tz_source"> {
  return slackLink.confirmed && slackLink.resolved_id
    ? { tz: MOCK_SLACK_TZ, tz_source: "slack" }
    : { tz: "UTC", tz_source: "utc_fallback" };
}

// The current user's Slack ping preferences (PRD #4849): every class pings, no quiet hours
// and no daily digest (digest_at null, #4850 M2) until changed. The slack-linked scenario
// starts with the PRD's example window. slackPrefsAllowed mirrors the server's validation per
// class: only Automation accepts "digest_only", and only while a digest time is set (the
// pairing check in setMySlackPrefs). The zone is not stored here: every response derives it
// from the link (slackPrefsZone).
let slackPrefs: Omit<SlackNotifyPrefs, "tz" | "tz_source"> = {
  outcome: "ping",
  progress: "ping",
  health: "ping",
  automation: "ping",
  quiet_start: slackLinkedDemo ? "22:00" : "",
  quiet_end: slackLinkedDemo ? "08:00" : "",
  decisions_respect_quiet: false,
  digest_at: null,
  show_run_details: false,
};
const slackPrefsResponse = (): SlackNotifyPrefs => ({ ...slackPrefs, ...slackPrefsZone() });
const slackPrefsAllowed: Record<"outcome" | "progress" | "health" | "automation", readonly string[]> = {
  outcome: ["ping", "card_only"],
  progress: ["ping", "card_only"],
  health: ["ping", "card_only"],
  automation: ["ping", "off", "digest_only"],
};

// The server's "HH:MM" rule for a quiet time: exactly two digits, a colon, two digits,
// 00:00 to 23:59 ("7:00", "24:00" and "22:00:00" are refused).
const isQuietClock = (v: string) => /^([01]\d|2[0-3]):[0-5]\d$/.test(v);

// The handler's slackDigestParams message for a digest_at that is neither null, "" nor a time.
const SLACK_DIGEST_AT_BAD = "digest_at must be a time as HH:MM, from 00:00 to 23:59, or null to turn the daily digest off";

// slackQuietError mirrors the handler's slackQuietParams messages, in its order, for a body
// that names at least one of the two times. "" = valid.
function slackQuietError(start: string | undefined, end: string | undefined): string {
  if (start === undefined || end === undefined) return "quiet_start and quiet_end must be sent together";
  if (start === "" && end === "") return "";
  if ((start === "") !== (end === "")) {
    return "quiet_start and quiet_end must both be times, or both empty to turn quiet hours off";
  }
  if (!isQuietClock(start)) return "quiet_start must be a time as HH:MM, from 00:00 to 23:59";
  if (!isQuietClock(end)) return "quiet_end must be a time as HH:MM, from 00:00 to 23:59";
  if (start === end) return "quiet_start and quiet_end must be different times";
  return "";
}

// PRD #4212 worker settings the demo lets an admin reset. A key reads "db" once it holds a
// non-default value or was saved explicitly, else "default" (the demo has no env overlay).
const EPHEMERAL_WORKER_KEYS = new Set(["ephemeral_max_per_user", "ephemeral_default_size", "hosted_default_size", "ephemeral_lease"]);
const explicitWorkerKeys = new Set<string>();

/**
 * The default-size settings keys whose STORED value is the size `name`, sorted by key, as
 * the api's delete guard reads app_settings (PRD #4213): a key at its compiled-in default and
 * never saved is not stored, so it names nothing.
 */
export function mockStoredSizeSettings(name: string): string[] {
  return (["ephemeral_default_size", "hosted_default_size"] as const).filter((key) => {
    const stored = explicitWorkerKeys.has(key) || appSettings[key] !== SEED_APP_SETTINGS[key];
    return stored && (appSettings[key] ?? "").trim() === name;
  });
}

// settingsResponse builds the admin SettingsResponse from the mock's current
// state: readable non-secret values, per-secret configured flags, and per-key
// sources (all db/default — the demo has no ENV overlay).
function settingsResponse(): SettingsResponse {
  const sources: Record<string, SettingSource> = {};
  for (const key of Object.keys(appSettings)) sources[key] = "db";
  for (const key of Object.keys(slackSecrets)) sources[key] = slackSecrets[key] ? "db" : "default";
  // An empty judge_model is the explicit reset (PRD #3245): the response reports the
  // built-in as the effective value with source "default", like the server.
  const effective: AppSettings = { ...appSettings };
  for (const key of EPHEMERAL_WORKER_KEYS) {
    const def = SEED_APP_SETTINGS[key as keyof AppSettings];
    sources[key] = explicitWorkerKeys.has(key) || appSettings[key as keyof AppSettings] !== def ? "db" : "default";
  }
  if (appSettings.judge_model.trim() === "") {
    effective.judge_model = MOCK_JUDGE_BUILTINS.claude;
    sources.judge_model = "default";
  }
  if (appSettings.codex_judge_model.trim() === "") {
    effective.codex_judge_model = MOCK_JUDGE_BUILTINS.codex;
    sources.codex_judge_model = "default";
  }
  // The summary keys follow the same reset contract (PRD #3248).
  if (appSettings.summary_model.trim() === "") {
    effective.summary_model = MOCK_SUMMARY_BUILTINS.claude;
    sources.summary_model = "default";
  }
  if ((appSettings.codex_summary_model ?? "").trim() === "") {
    effective.codex_summary_model = MOCK_SUMMARY_BUILTINS.codex;
    sources.codex_summary_model = "default";
  }
  // The demo has no real socket, so Slack is always "disabled" here.
  return {
    unprotected_users: state.vaultMode === "unprotected" ? 1 : 0,
    settings: effective,
    secrets: { ...slackSecrets },
    sources,
    defaults: {
      ...SEED_APP_SETTINGS,
      judge_model: MOCK_JUDGE_BUILTINS.claude,
      codex_judge_model: MOCK_JUDGE_BUILTINS.codex,
      summary_model: MOCK_SUMMARY_BUILTINS.claude,
      codex_summary_model: MOCK_SUMMARY_BUILTINS.codex,
    },
    slack_status: "disabled",
    oidc_status: oidcDemo().oidcStatus,
    oidc_provider_name: oidcDemo().providerName,
  };
}

// Shared session/status projection; wrapper absence does not determine mode.
function mockVaultStatus(): VaultStatus {
  return {
    ...mockVaultMaterial(oidcDemo().passwordless),
    policy: appSettings.vault_policy === "optional" ? "optional" : "required",
  };
}

// Project mode and lock state from one status observation for both admin meters.
export function mockVaultRateFields(userId: string) {
  if (userId !== state.session?.id) return {};
  const vault = mockVaultStatus();
  return { vault_mode: vault.mode, vault_locked: vault.mode === "protected" && !vault.unlocked };
}

// sessionBody is the auth/session bootstrap payload: the signed-in user, the
// current instance labels (PRD #19 M2, PRD #764: the single `uzi` label and the
// autopilot label), and the resolved `appearance` object (PRD #1167 "Lights on" m2),
// mirroring the real API so the mocked SPA resolves it the same way.
export function sessionBody() {
  // PRD #1167 "Lights on" m2: resolve the appearance from the raw user overrides
  // against the instance defaults, using the SAME chain (theme.resolveAppearance) the
  // server and the SPA use — a valid override wins, else the instance default, else the
  // compiled fallback, polarity-aware for the theme slots.
  const overrides = {
    mode: userSettings.appearance_mode,
    light: userSettings.light_theme,
    dark: userSettings.dark_theme,
    typeface: userSettings.typeface,
  };
  const defaults = {
    mode: appSettings.default_appearance_mode,
    light: appSettings.default_light_theme,
    dark: appSettings.default_dark_theme,
    typeface: appSettings.default_typeface,
  };
  const resolved = resolveAppearance(overrides, defaults);
  return {
    user: requireSession(),
    uzi_label: appSettings.uzi_label,
    autopilot_label: appSettings.autopilot_label,
    appearance: {
      mode: resolved.mode,
      light_theme: resolved.light,
      dark_theme: resolved.dark,
      typeface: resolved.typeface,
      sidebar_motion: userSettings.sidebar_motion ?? DEFAULT_SIDEBAR_MOTION,
      overrides: {
        mode: userSettings.appearance_mode,
        light_theme: userSettings.light_theme,
        dark_theme: userSettings.dark_theme,
        typeface: userSettings.typeface,
        sidebar_motion: userSettings.sidebar_motion ?? null,
      },
      defaults: {
        mode: appSettings.default_appearance_mode,
        light_theme: appSettings.default_light_theme,
        dark_theme: appSettings.default_dark_theme,
        typeface: appSettings.default_typeface,
        sidebar_motion: DEFAULT_SIDEBAR_MOTION,
      },
    },
    // Deprecated single-theme trio (PRD #21), derived from the resolved appearance so
    // the pre-m2 picker stays coherent: `theme` is the resolved slot for the resolved
    // mode (system falls to the dark slot), `theme_override` is the raw legacy override,
    // and `default_theme` is the legacy-chained instance dark default.
    theme: resolved.mode === "light" ? resolved.light : resolved.dark,
    theme_override: userSettings.theme,
    default_theme: resolveAppearance(
      {},
      { dark: appSettings.default_dark_theme || appSettings.default_theme },
    ).dark,
    vault: mockVaultStatus(),
    has_password: !oidcDemo().passwordless,
    // Judge consent (PRD #69 M4), resolved exactly like the server: enforced only when
    // BOTH the kill-switch and enforce-all are on (Gate-2-wins), and the effective model
    // is the Claude lane of the shared mock judge resolver (PRD #3245), like auth.go.
    judge_enforced_by_admin: appSettings.judge_enabled === "true" && appSettings.judge_enforce_all === "true",
    effective_judge_model: resolveMockJudgeModel("claude", userSettings.judge_model, appSettings.judge_model).model,
  };
}

function recordedEffectiveScenario(): RecordedEffectiveScenario {
  const name = ({ "codex-only": "codexOnly", "overflow-codex-default": "overflowCodexDefault", "planning-pair": "planning", "planning-codex-pair": "planningCodex" } as Record<string, string>)[mockScenario()] ?? "default";
  const found = RECORDED_EFFECTIVE_SCENARIOS.find(s => s.name === name);
  if (!found) throw new Error(`no recorded effective-settings scenario ${name}`);
  return found;
}

// PRD #3257: the recordings are all taken with "Judge runs on" unset, so the stored choice is
// applied at response time, exactly as effective_settings.go derives it: an explicit choice is a
// user_default judge_harness, and the other lane's judge_model cell gains the not_used note.
// With the setting unset the recording is served unchanged.
function withJudgeRunsOn(view: EffectiveSettings, runsOn: Harness | null | undefined): EffectiveSettings {
  if (!runsOn) return view;
  view.judge_harness = { value: runsOn, source: "user_default", fixed_at: "create", notes: [] };
  view.models = view.models.map(c =>
    c.setting === "judge_model" && c.harness !== runsOn && !c.notes.includes("not_used")
      ? { ...c, notes: [...c.notes, "not_used"] }
      : c,
  );
  return view;
}

// Issue #3258 N3: the recordings carry no lead-template effort, so the delivered mock lead
// template's effort is applied at response time, mirroring how leadEffortSettingCell derives it: when
// the owner's preference for the harness is NULL or blank, the worker_effort cell resolves to the
// template's level with source template, and its default names the template. The demo ships no
// lead row, so without a delivered lead template effort the recording is served unchanged. The
// extra `c.effort === null` check only keeps a recorded stored preference authoritative.
function withLeadTemplateEffort(view: EffectiveSettings, efforts: { claude: string | null; codex: string | null }, prefs: { claude: unknown; codex: unknown }): EffectiveSettings {
  view.efforts = view.efforts.map(c => {
    if (c.setting !== "worker_effort") return c;
    const h = c.harness as "claude" | "codex";
    const level = efforts[h];
    if (!level) return c;
    const next = { ...c, default_effort: level, default_source: "template" };
    const pref = prefs[h];
    if (c.effort === null && (pref === null || pref === undefined || (typeof pref === "string" && pref.trim() === ""))) {
      return { ...next, resolved_effort: level, source: "template", mode: "explicit" as const };
    }
    return next;
  });
  // Planning inherits the resolved run effort, including the template tier, unless pinned.
  view.efforts = view.efforts.map(c => {
    if (c.setting !== "planning_effort") return c;
    const h = c.harness as "claude" | "codex";
    const ordinary = view.efforts.find(o => o.setting === "worker_effort" && o.harness === h);
    if (!efforts[h] || !ordinary) return c;
    const next = { ...c, default_effort: ordinary.resolved_effort ?? "runtime", default_source: ordinary.source };
    return c.effort === null
      ? { ...next, resolved_effort: ordinary.resolved_effort, source: ordinary.source, mode: ordinary.mode }
      : next;
  });
  return view;
}

// Apply only saved fields to their own harness. Null inherits the recorded worker
// resolution unless an explicit ordinary user preference governs that lane.
function withPlanning(view: EffectiveSettings): EffectiveSettings {
  for (const harness of ["claude", "codex"] as const) {
    const model = userSettings[`planning_${harness}_model`], effort = userSettings[`planning_${harness}_effort`];
    if (model !== undefined) {
      const lane = userSettings[`default_${harness}_model`];
      const [m] = mockPlanningModelCells(model, lane, harness, mockLeadModelPins()[harness]);
      const inherited = lane != null ? m : view.models.find(c => c.setting === "worker_model" && c.harness === harness) ?? m;
      const resolved = model === null ? inherited : m;
      view.models = view.models.map(c => c.setting !== "planning_model" || c.harness !== harness ? c
        : { ...c, model: m.model, resolved_model: resolved.resolved_model, source: resolved.source });
    }
    if (effort !== undefined) {
      const lane = harness === "claude" ? userSettings.default_effort : userSettings.default_codex_effort;
      const [e] = mockPlanningEffortCells(effort, lane, harness, mockLeadTemplateEfforts()[harness]);
      const inherited = lane != null ? e : view.efforts.find(c => c.setting === "worker_effort" && c.harness === harness) ?? e;
      const resolved = effort === null ? inherited : e;
      view.efforts = view.efforts.map(c => c.setting !== "planning_effort" || c.harness !== harness ? c
        : { ...c, effort: e.effort, resolved_effort: resolved.resolved_effort, source: resolved.source, mode: resolved.mode });
    }
  }
  return view;
}

// Absent and null request members mean the same choice, so key on the normalized five members.
function previewRequestKey(r: StartPreviewRequest): string {
  const o = r.credential_override;
  return JSON.stringify([r.harness ?? null, o?.mode ?? null, o?.secret_id ?? null, r.model ?? null, r.effort ?? null]);
}

// A draft's absent and null harness and model mean the same choice, but an absent
// credential_override (as stored) and an explicit null (inherit, which a fire threads as an
// override) do not: the corpus records different answers for them, so the key keeps them apart.
// A saved schedule (schedule_id) is never recorded, so it falls through to the scenario's default case.
function scheduleRequestKey(r: ScheduleSettingsPreviewRequest): string {
  const o = r.credential_override;
  const override = o === undefined ? "absent" : o === null ? "null" : [o.mode, o.secret_id ?? null];
  return JSON.stringify([r.target ?? null, r.harness ?? null, r.model ?? null, r.override_subagent_model ?? false, override]);
}

// stageSettingsPatch applies a PUT /me/settings-style patch to a COPY of `base`: only the
// fields present in the body, mirroring the real handler so a theme-only save never clears
// the model and vice versa. It throws the first ApiError and never touches `base`, so a
// caller commits only after every field validates (the real handler's validate-all-then-write
// ordering). Shared by putMySettings and putMyModelSettings, so both accept and reject alike.
function stageSettingsPatch(base: UserSettings, patch: UserSettingsPatch): UserSettings {
  let next = { ...base };
  if ("vault_auto_reunlock" in patch) {
    if (typeof patch.vault_auto_reunlock !== "boolean") throw new ApiError(400, "vault_auto_reunlock must be boolean");
    next.vault_auto_reunlock = patch.vault_auto_reunlock;
  }
  if ("cross_check_pins" in patch) {
    const list: unknown = patch.cross_check_pins;
    if (!Array.isArray(list) || list.length > 4) throw new ApiError(400, "cross_check_pins: expected at most four cells");
    const pins = (base.cross_check_pins ?? []).map(p => ({ ...p }));
    const seen = new Set<string>();
    for (const raw of list) {
      if (!raw || typeof raw !== "object" || Array.isArray(raw)) throw new ApiError(400, "cross_check_pins: invalid cell");
      const cell = raw as Record<string, unknown>;
      const name = `cross_check_pins[${cell.stage}/${cell.harness}]`;
      if ((cell.stage !== "plan" && cell.stage !== "code") || (cell.harness !== "claude" && cell.harness !== "codex"))
        throw new ApiError(400, `${name}: invalid stage/harness`);
      if (Object.keys(cell).some(k => !["stage", "harness", "model", "effort"].includes(k)))
        throw new ApiError(400, `${name}: unknown field`);
      const harness: Harness = cell.harness;
      const stage = cell.stage;
      const key = `${stage}/${harness}`;
      if (seen.has(key)) throw new ApiError(400, `${name}: duplicate cell`);
      seen.add(key);
      const previous = pins.find(p => p.stage === stage && p.harness === harness);
      const pin: CrossCheckPinDTO = previous ?? { stage, harness, model: null, effort: null, worker_default_model: null, resolved_model: null, resolved_effort: "medium", model_source: "worker default", effort_source: "worker default", active: true };
      for (const field of ["model", "effort"] as const) {
        if (!(field in cell)) continue;
        const value = cell[field];
        if (value !== null && typeof value !== "string") throw new ApiError(400, `${name}.${field}: expected string or null`);
        const normalized = typeof value === "string" ? normalizeCheckerValue(value) : "";
        const warning = field === "model" ? checkerModelWarning(normalized, harness)
          : normalized && !["low", "medium", "high", "xhigh", "max"].includes(normalized) ? "invalid effort" : "";
        if (warning) throw new ApiError(400, `${name}.${field}: ${warning}`);
        pin[field] = normalized || null;
      }
      if (!previous && ("model" in cell || "effort" in cell)) pins.push(pin);
    }
    next.cross_check_pins = pins;
  }
  if (patch.default_model !== undefined) {
    // PRD #1551 D3: the deprecated legacy field is bridged to the effective-harness
    // lane, never stored on its own. The effective harness is the pin supplied in
    // THIS patch when present, else the stored pin (resolved through D11). A value that
    // conflicts with an explicit lane sent in the same body is a 400, and the same
    // cross-vocabulary rule as the explicit lane applies. New clients never send this.
    const pin = patch.default_harness !== undefined ? patch.default_harness : base.default_harness;
    const lane = effectiveLegacyLane(pin);
    const trimmed = patch.default_model?.trim() ?? "";
    const val = trimmed === "" ? null : trimmed;
    if (lane === "codex") {
      if (val !== null && KNOWN_CLAUDE_ALIASES.includes(val)) {
        throw new ApiError(400, "default_codex_model: a Claude model is not valid for the Codex lane");
      }
      if (patch.default_codex_model !== undefined && (patch.default_codex_model?.trim() || null) !== val) {
        throw new ApiError(400, "default_model conflicts with default_codex_model");
      }
      next = { ...next, default_codex_model: val };
    } else {
      if (val !== null && CODEX_ROLE_MODELS.includes(val)) {
        throw new ApiError(400, "default_claude_model: a Codex model is not valid for the Claude lane");
      }
      if (patch.default_claude_model !== undefined && (patch.default_claude_model?.trim() || null) !== val) {
        throw new ApiError(400, "default_model conflicts with default_claude_model");
      }
      next = { ...next, default_claude_model: val };
    }
  }
  if (patch.default_claude_model !== undefined) {
    // Blank clears to inherit (null); every known Codex role id is rejected here
    // (cross-vocabulary 400). Other custom Claude ids remain accepted.
    const trimmed = patch.default_claude_model?.trim() ?? "";
    const val = trimmed === "" ? null : trimmed;
    if (val !== null && CODEX_ROLE_MODELS.includes(val)) {
      throw new ApiError(400, "default_claude_model: a Codex model is not valid for the Claude lane");
    }
    next = { ...next, default_claude_model: val };
  }
  if (patch.default_codex_model !== undefined) {
    // PRD #1551 M1/D3/D5: blank clears to inherit (null); a known Claude alias is
    // rejected here (cross-vocabulary 400). Unlike the other lanes the Codex lane
    // accepts a custom id, so any non-Claude-alias id is stored as given.
    const trimmed = patch.default_codex_model?.trim() ?? "";
    const val = trimmed === "" ? null : trimmed;
    if (val !== null && KNOWN_CLAUDE_ALIASES.includes(val)) {
      throw new ApiError(400, "default_codex_model: a Claude model is not valid for the Codex lane");
    }
    if (val !== null && /\s/u.test(val)) {
      throw new ApiError(400, "default_codex_model: model must be a single token with no spaces");
    }
    next = { ...next, default_codex_model: val };
  }
  if (patch.default_effort !== undefined) {
    next = { ...next, default_effort: mockDefaultEffort(patch.default_effort) };
  }
  if (patch.default_codex_effort !== undefined) {
    next = { ...next, default_codex_effort: mockDefaultEffort(patch.default_codex_effort) };
  }
  // PRD #3252: absent keeps, null/blank clears. Both validate before `next` is committed,
  // so a bad field writes nothing.
  if (patch.planning_codex_model !== undefined) next = { ...next, planning_codex_model: mockPlanningModel(patch.planning_codex_model, "codex") };
  if (patch.planning_codex_effort !== undefined) next = { ...next, planning_codex_effort: mockPlanningEffort(patch.planning_codex_effort, "codex") };
  if (patch.planning_claude_model !== undefined) {
    next = { ...next, planning_claude_model: mockPlanningModel(patch.planning_claude_model) };
  }
  if (patch.planning_claude_effort !== undefined) {
    next = { ...next, planning_claude_effort: mockPlanningEffort(patch.planning_claude_effort) };
  }
  if (patch.judge_model !== undefined) {
    // Blank clears to inherit; otherwise validateClaudeJudgeModel's ValidateClaudeLaneModel
    // (the byte cap, no control/format characters or whitespace, no Codex role id, PRD #3245).
    const trimmed = patch.judge_model?.trim() ?? "";
    const modelError = trimmed === "" ? "" : claudeReviewModelError(trimmed);
    if (modelError !== "") throw new ApiError(400, `judge_model: ${modelError}`);
    next = { ...next, judge_model: trimmed === "" ? null : trimmed };
  }
  if (patch.codex_judge_model !== undefined) {
    // PRD #3245: blank clears to inherit; otherwise a curated Codex id only, mirroring
    // the server's validateCodexJudgeModel.
    const trimmed = patch.codex_judge_model?.trim() ?? "";
    if (trimmed !== "" && !CODEX_CURATED_MODELS.includes(trimmed)) {
      throw new ApiError(400, `codex_judge_model: "${trimmed}" is not a supported Codex model`);
    }
    next = { ...next, codex_judge_model: trimmed === "" ? null : trimmed };
  }
  if (patch.summary_model !== undefined) {
    // Same rules as judge_model (PRD #362 M2, PRD #3248): the server's Claude-lane validator.
    const trimmed = patch.summary_model?.trim() ?? "";
    const modelError = trimmed === "" ? "" : claudeReviewModelError(trimmed);
    if (modelError !== "") throw new ApiError(400, `summary_model: ${modelError}`);
    next = { ...next, summary_model: trimmed === "" ? null : trimmed };
  }
  if (patch.codex_summary_model !== undefined) {
    // PRD #3248: blank clears to inherit; otherwise a Codex role id only, mirroring the
    // server's validateCodexSummaryModel.
    const trimmed = patch.codex_summary_model?.trim() ?? "";
    if (trimmed !== "" && !CODEX_ROLE_MODELS.includes(trimmed)) {
      throw new ApiError(400, `codex_summary_model: "${trimmed}" is not a supported Codex model`);
    }
    next = { ...next, codex_summary_model: trimmed === "" ? null : trimmed };
  }
  if (patch.task_review_model !== undefined) {
    // PRD #1570: blank clears to the built-in; the Claude lane refuses a Codex role id,
    // mirroring the server's Claude-lane validator.
    const trimmed = patch.task_review_model?.trim() ?? "";
    const modelError = trimmed === "" ? "" : claudeReviewModelError(trimmed);
    if (modelError !== "") {
      throw new ApiError(400, `task_review_model: ${modelError}`);
    }
    next = { ...next, task_review_model: trimmed === "" ? null : trimmed };
  }
  if (patch.codex_task_review_model !== undefined) {
    const trimmed = patch.codex_task_review_model?.trim() ?? "";
    if (trimmed !== "" && !CODEX_ROLE_MODELS.includes(trimmed)) {
      throw new ApiError(400, `codex_task_review_model: "${trimmed}" is not a supported Codex model`);
    }
    next = { ...next, codex_task_review_model: trimmed === "" ? null : trimmed };
  }
  if (patch.task_review_effort !== undefined) {
    next = { ...next, task_review_effort: mockTaskReviewEffort(patch.task_review_effort, "task_review_effort") };
  }
  if (patch.codex_task_review_effort !== undefined) {
    next = { ...next, codex_task_review_effort: mockTaskReviewEffort(patch.codex_task_review_effort, "codex_task_review_effort") };
  }
  if (patch.theme !== undefined) {
    const t = patch.theme?.trim() ?? "";
    if (t !== "" && !isTheme(t)) throw new ApiError(400, `unknown theme: "${t}"`);
    // PRD #1167 "Lights on" m2: a valid legacy theme value also FOLDS into the
    // appearance columns — it sets the matching-polarity slot AND pins appearance_mode
    // to that polarity, mirroring the Go legacy mapping. Any explicit appearance_* field
    // in the same PUT wins, because those are applied AFTER this block below. An empty
    // value clears the legacy override AND the migrated appearance override (mode +
    // dark slot), mirroring the server's legacy-reset coherence.
    if (t === "") {
      next = { ...next, theme: null, appearance_mode: null, dark_theme: null };
    } else {
      const polarity = THEME_POLARITY[t as Theme];
      next = {
        ...next,
        theme: t,
        appearance_mode: polarity,
        ...(polarity === "light" ? { light_theme: t } : { dark_theme: t }),
      };
    }
  }
  // PRD #1167 "Lights on" m2: the four raw appearance overrides. Tri-state like the rest
  // of the patch — absent leaves the field, present-null clears it back to inherit, and a
  // value is validated (polarity-aware for the theme slots) then set. Applied AFTER the
  // legacy theme fold above, so an explicit field wins when both are sent in one PUT.
  if (patch.appearance_mode !== undefined) {
    if (patch.appearance_mode !== null && !isAppearanceMode(patch.appearance_mode)) {
      throw new ApiError(400, "appearance_mode: must be one of system, light, dark");
    }
    next = { ...next, appearance_mode: patch.appearance_mode };
  }
  if (patch.light_theme !== undefined) {
    if (patch.light_theme !== null && !isLightTheme(patch.light_theme)) {
      throw new ApiError(400, "light_theme: must be a light theme");
    }
    next = { ...next, light_theme: patch.light_theme };
  }
  if (patch.dark_theme !== undefined) {
    if (patch.dark_theme !== null && !isDarkTheme(patch.dark_theme)) {
      throw new ApiError(400, "dark_theme: must be a dark theme");
    }
    next = { ...next, dark_theme: patch.dark_theme };
  }
  if (patch.typeface !== undefined) {
    if (patch.typeface !== null && !isTypeface(patch.typeface)) {
      throw new ApiError(400, "typeface: must be one of system, plex");
    }
    next = { ...next, typeface: patch.typeface };
  }
  if (patch.sidebar_motion !== undefined) {
    // Tri-state: true/false sets, null clears back to inherit; anything else is a 400.
    if (patch.sidebar_motion !== null && typeof patch.sidebar_motion !== "boolean") {
      throw new ApiError(400, "sidebar_motion: must be a boolean or null");
    }
    next = { ...next, sidebar_motion: patch.sidebar_motion };
  }
  if (patch.sidebar_token_ids !== undefined) {
    // Whole-set replace, mirroring how the real handler would treat a list
    // value; null clears back to default-only. Ids are stored as given — a
    // stale id (deleted token) is harmless, it just matches nothing.
    next = { ...next, sidebar_token_ids: patch.sidebar_token_ids ?? [] };
  }
  if (patch.sidebar_codex_account_ids !== undefined) {
    // Whole-set replace, mirroring the real handler; null clears back to default-only.
    // The Codex sibling of sidebar_token_ids (PRD #1209 M3).
    next = { ...next, sidebar_codex_account_ids: patch.sidebar_codex_account_ids ?? [] };
  }
  if (patch.mr_rework_enabled !== undefined) {
    // Tri-state (PRD #700 M6): present-false opts out, present-true re-enables,
    // present-null clears back to the default-ON state (stored as null). Mirrors
    // the server treating an absent/null value as ON.
    next = { ...next, mr_rework_enabled: patch.mr_rework_enabled ?? null };
  }
  if (patch.now_summary_enabled !== undefined) {
    // Tri-state like mr_rework_enabled (PRD #2603): null clears back to the default ON.
    next = { ...next, now_summary_enabled: patch.now_summary_enabled ?? null };
  }
  if (patch.default_harness !== undefined) {
    // Tri-state (PRD #1429 M1/D3, review fix M4a): present-null clears to "no
    // preference" (implicit run creation falls through D11); a claude|codex value
    // sets the pin; anything else is a 400 — mirrors the server's validateHarness so
    // Models saves (and their notice text) match the real handler in the demo.
    if (patch.default_harness !== null && patch.default_harness !== "claude" && patch.default_harness !== "codex") {
      throw new ApiError(400, "default_harness: must be one of claude, codex");
    }
    next = { ...next, default_harness: patch.default_harness };
  }
  if (patch.judge_runs_on !== undefined) {
    // Tri-state like default_harness (PRD #3257): null clears to "same as the run"; anything
    // but claude|codex is a 400, as the server's validateJudgeRunsOn.
    if (patch.judge_runs_on !== null && patch.judge_runs_on !== "claude" && patch.judge_runs_on !== "codex") {
      throw new ApiError(400, "invalid judge_runs_on");
    }
    next = { ...next, judge_runs_on: patch.judge_runs_on };
  }
  return next;
}

// PRD #3263: PUT /me/model-settings' closed allowlist, in the server's decode order
// (handler/model_settings.go decodeModelSettingsRequest), so the FIRST error matches the
// real client's flat error/field pair.
const MODEL_SETTINGS_SCALAR_KEYS = [
  "default_claude_model", "default_codex_model", "default_effort", "default_codex_effort",
  "judge_model", "codex_judge_model", "summary_model", "codex_summary_model",
  "task_review_model", "codex_task_review_model", "task_review_effort", "codex_task_review_effort",
  "default_harness", "judge_runs_on",
  "planning_claude_model", "planning_claude_effort", "planning_codex_model", "planning_codex_effort",
] as const;
const MODEL_SETTINGS_KEYS: ReadonlySet<string> = new Set([...MODEL_SETTINGS_SCALAR_KEYS, "cross_check_pins"]);

// A one-shot write-failure injection for tests and demos, mirroring the server's failure
// model: "write_failed" is a pre-commit 500 (nothing written), "commit_unknown" the 500 whose
// outcome is unknown (the mock does not apply it), "saved_readback_failed" a durable write whose
// readback failed, and "effective_readback_failed" a 200 without a prediction.
type MockModelSettingsFailure = "write_failed" | "commit_unknown" | "saved_readback_failed" | "effective_readback_failed";
let nextModelSettingsFailure: MockModelSettingsFailure | null = null;
export function failNextMockModelSettingsWrite(failure: MockModelSettingsFailure | null): void {
  nextModelSettingsFailure = failure;
}

// validateModelSettingsBody collects EVERY defect of a PUT /me/model-settings body without
// writing anything: unknown keys first (sorted, at most five, as the server caps them), then each
// scalar through the same stageSettingsPatch validators putMySettings uses, then each pin cell
// member with its stage/harness/member identity.
function validateModelSettingsBody(body: Record<string, unknown>): ModelSettingsFieldError[] {
  const unknown = Object.keys(body).filter((k) => !MODEL_SETTINGS_KEYS.has(k)).sort();
  if (unknown.length > 0) return unknown.slice(0, 5).map((k) => ({ field: k, message: `unknown field ${k}` }));
  const errors: ModelSettingsFieldError[] = [];
  const messageOf = (err: unknown) => (err instanceof ApiError ? err.message : String(err));
  for (const key of MODEL_SETTINGS_SCALAR_KEYS) {
    if (!(key in body)) continue;
    const value = body[key];
    if (value !== null && typeof value !== "string") {
      errors.push({ field: key, message: `${key}: must be a string or null` });
      continue;
    }
    try {
      stageSettingsPatch(userSettings, { [key]: value } as UserSettingsPatch);
    } catch (err) {
      errors.push({ field: key, message: messageOf(err) });
    }
  }
  if ("cross_check_pins" in body) {
    const list = body.cross_check_pins;
    if (!Array.isArray(list) || list.length > 4) {
      errors.push({ field: "cross_check_pins", message: "cross_check_pins: expected at most four cells" });
      return errors;
    }
    const seen = new Set<string>();
    for (const raw of list) {
      if (!raw || typeof raw !== "object" || Array.isArray(raw)) {
        errors.push({ field: "cross_check_pins", message: "cross_check_pins: invalid cell" });
        continue;
      }
      const cell = raw as Record<string, unknown>;
      const name = `cross_check_pins[${String(cell.stage)}/${String(cell.harness)}]`;
      if ((cell.stage !== "plan" && cell.stage !== "code") || (cell.harness !== "claude" && cell.harness !== "codex")) {
        errors.push({ field: "cross_check_pins", message: `${name}: invalid stage/harness` });
        continue;
      }
      const stage = cell.stage, harness: Harness = cell.harness;
      if (Object.keys(cell).some((k) => !["stage", "harness", "model", "effort"].includes(k))) {
        errors.push({ field: "cross_check_pins", message: `${name}: unknown field`, stage, harness });
        continue;
      }
      if (seen.has(`${stage}/${harness}`)) {
        errors.push({ field: "cross_check_pins", message: `${name}: duplicate cell`, stage, harness });
        continue;
      }
      seen.add(`${stage}/${harness}`);
      for (const member of ["model", "effort"] as const) {
        if (!(member in cell)) continue;
        try {
          stageSettingsPatch(userSettings, { cross_check_pins: [{ stage, harness, [member]: cell[member] as string | null }] });
        } catch (err) {
          errors.push({ field: "cross_check_pins", message: messageOf(err), stage, harness, member });
        }
      }
    }
  }
  return errors;
}

// Mirrors the server's BothHarnessesUsable gate on the plan/code cross-check toggles
// (PRD #4574 M2): each half follows its lane decision. A selected usable provider source makes
// the engine usable (even with no vendor credential); a selected but unusable source refuses
// (even when the vendor credential is usable); with no selected source the vendor credential
// decides. Since #4762 there is no stricter Codex-half rule: a selected Claude source with no
// Codex source no longer refuses the Codex half, the vendor Codex credential decides (the Claude
// half is unchanged, so an unusable or missing Claude side still refuses).
function bothHarnessesUsable(): boolean {
  const half = (engine: "claude" | "codex", vendorUsable: boolean): boolean => {
    const source = mockSelectedSourceState(engine);
    if (source === "none") return vendorUsable;
    return source === "usable";
  };
  return half("claude", hasAnthropicToken(secrets)) &&
    half("codex", isCodexUsable(secrets, userSettings.codex_account_mode));
}

// PRD #3254 M3: serve the recorded preview for this demo scenario. An unrecorded
// draft gets the plain case for its target, or the scenario's first preview.
export async function previewRecordedScheduleSettings(body: ScheduleSettingsPreviewRequest): Promise<ScheduleSettingsPreview> {
  requireSession();
  const key = scheduleRequestKey(body);
  const previews = recordedEffectiveScenario().schedule_previews;
  const hit = previews.find(p => scheduleRequestKey(p.request) === key)
    ?? previews.find(p => scheduleRequestKey(p.request) === scheduleRequestKey({ target: body.target }))
    ?? previews[0];
  return delay(structuredClone(hit.response), 60);
}

export const settingsApi = {
  vaultStatus: async () => delay(mockVaultStatus(), 40),
  vaultDisable: async (): Promise<VaultDisableResponse> => {
    const vault = mockVaultStatus();
    if (vault.policy === "required") throw new ApiError(403, "instance policy requires credential protection");
    if (vault.mode === "protected") {
      if (!vault.exists) throw new ApiError(409, "vault is not set up; enable it before disabling protection");
      if (!vault.unlocked) throw new ApiError(409, "vault is locked; unlock before disabling protection");
    }
    state.vaultMode = "unprotected";
    state.vaultExists = false;
    state.vaultUnlocked = false;
    return delay({ mode: "unprotected" }, 150);
  },

  // PRD #685: public branding read. Coerces the string-space settings to the typed
  // (bool) chrome shape and derives the two *_present flags from the tracked assets.
  branding: async () =>
    delay({
      app_logo_mode: appSettings.app_logo_mode,
      app_logo_preset: appSettings.app_logo_preset,
      app_logo_present: brandingAssets.app,
      app_logo_keep_name: appSettings.app_logo_keep_name === "true",
      brand_mode: appSettings.brand_mode,
      brand_company: appSettings.brand_company,
      brand_placement: appSettings.brand_placement,
      brand_plaque: appSettings.brand_plaque === "true",
      brand_logo_present: brandingAssets.brand,
    }),
  // Admin logo upload/delete. The demo enforces the same type allowlist and 256 KiB
  // cap the server does, then records presence (never bytes).
  uploadBrandingLogo: async (slot: string, file: File) => {
    requireSession();
    if (slot !== "app" && slot !== "brand") {
      throw new ApiError(404, "unknown logo slot");
    }
    const allowed = ["image/png", "image/webp", "image/svg+xml"];
    if (!allowed.includes(file.type)) {
      throw new ApiError(400, "logo must be a PNG, WebP or SVG image");
    }
    if (file.size > 262144) {
      throw new ApiError(400, "logo must be at most 262144 bytes");
    }
    brandingAssets[slot] = true;
    await delay(undefined, 40);
  },
  deleteBrandingLogo: async (slot: string) => {
    requireSession();
    if (slot !== "app" && slot !== "brand") {
      throw new ApiError(404, "unknown logo slot");
    }
    brandingAssets[slot] = false;
    return delay({ status: "ok" });
  },
  // ── Admin: instance settings (PRD #19) ───────────────────────────────────────
  // Mirrors the server's Decision 8 validation so the demo surfaces the same
  // rejection messages the real API would.
  getSettings: async () => delay(settingsResponse()),
  // Demo is fully DEK-sealed (no legacy rows), so the admin migration notice is
  // hidden; the wiring is still exercised by the AdminSettings unit test.
  vaultMigration: async () => delay({ master_sealed: 0 }),
  // ── Upstream release check (PRD #836 M5) ─────────────────────────────────────
  // Admin read (RequireAdminRO): the full release-check status backing the Updates
  // card, derived from the persisted facts + the live toggles.
  getReleaseCheck: async () => {
    requireSession();
    return delay({ release_check: releaseCheckStatus() });
  },
  // "Check now" (RequireAdmin): simulate a successful re-check by refreshing the
  // checked-at stamp, then return the refreshed status.
  checkReleaseNow: async () => {
    requireSession();
    releaseCheckFacts.checked_at = new Date().toISOString();
    return delay({ release_check: releaseCheckStatus() });
  },
  // Snooze the escalation banner (RequireAdmin, PRD #836 M6): set the snooze tag to the
  // current latest_tag so subsequent getReleaseCheck reads report banner_snoozed:true,
  // then return the refreshed status — mirroring the server's tag-keyed upsert.
  snoozeReleaseBanner: async () => {
    requireSession();
    releaseBannerSnoozeTag = releaseCheckFacts.latest_tag;
    return delay({ release_check: releaseCheckStatus() });
  },
  updateSettings: async (updates: UpdateSettingsPayload) => {
    // Secret tokens are write-only: validated + recorded as configured, never
    // merged into the readable settings (mirrors the real structural exclusion).
    const nonSecret: Partial<AppSettings> = {};
    for (const [key, raw] of Object.entries(updates)) {
      const value = raw ?? "";
      if (key === "vault_reunlock_days") {
        if (!/^(?:[1-9]|[12][0-9]|30)$/.test(value)) throw new ApiError(400, "vault_reunlock_days must be a canonical integer from 1 to 30");
        nonSecret.vault_reunlock_days = value;
        continue;
      }
      if (key === "vault_policy") {
        if (value !== "optional" && value !== "required") {
          throw new ApiError(400, "vault_policy must be optional or required");
        }
        nonSecret.vault_policy = value;
        continue;
      }
      if (key === "slack_bot_token" || key === "slack_app_token") {
        const prefix = key === "slack_bot_token" ? "xoxb-" : "xapp-";
        if (!value.startsWith(prefix)) {
          throw new ApiError(400, `${key}: token must start with ${prefix}`);
        }
        slackSecrets[key] = true;
        continue;
      }
      // Agent-source config (PRD #602 M5) routes to the dedicated agent-source state,
      // not the readable settings — the card reads it back through getAgentSource.
      if (key === "agent_source_credential") {
        // Write-only secret: an empty value leaves it unchanged; any value marks it
        // configured. Never merged into the readable settings.
        if (value.trim() !== "") agentSource.config.credential_configured = true;
        continue;
      }
      if (key === "agent_source_repo_url") {
        const url = value.trim();
        if (url !== "") {
          // Mirror the server's write-time SSRF-allowlist gate (and its https-only rule).
          let host = "";
          try {
            const parsed = new URL(url);
            if (parsed.protocol !== "https:") throw new Error("scheme");
            host = parsed.hostname;
          } catch {
            throw new ApiError(400, "agent_source_repo_url: must be an https URL");
          }
          if (!mockAllowedAgentSourceHosts.includes(host)) {
            throw new ApiError(400, "URL is not in the agent-source allowlist");
          }
        }
        agentSource.config.url = url;
        if (url === "") {
          // Deconfiguring the source clears its sync history and any staged snapshot
          // — there is nothing left to sync from or review, so the card returns to
          // its clean "never synced / nothing staged" fresh-install shape.
          agentSource.config.enabled = false;
          agentSource.status = {};
          agentSource.staged = null;
        } else if (agentSource.staged) {
          // Keep the staged snapshot's source_url coherent with the configured URL.
          agentSource.staged.source_url = url;
        }
        continue;
      }
      if (key === "agent_source_ref") {
        agentSource.config.ref = value.trim();
        if (agentSource.staged) agentSource.staged.source_ref = value.trim();
        continue;
      }
      if (key === "agent_source_folder") {
        // PRD #702 M1: repo-relative subfolder. Empty resolves to the default
        // (".claude/agents") server-side; a configured value normalizes away a
        // single trailing slash, mirroring the Cache reader.
        const folder = value.trim();
        agentSource.config.folder = folder === "" ? ".claude/agents" : folder.replace(/\/$/, "");
        continue;
      }
      if (key === "agent_source_enabled") {
        if (value !== "true" && value !== "false") {
          throw new ApiError(400, "agent_source_enabled: must be \"true\" or \"false\"");
        }
        agentSource.config.enabled = value === "true";
        continue;
      }
      if (key === "agent_source_interval") {
        const v = value.trim();
        if (v !== "" && !/^\d+(ns|us|µs|ms|s|m|h)$/.test(v)) {
          throw new ApiError(400, "agent_source_interval: must be a Go duration (e.g. 1h)");
        }
        agentSource.config.interval = v || "1h";
        continue;
      }
      // default_theme routes to the theme registry, not the label rules (PRD #21).
      if (key === "default_theme") {
        if (!isTheme(value)) throw new ApiError(400, `default_theme: unknown theme: "${value}"`);
        nonSecret.default_theme = value;
        continue;
      }
      // PRD #1167 "Lights on" m2: the four instance appearance defaults route to the
      // theme registry like default_theme, polarity-aware for the two theme slots.
      if (key === "default_appearance_mode") {
        if (!isAppearanceMode(value)) {
          throw new ApiError(400, "default_appearance_mode: must be one of system, light, dark");
        }
        nonSecret.default_appearance_mode = value;
        continue;
      }
      if (key === "default_light_theme") {
        if (!isLightTheme(value)) {
          throw new ApiError(400, "default_light_theme: must be a light theme");
        }
        nonSecret.default_light_theme = value;
        continue;
      }
      if (key === "default_dark_theme") {
        if (!isDarkTheme(value)) {
          throw new ApiError(400, "default_dark_theme: must be a dark theme");
        }
        nonSecret.default_dark_theme = value;
        continue;
      }
      if (key === "default_typeface") {
        if (!isTypeface(value)) {
          throw new ApiError(400, "default_typeface: must be one of system, plex");
        }
        nonSecret.default_typeface = value;
        continue;
      }
      // slack_enabled / judge_enabled / … are strict bools, not labels — without this
      // arm they would fall through to the label rules and fail open on "yes"/"maybe".
      if (
        key === "slack_enabled" ||
        key === "judge_enabled" ||
        key === "judge_enforce_all" ||
        key === "ephemeral_workers_enabled" ||
        key === "worker_hibernation_enabled" ||
        key === "worker_hibernation_auto" ||
        key === "worker_hibernation_surplus" ||
        key === "now_summary_enabled" ||
        key === "release_check_enabled" ||
        key === "release_check_banner_enabled" ||
        key === "health_enabled" ||
        key === "capability_aware_scheduling" ||
        key === "completion_interlock_rollout" ||
        key === "github_project_sync_enabled"
      ) {
        if (value !== "true" && value !== "false") {
          throw new ApiError(400, `${key}: must be "true" or "false"`);
        }
        (nonSecret as Record<string, string>)[key] = value;
        continue;
      }
      if (key === "worker_hibernation_idle_after") {
        // PRD #4207: mirrors the server's Go time.ParseDuration + 1h..2160h bound: an
        // optional sign (after the server's TrimSpace), then "0" or unit-suffixed components (decimals allowed).
        const units: Record<string, number> = { h: 3600, m: 60, s: 1, ms: 1e-3, us: 1e-6, "µs": 1e-6, ns: 1e-9 };
        const comp = "(\\d+(?:\\.\\d*)?|\\.\\d+)(ns|us|µs|ms|h|m|s)";
        const m0 = new RegExp(`^([-+]?)(0|(?:${comp})+)$`).exec(value.trim());
        if (!m0) {
          throw new ApiError(400, 'worker_hibernation_idle_after: must be a duration like "336h"');
        }
        let seconds = 0;
        for (const m of m0[2].matchAll(new RegExp(comp, "g"))) seconds += Number(m[1]) * units[m[2]];
        if (m0[1] === "-") seconds = -seconds;
        if (seconds < 3600 || seconds > 2160 * 3600) {
          throw new ApiError(400, "worker_hibernation_idle_after: must be between 1h and 2160h");
        }
        nonSecret.worker_hibernation_idle_after = value;
        continue;
      }
      if (key === "worker_hibernation_surplus_idle_after") {
        // PRD #4395: same Go time.ParseDuration subset as idle_after, bounded 15m..336h.
        const units: Record<string, number> = { h: 3600, m: 60, s: 1, ms: 1e-3, us: 1e-6, "µs": 1e-6, ns: 1e-9 };
        const comp = "(\\d+(?:\\.\\d*)?|\\.\\d+)(ns|us|µs|ms|h|m|s)";
        const m0 = new RegExp(`^([-+]?)(0|(?:${comp})+)$`).exec(value.trim());
        if (!m0) {
          throw new ApiError(400, 'worker_hibernation_surplus_idle_after: must be a duration like "2h"');
        }
        let seconds = 0;
        for (const m of m0[2].matchAll(new RegExp(comp, "g"))) seconds += Number(m[1]) * units[m[2]];
        if (m0[1] === "-") seconds = -seconds;
        if (seconds < 15 * 60 || seconds > 336 * 3600) {
          throw new ApiError(400, "worker_hibernation_surplus_idle_after: must be between 15m and 336h");
        }
        nonSecret.worker_hibernation_surplus_idle_after = value;
        continue;
      }
      if (key === "custody_hold_limit") {
        // Mirrors validateCustodyHoldLimit server-side: trim, digits only, 1..1000.
        const t = value.trim();
        const n = /^[0-9]+$/.test(t) ? Number(t) : NaN;
        if (!(n >= 1 && n <= 1000)) {
          throw new ApiError(400, "custody_hold_limit: must be a whole number between 1 and 1000");
        }
        nonSecret.custody_hold_limit = value;
        continue;
      }
      if (EPHEMERAL_WORKER_KEYS.has(key)) {
        // PRD #4212: "" (or whitespace, trimmed like the server's NormalizeForStorage) resets
        // to the default; otherwise mirror the server validators.
        if (value.trim() === "") {
          explicitWorkerKeys.delete(key);
          (nonSecret as Record<string, string>)[key] = SEED_APP_SETTINGS[key as keyof AppSettings] as string;
          continue;
        }
        const t = value.trim();
        if (key === "ephemeral_max_per_user") {
          if (!/^[0-9]+$/.test(t) || Number(t) > 20) {
            throw new ApiError(400, "ephemeral_max_per_user: must be a whole number between 0 and 20");
          }
        } else if (key === "ephemeral_lease") {
          const units: Record<string, number> = { h: 3600, m: 60, s: 1, ms: 1e-3 };
          const comp = "(\\d+(?:\\.\\d*)?|\\.\\d+)(ms|h|m|s)";
          const m0 = new RegExp(`^(0|(?:${comp})+)$`).exec(t);
          let seconds = 0;
          if (m0) for (const m of m0[1].matchAll(new RegExp(comp, "g"))) seconds += Number(m[1]) * units[m[2]];
          if (!m0) throw new ApiError(400, 'ephemeral_lease: must be a duration like "30m"');
          if (seconds > 2 * 3600) throw new ApiError(400, "ephemeral_lease: must be between 0s and 2h");
        } else if (!mockSizeSpec(t)) {
          // Any size in the one mock size list, builtin or admin-added (PRD #4213 M3), as
          // the api's write checks its size table; the text is the api's.
          throw new ApiError(400, `${key}: unknown worker size`);
        }
        explicitWorkerKeys.add(key);
        (nonSecret as Record<string, string>)[key] = t;
        continue;
      }
      if (key === "hosted_worker_quota") {
        if (!/^[+-]?\d+$/.test(value.trim())) {
          throw new ApiError(400, "hosted_worker_quota: must be a whole number of workers");
        }
        const n = Number(value.trim());
        if (n < 0 || n > 20) {
          throw new ApiError(400, "hosted_worker_quota: must be 0 (self-service disabled) or between 1 and 20 workers");
        }
        nonSecret.hosted_worker_quota = value;
        continue;
      }
      // judge_cooldown_seconds: 0 (off) or 60..86400 seconds; judge_daily_budget: 0
      // (unlimited) or 1..10000 runs (PRD #69 M5, mirroring the server validators).
      if (key === "judge_cooldown_seconds") {
        if (!/^\d+$/.test(value)) throw new ApiError(400, "judge_cooldown_seconds: must be a whole number");
        const n = Number(value);
        if (n !== 0 && (n < 60 || n > 86400)) {
          throw new ApiError(400, "judge_cooldown_seconds: must be 0 (off) or between 60 and 86400");
        }
        nonSecret.judge_cooldown_seconds = String(n);
        continue;
      }
      if (key === "judge_daily_budget") {
        if (!/^\d+$/.test(value)) throw new ApiError(400, "judge_daily_budget: must be a whole number");
        const n = Number(value);
        if (n < 0 || n > 10000) {
          throw new ApiError(400, "judge_daily_budget: must be 0 (unlimited) or between 1 and 10000 judge runs");
        }
        nonSecret.judge_daily_budget = String(n);
        continue;
      }
      // judge_model (PRD #46) is trimmed and may be blank: "" is the reset to the
      // built-in (PRD #3245), mirroring the server's trim-at-storage.
      if (key === "judge_model") {
        const trimmed = value.trim();
        if (/\s/.test(trimmed)) throw new ApiError(400, "judge_model: must be a single token with no spaces");
        // The Claude-lane guard (PRD #3245): no Codex role id in the Claude key.
        if (CODEX_ROLE_MODELS.includes(trimmed)) throw new ApiError(400, "judge_model: model is a Codex model id");
        nonSecret.judge_model = trimmed;
        continue;
      }
      // codex_judge_model (PRD #3245): trimmed, "" is the reset to the built-in, otherwise a
      // curated Codex id, mirroring the server's validator.
      if (key === "codex_judge_model") {
        const trimmed = value.trim();
        if (KNOWN_CLAUDE_ALIASES.includes(trimmed)) {
          throw new ApiError(400, "codex_judge_model: must be a Codex model; this is a Claude model alias");
        }
        if (trimmed !== "" && !CODEX_CURATED_MODELS.includes(trimmed)) {
          throw new ApiError(400, "codex_judge_model: is not a Codex judge model");
        }
        nonSecret.codex_judge_model = trimmed;
        continue;
      }
      // summary_model (PRD #362) is a model alias: non-empty single token, mirroring
      // the server's PRD #17 ValidateModel rules.
      // Trimmed at storage; "" is the reset to the built-in (PRD #3248), and a Codex role id
      // is refused in the Claude lane like judge_model.
      if (key === "summary_model") {
        const trimmed = value.trim();
        if (/\s/.test(trimmed)) throw new ApiError(400, `${key}: must be a single token with no spaces`);
        if (CODEX_ROLE_MODELS.includes(trimmed)) throw new ApiError(400, `${key}: model is a Codex model id`);
        nonSecret.summary_model = trimmed;
        continue;
      }
      // codex_summary_model (PRD #3248): trimmed, "" resets to the built-in, otherwise any
      // Codex role id; mirrors the server's validateCodexSummaryModel messages.
      if (key === "codex_summary_model") {
        const trimmed = value.trim();
        if (KNOWN_CLAUDE_ALIASES.includes(trimmed)) {
          throw new ApiError(400, "codex_summary_model: must be a Codex model; this is a Claude model alias");
        }
        if (trimmed !== "" && !CODEX_ROLE_MODELS.includes(trimmed)) {
          throw new ApiError(400, "codex_summary_model: is not a Codex summary model");
        }
        nonSecret.codex_summary_model = trimmed;
        continue;
      }
      // public_base_url must be http(s) (PRD #25).
      if (key === "public_base_url") {
        if (!/^https?:\/\/.+/.test(value)) {
          throw new ApiError(400, "public_base_url: must use http or https");
        }
        nonSecret.public_base_url = value;
        continue;
      }
      // PRD #685 branding config. Enum keys are checked against their allowed sets;
      // the two flags are strict bools; brand_company is free text (may be "", may
      // contain commas — mirrors the server's dedicated termsafe validator), capped
      // at 64 runes.
      if (key === "app_logo_mode") {
        if (value !== "default" && value !== "custom" && value !== "preset") {
          throw new ApiError(400, 'app_logo_mode: must be "default", "custom" or "preset"');
        }
        nonSecret.app_logo_mode = value;
        continue;
      }
      // app_logo_preset (PRD #780): a web-catalog slug. Mirrors the server's
      // validateBrandingSlug SHAPE gate — empty is allowed ("no preset"), any other
      // value must be a short lowercase slug. Membership against the catalog is NOT
      // checked here (the web catalog is the source of truth; unknown slugs degrade).
      if (key === "app_logo_preset") {
        if (value !== "" && !/^[a-z][a-z0-9-]{0,31}$/.test(value)) {
          throw new ApiError(400, "app_logo_preset: must be a short lowercase slug (a-z, 0-9, hyphen; 32 chars max)");
        }
        nonSecret.app_logo_preset = value;
        continue;
      }
      if (key === "brand_mode") {
        if (value !== "none" && value !== "text" && value !== "logo") {
          throw new ApiError(400, 'brand_mode: must be "none", "text" or "logo"');
        }
        nonSecret.brand_mode = value;
        continue;
      }
      if (key === "brand_placement") {
        if (value !== "below" && value !== "topright") {
          throw new ApiError(400, 'brand_placement: must be "below" or "topright"');
        }
        nonSecret.brand_placement = value;
        continue;
      }
      if (key === "app_logo_keep_name" || key === "brand_plaque") {
        if (value !== "true" && value !== "false") {
          throw new ApiError(400, `${key}: must be "true" or "false"`);
        }
        (nonSecret as Record<string, string>)[key] = value;
        continue;
      }
      if (key === "brand_company") {
        if ([...value].length > 64) {
          throw new ApiError(400, "brand_company: must be at most 64 characters");
        }
        nonSecret.brand_company = value;
        continue;
      }
      // Run-health detector thresholds (PRD #47), mirroring the server's
      // validateHealthSeconds: a whole number of seconds, accept 0 (off), otherwise the
      // inclusive range [60, 86400].
      if (
        key === "health_stall_seconds" ||
        key === "health_tool_call_seconds" ||
        key === "health_queued_seconds" ||
        key === "health_approval_seconds" ||
        key === "health_nudge_cooldown_seconds"
      ) {
        if (!/^\d+$/.test(value)) {
          throw new ApiError(400, `${key}: must be a whole number of seconds`);
        }
        const n = Number(value);
        if (n !== 0 && (n < 60 || n > 86400)) {
          throw new ApiError(400, `${key}: must be 0 (off) or between 60 and 86400`);
        }
        (nonSecret as Record<string, string>)[key] = String(n);
        continue;
      }
      // Near-timeout percent (PRD #1170), mirroring the server's validateHealthPercent:
      // a whole number that is 0 (disable) or in the inclusive range [50, 99]. 100 is
      // rejected because the sweeper fires the timeout at 100%.
      if (key === "health_near_timeout_pct") {
        if (!/^-?\d+$/.test(value)) {
          throw new ApiError(400, `${key}: must be 0 (disabled) or between 50 and 99 percent`);
        }
        const n = Number(value);
        if (n !== 0 && (n < 50 || n > 99)) {
          throw new ApiError(400, `${key}: must be 0 (disabled) or between 50 and 99 percent`);
        }
        (nonSecret as Record<string, string>)[key] = String(n);
        continue;
      }
      // Per-request extension cap (PRD #1189, #2735), mirroring the server's
      // validateExtensionCapSeconds: a whole number that is 0 (disable) or in the inclusive
      // range [3600, 604800] (1h to 7d). Note the bounds differ from the health-seconds fields.
      if (key === "run_extension_cap_seconds") {
        const msg = "run_extension_cap_seconds: must be 0 (disabled) or between 3600 and 604800 seconds";
        if (!/^\d+$/.test(value)) throw new ApiError(400, msg);
        const n = Number(value);
        if (n !== 0 && (n < 3600 || n > 604800)) throw new ApiError(400, msg);
        nonSecret.run_extension_cap_seconds = String(n);
        continue;
      }
      // Research fetch caps (PRD #1906), mirroring settings_fetch_caps.go: a base-10 integer
      // in the key's [min, max]; no zero, no "unlimited".
      if (key in FETCH_CAP_BOUNDS) {
        const [min, max] = FETCH_CAP_BOUNDS[key];
        if (!/^\d+$/.test(value.trim())) throw new ApiError(400, `${key}: must be a whole number`);
        const n = Number(value.trim());
        if (n < min || n > max) throw new ApiError(400, `${key}: must be between ${min} and ${max}`);
        (nonSecret as Record<string, string>)[key] = String(n);
        continue;
      }
      // docker_repo_allowlist (PRD #957): a comma-separated list of repo ids, mirroring the
      // server's validateRepoAllowlist. Empty is allowed (fail-closed empty); every
      // non-empty token must be a valid UUID. The raw (untrimmed) value is stored.
      if (key === "docker_repo_allowlist") {
        const ok = value
          .split(",")
          .map(trimAllowlistToken)
          .filter((t) => t !== "")
          .every((t) => uuidIdentity(t) !== null);
        if (!ok) {
          throw new ApiError(
            400,
            "docker_repo_allowlist: must be a comma-separated list of repo ids (UUIDs)",
          );
        }
        nonSecret.docker_repo_allowlist = value;
        continue;
      }
      // mr_review_trusted_bots (issue #2347), following the server's validateTrustedBots
      // through the same rules the admin card uses (stricter in places, never looser). Empty is valid (no bot trusted).
      if (key === "mr_review_trusted_bots") {
        const problem = trustedBotsValueError(value);
        if (problem) throw new ApiError(400, `mr_review_trusted_bots: ${problem}`);
        nonSecret.mr_review_trusted_bots = value;
        continue;
      }
      if (key !== "autopilot_label" && key !== "uzi_label") {
        throw new ApiError(400, `unknown setting: ${key}`);
      }
      if (!value || value.trim() === "") throw new ApiError(400, `${key}: must not be empty`);
      if (value.length > 64) throw new ApiError(400, `${key}: must be at most 64 characters`);
      if (value.includes(",")) throw new ApiError(400, `${key}: must not contain a comma`);
      (nonSecret as Record<string, string>)[key] = value;
    }
    const merged = { ...appSettings, ...nonSecret };
    // The `uzi` and autopilot labels must differ (PRD #764), mirroring the server's
    // ValidateMerged.
    if (merged.uzi_label === merged.autopilot_label) {
      throw new ApiError(400, "uzi_label and autopilot_label must differ");
    }
    appSettings = merged;
    persistSettings();
    return delay(settingsResponse());
  },
  // ── Autopilot opt-in (PRD #19 M3) ────────────────────────────────────────────
  setAutopilotEnabled: async (enabled: boolean) => {
    const u = requireSession();
    u.autopilot_enabled = enabled;
    return delay({ user: { ...u } }, 200);
  },

  // ── Plan cross-check consent (PRD #2149 M1) ─────────────────────────────────
  setCodeCrossCheckEnabled: async (code: boolean) => {
    const u = requireSession();
    if (code && !bothHarnessesUsable()) {
      throw new ApiError(409, "both Claude and Codex credentials must be usable");
    }
    u.code_cross_check_enabled = code;
    return delay({ user: { ...u } }, 200);
  },
  setPlanCrossCheckEnabled: async (plan: boolean) => {
    const u = requireSession();
    if (plan && !bothHarnessesUsable()) {
      throw new ApiError(409, "both Claude and Codex credentials must be usable");
    }
    u.plan_cross_check_enabled = plan;
    return delay({ user: { ...u } }, 200);
  },

  // ── Usage-limit default (PRD #35 M3) ─────────────────────────────────────────
  // 🔴 TOUCHES THE USER ROW ONLY. It must not walk `state.runs` "helpfully" applying
  // the new default: the flag is copied onto a run at CREATION, so a sweep would
  // silently undo every per-run override the user had made — including on the run
  // they are looking at. The demo has to teach that these are two separate controls,
  // because that is the thing about this feature people get wrong.
  setWaitOnLimit: async (enabled: boolean) => {
    const u = requireSession();
    u.wait_on_limit = enabled;
    return delay({ user: { ...u } }, 200);
  },

  // ── Weekly usage reserve (PRD #3522 M1) ──────────────────────────────────────
  // Mirrors PUT /api/me/usage-reserve (handler/usage_reserve.go): both fields are
  // required, the threshold is an integer 1..100 or null (off), pause_running a boolean,
  // and the write lands on the session user, never a body id. 400 messages match the server.
  setUsageReserve: async (thresholdPct: number | null, pauseRunning: boolean) => {
    const u = requireSession();
    if (thresholdPct === undefined) {
      throw new ApiError(400, "threshold_pct is required (an integer 1..100, or null to turn the reserve off)");
    }
    if (pauseRunning === undefined) {
      throw new ApiError(400, "pause_running is required (true or false)");
    }
    if (thresholdPct !== null && (!Number.isInteger(thresholdPct) || thresholdPct < 1 || thresholdPct > 100)) {
      throw new ApiError(400, "threshold_pct must be an integer from 1 to 100, or null");
    }
    if (typeof pauseRunning !== "boolean") {
      throw new ApiError(400, "pause_running must be true or false");
    }
    u.weekly_reserve_pct = thresholdPct;
    u.weekly_reserve_pause_running = pauseRunning;
    return delay({ user: { ...u } }, 200);
  },

  // ── Weekly-limit warning margin (PRD #4123 module 6) ─────────────────────────
  // Mirrors PUT /api/me/weekly-warning-margin (handler/weekly_warning_margin.go): margin_pts
  // is required and must be an integer 0..50 (0 = off); a rejected value writes nothing. The
  // response is the stored value alone. 400 messages match the server.
  setWeeklyWarningMargin: async (marginPts: number) => {
    requireSession();
    if (marginPts === undefined) {
      throw new ApiError(400, "margin_pts is required (an integer 0..50)");
    }
    if (typeof marginPts !== "number" || !Number.isInteger(marginPts) || marginPts < 0 || marginPts > 50) {
      throw new ApiError(400, "margin_pts must be an integer from 0 to 50");
    }
    userSettings = { ...userSettings, weekly_warning_margin_pts: marginPts };
    persistSettings();
    return delay({ weekly_warning_margin_pts: marginPts }, 200);
  },

  // ── Early-limit-reset Slack alert opt-in (PRD #1020 M4/M5) ────────────────────
  // Own-user (session identity, never a body id, mirroring the server). Default true.
  setNotifyEarlyReset: async (enabled: boolean) => {
    const u = requireSession();
    u.notify_early_limit_reset = enabled;
    return delay({ user: { ...u } }, 200);
  },

  // ── Run-judge opt-in (PRD #46) ───────────────────────────────────────────────
  // Own-user (session identity, never a body id, mirroring the server's audit H3).
  setJudgeEnabled: async (
    enabled: boolean,
    anthropicToken?: string | null,
    judgeBindMode?: BindMode,
  ) => {
    const u = requireSession();
    u.judge_enabled = enabled;
    // Three-way, like the server: undefined leaves the binding, null clears it, a
    // label binds it (400 when it names nothing).
    if (anthropicToken !== undefined) {
      if (anthropicToken === null || anthropicToken.trim() === "") {
        u.judge_anthropic_secret_id = null;
        u.judge_anthropic_secret_label = null;
      } else {
        const secret = secrets.find(
          (x) =>
            x.kind === "anthropic_token" &&
            x.label.toLowerCase() === anthropicToken.trim().toLowerCase(),
        );
        if (!secret) throw new ApiError(400, "no Anthropic token with that label");
        u.judge_anthropic_secret_id = secret.id;
        u.judge_anthropic_secret_label = secret.label;
      }
    }
    // PRD #1140 M3: the three-valued bind mode rides along when provided, so the
    // mock reflects the effective mode the picker drives (auto / default / pinned).
    if (judgeBindMode !== undefined) {
      u.judge_anthropic_bind_mode = judgeBindMode;
    }
    return delay({ user: { ...u } }, 200);
  },
  // Admin per-user toggle: target from the id argument (the path on the server).
  setUserJudgeEnabled: async (id: string, enabled: boolean) => {
    const u = users.find((x) => x.id === id);
    if (!u) throw new ApiError(404, "user not found");
    u.judge_enabled = enabled;
    return delay({ user: { ...u } });
  },

  // ── CI-autofix opt-in (PRD #71) ──────────────────────────────────────────────
  // Own-user (session identity, never a body id, mirroring the server).
  setCIAutofixEnabled: async (enabled: boolean | null) => {
    const u = requireSession();
    u.ci_autofix_enabled = enabled;
    return delay({ user: { ...u } }, 200);
  },
  // Admin per-user toggle: target from the id argument (the path on the server).
  setUserCIAutofixEnabled: async (id: string, enabled: boolean | null) => {
    const u = users.find((x) => x.id === id);
    if (!u) throw new ApiError(404, "user not found");
    u.ci_autofix_enabled = enabled;
    return delay({ user: { ...u } });
  },

  // ── AI-attribution opt-out (issue #916) ──────────────────────────────────────
  // Own-user (session identity, never a body id, mirroring the server). Default true.
  setAttributionEnabled: async (enabled: boolean) => {
    const u = requireSession();
    u.attribution_enabled = enabled;
    return delay({ user: { ...u } }, 200);
  },

  // ── Ephemeral-workers opt-in (PRD #649) ──────────────────────────────────────
  // Own-user (session identity, never a body id, mirroring the server).
  setEphemeralWorkersEnabled: async (prefs: boolean | { enabled?: boolean; docker?: boolean }) => {
    const u = requireSession();
    const patch = typeof prefs === "boolean" ? { enabled: prefs } : prefs;
    // Validate the whole partial update before changing either session or backing user.
    if (patch.docker === true && !(await workersApi.hostedConfig()).docker_enabled) {
      throw new ApiError(409, "Docker-capable hosted workers are unavailable on this instance");
    }
    const next = {
      ephemeral_workers_enabled: patch.enabled ?? u.ephemeral_workers_enabled,
      ephemeral_docker_enabled: patch.docker ?? u.ephemeral_docker_enabled,
    };
    Object.assign(u, next);
    const stored = users.find((x) => x.id === u.id);
    if (stored) Object.assign(stored, next);
    ephemeralPreferences[u.id] = next;
    persistSettings();
    return delay({ user: { ...u } }, 200);
  },
  getMySettings: async () => delay(mySettingsResponse()),
  setHarnessOverflow: async (enabled: boolean) => {
    requireSession();
    userSettings = { ...userSettings, harness_overflow_enabled: enabled };
    persistSettings();
    return delay({ harness_overflow_enabled: enabled });
  },
  // Issue #3719: PUT /me/codex-account-mode, mirroring handler.SetCodexAccountMode — a
  // closed two-value vocabulary (400 otherwise) answered with the stored mode alone.
  setCodexAccountMode: async (mode: CodexAccountMode) => {
    if (mode !== "default" && mode !== "auto") {
      throw new ApiError(400, 'codex_account_mode must be "default" or "auto"');
    }
    userSettings = { ...userSettings, codex_account_mode: mode };
    persistSettings();
    return delay({ codex_account_mode: mode });
  },
  // PRD #3254 M2: the recorded server behavior for the active demo scenario, not a second
  // resolver. "codex-only" serves the codexOnly recording and "overflow-codex-default" the
  // overflowCodexDefault one (the recorded refused-alternative case) and "planning-pair" the
  // planning one (an owner with a Claude planning pair, PRD #3252); anything else the default.
  getEffectiveSettings: async (): Promise<EffectiveSettings> => {
    requireSession();
    const view = withLeadTemplateEffort(
      withJudgeRunsOn(structuredClone(recordedEffectiveScenario().get), userSettings.judge_runs_on),
      mockLeadTemplateEfforts(),
      { claude: userSettings.default_effort, codex: userSettings.default_codex_effort });
    view.models = view.models.map(c => {
      if (c.setting !== "worker_model") return c;
      const model = c.harness === "claude" ? userSettings.default_claude_model : userSettings.default_codex_model;
      return model ? { ...c, model, resolved_model: model, source: "user_default" } : c;
    });
    view.efforts = view.efforts.map(c => {
      if (c.setting !== "worker_effort") return c;
      const pref = c.harness === "claude" ? userSettings.default_effort : userSettings.default_codex_effort;
      if (!pref) return c;
      const { effort, resolved_effort, source, mode } = mockEffortCell(c.harness, pref);
      return { ...c, effort, resolved_effort, source: source === "user_default" ? "user_default" : "builtin", mode };
    });
    return delay(withPlanning(view), 60);
  },
  previewStartSettings: async (body: StartPreviewRequest): Promise<StartPreview> => {
    requireSession();
    const key = previewRequestKey(body);
    const previews = recordedEffectiveScenario().start_previews;
    // An unrecorded request gets the scenario's default case: the recorded no-harness, no-override start.
    const hit = previews.find(p => previewRequestKey(p.request) === key) ?? previews.find(p => previewRequestKey(p.request) === previewRequestKey({ harness: null, credential_override: null })) ?? previews[0];
    const preview = structuredClone(hit.response);
    if (body.repo_id || body.issue_iid || body.provider) {
      if (!body.repo_id || !body.issue_iid) throw new ApiError(400, "repo_id and issue_iid are required");
      if (!state.boards.get(body.repo_id)?.cards.some((card) => card.iid === body.issue_iid)) {
        throw new ApiError(404, "issue not found");
      }
      const tokenOverride = body.credential_override != null && body.credential_override.mode !== "inherit";
      const candidates = mockIssueProviderCandidates(body.harness, body.model, tokenOverride)
        .map(({ id, name, engine }) => ({ id, name, engine }));
      preview.provider_candidates = candidates;
      if (body.provider && body.provider !== "none") {
        const provider = candidates.find((candidate) => candidate.id === body.provider);
        if (!provider) {
          const available = mockIssueProviderCandidates().find((candidate) => candidate.id === body.provider);
          let refusal: StartPreview["refusal"] = "provider_model_unmapped";
          if (!available) refusal = "provider_not_found";
          else if (tokenOverride) refusal = "credential_override_provider_source";
          else if (body.harness && available.engine !== body.harness) refusal = "provider_harness_conflict";
          return delay({
            version: preview.version, provider_candidates: candidates, harness: null, credential: null,
            refusal_detail: null, refusal,
          }, 60);
        }
        return delay({
          version: preview.version, provider_candidates: candidates, provider, refusal: null, refusal_detail: null,
          credential: null, harness: { value: provider.engine, source: "run_override", fixed_at: "create", notes: [] },
          ...(body.model ? { worker_model: {
            harness: provider.engine, default_model: body.model, default_source: "builtin", resolved_model: body.model,
            model: body.model, source: "run_override" as const,
          } } : {}),
          ...(body.effort ? { worker_effort: { ...mockEffortCell(provider.engine, body.effort), source: "run_override" } } : {}),
        }, 60);
      }
    }
    return delay(preview, 60);
  },
  putMySettings: async (patch: UserSettingsPatch) => {
    // Staged into a LOCAL copy first and committed only after every field validates, so a
    // body whose first field is valid and second is not (e.g. appearance_mode:"light"
    // + light_theme:"ember") returns 400 without half-applying.
    userSettings = stageSettingsPatch(userSettings, patch);
    persistSettings();
    return delay(mySettingsResponse());
  },
  // PRD #3263: PUT /me/model-settings, mirroring handler.PutMyModelSettings: validate the WHOLE
  // body first and answer every defect in one 400 (first also as error/field) with nothing
  // written; only a valid body is applied, in one step, and answered with the canonical
  // settings plus the existing effective-settings projection.
  putMyModelSettings: async (patch: ModelSettingsPatch): Promise<ModelSettingsSaveResponse> => {
    requireSession();
    const body: unknown = patch;
    if (!body || typeof body !== "object" || Array.isArray(body)) throw new ApiError(400, "invalid request body", { error: "invalid request body" });
    const errors = validateModelSettingsBody(body as Record<string, unknown>);
    if (errors.length > 0) {
      throw new ApiError(400, errors[0].message, { error: errors[0].message, field: errors[0].field, errors });
    }
    const failure = nextModelSettingsFailure;
    nextModelSettingsFailure = null;
    if (failure === "write_failed") throw new ApiError(500, "internal error", { error: "internal error" });
    if (failure === "commit_unknown") {
      const message = "the save may or may not have been applied; check with `uzi settings get`";
      throw new ApiError(500, message, { error: message, reason: "settings_commit_unknown" });
    }
    userSettings = stageSettingsPatch(userSettings, patch as UserSettingsPatch);
    persistSettings();
    if (failure === "saved_readback_failed") {
      const message = "settings saved; reading them back failed";
      throw new ApiError(500, message, { error: message, reason: "settings_saved_readback_failed" });
    }
    const { settings } = mySettingsResponse();
    if (failure === "effective_readback_failed") {
      return delay({ settings, effective: null, effective_error: "settings_effective_readback_failed" });
    }
    return { settings, effective: await settingsApi.getEffectiveSettings() };
  },
  // ── Slack linking (PRD #25 M3) ───────────────────────────────────────────────
  getMySlack: async () => delay(slackLinkResponse()),
  setMySlackNotify: async (notify: boolean) => {
    slackLink = { ...slackLink, notify };
    return delay(slackLinkResponse());
  },
  setMySlackOverride: async (memberId: string | null) => {
    const member = memberId?.trim() ?? "";
    if (member === "") {
      // Clear the override: fall back to email auto-match (nothing resolved here).
      slackLink = { ...slackLink, member_id: null, resolved_id: null, confirmed: false };
    } else {
      if (!/^[A-Za-z0-9]{1,64}$/.test(member)) throw new ApiError(400, "invalid Slack member ID");
      // A set resets confirmation: the target must Confirm before content flows.
      slackLink = { ...slackLink, member_id: member, resolved_id: member, confirmed: false };
    }
    return delay(slackLinkResponse());
  },
  getMySlackPrefs: async () => delay(slackPrefsResponse()),
  // A partial update with the handler's rules and messages, in its order: the strict decode
  // (an unknown field, tz and tz_source included, or a wrong type refuses the whole body; a
  // JSON null counts as omitted, except for digest_at, where null turns the digest off), then
  // each class, then the quiet window, which is one setting, then the digest time, then the
  // final-row pairing rule (Digest only needs a digest time) the table CHECK enforces.
  setMySlackPrefs: async (patch: SlackNotifyPrefsPatch) => {
    const body = Object.entries((patch ?? {}) as Record<string, unknown>);
    const given: Record<string, string | boolean> = {};
    // digest_at keeps presence: undefined = absent (keep; JSON.stringify drops it), null = off.
    let digestRaw: unknown = undefined;
    for (const [key, value] of body) {
      if (key === "digest_at") {
        digestRaw = value;
        continue;
      }
      const isClass = Object.prototype.hasOwnProperty.call(slackPrefsAllowed, key);
      const wantsString = isClass || key === "quiet_start" || key === "quiet_end";
      if (!wantsString && key !== "decisions_respect_quiet" && key !== "show_run_details") throw new ApiError(400, "invalid request body");
      if (value === null || value === undefined) continue;
      if (wantsString ? typeof value !== "string" : typeof value !== "boolean") {
        throw new ApiError(400, "invalid request body");
      }
      given[key] = value as string | boolean;
    }
    if (Object.keys(given).length === 0 && digestRaw === undefined) {
      throw new ApiError(
        400,
        "at least one of outcome, progress, health, automation, quiet_start with quiet_end, decisions_respect_quiet, digest_at, or show_run_details is required",
      );
    }
    const next = { ...slackPrefs };
    for (const [key, allowed] of Object.entries(slackPrefsAllowed) as [keyof typeof slackPrefsAllowed, readonly string[]][]) {
      const value = given[key];
      if (value === undefined) continue;
      if (!allowed.includes(value as string)) throw new ApiError(400, `${key} must be one of: ${allowed.join(", ")}`);
      Object.assign(next, { [key]: value });
    }
    if ("quiet_start" in given || "quiet_end" in given) {
      const start = given.quiet_start as string | undefined;
      const end = given.quiet_end as string | undefined;
      const message = slackQuietError(start, end);
      if (message) throw new ApiError(400, message);
      next.quiet_start = start ?? "";
      next.quiet_end = end ?? "";
    }
    if (typeof given.decisions_respect_quiet === "boolean") next.decisions_respect_quiet = given.decisions_respect_quiet;
    if (typeof given.show_run_details === "boolean") next.show_run_details = given.show_run_details;
    if (digestRaw !== undefined) {
      if (digestRaw === null || digestRaw === "") next.digest_at = null;
      else if (typeof digestRaw === "string" && isQuietClock(digestRaw)) next.digest_at = digestRaw;
      else throw new ApiError(400, SLACK_DIGEST_AT_BAD);
    }
    // The pairing rule is checked on the row the save would leave, so Digest only and a digest
    // time can be chosen together in one PUT. Nothing is written on a refusal.
    if (next.automation === "digest_only" && !next.digest_at) {
      throw new ApiError(
        400,
        given.automation === "digest_only"
          ? "Set a daily digest time before choosing Digest only for automation"
          : "Choose Ping me or Off for automation first",
      );
    }
    slackPrefs = next;
    return delay(slackPrefsResponse());
  },
  testMySlackDM: async () => {
    if (!slackLink.resolved_id) throw new ApiError(400, "no linked Slack account to send a test DM to");
    return delay({ status: "sent" });
  },
  getSlackStatus: async () => delay({ slack_status: "disabled" }),
};
