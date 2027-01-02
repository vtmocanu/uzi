// DTO types for the api client, split out of ./api.ts (issue #960) so the barrel
// module stays small. Pure data declarations only — no runtime code and NOTHING
// imported from ./api (that would reintroduce a cycle). ./api re-exports every
// name here (`export type *`) so the lib/api barrel surface is unchanged.

import type { RunKind } from "./runKind";

export interface CrossCheckHistoryAvailabilityDTO { available: boolean }
export interface CrossCheckHistoryDTO {
  groups: CrossCheckHistoryGroupDTO[];
  next_cursor?: string;
}
export interface CrossCheckHistoryGroupDTO {
  parent_id: string;
  parent_title: string;
  parent_status: string;
  latest_at: string;
  active: boolean;
  total_attempts: number;
  matching_attempts: number;
  active_attempts: number;
  active_hidden: number;
  active_context?: string;
  attempts: CrossCheckHistoryAttemptDTO[];
  older_cursor?: string;
  omission?: string;
  refresh_needed: boolean;
}
export interface CrossCheckHistoryAttemptDTO {
  stage: string;
  round: number;
  result: string;
  review: string;
  execution: string;
  reason: string;
  findings_count: number | null;
  created_at: string;
  decided_at: string | null;
  interrupted_at: string | null;
  deadline_at: string;
  child_id: string | null;
  child_status: string | null;
  child_context: string;
  model: string | null;
  effort: string | null;
  historical: boolean;
  active: boolean;
  effect: string;
  next_action: string;
}
export interface CrossCheckHistoryParams {
  lifecycle?: "active" | "past";
  stage?: "all" | "plan" | "code";
  outcome?: "any" | "didnt_finish" | "raised_issues" | "passed" | "replaced";
  limit?: number;
  attempt_limit?: number;
  cursor?: string;
  attempt_cursor?: string[];
}

export interface User {
  id: string;
  email: string;
  display_name: string | null;
  is_admin: boolean;
  is_active: boolean;
  // autopilot_enabled is the per-user opt-in to unattended autopilot runs (PRD #19
  // M3). Default false; toggled from the user's own Settings page.
  autopilot_enabled: boolean;
  // Per-user consent for the required plan cross-check on new auto-approved runs.
  plan_cross_check_enabled?: boolean;
  /** Independent advisory code-check consent; absent on older APIs means disabled. */
  code_cross_check_enabled?: boolean;
  // judge_enabled is the per-user opt-in to run retrospectives (PRD #46). Default
  // false; the user toggles their own from Settings, an admin can force any user's.
  judge_enabled: boolean;
  // ci_autofix_enabled is the per-user opt-in to automatic CI fixes (PRD #71, made
  // a tri-state in #914 M3): true = explicit on, false = explicit off, null =
  // inherit the admin global default (on). The user toggles their own from
  // Settings, an admin can force any user's.
  ci_autofix_enabled: boolean | null;
  // attribution_enabled is the per-user opt-out for AI attribution in worker commits
  // (issue #916). Default TRUE (today's behavior): when true the worker's commits keep
  // the Co-Authored-By: Claude trailer; when false it is suppressed on the user's next
  // run. Owner-only; toggled from their own Settings.
  attribution_enabled: boolean;
  // ephemeral_workers_enabled is the per-user opt-in to have the api auto-provision a
  // run-bound throwaway hosted worker when one of the user's runs is unplaceable for a
  // capability (PRD #529/#649). Default false; toggled from the Workers page. No
  // dedicated AuthContext field — it rides `user` like `judge_enabled`.
  ephemeral_workers_enabled: boolean;
  ephemeral_docker_enabled: boolean;
  /** PRD #35: this user's DEFAULT for the usage-limit park — every run they create
   *  inherits it, including the three kinds with no start affordance at all
   *  (autopilot, ci_fix, self_improve), which is why the default exists rather than
   *  a per-start prompt. Default false; toggled from their own Settings.
   *
   *  It is a DEFAULT, not a live switch: changing it never touches a run that
   *  already exists. `Run.wait_on_limit` is the per-run value, set from this at
   *  creation and overridable on the run view — so the two disagreeing is the normal
   *  state of a user who overrode one run, not a sync bug to fix. */
  wait_on_limit: boolean;
  /** PRD #3522: weekly usage reserve threshold (1..100), null when off. */
  weekly_reserve_pct?: number | null;
  /** PRD #3522: also pause running runs at the reserve (default true). */
  weekly_reserve_pause_running?: boolean;
  /** PRD #1020: this user's opt-in to an alert when the poller observes their
   *  Anthropic usage window has reset earlier than its previously reported reset
   *  time. Default true; toggled from their own Settings. */
  notify_early_limit_reset: boolean;
  // Which Anthropic credential this user's RETROSPECTIVES spend (PRD #104 M4),
  // independent of what their runs spend — the point of the feature. Both null ⇒
  // unbound ⇒ their default token. The label, never the value.
  judge_anthropic_secret_id: string | null;
  judge_anthropic_secret_label: string | null;
  // Which bind mode this user's RETROSPECTIVES use (PRD #1140): default / pinned /
  // auto. The EFFECTIVE mode (a pinned binding whose token was deleted reports
  // default). auto picks retrospectives' token from the user's pool.
  judge_anthropic_bind_mode: BindMode;
  created_at: string;
  last_login: string | null;
}

// SecretDependentPage is one paged list in the dependents read (PRD #1732 D11): the first
// page of items, the TOTAL count (which can exceed the page), and a cursor for the next page.
export interface SecretDependentPage<T> {
  items: T[];
  total: number;
  next_cursor?: string;
}

// SecretDependents is GET /api/me/secrets/{kind}/{id}/dependents (PRD #1732 D11): what relies
// on one credential right now, read by the Disable dialog. `default` says whether it is its
// slot's default; `judge` whether the run judge is pinned to it; `enabled_siblings` are the
// other ENABLED Codex aliases on the same provider account (always empty for Anthropic).
export interface SecretDependents {
  default: boolean;
  judge: boolean;
  workers: SecretDependentPage<{ id: string; name: string }>;
  schedules: SecretDependentPage<{ id: string; target: string }>;
  runs: SecretDependentPage<{ id: string; status: string }>;
  enabled_siblings: SecretDependentPage<{ id: string; label: string }>;
}

// ── Custom providers (PRD #4320 M3) ──────────────────────────────────────────
export type ProviderModelRole = "opus" | "sonnet" | "haiku" | "fable" | "default" | "gpt-6-astra" | "gpt-5.6-sol" | "gpt-6-sol" | "gpt-6.1-sol" | "gpt-6.2-sol" | "gpt-6.2-astra" | "gpt-6.3-astra" | "gpt-6-luna";

export interface ProviderModelEntry {
  model: string;
  context_window?: number;
  // Optional per-model reasoning effort (issue #5115); "off" sends no reasoning effort for the model.
  effort?: "low" | "medium" | "high" | "xhigh" | "max" | "off";
}

// The engine requires haiku (Claude) or default (Codex); remaining entries are optional.
export type ProviderModelMap = Partial<Record<ProviderModelRole, ProviderModelEntry>>;

export type ProviderAuthStyle = "bearer" | "x_api_key";

export interface ProviderProbe {
  auth_result: "ok" | "rejected" | "inconclusive";
  tool_result?: "passed" | "not_supported" | "inconclusive" | "not_run";
  probed_at: string;
}

/** Why up-to-date workers refuse cross-checks with a provider key (PRD #4322 D38). The server
 *  omits the member for any other key; a client renders only these two values and never the raw
 *  value it received. */
export type ProviderKeyShapeWarning = "structural_character" | "number_only";

/** The effort check of a provider Test (issue #5112): returned only, never stored. `level`, `model`,
 *  `source` and `reason` are omitted when empty; `reason` appears only with outcome "not_run". */
export interface ProviderEffortCheck {
  outcome: "accepted" | "rejected" | "inconclusive" | "not_run";
  level?: "low" | "medium" | "high" | "xhigh" | "max";
  model?: string;
  source?: "requested" | "user_default" | "provider_model" | "builtin";
  reason?: "auth_not_ok" | "runtime_default" | "level_required" | "model_effort_off" | "no_wire_value";
}

/** The 200 body of a provider key Test (POST /me/providers/{id}/test and
 *  /admin/providers/{id}/test). probe mirrors the Go DTO's pointer, so it can be null;
 *  key_shape_warning is omitted for a key cross-check can use. effort_check mirrors the Go DTO's
 *  pointer: the server sends it on every Test, so the key is required here. During a rollout a
 *  newer web can read an older API response where the key is absent (undefined at runtime); both
 *  callers test it for truthiness, so an absent key and a null one both render as no effort result. */
export interface ProviderTestResult {
  probe: ProviderProbe | null;
  key_shape_warning?: ProviderKeyShapeWarning;
  effort_check: ProviderEffortCheck | null;
}

export interface ProviderDTO {
  id: string;
  name: string;
  engine: "claude" | "codex";
  retired: boolean;
  current_revision: number;
  protocol: "anthropic_messages" | "openai_responses";
  base_url: string;
  auth_style: ProviderAuthStyle;
  model_map: ProviderModelMap;
  /** null for a personal provider; "per_user_key" for an admin-shared definition (PRD #4324),
   *  whose has_key, key_enabled and probe then describe the caller's own key only; "operator_key"
   *  for an organization-funded definition the caller is granted (PRD #4540 R7), whose has_key and
   *  key_enabled project the ORGANIZATION key (present, enabled) and whose probe is always null. */
  credential_mode: "per_user_key" | "operator_key" | null;
  has_key: boolean;
  key_enabled: boolean;
  probe: ProviderProbe | null;
}

// ── Admin-shared providers (PRD #4324) ───────────────────────────────────────
/** GET /api/admin/providers row: a shared definition plus two counts. It never carries a key
 *  or any user's Test evidence. Endpoint and auth style are fixed at creation. */
export interface AdminSharedProvider {
  id: string;
  name: string;
  engine: ProviderDTO["engine"];
  retired: boolean;
  current_revision: number;
  protocol: ProviderDTO["protocol"];
  base_url: string;
  auth_style: ProviderAuthStyle;
  model_map: ProviderModelMap;
  credential_mode: "per_user_key" | "operator_key";
  selected_user_count: number;
  attached_key_count: number;
  /** Recipient settings of an organization-funded definition on either engine (Claude: PRD #4540;
   *  Codex: PRD #5028 M2): true grants access to all users and `named_grant_count` counts
   *  individually granted users. Always present; false and 0 for per_user_key. */
  operator_all_users: boolean;
  named_grant_count: number;
  /** Present only for an organization-funded definition (credential_mode "operator_key", PRD #4540):
   *  the state of its one organization key. Never the key itself. */
  operator_key?: {
    present: boolean;
    enabled: boolean;
    set_at?: string;
    probe?: ProviderProbe;
  };
}

export interface AdminSharedProviderList {
  providers: AdminSharedProvider[];
}

/** One page of GET /api/admin/providers/{id}/grants (PRD #4540 M2): a keyset page on user_id.
 *  Items carry only the user id; the admin UI joins them to GET /api/admin/users. */
export interface AdminProviderGrants {
  operator_all_users: boolean;
  named_grant_count: number;
  grants: { user_id: string }[];
  /** null on the last page; otherwise pass it back as `cursor`. */
  next_cursor: string | null;
}

/** POST /api/admin/providers/{id}/revoke-recipients response (all-users is turned off as well). */
export interface AdminRevokeRecipients {
  named_grants_removed: number;
}

/** POST /api/admin/providers body: keyless (each user attaches their own key). The client
 *  derives the protocol from the engine: Claude speaks Anthropic Messages, Codex speaks
 *  OpenAI Responses and is bearer-only with a required `default` slot. */
export interface AdminSharedProviderCreateInput {
  engine: ProviderDTO["engine"];
  name: string;
  base_url: string;
  auth_style: ProviderAuthStyle;
  model_map: ProviderModelMap;
  /** Omitted means "per_user_key". "operator_key" lets the admin set and test one organization
   *  key on either engine and grant it to named users or all users (Claude: PRD #4540; Codex:
   *  PRD #5028 M2). */
  credential_mode?: "per_user_key" | "operator_key";
  /** Required true for an operator_key definition: the admin accepts the recipient-trust disclosures. */
  acknowledge_recipient_trust?: boolean;
}

export interface ProvidersList {
  enabled: boolean;
  allowed_base_urls: string[];
  providers: ProviderDTO[];
}

export interface CreateProviderInput {
  engine?: ProviderDTO["engine"];
  protocol?: ProviderDTO["protocol"];
  name: string;
  base_url: string;
  auth_style: ProviderAuthStyle;
  model_map: ProviderModelMap;
}

// TestSecretResult is the flat, sanitized response from the explicit credential Test action.
export interface TestSecretResult {
  status: "ok" | "rejected" | "permission_denied" | "inconclusive";
  reason?: "vault_locked" | "superseded" | "generic";
  display?: string;
}

// SecretMeta is the metadata-only view of ONE stored per-user secret. The secret
// value is never returned by the API, so it never appears here.
//
// Since PRD #104 a user may hold several tokens of one kind, so this carries the
// id (without it a multi-token list is indistinguishable rows), the user-chosen
// label, and which one is the default that unbound workers spend.
export interface SecretMeta {
  id: string;
  kind: string;
  label: string;
  is_default: boolean;
  /** PRD #111 M2: the owner's opt-in to the auto-selection pool — an `auto` worker
   *  spends only tokens flagged here. Default false; opting in is deliberate.
   *
   *  This is the SETTING, not the live answer. Whether the selector could actually
   *  pick the token right now also depends on its rate-limit reading, which arrives
   *  as `auto_status` on TokenRateLimits and is computed server-side. */
  auto_eligible: boolean;
  /** PRD #1147: the Codex/OpenAI credential's resolver-observed lifecycle state,
   *  present ONLY on the Codex kinds (`codex_auth`/`openai_api_key`) — it is the Go
   *  DTO's `omitempty` field, so an anthropic_token row omits it entirely. On create
   *  it is "staging" (codex_auth) or "static" (openai_api_key); the resolver later
   *  moves a codex_auth row to "linked" or "failed". Optional, matching the omitempty,
   *  and stateless UI (a badge read straight off this — never a second fetch). */
  codex_status?: string;
  /** PRD #1732 D10: whether the credential is available. A disabled credential keeps its
   *  value, label, pool opt-in and sidebar preference; it is only suspended. It never keeps
   *  the default flag (D4: a disabled credential is never the default).
   *  `enabled` is derived server-side from `disabled_at IS NULL`. */
  enabled: boolean;
  /** When the credential was disabled (ISO-8601), null while enabled. A repeated disable
   *  keeps the original timestamp, so this is the "Disabled since" date. */
  disabled_at: string | null;
  created_at: string;
  updated_at: string;
}

// UserSettings is the current user's own (non-secret) settings. theme is
// the per-user UI theme override; null means "use the instance default" (PRD
// #21).
export interface CrossCheckPinDTO {
  stage: "plan" | "code";
  harness: Harness;
  model: string | null;
  effort: string | null;
  worker_default_model: string | null;
  resolved_model: string | null;
  resolved_effort: string;
  model_source: "pin" | "worker default";
  effort_source: "pin" | "worker default" | "cross-check default";
  active: boolean;
}

/** One harness's cell of a model setting (PRD #3245): the stored lane value and what
 *  resolves for this user. A setting's cells are always ordered claude, codex. `*_source`
 *  and `source` are the shared provenance tokens (user_default | instance_default |
 *  builtin), labelled by fixtures/model-settings/contract.json. */
export interface ModelSettingCell {
  harness: Harness;
  model: string | null;
  default_model: string;
  default_source: string;
  resolved_model: string;
  source: string;
}

/** One harness's cell of the ordinary reasoning-effort setting (PRD #3247), parallel to
 *  ModelSettingCell. `effort` is the stored token (null = Default, a level, or
 *  "runtime"); `resolved_effort` is the level a claim sends, null exactly when `mode`
 *  is "runtime_default". `source` and `default_source` are user_default | template | builtin; labelled by
 *  fixtures/model-settings/contract.json. */
export interface EffortSettingCell {
  harness: Harness;
  effort: string | null;
  default_effort: string;
  default_source: string;
  resolved_effort: string | null;
  source: string;
  mode: "explicit" | "runtime_default";
  /** Codex cell only (issue #3251): the effort the Codex model catalog applies when no
   *  level is sent. Absent on the Claude cell and on an older server. */
  catalog_default?: CatalogDefault;
}

/** What a Codex run's catalog reported as its default effort (issue #3251). `state` is
 *  known, unknown (nothing reported yet; effort/model/runtime_version are null) or
 *  varies (workers disagree). effort "none" means the catalog requests no level. */
export interface CatalogDefault {
  state: "known" | "unknown" | "varies";
  effort: string | null;
  model: string | null;
  runtime_version: string | null;
  observed_at: string | null;
}

/** PRD #3254: the closed provenance vocabularies of the effective-settings view, mirroring the
 *  Go constants (handler/effective_settings.go, workersvc/effective_settings.go) and the
 *  source_labels of fixtures/model-settings/contract.json. */
type EffectiveModelSource =
  | "user_default" | "instance_default" | "builtin" | "schedule_pin" | "template"
  | "cross_check_pin" | "cross_check_worker_default" | "run_override" | "user_planning_default";
type EffectiveEffortSource =
  | "user_default" | "builtin" | "cross_check_pin" | "cross_check_default" | "template" | "run_override" | "user_planning_default";
type EffectiveHarnessSource = "run_override" | "schedule_pin" | "user_default" | "automatic" | "chosen_at_create" | "same_as_run";
type EffectiveCredentialSource =
  | "claim_selection" | "codex_default_credential" | "chosen_at_create" | "auto_selection" | "owner_default" | "token_override";
type EffectiveRefusal =
  | "no_credential_for_harness" | "no_usable_credential" | "credential_disabled" | "credential_not_found"
  | "credential_override_harness_unsupported" | "credential_override_invalid"
  | "model_incompatible_with_harness" | "provider_source_unusable"
  | "provider_lane_unsupported" | "provider_model_unmapped" | "provider_binding_stale"
  | "provider_destination_not_allowed" | "credential_override_provider_source" | "provider_not_granted"
  | "provider_not_found" | "provider_ambiguous" | "provider_mode_unsupported" | "provider_harness_conflict"
  | "harness_label_invalid" | "harness_label_conflict";
/** PRD #4540 R7: `not_granted` comes with `provider_source_unusable` when the selected
 *  organization-funded provider is no longer shared with the caller. */
type EffectiveRefusalDetail = "credential_disabled" | "codex_pool_unavailable" | "not_granted"
  | "provider_missing" | "retired" | "base_url_not_allowed" | "key_missing" | "key_disabled" | "provider_invalid" | "binding_changed";
type EffectiveModelSetting = "worker_model" | "planning_model" | "judge_model" | "summary_model" | "task_review_model" | "cross_check_plan" | "cross_check_code";
type EffectiveEffortSetting = "worker_effort" | "planning_effort" | "task_review_effort" | "cross_check_plan" | "cross_check_code";

/** PRD #3252: the lead model and effort of every turn before plan approval, exactly the claim's
 *  `plan_phase`. Present on a preview only for a run whose owner's harness planning model or
 *  effort applies; omitted otherwise. `model` / `effort` are omitted when the plan side ships none
 *  (it then follows the implement side, the preview's own worker cells). The sources are the claim's
 *  provenance tokens: `user_planning_default` for a planning value, else the implement value's
 *  source (`run_override` or `schedule_pin` freeze the model in both phases). */
export interface EffectivePlanPhase {
  model?: string;
  effort?: string;
  model_source?: EffectiveModelSource;
  effort_source?: EffectiveEffortSource;
}

/** PRD #3254: a supplied value that does not apply (a schedule's model pin on the other harness). */
export interface EffectiveIgnored {
  value: string;
  source: string;
}

/** PRD #3254: one harness's model cell of a setting (the shared ModelSettingCell, flattened)
 *  plus which setting it is and when the value is fixed. `resolved_model` "" means the runtime
 *  decides (note `sdk_default`). `fixed_at` is create or claim. */
export interface EffectiveModelCell extends ModelSettingCell {
  source: EffectiveModelSource;
  setting: EffectiveModelSetting;
  fixed_at: string;
  ignored: EffectiveIgnored | null;
  notes: string[];
}

/** PRD #3254: one harness's effort cell (the shared EffortSettingCell, flattened). */
export interface EffectiveEffortCell extends EffortSettingCell {
  source: EffectiveEffortSource;
  setting: EffectiveEffortSetting;
  fixed_at: string;
  notes: string[];
}

/** PRD #3254: which credential a run would use and when that is fixed, never which one.
 *  `kind` is anthropic or codex; `auth_mode` (codex only) is subscription or api_key. */
export interface Credential {
  kind: string;
  source: EffectiveCredentialSource;
  fixed_at: string;
  auth_mode: string | null;
}

/** PRD #3254: a predicted harness. `value` is null with source chosen_at_create when a
 *  creation-time policy (a note: automatic_weekly_reset or overflow) picks it at creation. The
 *  judge_harness cell (PRD #3257) is null with source same_as_run when "Judge runs on" is unset. */
export interface HarnessValue {
  value: string | null;
  source: EffectiveHarnessSource;
  fixed_at: string;
  notes: string[];
}

export interface EffectiveHarness {
  harness: Harness;
  usable: boolean;
  refusal: EffectiveRefusal | null;
  refusal_detail: EffectiveRefusalDetail | null;
  credential: Credential | null;
}

export interface EffectiveStartChoice {
  choice: string;
  harness: HarnessValue | null;
  refusal: EffectiveRefusal | null;
  refusal_detail: EffectiveRefusalDetail | null;
  anthropic_override_allowed: boolean;
}

/** GET /api/me/effective-settings (PRD #3254). */
export interface EffectiveSettings {
  version: number;
  harnesses: EffectiveHarness[];
  start: EffectiveStartChoice[];
  models: EffectiveModelCell[];
  efforts: EffectiveEffortCell[];
  cross_check: { models: EffectiveModelCell[]; efforts: EffectiveEffortCell[] };
  /** PRD #3257: the harness a judge run would use; always present. */
  judge_harness: HarnessValue;
}

export interface StartPreviewCredentialOverride {
  mode: string;
  secret_id?: string;
}

/** POST /api/me/effective-settings/start-preview body. */
export interface StartPreviewRequest {
  repo_id?: string | null;
  issue_iid?: number | null;
  provider?: string | null;
  harness: string | null;
  credential_override: StartPreviewCredentialOverride | null;
  /** PRD #3250: the start-time model, shape-checked like run create (no trim). A model opts the
   *  run out of automatic harness selection. Omit for the default. */
  model?: string | null;
  /** PRD #3250: the start-time reasoning effort (low, medium, high, xhigh or max). Omit for the default. */
  effort?: string | null;
}

/** One harness a creation-time policy might choose, computed as if it were chosen. A refused
 *  branch has a null credential and its own refusal; both are null on a valid branch. */
export interface StartPreviewAlternative {
  harness: string;
  credential: Credential | null;
  refusal: EffectiveRefusal | null;
  refusal_detail: EffectiveRefusalDetail | null;
  /** Present only when the request carried an effort (source run_override). There is no worker_model
   *  here: a request with a model never leaves the harness undecided (D22). */
  worker_effort?: EffortSettingCell;
  /** PRD #3252: the harness plan-phase pair; present only when the planning lane applies. */
  plan_phase?: EffectivePlanPhase;
}

/** The start-preview response. When the harness is chosen at creation, `credential` is null and
 *  `alternatives` lists Claude then Codex. A top-level `refusal` is set for a failure before a
 *  harness is decided, for a refusal on a decided harness, or when every alternative is refused for
 *  the same reason. A credential refusal leaves `credential` null; `model_incompatible_with_harness`
 *  keeps it whenever the credential resolves, and is null only when, on a request that named the
 *  harness, it superseded a credential refusal (create checks that model first). */
export interface StartPreviewProvider {
  id: string;
  name: string;
  engine: string;
}

export interface StartPreview {
  provider_candidates?: StartPreviewProvider[];
  provider?: StartPreviewProvider;
  version: number;
  harness: HarnessValue | null;
  refusal: EffectiveRefusal | null;
  refusal_detail: EffectiveRefusalDetail | null;
  credential: Credential | null;
  /** Present only when the request carried that choice and the harness is decided (source
   *  run_override, effort mode explicit); with an undecided harness each alternative carries its own. */
  worker_model?: ModelSettingCell;
  worker_effort?: EffortSettingCell;
  /** PRD #3252: the harness plan-phase pair; present only when the harness is decided and
   *  the planning lane applies. */
  plan_phase?: EffectivePlanPhase;
  alternatives?: StartPreviewAlternative[];
}

/** PRD #3254 M3: the schedule preview's refusals, the start-preview set plus the save-step
 *  (invalid_model, credential_override_lane_not_switchable) and fire-step (codex_override_conflict,
 *  codex_pool_unavailable) ones; the PRD #4320 provider refusals (provider_source_unusable,
 *  provider_lane_unsupported, provider_model_unmapped, provider_binding_stale,
 *  provider_destination_not_allowed, credential_override_provider_source) and the PRD #4540
 *  inherited-binding provider_not_granted are in EffectiveRefusal
 *  and so in this union too. It mirrors handler/effective_settings_schedule.go and the
 *  scheduler's skip reasons it maps. */
type ScheduleRefusal =
  | EffectiveRefusal | "invalid_model" | "credential_override_lane_not_switchable"
  | "codex_override_conflict" | "codex_pool_unavailable";

/** POST /api/me/effective-settings/schedule-preview body. Without `schedule_id` it is a draft and
 *  `target` is required; with it, supplied fields replace the stored ones. `harness`, `model` and
 *  `credential_override` distinguish omitted (as stored) from null (clear). */
export interface ScheduleSettingsPreviewRequest {
  provider?: string | null;
  repo_id?: string;
  issue_iid?: number;
  schedule_id?: string;
  target?: string;
  harness?: string | null;
  model?: string | null;
  override_subagent_model?: boolean;
  credential_override?: StartPreviewCredentialOverride | null;
}

/** One own subagent whose template pins a model for the harness. */
export interface EffectiveSubagentPin {
  name: string;
  model: string;
}

/** How a run's subagents pick a model. `lead_value` "" means the SDK decides. `pinned` lists at
 *  most 32 subagents sorted by name; `pinned_truncated` says there were more. */
export interface EffectiveSubagents {
  mode: "follow_lead" | "own_pins";
  lead_value: string;
  pinned: EffectiveSubagentPin[];
  pinned_truncated: boolean;
  /** Labels; `repo_agents_not_predicted` is always present. */
  notes: string[];
}

/** One harness a creation-time policy might choose for a schedule fire, computed as if it were
 *  chosen. A refused branch has null worker_model, worker_effort, credential and subagents and
 *  carries its own refusal; both refusal fields are null on a valid branch. */
export interface ScheduleAlternative {
  harness: string;
  worker_model: EffectiveModelCell | null;
  worker_effort: EffectiveEffortCell | null;
  credential: Credential | null;
  subagents: EffectiveSubagents | null;
  refusal: ScheduleRefusal | null;
  refusal_detail: EffectiveRefusalDetail | null;
  /** PRD #3252: the harness plan-phase pair; omitted unless the planning lane applies. */
  plan_phase?: EffectivePlanPhase;
}

/** The schedule-preview response: what firing the schedule now and claiming the run would use.
 *  When the harness is chosen at creation, `harness.value` is null, the four harness-dependent
 *  fields are null and `alternatives` lists Claude then Codex. A top-level `refusal` is set for a
 *  save-step failure, a failure before the harness is decided, a fire-rule refusal on a known
 *  harness, or when every alternative is refused for the same reason. */
export interface ScheduleSettingsPreview {
  provider_candidates?: StartPreviewProvider[];
  provider?: StartPreviewProvider;
  version: number;
  harness: HarnessValue | null;
  refusal: ScheduleRefusal | null;
  refusal_detail: EffectiveRefusalDetail | null;
  worker_model: EffectiveModelCell | null;
  worker_effort: EffectiveEffortCell | null;
  credential: Credential | null;
  subagents: EffectiveSubagents | null;
  notes: string[];
  alternatives?: ScheduleAlternative[];
  /** PRD #3252: the harness plan-phase pair of a fire on its harness; omitted unless the planning lane
   *  applies (carried per alternative when the harness is chosen at creation). */
  plan_phase?: EffectivePlanPhase;
}

export interface UserSettings {
  vault_auto_reunlock?: boolean;
  cross_check_pins?: CrossCheckPinDTO[];
  /** @deprecated PRD #1551 D2: superseded by the explicit per-harness lanes below.
   *  Kept for one compatibility release as a server-projected legacy field — the
   *  server derives it from the effective-harness lane, so a stale client reading it
   *  still sees a coherent single model. New clients read default_claude_model /
   *  default_codex_model and never write default_model. Null means inherit. */
  default_model: string | null;
  /** Per-user Claude worker-model default (PRD #1551 M1/D2); null = inherit the lead
   *  template's model. Optional so an older server that predates the split reads as
   *  inherit; the server sends it going forward. Validated by the same model rules as
   *  default_model, and a curated Codex id is rejected here (D3 cross-vocabulary 400). */
  default_claude_model?: string | null;
  /** Per-user Codex worker-model default (PRD #1551 M1/D2); null = inherit the Codex
   *  fallback (gpt-6.2-sol). Optional for the same back-compat reason. Unlike the other
   *  lanes it accepts a custom id (D5), but a known Claude alias is rejected here (D3). */
  default_codex_model?: string | null;
  /** Per-user default reasoning effort (PRD #617); null means the user has not chosen
   *  (inherit), which resolves to the uzi default (`medium`) at claim assembly (issue
   *  #1157). One of low|medium|high|xhigh|max when set. */
  default_effort: string | null;
  /** Independent Codex effort; null inherits medium. Optional for older servers. */
  default_codex_effort?: string | null;
  /** Per-user judge model override (PRD #69 M2); null means inherit the instance
   *  judge_model (which itself falls back to opus). Written through PUT /me/settings
   *  alongside default_model, validated by the same model rules. */
  judge_model: string | null;
  /** Per-user Codex judge model (PRD #3245); null inherits the instance Codex judge
   *  model, then the built-in. A curated Codex id when set. Optional for older servers. */
  codex_judge_model?: string | null;
  /** Read-only resolved view of both judge lanes (PRD #3245), claude then codex.
   *  Never sent on a PUT. Optional for older servers. */
  judge_models?: ModelSettingCell[];
  /** Read-only resolved view of both ordinary effort preferences (PRD #3247), claude
   *  then codex. Never sent on a PUT. Optional for older servers. */
  effort_settings?: EffortSettingCell[];
  /** Per-user run-summary model override (PRD #362 M2); null means inherit the
   *  instance summary_model (which itself falls back to haiku). Written through
   *  PUT /me/settings alongside judge_model, validated by the same model rules. */
  summary_model: string | null;
  /** Per-user Codex summary model (PRD #3248); null inherits the instance Codex summary
   *  model, then the built-in. A Codex role id when set. Optional for older servers. */
  codex_summary_model?: string | null;
  /** Read-only resolved view of both summary lanes (PRD #3248), claude then codex.
   *  Never sent on a PUT. Optional for older servers. */
  summary_models?: ModelSettingCell[];
  /** Per-user task-review model for the optional `uzi handoff --review` pass (PRD #1570);
   *  null inherits the built-in default. Claude lane: any non-Codex model id. */
  task_review_model?: string | null;
  /** Per-user Codex task-review model (PRD #1570); null inherits the built-in default. */
  codex_task_review_model?: string | null;
  /** Read-only resolved view of both task-review lanes (PRD #1570), claude then codex. */
  task_review_models?: ModelSettingCell[] | null;
  /** Per-user task-review effort per harness (PRD #1570 M2): a level, "runtime", or null =
   *  inherit the worker effort. */
  task_review_effort?: string | null;
  codex_task_review_effort?: string | null;
  /** Read-only resolved task-review effort cells, claude then codex. Never sent on a PUT. */
  task_review_efforts?: EffortSettingCell[] | null;
  /** Per-user planning model and effort (PRD #3252); null inherits. Optional for
   *  older servers. */
  planning_claude_model?: string | null;
  planning_claude_effort?: string | null;
  planning_codex_model?: string | null;
  planning_codex_effort?: string | null;
  /** Read-only resolved planning cells (PRD #3252), Claude then Codex cells. Never sent on a PUT. */
  planning_models?: ModelSettingCell[];
  planning_efforts?: EffortSettingCell[];
  theme: string | null;
  /** PRD #1167 "Lights on" (m2): the four RAW per-user appearance overrides, each
   *  null = inherit the instance default. appearance_mode is system|light|dark;
   *  light_theme / dark_theme are theme ids of the matching polarity; typeface is
   *  system|plex. Resolved against the instance defaults by theme.resolveAppearance.
   *  These supersede the single-value `theme` above, which stays for the legacy chain. */
  appearance_mode: string | null;
  light_theme: string | null;
  dark_theme: string | null;
  typeface: string | null;
  /** Raw per-user choice for animated sidebar icons; null = inherit the instance
   *  default (on). Optional for older servers: absent follows the default, never
   *  a stored false. */
  sidebar_motion?: boolean | null;
  /** Resolved sidebar-icon animation flag (override else the server default).
   *  Read-only; never sent on a PUT. Optional for older servers. */
  effective_sidebar_motion?: boolean;
  /** Ids of NON-default tokens whose rate meters the user also wants on the
   *  sidebar rail. The default token always shows and is never listed here.
   *  Absent (older server) reads as []: default-only, the pre-feature look. */
  sidebar_token_ids?: string[];
  /** Ids of LINKED Codex subscription accounts the user surfaced on the sidebar rail
   *  (PRD #1209 M1) — the codex sibling of sidebar_token_ids. The default account always
   *  shows and is never listed here; the server prunes stale ids on read. Absent (older
   *  server) reads as []: default-only. */
  sidebar_codex_account_ids?: string[];
  /** Per-user opt-in for the MR review watcher (PRD #700 M5/M6); default ON.
   *  null/absent reads as enabled (the default-ON state); an explicit false means
   *  the user opted this account out, so the watcher stops auto-reworking their MRs.
   *  The admin global kill-switch is separate. */
  mr_rework_enabled?: boolean | null;
  /** Per-user switch for the model-written "Now" line on the run progress card (PRD #2603);
   *  default ON. null/absent reads as enabled; an explicit false opts this account out. The
   *  instance kill-switch (AppSettings.now_summary_enabled) is separate. */
  now_summary_enabled?: boolean | null;
  /** PRD #3522: weekly usage reserve threshold (1..100), null when off. */
  weekly_reserve_pct?: number | null;
  /** PRD #3522: also pause running runs at the reserve (default true). */
  weekly_reserve_pause_running?: boolean;
  /** PRD #4123: the weekly-limit early-warning margin in percentage points (0..50, default 15);
   *  0 turns the early warnings off (park explanations stay). Written only through
   *  PUT /me/weekly-warning-margin. Absent on a server that predates the setting. */
  weekly_warning_margin_pts?: number;
  /** Issue #3719: how a new Codex run chooses its login. "default" binds the default alias;
   *  "auto" picks among the pooled aliases. Absent on a server that predates the setting. */
  codex_account_mode?: CodexAccountMode | string;
  /** Owner opt-in, written only through PUT /me/harness-overflow. */
  harness_overflow_enabled: boolean;
  /** Per-user default harness (PRD #1429 M1 / D3); null = "no preference", so implicit run
   *  creation falls through the D11 resolver. One of claude|codex when set; the web Run
   *  Defaults page writes it. */
  default_harness: Harness | null;
  /** Per-user "Judge runs on" (PRD #3257); null = same as the run being reviewed. One of
   *  claude|codex when set. Always present on the wire, like default_harness. */
  judge_runs_on: Harness | null;
  /** Provider the Claude lane runs on (PRD #4320); null = the vendor Claude ladder. Always on the
   *  wire; typed optional so pre-feature fixtures stay valid until the UI milestone. Read-only
   *  on the settings PUT: it is set by PUT /api/me/providers/claude-source. */
  claude_provider_id?: string | null;
  codex_provider_id?: string | null;
}

// UserSettingsPatch is the PATCH-like body of PUT /me/settings: a field present
// is applied (null clears it), a field absent is left unchanged — so the model
// card and the Appearance picker save independently over the one endpoint.
export interface UserSettingsPatch {
  vault_auto_reunlock?: boolean;
  cross_check_pins?: { stage: "plan" | "code"; harness: Harness; model?: string | null; effort?: string | null }[];
  /** @deprecated PRD #1551 D3: the legacy single-model field. New clients (the grouped
   *  Run Defaults card) send default_claude_model / default_codex_model instead and never
   *  send this. Kept only for the bounded stale-client bridge, where the server routes it
   *  to the effective-harness lane. */
  default_model?: string | null;
  /** Per-user Claude worker-model default (PRD #1551 M1); present-null clears to inherit,
   *  a value sets it, absent leaves it untouched. */
  default_claude_model?: string | null;
  /** Per-user Codex worker-model default (PRD #1551 M1); present-null clears to inherit,
   *  a value (curated or custom, D5) sets it, absent leaves it untouched. */
  default_codex_model?: string | null;
  /** Per-user reasoning effort (PRD #617); present-null clears back to inherit. */
  default_effort?: string | null;
  default_codex_effort?: string | null;
  /** Per-user planning model and effort (PRD #3252); present-null clears to "Same as the run". */
  planning_claude_model?: string | null;
  planning_claude_effort?: string | null;
  planning_codex_model?: string | null;
  planning_codex_effort?: string | null;
  /** Per-user judge model (PRD #69 M2); present-null clears back to inherit. */
  judge_model?: string | null;
  /** Per-user Codex judge model (PRD #3245); present-null clears back to inherit. */
  codex_judge_model?: string | null;
  /** Per-user run-summary model (PRD #362 M2); present-null clears back to inherit. */
  summary_model?: string | null;
  /** Per-user Codex summary model (PRD #3248); present-null clears back to inherit. */
  codex_summary_model?: string | null;
  /** Per-user task-review models (PRD #1570); present-null clears back to the built-in. */
  task_review_model?: string | null;
  codex_task_review_model?: string | null;
  /** Task-review efforts (PRD #1570 M2): a level or "runtime"; present-null clears to inherit. */
  task_review_effort?: string | null;
  codex_task_review_effort?: string | null;
  theme?: string | null;
  /** PRD #1167 "Lights on" (m2): tri-state appearance override fields — absent leaves
   *  the field unchanged, present-null clears it back to inherit, a value sets it
   *  (validated server-side by the polarity-aware theme narrowers). Explicit fields win
   *  over the legacy `theme` mapping when both are present in one PUT. */
  appearance_mode?: string | null;
  light_theme?: string | null;
  dark_theme?: string | null;
  typeface?: string | null;
  /** Sidebar icon animations: absent keeps, true/false sets, null clears back to
   *  inherit. */
  sidebar_motion?: boolean | null;
  /** Replaces the whole sidebar-token set (null clears it); absent leaves it. */
  sidebar_token_ids?: string[] | null;
  /** Replaces the whole sidebar Codex-account set (null clears it); absent leaves it.
   *  A well-formed id that is not one of the caller's linked accounts is a 400 (unlike
   *  sidebar_token_ids, which silently drops); the default account is excluded, not
   *  rejected (PRD #1209 M1). */
  sidebar_codex_account_ids?: string[] | null;
  /** Per-user MR-review-watcher opt-in (PRD #700 M6); present-false opts out,
   *  present-true (or null clearing back to the default-ON) re-enables. */
  mr_rework_enabled?: boolean | null;
  /** Per-user "Now" summary switch (PRD #2603); present-false opts out, present-true (or
   *  null clearing back to the default-ON) re-enables. */
  now_summary_enabled?: boolean | null;
  /** Per-user default harness (PRD #1429 M1 / D3); present-value sets the pin (claude|codex),
   *  present-null clears back to "no preference", absent leaves it unchanged. */
  default_harness?: Harness | null;
  /** Per-user "Judge runs on" (PRD #3257); same tri-state as default_harness: a value sets the
   *  judge harness, null clears back to "same as the run", absent leaves it unchanged. */
  judge_runs_on?: Harness | null;
}

/** One cross_check_pins cell of PUT /me/model-settings: omitted members stay unchanged,
 *  null clears that member's override. */
export interface ModelSettingsPinPatch {
  stage: "plan" | "code";
  harness: Harness;
  model?: string | null;
  effort?: string | null;
}

/** PUT /api/me/model-settings body (PRD #3263): the closed 19-key allowlist, written in one
 *  transaction. Omitted keys stay unchanged; null clears an override. Values are validated
 *  server-side, so the scalars are plain strings here. */
export interface ModelSettingsPatch {
  default_harness?: string | null;
  default_claude_model?: string | null;
  default_codex_model?: string | null;
  default_effort?: string | null;
  default_codex_effort?: string | null;
  planning_claude_model?: string | null;
  planning_claude_effort?: string | null;
  planning_codex_model?: string | null;
  planning_codex_effort?: string | null;
  judge_runs_on?: string | null;
  judge_model?: string | null;
  codex_judge_model?: string | null;
  summary_model?: string | null;
  codex_summary_model?: string | null;
  task_review_model?: string | null;
  codex_task_review_model?: string | null;
  task_review_effort?: string | null;
  codex_task_review_effort?: string | null;
  cross_check_pins?: ModelSettingsPinPatch[];
}

/** The 200 body of PUT /me/model-settings: the canonical settings read after commit, and the
 *  effective-settings prediction. `effective` is null, with effective_error
 *  "settings_effective_readback_failed", when only the prediction could not be read: the save
 *  still committed. */
export interface ModelSettingsSaveResponse {
  settings: UserSettings;
  effective: EffectiveSettings | null;
  effective_error?: string;
}

/** One entry of the 400 `errors` array of PUT /me/model-settings. stage/harness/member are set
 *  only for a cross_check_pins cell defect. */
export interface ModelSettingsFieldError {
  field: string;
  message: string;
  stage?: "plan" | "code";
  harness?: Harness;
  member?: "model" | "effort";
}

// AgentTemplateScope mirrors the skill scopes (PRD #18 M6): builtin (shipped),
// global (admin, visible to all), user (self-service, owner-visible).
export type AgentTemplateScope = "builtin" | "global" | "user";

// SlackLink is the current user's own Slack linking state (PRD #25 M3), for the
// Settings → Notifications section. state is derived: unlinked (no resolved id) |
// pending (resolved, awaiting the Confirm DM) | confirmed. member_id is the manual
// override (null = rely on email auto-match); resolved_id is the effective linked
// Slack id (the override, else the cached email match). workspace is the
// server-derived Slack workspace connection state for this uzi instance (PRD #56):
// unconfigured (no Slack set up) | connecting (reconnecting) | connected | error.
export interface SlackLink {
  member_id: string | null;
  notify: boolean;
  resolved_id: string | null;
  confirmed: boolean;
  state: "unlinked" | "pending" | "confirmed";
  workspace: "unconfigured" | "connecting" | "connected" | "error";
}

// SlackNotifyPrefs is the current user's choice, per informational Slack event class
// (PRD #4849): "ping" posts a thread reply as before, "card_only" updates the live run
// card silently. Automation can also be "off", or "digest_only" (#4850 M2): no DM, the
// notice appears in the next daily digest. The server accepts "digest_only" only while
// digest_at is set (it refuses it otherwise, and refuses clearing digest_at while it is
// chosen); both may be sent in one PUT. Owner-action holds and account notices have no
// field: account notices always post, owner-action holds always post but an eligible hold
// waits out quiet hours. A server with no saved row reports every class as "ping".
//
// Quiet hours (PRD #4850): quiet_start and quiet_end are "HH:MM" wall-clock times (00:00
// to 23:59) read in the member's zone, both set or both "" (off); the window may cross
// midnight. decisions_respect_quiet lets plan and question cards wait for the window to
// end too. show_run_details (issue #4952, default false) makes active live run cards show
// the detailed view; unless it is true they stay compact, and terminal cards are unchanged.
// tz and tz_source are read-only: the IANA zone the times are read in ("UTC"
// when tz_source is "utc_fallback", meaning Slack reported none) and where it came from.
// "utc_fallback" is also what a PUT answers when its save committed but the follow-up read
// of the zone failed (the server still answers 200), so the zone line in Settings is a
// best-effort description, not proof that Slack reported no zone.
export interface SlackNotifyPrefs {
  outcome: "ping" | "card_only";
  progress: "ping" | "card_only";
  health: "ping" | "card_only";
  automation: "ping" | "off" | "digest_only";
  quiet_start: string;
  quiet_end: string;
  decisions_respect_quiet: boolean;
  // digest_at is the daily digest time ("HH:MM"), null when the digest is off; absent from a
  // server that predates the digest (#4850 M2).
  digest_at?: string | null;
  show_run_details: boolean;
  tz: string;
  tz_source: "slack" | "utc_fallback";
}

// SlackNotifyPrefsPatch is the PUT body: any subset of the writable fields. An omitted
// field keeps its stored value; quiet_start and quiet_end go together (both "" clears the
// window); digest_at null (or "") turns the daily digest off. tz and tz_source are read-only, and the server refuses a body that names them.
export type SlackNotifyPrefsPatch = Partial<Omit<SlackNotifyPrefs, "tz" | "tz_source">>;

// AgentTemplate is a stored agent definition. tools is null when the template
// inherits all tools; model/codex_model are the nullable Claude/Codex pins. scope/user_id
// carry the M6 ownership model; is_builtin is retained (== scope 'builtin').
export interface AgentTemplate {
  id: string;
  name: string;
  description: string;
  model: string | null;
  codex_model: string | null;
  // Per-harness reasoning-effort pins (PRD #3258): one of low|medium|high|xhigh|max, or null for
  // no pin. Optional for api/web rollout skew (a server that predates them omits the keys).
  effort?: string | null;
  codex_effort?: string | null;
  tools: string[] | null;
  prompt_body: string;
  is_builtin: boolean;
  scope: AgentTemplateScope;
  user_id: string | null;
  updated_by: string | null;
  // differs_from_builtin is computed server-side per request (issue #201 M4a):
  // whether this row's mutable columns still match the definition the
  // running release ships under the same name. It is false for anything that has
  // no shipped counterpart — a global row, a user row that merely shares a
  // builtin's name, and a builtin this release no longer ships.
  //
  // NON-OPTIONAL ON PURPOSE. With a `?` every mock literal stays silent and the
  // badge never renders in mock mode, which is exactly the blindness the web-ux
  // pass would then be unable to see. Declared required, typecheck names every
  // literal that has to be updated.
  differs_from_builtin: boolean;
  // origin is the scope-aware provenance of this row (PRD #602 M5): where its body
  // came from, distinct from `scope` (which is about visibility/ownership):
  //   - "embedded" — shipped with this binary, untouched (a pristine builtin);
  //   - "admin"    — a human admin edited a builtin away from the shipped default;
  //   - "synced"   — the body came from the configured agent-source repo (an
  //                  overridden builtin, scope='builtin', OR a synced-only role,
  //                  scope='global' with no embedded counterpart);
  //   - null       — no provenance applies (a plain admin `global`, a `user` row).
  // Optional for api/web rollout skew: a pre-#602 server omits the key. An absent
  // value reads as "embedded" for a builtin (see templateOrigin) so a missing field
  // never turns a shipped default into a synced/admin badge.
  origin?: "embedded" | "synced" | "admin" | null;
  created_at: string;
  updated_at: string;
}

// BuiltinDefinition is the definition THIS BINARY ships for a builtin template
// (GET /agent-templates/{id}/builtin, issue #201 M4a) — the shipped side of the
// drift comparison, served so the editor can show a diff BEFORE Reset overwrites
// the row. Null semantics match AgentTemplate's: model null = inherit, tools null
// = inherit all. It carries no id, scope or timestamps: it lives in the binary,
// not in a table.
export interface BuiltinDefinition {
  name: string;
  description: string;
  model: string | null;
  codex_model: string | null;
  effort?: string | null;
  codex_effort?: string | null;
  tools: string[] | null;
  prompt_body: string;
}

// AgentTemplateInput is the create/edit shape. name and scope are only sent on
// create (both immutable afterwards); scope is "global" (admin) or "user"
// (owner) — "builtin" is never creatable via the API. A blank/absent scope
// defaults to global server-side (the pre-M6 admin create).
export interface AgentTemplateInput {
  name?: string;
  description: string;
  model: string | null;
  // Omitted on PUT preserves the stored pin; null or blank clears it.
  codex_model?: string | null;
  // Omitted on PUT preserves the stored effort pin; null or blank clears it.
  effort?: string | null;
  codex_effort?: string | null;
  tools: string[] | null;
  prompt_body: string;
  scope?: "global" | "user";
}

// TemplateAllocation is one template in the caller's allocation view (PRD #18
// M7): whether it is a global default, the caller's own overlay (null = none),
// and the resolved effective decision (overlay wins, else the global default).
export interface TemplateAllocation {
  id: string;
  name: string;
  description: string;
  scope: AgentTemplateScope;
  is_builtin: boolean;
  global_default: boolean;
  my_override: boolean | null;
  effective: boolean;
}

// TemplateAllocationsInput is the replace-set write. Each half is optional: an
// omitted half is left untouched. global_default_ids is admin-only (the shared
// default set); my_overrides is the caller's own overlay.
export interface TemplateAllocationsInput {
  global_default_ids?: string[];
  my_overrides?: { template_id: string; enabled: boolean }[];
}

// ── Agent skills (PRD #16) ────────────────────────────────────────────────

// "product" (PRD #1909 M6 D9) is a product's approved skill set. The skills listing never
// returns it (product skills are managed per product under Admin, Products); it is here so
// every exhaustive scope mirror (SCOPE_LABEL) names it and a leaked row renders labelled.
export type SkillScope = "builtin" | "global" | "user" | "product";

// Skill is a stored SKILL.md playbook. body is the markdown content (returned,
// unlike a secret — it is user-authored and editable). user_id is set only for
// scope "user"; updated_by tracks the last editor (null on a pristine builtin).
export interface Skill {
  id: string;
  name: string;
  description: string;
  body: string;
  scope: SkillScope;
  user_id: string | null;
  updated_by: string | null;
  created_at: string;
  updated_at: string;
}

// SkillCreateInput is the create body. name and scope are set once (both
// immutable afterwards); scope is "global" (admin) or "user" (owner) — "builtin"
// is never creatable via the API.
export interface SkillCreateInput {
  name: string;
  description: string;
  body: string;
  scope: "global" | "user";
}

// SkillUpdateInput is the edit body: only description and body are mutable.
export interface SkillUpdateInput {
  description: string;
  body: string;
}

// AllocatedSkill is one skill allocated to an agent template, in the caller's
// view (no body — the allocation view lists what is attached, not its content).
export interface AllocatedSkill {
  skill_id: string;
  name: string;
  description: string;
  scope: SkillScope;
}

// TemplateSkills splits a template's allocations the caller may see into the
// shared (admin-managed) half and the caller's own overlay half. The union of
// the two is what the caller's runs on this template actually receive.
export interface TemplateSkills {
  shared: AllocatedSkill[];
  mine: AllocatedSkill[];
}

// AllocationsInput is the replace-set write. Each half is optional: an omitted
// (undefined) half is left untouched; a provided array fully replaces that half.
// shared is admin-only; mine is any user's own overlay.
export interface AllocationsInput {
  shared_skill_ids?: string[];
  my_skill_ids?: string[];
}

// Privilege report (PRD #5): the token-level and per-repo least-privilege
// findings the checker produced. status is the denormalized worst-case tier.
export type PrivilegeStatus = "ok" | "warnings" | "violations" | "error";

export interface PrivilegeTokenReport {
  scopes: string[];
  active: boolean;
  expires_at?: string;
  violations: string[];
  warnings: string[];
}

// A per-repo finding's severity (PRD #66 D5/D6). "block" findings mean the bot can
// reach the default branch (or uzi could not tell — fail closed); "warn" are
// advisory. Mirrors privcheck.Severity's json values exactly.
export type PrivilegeSeverity = "block" | "warn";

// One coded per-repo finding (PRD #66 D5). code is the stable enum
// (default_branch_unprotected, write_role_can_push, …); severity comes from the
// server's single findingSeverity table; message is human copy. Mirrors
// privcheck.Finding's json tags (code, severity, message) exactly.
export interface PrivilegeFinding {
  code: string;
  severity: PrivilegeSeverity;
  message: string;
}

export interface PrivilegeRepoReport {
  repo_id: string;
  path: string;
  // The bot's role on the repo as the neutral forge.Role enum
  // (none|read|write|admin|owner), PRD #65 D7. Was a raw GitLab access level
  // (number); it is now a string because Forgejo has no numeric levels and mapping
  // write→30 would be a driver lying to satisfy a GitLab-shaped contract. Display
  // only — the checker asserts role against RoleWrite server-side and renders any
  // violation copy itself, so the web never compares this numerically.
  role: string;
  member: boolean;
  // Coded per-repo findings (PRD #66 D5), replacing the old free-text
  // violations/warnings string slices. Always present (server serializes [] not
  // null); split by severity at the call site.
  findings: PrivilegeFinding[];
}

export interface PrivilegeReport {
  checked_at: string;
  token: PrivilegeTokenReport;
  repos: PrivilegeRepoReport[];
  status: PrivilegeStatus;
}

export interface ForgeConnection {
  id: string;
  forge_type: string;
  base_url: string;
  bot_username: string;
  bot_forge_user_id: number;
  // human_username is the owning user's own forge account, used for autopilot
  // attribution (PRD #19 M3). Null until the user declares it.
  human_username: string | null;
  created_at: string;
  last_verified_at: string | null;
  // Least-privilege surfacing. A null status means never checked (unchecked
  // badge, never a tick); the report is null until the first check.
  privilege_status: PrivilegeStatus | null;
  privilege_checked_at: string | null;
  privilege_report: PrivilegeReport | null;
}

// PipelineStatus is a watched ref's latest CI pipeline (PRD #6), or null on a DTO
// when the ref has no CI or has not been synced yet. status is the raw GitLab
// pipeline status; the web layer collapses it to a badge tone (pipelineBadge.ts).
// web_url links to the pipeline on the forge; synced_at drives badge staleness.
export interface PipelineStatus {
  /** The watched ref this pipeline is for (default branch or an agent branch) —
   *  what the Fix CI trigger POSTs to fix it (PRD #6). */
  ref: string;
  status: string;
  web_url: string;
  pipeline_id: number;
  synced_at: string;
}

// A repo's link to an issue tracker project and eligibility tag, as stored at link time.
export interface RepoIssueTrackerLink {
  connection_id: string;
  project_id: string;
  project_short_name: string;
  tag_id: string;
  tag_name: string;
  // RFC 3339.
  linked_at: string;
}

export interface Repo {
  ignored_inferred_capabilities?: string[];
  /** Separate checker consent; absent on older APIs means off. */
  cross_check_repo_instructions_enabled?: boolean;
  code_cross_check_guidance?: string | null;
  /** Live environment variables (enabled and disabled; not those pending deletion). */
  env_var_count: number;
  id: string;
  connection_id: string;
  forge_project_id: number;
  path_with_namespace: string;
  web_url: string;
  default_branch: string | null;
  enabled: boolean;
  // Repo-skills opt-in (PRD #16): when true, a run on this repo also loads
  // skills from the repo's own .claude/skills/ (skills only, never hooks/
  // settings/commands). Default false.
  repo_skills_enabled: boolean;
  agent_source_default?: AgentSource | null;
  // Repo-instructions opt-in (PRD #246): when true, the lead reads the repo's
  // root CLAUDE.md as nonce-fenced, advisory, lead-only context. It is the second
  // capability behind the "Trusted repo" affordance, independently revocable from
  // repo_skills_enabled. Default false.
  repo_claudemd_enabled: boolean;
  // Tier-2 opt-in (PRD #18 M5): when true, a run on this repo also unions the
  // packages from the repo's own devbox.json (packages-only). Default false.
  repo_devbox_opt_in: boolean;
  // Per-repo self-improve dogfooding capability (PRD #686): when true, a
  // scheduled self-improvement run on this repo folds the owner's improve_uzi
  // judge backlog into the cycle and selects the uzi-specific worker directive.
  // Default false (a normal project gets the generic "improve this project" run).
  repo_fold_improve_uzi_backlog: boolean;
  // Static per-repo capability hint (PRD #84 M2): a server-owned subset of the
  // capability vocabulary ({docker, jvm}). A run on this repo inherits these as its
  // required_capabilities, so the scheduler routes it only to a worker that has them.
  // The server capability.Filters the list, so only valid names persist. Default [].
  required_capabilities?: string[];
  // Default-branch CI status (PRD #6), null when there is no cached default-branch
  // pipeline (no CI, MR-only pipelines, or not yet synced).
  pipeline: PipelineStatus | null;
  // Admin per-repo guardrail override metadata (PRD #66 D8), null when no override
  // is active. Display-only surfacing shipped by M8 so M9 can render the badge; M8
  // itself adds no UI control. Shares the GuardrailOverrideMeta shape with BlockedRepo.
  guardrail_override?: GuardrailOverrideMeta | null;
  // Server-computed "would a run be refused on this repo right now" (PRD #66 M9,
  // D8): the stored findings run through the single shared Go downgrade + Blocks(),
  // with the override already applied. The badge STATE reads THIS boolean and never
  // re-derives the waivable set. False on a never-checked connection is "unknown,
  // not safe" — the enable/run gates still fail closed server-side.
  guardrail_blocked: boolean;
  // Computed, caller-scoped "is this repo on the global Docker-worker allowlist"
  // (PRD #361): a boolean about the caller's own repo, never the list. Set by the
  // list handlers, like guardrail_blocked. Drives the Repos-page Setup chip.
  docker_allowlisted: boolean;
  // Computed, caller-scoped "is a run on this repo actually blocked by the Docker-
  // allowlist gap right now" (PRD #361): enabled repo, a queued run, ≥1 online worker,
  // and zero eligible online workers. Drives the Setup chip's info escalation; computed
  // from eligibility, not the sweeper's health text. Set by the list handlers.
  docker_blocked: boolean;
  // The repo's link to an external issue tracker project (PRD #4173 M6). The key is
  // absent when the repo is not linked; null is tolerated and reads the same.
  issue_tracker_link?: RepoIssueTrackerLink | null;
  // Advisory, absent when false: the repo still awaits its first enable, is not linked,
  // and an issue tracker allowlist or connection exists, so the link control is offered.
  // The link service decides and refuses; the web shows its answer.
  issue_tracker_linkable?: boolean;
  // Caller-scoped GitHub Projects v2 sync-health summary (PRD #576 M2), null/absent
  // when the repo is not linked. Drives the Sync badge tone: linked && healthy → green
  // (ok), linked && !healthy (last_error set) → danger, absent → neutral. Derived from
  // the github_project_links row (last_error/last_synced_at); set by the list handlers.
  github_project_sync?: {
    linked: boolean;
    healthy: boolean;
    last_error?: string;
    last_synced_at?: string;
  } | null;
  // Latest guardrail override-request state for a not-yet-enabled repo (issue #1432),
  // absent/null otherwise. List-computed like guardrail_blocked — never set on the
  // single-repo PUT/PATCH responses. Drives the member's pending/approved/rejected
  // affordance; the live enable guard stays authoritative regardless of this state.
  override_request?: OverrideRequestState | null;
}

// GuardrailOverrideMeta is the audit metadata for an active admin per-repo guardrail
// override (PRD #66 D8): the reason, the actor (email when resolvable, else the raw
// id), and when it was set.
export interface GuardrailOverrideMeta {
  reason: string;
  by: string;
  at: string;
}

// OverrideRequestState is the member-facing state of a guardrail override request
// (issue #1432): the current status, the reason the owner gave, when it was raised,
// and — once an admin decides — when and any note. Mirrors apitypes.OverrideRequestStateDTO.
export interface OverrideRequestState {
  status: string;
  reason: string;
  created_at: string;
  decided_at: string | null;
  decision_note: string | null;
}

// GitHub Projects v2 sync status for one repo (PRD #534). Returned by the
// per-repo status endpoint when the repo is linked; a 404 means "not linked"
// (indistinguishable from a non-owner probe — existence-hiding is intentional).
export interface ProjectSyncStatus {
  project_number: number;
  owned_by_uzi: boolean;
  last_synced_at: string | null;
  last_error: string | null;
  item_count: number;
  // Board columns with no matching Status option at the last adopt/resync (PRD #576
  // M3): the panel surfaces them with a Resync prompt. Always an array from the server
  // (never null); optional here so a pre-M3 fixture without the field still typechecks.
  unmatched_columns?: string[];
  // True when the synced Status field has no "Done" option, so closed issues cannot show
  // a Done status (PRD #584 M4). Optional so a pre-M4 fixture without the field typechecks.
  no_done_option?: boolean;
}
// Which GitHub owner a provision/adopt targets (PRD #534): the connecting user,
// an org, or the token's own viewer. "user" is the default.
export type ProjectSyncOwnerKind = "user" | "org" | "viewer";

// BlockedRepo is one row of the admin cross-user blocked-repos list (PRD #66 M9,
// D8): a repo that is blocked by the guardrail OR carries an active admin override.
export interface BlockedRepo {
  id: string;
  path: string;
  owner_id: string;
  owner_email: string;
  forge_type: string;
  // Blocked is the stored-report equivalent of Repo.guardrail_blocked. An
  // overridden-clean repo reads false but still appears; an overridden repo whose
  // only finding is protection_unreadable reads true (the override never waives it).
  blocked: boolean;
  // Human messages of the block findings; empty for an overridden-clean repo.
  block_messages: string[];
  guardrail_override: GuardrailOverrideMeta | null;
  // The owning connection's last privilege-check state; null when never checked.
  privilege_status: string | null;
  privilege_checked_at: string | null;
}

// GuardrailFinding is one coded blocking privcheck finding snapshotted onto a
// guardrail override request (issue #1432): the reason an enable was refused,
// carried for audit/display so an admin sees WHY without a fresh forge read.
// severity is a plain string (the wire carries "block"/"warn", but the contract
// fixture uses a generic populated value, so it is not narrowed to a union).
// Mirrors apitypes.GuardrailFindingDTO.
export interface GuardrailFinding {
  code: string;
  severity: string;
  message: string;
}

// GuardrailOverrideRequest is one row of the admin cross-user override-request
// queue (issue #1432): a member's pending request that an admin allow a guardrail-
// blocked repo, joined to its repo path, owning user (id + email), and forge type
// so the admin can triage the whole queue without a per-row fan-out. findings is
// the audit/display snapshot of what blocked the enable. Mirrors
// apitypes.GuardrailOverrideRequestDTO.
export interface GuardrailOverrideRequest {
  id: string;
  repo_id: string;
  repo_path: string;
  owner_id: string;
  owner_email: string;
  forge_type: string;
  reason: string;
  findings: GuardrailFinding[];
  status: string;
  created_at: string;
}

// Mirrors apitypes.AdminDockerAllowlistRepoDTO.
export interface AdminDockerAllowlistRepo {
  id: string;
  path_with_namespace: string;
  enabled: boolean;
  owner_email: string;
  connection_id: string;
  forge_type: string;
  base_url: string;
}

// GET /api/admin/docker-allowlist-repos always returns an array.
export interface AdminDockerAllowlistRepos {
  repos: AdminDockerAllowlistRepo[];
}

// AdminBlockedRepos is the GET /api/admin/blocked-repos envelope (PRD #66 M9). When
// checks_unknown is true at least one connection was never privilege-checked, so an
// empty list is "unknown", NOT "none blocked" (R1) — the page says so.
export interface AdminBlockedRepos {
  repos: BlockedRepo[];
  checks_unknown: boolean;
  // The PENDING cross-user guardrail override requests (issue #1432): members who
  // could not enable a blocked repo asking an admin to allow it. REQUIRED, never
  // optional — the handler initializes it to an empty slice, so an admin with no
  // pending requests sees [] rather than null.
  requests: GuardrailOverrideRequest[];
}

// RepoActivity is one row of GET /api/admin/repo-activity (issue #4334): a repo's id, forge
// path, whether it is enabled and when its newest run of any kind was created (null when it
// has never run). `path_with_namespace` is user-controlled: sanitize before rendering.
export interface RepoActivity {
  id: string;
  path_with_namespace: string;
  enabled: boolean;
  last_run_at: string | null;
}

// AdminRepoActivity is the GET /api/admin/repo-activity envelope: every enabled repo plus
// every disabled repo that has a listed non-terminal run. The handler always sends an array
// (never null), so an empty list is "no repos", not "unknown".
export interface AdminRepoActivity {
  repos: RepoActivity[];
}

// EgressProfileWarning is a note about a stored host entry of an egress profile (PRD
// #1906 Decision 4), mirroring apitypes.EgressProfileWarningDTO. Codes:
// "multi_publisher_override" (a multi-publisher host admitted by an explicit override),
// "multi_publisher_needs_override" (reads only: the built-in list now flags a stored entry
// that has no override, so it matches nothing), "stale_entry" (reads only: the current
// rules refuse a stored entry, so it matches nothing). `message` is server text: render
// it as plain text.
export interface EgressProfileWarning {
  entry: string;
  code: string;
  message: string;
}

// EgressProfile is the admin view of one egress profile ("site list", PRD #1906 M1),
// mirroring apitypes.EgressProfileDTO: GET/POST/PUT /api/admin/egress-profiles. `hosts`
// are the normalized entries (an exact host or "*.base"; a wildcard matches proper
// subdomains only, not the apex); `multi_publisher_override` is the subset of `hosts` the
// admin accepted despite the multi-publisher warning. The api always sends [] (never
// null) for the three arrays.
export interface EgressProfile {
  id: string;
  name: string;
  description: string;
  hosts: string[];
  multi_publisher_override: string[];
  warnings: EgressProfileWarning[];
  created_by: string | null;
  updated_by: string | null;
  created_at: string;
  updated_at: string;
}

// EgressProfileWriteInput is the PUT body (the name is immutable and not sent); the POST
// body adds `name`. Every PUT replaces description, hosts and overrides in full.
export interface EgressProfileWriteInput {
  description: string;
  hosts: string[];
  multi_publisher_override: string[];
}

// EgressProfileProblem is one entry of a 422 `invalid_egress_profile` body's `problems`:
// `field` is "name", "description", "hosts", "hosts[3]" or "multi_publisher_override[0]";
// `entry` echoes the refused entry as sent, when there is one. Server text: plain text only.
export interface EgressProfileProblem {
  field: string;
  entry?: string;
  code: string;
  message: string;
}

export interface BoardColumn {
  label_name: string;
  position: number;
}

// Tool allowlist entry (PRD #18 M4): an admin-permitted package. pinned_version,
// when set, requires the profile to request exactly that version.
export interface ToolAllowlistEntry {
  id: string;
  name: string;
  pinned_version: string | null;
  note: string | null;
  updated_by: string | null;
  created_at: string;
  updated_at: string;
}

// Per-repo run environment variables (PRD #4416 M1). A secret's value is never
// returned: `value` is null for it. A plain value is null only while the vault is
// locked (`value_withheld`).
export type RunEnvState = "enabled" | "disabled" | "pending_deletion";

export interface RunEnvVar {
  var_id: string;
  name: string;
  secret: boolean;
  description: string;
  value: string | null;
  value_withheld: boolean;
  state: RunEnvState;
  rev: number;
  disabled_at: string | null;
  created_at: string;
  updated_at: string;
}

export interface RunEnvCounts {
  total: number;
  disabled: number;
  pending_deletion: number;
  limit: number;
}

export interface RunEnvList {
  variables: RunEnvVar[];
  counts: RunEnvCounts;
  vault_locked: boolean;
}

/** Write body: every field optional; an omitted value keeps the stored one. */
export interface RunEnvWriteInput {
  value?: string;
  secret?: boolean;
  description?: string;
}

export interface RunEnvDeleteResult {
  state: "deleted" | "pending_deletion";
}

export interface ToolAllowlistWriteInput {
  name?: string; // create only; ignored on update
  pinned_version?: string;
  note?: string;
}

// LatestRun is the newest run for a card's issue (PRD #12 M2), or null when the
// issue has never run. Display-only: no secrets. is_mine gates the in-app run-view
// link (a non-owner would 403 on the run); run_count drives the "×N" retry hint.
export interface LatestRun {
  publication_hold_reason?: string;
  fail_origin?: string | null;
  /** Stored creation history; [] on a current API. Optional for older payloads. */
  auto_approve_blocked_reasons?: string[];
  id: string;
  status: RunStatus;
  mr_iid: number | null;
  // Issue #2004: the whole-run duration anchors (see Run.first_started_at). Optional for
  // rollout skew: an older api omits both keys.
  first_started_at?: string | null;
  finished_at?: string | null;
  // Forge-supplied MR/PR web URL persisted by the worker at creation (PRD #65 D8),
  // null on runs created before it landed. Rendered directly through isHttpsUrl; a
  // null falls back to a forge-aware URL reconstruction (forgeUrls.ts) that picks the
  // path segment per forge_type. It is preferred as the forge's own canonical URL
  // (freshest, e.g. survives a repo rename), not because the fallback is forge-wrong.
  mr_web_url: string | null;
  // Last merge-request state the PRD #24 watcher observed for mr_iid
  // (opened|closed|merged|locked), null when never observed. Display-only hint
  // (PRD #33): mrChipState maps it to the chip variant. Kept fresh only for the
  // board card (the issue's latest run); a superseded run's value can be stale.
  mr_state: string | null;
  failure_reason: string | null;
  // Server-stamped stop signal (PRD #33, widened by #108 M5); null for every
  // non-stop run. Read by isStoppedRun, which renders the two HUMAN kinds as a calm
  // "stopped" and deliberately leaves "auto_stopped" looking like the breakage it is.
  stop_kind: StopKind | null;
  // Optional operator cancel reason or server-composed stop diagnostics. Owner-gated on the
  // shared board (the server sends it only to the run's owner, like failure_reason;
  // a non-owner viewer gets null). Untrusted free text — render via stripUnsafeChars.
  stop_reason: string | null;
  // issue #321: server-computed planning-phase display flag (true only while a run is
  // in its pre-approval PLANNING turn — running, iteration 0, no persisted plan yet).
  // OPTIONAL for the SAME api/web rollout skew as plan_source: a mid-deploy api pod that
  // predates the field omits the key, and an absent value reads as not-planning
  // (isPlanningRun requires `=== true`). Derived, not a real runs.status value.
  is_planning?: boolean;
  // issue #750: server-computed plan-revise display flag (true while the run's latest
  // {plan, plan_revising} message is a plan_revising — a "revise" replan in flight). The
  // server does NOT status-gate it, so the client combines it with status
  // (isRevisingRun requires status === "awaiting_approval" AND `=== true`). OPTIONAL for
  // the SAME rollout skew as is_planning: a pre-feature api pod omits the key, and an
  // absent value reads as not-revising. Derived, not a real runs.status value.
  is_revising?: boolean;
  // Run-health flag (PRD #47). health + health_since are non-sensitive (like
  // stop_kind) and always present. health_reason can name owner state ("your vault
  // is locked"), so the server sends it only to the run's owner (is_mine); a
  // non-owner viewer of a shared board gets null. runBadge shows the warn variant.
  health: RunHealth;
  health_reason: string | null;
  health_since: string | null;
  // deadline_at (PRD #1170): the server-computed wall-clock deadline for a RUNNING run,
  // null for a non-running/chat/judge/interactive run. Optional for the same api/web
  // rollout skew as is_planning: a pre-feature api pod omits the key.
  deadline_at?: string | null;
  // Read-time reason holding this queued run back; optional for api/web rollout skew.
  queue_reason?: QueueReason | null;
  // Read-time owner projection; foreign/admin shared reads redact account details.
  // Eligibility includes the per-run spread and is not a promised start time.
  codex_admission_class?: CodexAdmissionClass | null;
  codex_admission_eligible_at?: string | null;
  /** Owner-only active account cooldown; eligibility includes server spread, not dispatch time. */
  account_cooldown_class?: CodexAdmissionClass | null;
  account_cooldown_eligible_at?: string | null;
  // hold_reason (PRD #1226/#1497/#1732): why a `paused` run is server-held, null for an owner
  // pause or a non-paused run. Non-sensitive, so the board projection sends it on every card
  // (api/internal/handler/board.go latestRunDTO.HoldReason). effectiveRunStatus overlays
  // 'credential_disabled' so the card reads "waiting: credential disabled", not "paused",
  // 'credentials_reset' (PRD #3989) likewise reads "waiting: credentials were reset", and
  // 'provider_destination_not_allowed' / 'provider_binding_stale' (PRD #4320) read "provider URL not allowed: waiting" /
  // "provider binding changed: start a new run", and
  // the issue #3181 token-switch holds ('credential_switch_settling' / 'credential_switch_unsettled')
  // so they read "settling: token switch" / "held: token switch".
  // 'base_attestation_missing' (issue #3194) reads "base unverified: owner hold" likewise.
  // 'iteration_budget_exhausted' is a nonterminal owner hold: "Iteration limit reached".
  // Resume grants a fresh finite allowance; Extend adds wall time without resuming; Cancel ends it.
  // 'run_override_unavailable' (issue #3250) reads "model choice unavailable: owner hold".
  // 'provider_not_granted' (PRD #4540) reads "provider access revoked: owner hold" (owner Resume after
  // an admin restores access).
  // 'phase_switch_unavailable' (issue #3252) reads "planning switch unavailable: owner hold". The set of
  // these non-completion holds is NON_COMPLETION_HOLDS in lib/runBadge.ts.
  // Optional for api/web rollout skew: an absent key reads as no hold.
  hold_reason?: string | null;
  owner_name: string;
  worker_name: string | null;
  is_mine: boolean;
  run_count: number;
  created_at: string;
  updated_at: string;
}

export interface Card {
  iid: number;
  title: string;
  state: string;
  labels: string[];
  // The issue tracker's readable id (e.g. "ABC-12", PRD 4173 M4), set only for a repo linked
  // to an issue tracker. Shown in place of `#iid`. It does not decide eligibility: the
  // board payload's `eligibility_label` does.
  issue_key?: string;
  // Forge user ids assigned to the issue (PRD #767 M5). The board widens "is this card
  // uzi's to run" to "carries the `uzi` label OR the board's bot is one of these ids",
  // so this rides the card alongside labels. A current server always sends [] not null,
  // but the field is optional so a payload from an OLD api replica during a rollout skew
  // (a new web bootstrap reading an old card DTO that predates this field) does not throw
  // in the consumer — a missing value is treated as "no assignees".
  assignee_ids?: number[];
  web_url: string;
  // The card's forge ("gitlab"|"forgejo"|"github"), so the UI picks the per-card MR/PR noun
  // (PRD #65 D2). A cross-repo view mixes forges, so it rides each card.
  forge_type: string;
  author: string | null;
  has_prd_link: boolean;
  column: string;
  closed: boolean;
  conflict: boolean;
  // The issue's forge-side updated_at (RFC3339), for the board's "Last updated" sort
  // mode (PRD #102 M5). Always present: the column is NOT NULL server-side. Compare it
  // with Date.parse, never as a string — Go trims trailing zeros from RFC3339
  // fractional seconds, so "…T10:00:00Z" and "…T10:00:00.5Z" do not sort correctly
  // lexicographically.
  forge_updated_at: string;
  latest_run: LatestRun | null;
  // CI status of the card's most-recent run's branch (PRD #6), null when that run
  // has no branch, no CI, or the card has never run. Drives the per-card badge and
  // the Fix CI affordance.
  pipeline: PipelineStatus | null;
  // Automatic CI fixing has stopped on the latest run's branch (PRD #1650 D3a): the
  // attempt cap or a no-progress halt, so fixing that failure is up to the user. Read from the
  // autofix ledger, not from `pipeline`, so it shows even with no cached pipeline.
  // A current server always sends both (false / 0 when not halted); optional so the
  // many typed Card literals in mocks and tests need not spell them out.
  ci_autofix_halted?: boolean;
  ci_autofix_attempts?: number;
}

export interface Board {
  repo_id: string;
  path_with_namespace: string;
  web_url: string;
  // The board's forge ("gitlab"|"forgejo"|"github"), so board-level chrome (the "columns are
  // <forge> labels" hint, the create-issue "opened on <forge>" note) names the right
  // platform (PRD #65 D2). A board is one repo/connection, so it is a single value.
  forge_type: string;
  columns: BoardColumn[];
  cards: Card[];
  // Repo default-branch CI status (PRD #6, the board header badge), null when
  // there is no cached default-branch pipeline.
  pipeline: PipelineStatus | null;
  // The board's single connection's bot forge user id (PRD #767 M5). A card is
  // runnable when it carries the `uzi` label OR this id is one of its assignee_ids.
  // Per-connection (a user may have several connections with different bot ids), so it
  // rides the board, not the user session. 0 when unresolved (never marks a card).
  // Optional: an OLD api replica during a rollout skew may omit it entirely, which the
  // consumer treats as "no bot" (0), the same as unresolved.
  bot_forge_user_id?: number;
  // The repo's durable first-import status (issue #4399). null for a legacy or disabled
  // repo. Optional: an OLD api replica during a rollout skew omits it, which the board
  // treats the same as null (no banner).
  initial_import?: InitialImport | null;
  // The stored eligibility tag name of a repo linked to an issue tracker (PRD #4173 M6):
  // an issue is uzi's when its labels include it. Absent on an unlinked repo, where the
  // configured uzi label decides.
  eligibility_label?: string;
}

// InitialImport is a just-enabled repo's first issue import, as the board reports it.
// error_class is present only when state is "failed".
export interface InitialImport {
  state: "waiting" | "running" | "succeeded" | "failed";
  updated_at: string;
  error_class?: string;
}

// BoardPrefs is the current user's per-repo board view preferences (PRD #196 M3),
// persisted server-side (per account, per repo) rather than per browser. It is the
// stored row served by GET/PUT /repos/{id}/board/prefs.
//
// show_all is the per-account "show all other issues" boolean that drives the board's
// uzi-only / all toggle (PRD #764). extra_labels is retained on the wire (a nullable
// sentinel: null = not customised, an array = the user's absolute set) but is no longer
// consumed by the client under the single-`uzi`-label membership model — it is only
// round-tripped so the stored row stays intact. No row yet reads as
// { extra_labels: null, show_all: false }.
export interface BoardPrefs {
  extra_labels: string[] | null;
  show_all: boolean;
}

// IssueDetail is the in-app issue view payload (PRD #12 §3): the board card
// fields plus the issue description (rendered as markdown; it carries the PRD
// link). Fetched live from the forge, so unlike a board card it has no latest_run
// — the issue view shows full run history from a separate listRuns call instead.
export interface IssueDetail {
  iid: number;
  title: string;
  state: string;
  labels: string[];
  // Forge user ids assigned to the issue (PRD #767 M5), fresh from the live forge
  // fetch. The issue view evaluates the same "carries `uzi` OR assigned to the bot"
  // runnable predicate the board does. A current server always sends [] not null,
  // but the field is optional (matching Card.assignee_ids) so a payload from an OLD
  // api replica during a rollout skew that omits it does not throw in the consumer —
  // a missing value is treated as "no assignees".
  assignee_ids?: number[];
  web_url: string;
  author: string | null;
  has_prd_link: boolean;
  column: string;
  closed: boolean;
  conflict: boolean;
  description: string;
  // The issue's forge ("gitlab"|"forgejo"|"github"), so the "Open on <forge>" button names
  // the right platform (PRD #65 D2).
  forge_type: string;
  // The repo's connection's bot forge user id (PRD #767 M5), so the issue view can
  // evaluate assignment-eligibility with the same predicate as the board. Per-connection.
  // Optional (matching Board.bot_forge_user_id): an OLD api replica during a rollout
  // skew may omit it entirely, which the consumer treats as "no bot" (0), the same as
  // unresolved.
  bot_forge_user_id?: number;
  // The issue's key ("ABC-12") and the stored eligibility tag name, on a repo linked to
  // an issue tracker only (PRD #4173 M6); absent on an unlinked repo.
  issue_key?: string;
  eligibility_label?: string;
}

export interface ForgeConfig {
  allowed_base_urls: string[];
  forge_types: string[];
}

// GET /api/issue-trackers/config (PRD #4173 M6): the operator's issue tracker base URL
// allowlist (always an array; empty means an operator must set it) and the supported kinds.
export interface IssueTrackerConfig {
  base_urls_by_kind: Record<string, string[]>;
  allowed_base_urls: string[];
  kinds: string[];
}

// An issue tracker connection (PRD #4173 M6, GET/POST /api/issue-trackers/connections).
// It carries no token field: the token is write-only, sent once in the create body.
export interface IssueTrackerConnection {
  id: string;
  kind: string;
  base_url: string;
  account_id: string;
  account_login: string;
  // The workspace the connection is bound to (Asana, PRD #4765); absent for a kind with none.
  workspace_id?: string;
  // RFC 3339.
  created_at: string;
  last_verified_at: string;
}

// A project the connection's account can see (GET …/connections/{id}/projects).
export interface IssueTrackerProject {
  id: string;
  short_name: string;
  name: string;
}

export interface IssueTrackerAccount {
  id: string;
  login: string;
}

// A named group in a tag's sharing settings. users_count is 0 when the issue tracker
// did not report it, which never counts as members (PRD #4173 D14).
export interface IssueTrackerGroup {
  id: string;
  name: string;
  all_users: boolean;
  users_count: number;
}

export interface IssueTrackerSharing {
  groups: IssueTrackerGroup[];
  users: IssueTrackerAccount[];
}

// A tag with its see (`read`) and apply (`use`) sharing settings and the two link
// verdicts judged for the connection's account (GET …/connections/{id}/tags).
export interface IssueTrackerTag {
  id: string;
  name: string;
  owner: IssueTrackerAccount;
  read: IssueTrackerSharing;
  use: IssueTrackerSharing;
  account_can_apply: boolean;
  others_can_apply: boolean;
}

// PUT /api/repos/{id}/issue-tracker-link body (PRD #4173 M6). There is no unlink or
// relink: a refusal is a 409 (400 for a project the connection cannot see) whose text
// the web shows verbatim.
export interface IssueTrackerLinkRequest {
  connection_id: string;
  project_id: string;
  tag_id: string;
}

// The PUT's answer: the stored link, with the repo it belongs to.
export interface IssueTrackerLinkResult extends RepoIssueTrackerLink {
  repo_id: string;
}

// One board column of a linked repo mapped to the State it stands for. A column absent
// from a mapping is unmapped: a move into it is refused until it is mapped.
export interface IssueTrackerColumnState {
  label_name: string;
  state: string;
}

// A linked repo's State mapping (GET/PUT /api/repos/{id}/issue-tracker-link/states). The
// PUT replaces the whole mapping; no two roles may share a State.
export interface IssueTrackerStateMapping {
  open_state: string;
  closed_state: string;
  columns: IssueTrackerColumnState[];
}

// A State of the linked project. closable: it may be the closed State (resolved and
// means done, never "Won't fix"); openable: it may be the open State or a column's.
export interface IssueTrackerState {
  name: string;
  resolved: boolean;
  archived: boolean;
  closable: boolean;
  openable: boolean;
}

// GET …/issue-tracker-link/states: the saved mapping (null until one is saved) and the
// project's States.
export interface IssueTrackerStatesView {
  mapping: IssueTrackerStateMapping | null;
  states: IssueTrackerState[];
}

// AppSettings is the instance-level settings surface (PRD #19). Admin-only. The
// API always returns every known key (a missing row reads as its default), so
// every field is always present. default_theme is the instance-default UI theme
// (PRD #21).
export interface AppSettings {
  vault_reunlock_days?: string;
  // Settings are a string map; callers accept only optional, otherwise required.
  // Missing on older APIs must also be treated as required.
  vault_policy?: string;
  autopilot_label: string;
  // PRD #764: the single run-eligibility label (default "uzi"). An issue is runnable
  // iff it carries this label; served as a raw string like every other setting.
  uzi_label: string;
  default_theme: string;
  // PRD #1167 "Lights on" (m2): the instance appearance DEFAULTS — the value each
  // per-user field inherits when the user has no override. Served in the admin
  // settings map like every other key. default_dark_theme mirrors the legacy
  // default_theme (the dark-polarity default kept in lockstep); the other three are
  // the new admin-set instance defaults for the mode switch, the light-polarity theme,
  // and the typeface.
  default_appearance_mode: string;
  default_light_theme: string;
  default_dark_theme: string;
  default_typeface: string;
  // Slack integration non-secret keys (PRD #25). slack_enabled is the text
  // "true"/"false"; public_base_url is the http(s) base for deep links in Slack
  // messages. The two Slack TOKENS are secret and never returned here — see
  // `secrets` on SettingsResponse.
  slack_enabled: string;
  public_base_url: string;
  // Run-judge keys (PRD #46). judge_enabled is the global kill-switch (text
  // "true"/"false"); judge_model is the model alias the judge runs on (opus by
  // default, PRD #69).
  judge_enabled: string;
  judge_model: string;
  // codex_judge_model (PRD #3245) is the instance Codex-lane judge model: a curated Codex
  // id, or "" for the built-in (the admin GET reports the built-in with source "default").
  codex_judge_model: string;
  // judge_enforce_all (PRD #69) is the text "true"/"false": when on, EVERY user's
  // finished runs are judged on that user's own token, bypassing the per-user opt-in
  // — but the kill-switch (judge_enabled) still dominates. judge_cooldown_seconds and
  // judge_daily_budget are the per-user spend guards, integer seconds / count as
  // strings (the API serves every setting as a string); 0 disables each guard.
  judge_enforce_all: string;
  judge_cooldown_seconds: string;
  judge_daily_budget: string;
  // Instance-wide CI-autofix kill-switch (PRD #914). The text "true"/"false" (default
  // "true"). When OFF, no user's failed pipeline is auto-fixed regardless of their
  // per-user opt-in — the admin per-user CI-autofix toggle is inert while it is off.
  ci_autofix_enabled: string;
  // Instance-wide kill-switch for the model-written "Now" summary on the run progress card
  // (PRD #2603). The text "true"/"false" (default "true"). When OFF, no run shows or
  // generates a summary regardless of a user's per-user setting. Optional so a response from
  // an older server (and fixtures that predate the key) still type-check.
  now_summary_enabled?: string;
  // Ephemeral worker auto-provisioning instance kill-switch (PRD #529 / #649 M1).
  // The text "true"/"false" (default "false"). When OFF, no run ever auto-provisions
  // a throwaway hosted worker regardless of a user's per-account opt-in; when ON,
  // users can still individually opt in on the Workers page. Web-only surfacing — the
  // key already round-trips through GET/PUT /admin/settings.
  ephemeral_workers_enabled: string;
  // Worker hibernation instance switch (PRD #4205): "true"/"false", default "false".
  // Turning it off wakes every hibernated worker (at most 10 per pass); waking
  // never depends on it. Optional so older responses and fixtures still type-check.
  worker_hibernation_enabled?: string;
  // Automatic hibernation of idle workers (PRD #4207): "true"/"false", default "false",
  // effective only while worker_hibernation_enabled is "true". idle_after is a Go
  // duration (default "336h", valid 1h..2160h). Optional for older responses.
  worker_hibernation_auto?: string;
  worker_hibernation_idle_after?: string;
  // Warm reserve (PRD #4395): "true"/"false", default "false", effective only while
  // enabled and auto are both "true". surplus_idle_after is a Go duration (default
  // "2h", valid 15m..336h); the server uses min(surplus_idle_after, idle_after).
  worker_hibernation_surplus?: string;
  worker_hibernation_surplus_idle_after?: string;
  // Per-user persistent hosted-worker quota: integer 0..20, default 2. Zero disables provisioning.
  hosted_worker_quota: string;
  // Ephemeral worker admin settings (PRD #4212). Optional for older responses.
  // ephemeral_max_per_user: integer 0..20, default "2"; ephemeral_default_size and
  // hosted_default_size: a worker size name, defaults "m" and "l" (writes accept any size
  // that exists, builtin or admin-added; "<key>: unknown worker size" otherwise, PRD #4213);
  // ephemeral_lease: Go duration 0..2h, default "2h".
  ephemeral_max_per_user?: string;
  ephemeral_default_size?: string;
  hosted_default_size?: string;
  ephemeral_lease?: string;
  // Per-owner custody admission limit: whole number 1..1000, default "8". Lowering it blocks future claims only.
  custody_hold_limit: string;
  // Upstream release-check toggles (PRD #836). Both the text "true"/"false" (default
  // "true"), round-tripping through GET/PUT /admin/settings like every other setting.
  // release_check_enabled is the master air-gap switch: when off, the api never calls
  // github.com. release_check_banner_enabled governs only the intrusive escalation
  // banner (M6); the pip and the admin Updates card do not depend on it. The Updates
  // card reads the LIVE values off the ReleaseCheckStatus DTO and writes them back
  // here through updateSettings (string-space), the same shape as the toggles above.
  release_check_enabled: string;
  release_check_banner_enabled: string;
  // Run-summary model (PRD #362 Decision 8): the model alias the inline run-summary
  // generator runs on (haiku by default), served as a raw string like every other
  // setting. Mirrors judge_model's admin machinery but delivers on the issue-run claim.
  summary_model: string;
  // codex_summary_model (PRD #3248) is the instance Codex-lane summary model: a Codex role
  // id, or "" for the built-in (the admin GET reports the built-in with source "default").
  // summary_model likewise accepts "" as the reset to the built-in haiku.
  // Optional so an older server (and fixtures that predate it) stay valid.
  codex_summary_model?: string;
  // Run-health detector keys (PRD #47, #1170). health_enabled is the text "true"/"false".
  // The *_seconds keys are integer seconds as strings; health_near_timeout_pct is a
  // percent of the run's wall-clock budget (0 to disable, else [50, 99]). The API serves
  // every setting as a string. 0 disables that one signal.
  health_enabled: string;
  health_stall_seconds: string;
  // Issue #2046: one lead tool call open this long on a quiet run flags it stalled; 0 disables.
  health_tool_call_seconds: string;
  health_near_timeout_pct: string;
  health_queued_seconds: string;
  health_approval_seconds: string;
  health_nudge_cooldown_seconds: string;
  // Per-request wall-clock extension cap (PRD #1189, #2735): the most extra time an owner may
  // add to a run in one Extend (the cumulative total is not capped), integer seconds as a string. 0 turns extending off
  // instance-wide. Its bounds differ from the health-seconds keys ({0} ∪ [3600, 604800]),
  // so it carries its OWN client validator in HealthSettingsCard, not validateHealthSeconds.
  run_extension_cap_seconds: string;
  // Docker-worker repo allowlist (PRD #89 M-allow): a comma-separated list of repo
  // ids (UUIDs). A docker-capable worker may only claim runs for repos on this list;
  // empty is fail-closed (a docker worker then claims no repo-bearing run). Non-docker
  // workers are unaffected. The admin UI edits it as a repo multiselect writing the
  // ids — admins pick paths, never paste UUIDs.
  docker_repo_allowlist: string;
  // Trusted review-bot allowlist (issue #2347): comma-separated `<base_url>#<forge_user_id>`
  // entries, e.g. `https://github.com#136622811`. MR review comments from non-collaborators
  // are withheld from automatic MR rework; a listed bot's comments are ingested (still as
  // untrusted evidence). Empty (the default) trusts no bot. Rules: lib/trustedReviewBots.ts.
  mr_review_trusted_bots: string;
  // Capability-aware scheduling kill-switch (PRD #84 M2). The text "true"/"false"
  // (default "true"). When on, a run is routed only to a worker that can run it
  // (e.g. a docker-needing run only to a docker worker). Turning it OFF reverts to
  // best-effort claiming; it does NOT disable the docker repo allowlist.
  capability_aware_scheduling: string;
  // Completion interlock kill-switch (issue #1626, PRD #1226). The text "true"/"false"
  // (default "true"). When on, a Claude issue run that would close its issue is held
  // until every milestone of its approved plan is marked done. Codex runs are not
  // checked yet.
  completion_interlock_rollout: string;
  // GitHub Projects v2 sync instance kill-switch (PRD #534 / issue #534 M2). The
  // text "true"/"false" (default "false"). When OFF, no run mirrors board-column
  // labels to a linked GitHub Projects Status field — an instance-wide rate-limit /
  // cost lever. GitLab and Forgejo repos are unaffected either way.
  github_project_sync_enabled: string;
  // Research fetch caps (PRD #1906 Open question 1): positive base-10 integers as strings,
  // bounds per key in api/internal/settings/settings_fetch_caps.go. The two byte caps are
  // decoded bytes; the Admin → Instance card edits them in MiB.
  fetch_max_file_bytes: string;
  fetch_max_run_bytes: string;
  fetch_max_run_files: string;
  fetch_max_concurrent_per_run: string;
  // How many fetch attempts one research run may make, allowed or refused (PRD #1906 M3).
  fetch_max_run_attempts: string;
  // Instance branding config (PRD #685). All six round-trip through GET/PUT
  // /admin/settings as raw strings like every other setting — the API serves the
  // whole settings surface as strings, so app_logo_keep_name/brand_plaque are the
  // text "true"/"false" HERE (string-space). The Admin → Branding page edits them
  // through getSettings/updateSettings in this same string-space; the public
  // /api/branding read below re-types them as bools for the chrome (bool-space).
  // Logo BYTES are never settings keys (Decision D7) — they live in branding_assets
  // and move through the dedicated upload/delete endpoints below.
  app_logo_mode: string; // "default" | "custom" | "preset"
  app_logo_preset: string; // "" or a brandPresets slug
  app_logo_keep_name: string; // "true" | "false"
  brand_mode: string; // "none" | "text" | "logo"
  brand_company: string; // free text, ≤ 64 runes, may be ""
  brand_placement: string; // "below" | "topright"
  brand_plaque: string; // "true" | "false"
}

// Branding is the public GET /api/branding shape (PRD #685): the same six config
// keys as AppSettings PLUS the two derived presence flags, but re-TYPED for the
// chrome. This is the bool-space half of the string↔bool split: the admin page
// works in string-space (AppSettings via getSettings/updateSettings), while the
// chrome consumes THIS, where app_logo_keep_name/brand_plaque and the two
// *_present flags are real booleans (the Go handler coerces "true"/"false" and
// derives *_present from branding_assets row existence). Logo bytes are NOT here
// (Decision D7) — presence is a bool; the image itself loads from
// /api/branding/logo/{slot}.
export interface Branding {
  app_logo_mode: string; // "default" | "custom" | "preset"
  app_logo_preset: string; // "" or a brandPresets slug
  app_logo_present: boolean;
  app_logo_keep_name: boolean;
  brand_mode: string; // "none" | "text" | "logo"
  brand_company: string;
  brand_placement: string; // "below" | "topright"
  brand_plaque: boolean;
  brand_logo_present: boolean;
}

// SettingSource reports where a setting's effective value comes from (PRD #25):
// an env var, the DB app_settings row, or the compiled-in default. An env-sourced
// key is greyed in the admin UI and a PUT to it is rejected (409).
export type SettingSource = "env" | "db" | "default";

// SettingsResponse is the admin GET/PUT body (PRD #25). `settings` carries the
// non-secret effective values; `secrets` reports, per secret key, whether a value
// is configured (never the value itself); `sources` reports every key's source.
export interface SettingsResponse {
  // Always reported by current GET/PUT handlers; absent on older APIs is unknown.
  unprotected_users?: number;
  settings: AppSettings;
  secrets: Record<string, boolean>;
  sources: Record<string, SettingSource>;
  // Compiled-in default of every non-secret key (PRD #3245); secret keys are never
  // present. Optional so an older server omits it.
  defaults?: Record<string, string>;
  // Live Slack socket connection state (PRD #25 M2): "disabled" | "connecting" |
  // "connected" | "error:<class>". The admin Slack card renders it as a chip.
  slack_status: string;
  // OIDC SSO health (PRD #45, Nit6): "disabled" | "ok" | "degraded" (configured but
  // discovery is failing). oidc_provider_name is the button label. Optional so an
  // older server omits them.
  oidc_status?: string;
  oidc_provider_name?: string;
}

// UpdateSettingsPayload extends the non-secret settings with the write-only
// secret token fields, sent only when the admin enters a new value (an omitted or
// empty token leaves the stored one unchanged).
export type UpdateSettingsPayload = Partial<AppSettings> & {
  slack_bot_token?: string;
  slack_app_token?: string;
  // Agent-source config (PRD #602 M5) is written through this same generic PUT —
  // there is no dedicated config-write route (that would bypass the SSRF-allowlist
  // gate the generic PUT enforces). Every value is a string like the rest of the
  // settings surface; `agent_source_enabled` is the text "true"/"false". The
  // credential is a WRITE-ONLY secret: send it only when setting or replacing it;
  // an omitted (or empty) value leaves the stored credential unchanged, exactly
  // like the Slack tokens above.
  agent_source_repo_url?: string;
  agent_source_ref?: string;
  // Repo-relative subfolder role files are read from (PRD #702 M1); empty/unset
  // resolves to the default ".claude/agents" server-side.
  agent_source_folder?: string;
  agent_source_enabled?: string;
  agent_source_interval?: string;
  agent_source_credential?: string;
};

// ── Agent source (PRD #602 M5) ────────────────────────────────────────────
// The admin surface for the configurable agent-source repo: config + last-sync
// status + a STAGED snapshot the admin reviews and approves. Nothing a sync
// fetches reaches a run until Approve. These types mirror the Go DTO in
// api/internal/handler/agent_source.go byte-for-byte (snake_case JSON tags).

// AgentSourceConfig is the editable config half. `credential_configured` is the
// only thing the API says about the private-repo credential — its value is never
// returned (write-only, set through updateSettings). `interval` is a Go duration
// string; `enabled` is a real bool here (the DTO decodes the "true"/"false" setting).
export interface AgentSourceConfig {
  url: string;
  ref: string;
  // Repo-relative subfolder role files are read from (PRD #702 M1); the server
  // resolves empty/unset to ".claude/agents", so this is always populated on read.
  folder: string;
  enabled: boolean;
  interval: string;
  credential_configured: boolean;
}

// AgentSourceStatus is the engine-recorded last-sync / last-apply state. Every
// field is optional: a never-synced install has none of them (the server omits
// empties). `last_sync_status` is "ok" | "error"; `last_sync_error` is the
// PAT-scrubbed, TTY-sanitized failure message. `counts` is the last sync's
// staged/changed/failed tally.
export interface AgentSourceStatus {
  last_sync_at?: string;
  last_sync_sha?: string;
  last_sync_status?: string;
  last_sync_error?: string;
  last_applied_at?: string;
  last_applied_sha?: string;
  counts?: AgentSourceCounts;
  // Update-availability signal (PRD #702 M4), DERIVED server-side at read time from
  // the persisted remote facts + the live config, so a pin bump or apply self-clears
  // it with no new egress. `update_available` is the derived boolean; `latest_ref` is
  // the newer semver tag when a tag-pinned update exists (naming it), ABSENT/empty for
  // a branch "moved" signal. `update_checked_at` (RFC3339) is when the last update
  // check ran, so the admin knows how fresh the signal is. The field is always present
  // once a check has run; optional-typed covers the never-checked install.
  update_available?: boolean;
  latest_ref?: string;
  update_checked_at?: string;
}

export interface AgentSourceCounts {
  staged: number;
  changed: number;
  failed: number;
}

// AgentSourceStagedRole is one parsed role in the staged snapshot. `ok` false is a
// skipped/failed role, with `reason` carrying the skip code (invalid, tools_all_denied,
// duplicate, too_large, …). `prompt_body` is ALREADY server-sanitized (termsafe) — it
// is rendered as a plain React text node, NEVER through dangerouslySetInnerHTML.
export interface AgentSourceStagedRole {
  name: string;
  ok: boolean;
  reason?: string;
  description?: string;
  // Raw source model remains optional for compatibility with older staged JSON.
  model?: string;
  // Review pins are always present; empty means Default for that harness.
  claude_model: string;
  codex_model: string;
  // The source role's Claude-family effort pin (#3258); empty means Default. Absent on
  // an older server.
  effort?: string;
  tools?: string[];
  prompt_body?: string;
  // True when the displayed `prompt_body` differs from the raw applied body because
  // control/bidi/format characters were stripped for display (termsafe). The preview
  // then under-represents the raw body, so the review surface flags it.
  body_sanitized?: boolean;
  notes?: string[];
}

// AgentSourceDiffEntry is one per-name classification of what applying this snapshot
// would do. `action` is the closed set add | override | conflict | unchanged | remove
// (see agentSourceActionMeta in AdminSettings for the display mapping).
export interface AgentSourceDiffEntry {
  name: string;
  action: string;
  detail?: string;
}

// AgentSourceStaged is the staged snapshot itself. `pending` is true while this
// snapshot has NOT been applied (its `fetched_sha` differs from last_applied_sha);
// it is the signal that an Approve is outstanding.
export interface AgentSourceStaged {
  fetched_at?: string;
  fetched_sha: string;
  source_url: string;
  source_ref: string;
  roles: AgentSourceStagedRole[];
  diff: AgentSourceDiffEntry[];
  counts: AgentSourceCounts;
  pending: boolean;
}

// AgentSourceView is the whole GET /admin/agent-source body: config + status +
// the staged snapshot (null when nothing has ever been staged).
export interface AgentSourceView {
  config: AgentSourceConfig;
  status: AgentSourceStatus;
  staged: AgentSourceStaged | null;
}

// AgentSourceApplyResult is the POST /admin/agent-source/apply response summary
// (mirrors agentsource.ApplyResult). The card re-fetches the view after applying,
// so it reads this only for the success notice counts.
export interface AgentSourceApplyResult {
  sha: string;
  applied: number;
  unchanged: number;
  conflicts: number;
  deprovisioned: number;
  skipped_parse: number;
  already_applied: boolean;
  message: string;
}

// Compiled-in label defaults, mirroring the API's settings package. The SPA uses
// them until the session bootstrap resolves the configured values (PRD #19 M2,
// PRD #764 for the `uzi` run-eligibility label).
export const DEFAULT_AUTOPILOT_LABEL = "autopilot";

// AppearanceState is the fully-resolved appearance the session bootstrap carries
// (PRD #1167 "Lights on", m2). `mode`/`light_theme`/`dark_theme`/`typeface` are the
// RESOLVED values the SPA stamps; `overrides` is the user's RAW per-field choices
// (each null = inherit) and `defaults` the instance defaults they resolve against,
// so the Appearance picker can render "inherit (…)" placeholders without a second
// fetch. Mirrors the Go wire object (theme.ResolveAppearance + the raw halves).
export interface AppearanceState {
  mode: string;
  light_theme: string;
  dark_theme: string;
  typeface: string;
  /** Resolved sidebar-icon animation flag. Optional for older servers: only a
   *  strict `true` reads as on. */
  sidebar_motion?: boolean;
  overrides: {
    mode: string | null;
    light_theme: string | null;
    dark_theme: string | null;
    typeface: string | null;
    sidebar_motion?: boolean | null;
  };
  defaults: {
    mode: string;
    light_theme: string;
    dark_theme: string;
    typeface: string;
    sidebar_motion?: boolean;
  };
}

export type VaultMode = "protected" | "unprotected";
export type VaultPolicy = "optional" | "required";

// Mode is independent of wrapper presence: protected users may still need enrollment.
export interface VaultStatus {
  mode: VaultMode;
  policy: VaultPolicy;
  unlocked: boolean;
  exists: boolean;
}

// The shared Go toggle DTO omits rotation_advice for disable.
export interface VaultToggleResponse {
  mode: VaultMode;
  rotation_advice?: string;
}

export type VaultEnableResponse = Required<VaultToggleResponse> & { mode: "protected" };
export type VaultDisableResponse = Pick<VaultToggleResponse, "mode"> & { mode: "unprotected" };

// SessionResponse is the auth/session bootstrap body (login, register, me). It
// carries the user, the instance forge labels the board and issue-creation UI
// need before their first call (PRD #19 M2, PRD #764: the single `uzi`
// run-eligibility label and the autopilot label), and the resolved `appearance`
// object the Appearance picker needs (PRD #1167 "Lights on": the resolved
// mode/theme pair/typeface plus the raw overrides and instance defaults).
export interface SessionResponse {
  user: User;
  // PRD #764: the single run-eligibility label. An issue is runnable iff it carries
  // this label; the board renders it as a runnable marker + filter facet.
  uzi_label: string;
  autopilot_label: string;
  // PRD #1167 "Lights on" (m2): the resolved appearance the SPA stamps, with the raw
  // overrides + instance defaults for the picker. Supersedes the deprecated trio below.
  appearance: AppearanceState;
  /** @deprecated PRD #1167: use `appearance.mode` + `appearance.light_theme` /
   *  `appearance.dark_theme` instead. Kept for the pre-m2 single-theme picker: the
   *  resolved theme (the light or dark slot per the resolved mode). */
  theme: string;
  /** @deprecated PRD #1167: use `appearance.overrides` instead. The user's raw
   *  single-theme override (null = none). */
  theme_override: string | null;
  /** @deprecated PRD #1167: use `appearance.defaults.dark_theme` instead. The instance
   *  dark-polarity default (the legacy single-theme instance default). */
  default_theme: string;
  // Older sessions may omit vault or its newer metadata. Missing mode/policy
  // must be treated as protected/required, never inferred from exists. Preserve
  // the pre-vault unlocked fallback when the entire object is absent.
  vault?: Pick<VaultStatus, "unlocked"> & Partial<Omit<VaultStatus, "unlocked">>;
  // has_password is false for OIDC-only users (NULL password_hash; PRD #45). Absent
  // (older server, or a password user) reads as true — no passphrase-create dialog.
  has_password?: boolean;
  // Judge consent surface (PRD #69 M4), resolved server-side so a non-admin (who
  // cannot read /admin/settings) still sees what their own token is committed to.
  // judge_enforced_by_admin is true only when the judge is ENFORCED (kill-switch on
  // AND enforce_all on) — the RunDefaults enforced banner reads it. effective_judge_model
  // is the model this user's judge actually runs on after the per-user→instance→default
  // resolution. Both optional so an older server (no enforced mode) reads as off / "".
  judge_enforced_by_admin?: boolean;
  effective_judge_model?: string;
}

// AuthConfig is the unauthenticated registration policy the register page reads
// to hide itself or hint the allowed domains before submit. The server stays
// authoritative; this is display + pre-validation only.
export interface AuthConfig {
  registration_enabled: boolean;
  allowed_email_domains: string[];
  // OIDC SSO (PRD #45). oidc_enabled reflects whether SSO is CONFIGURED (not whether
  // discovery has succeeded — the button stays visible so the lazy discovery-retry is
  // reachable when the IdP was down at boot). password_login_enabled hides the
  // password form + register when an operator goes SSO-only. All optional: an older
  // server omits them and reads as OIDC-off / password-on.
  oidc_enabled?: boolean;
  oidc_provider_name?: string;
  password_login_enabled?: boolean;
}

// BuildInfo is the unauthenticated GET /api/version response (PRD #175) — the set
// of coordinates a deployed instance can state about itself. Mirrors
// api/internal/apitypes/buildinfo.go.
//
// `version` and `founded` are always present; everything else is OMITTED when the
// build did not stamp it, never zero-valued. A `dev` build reporting commit "" and
// built_at "0001-01-01T00:00:00Z" would claim to know things it does not, so the
// optional markers here are load-bearing: the degraded shape is the COMMON case
// (every local docker-compose stack), not an edge.
//
// Nothing in this response is private — the image tag is in the chart, the commit
// is in the repo. `uptime_seconds` is the only runtime (rather than build) fact,
// and it is accepted as public; see the Version doc comment in
// api/internal/handler/handler.go, which is where that rule is enforced.
export interface BuildInfo {
  // The Model-B release coordinate (== image tag == chart appVersion), bare: the
  // Dockerfile strips a leading v and the SPA re-adds one for display. "dev" on an
  // un-stamped build. This key and value are unchanged from the single-string
  // response this type widened — WorkersSettings feeds it to PRD #113's worker
  // upgrade classification, so it gates a fleet feature.
  version: string;
  // Date of the project's first commit, YYYY-MM-DD. The AGE is computed HERE from
  // it rather than sent: two sources of truth would disagree the moment a
  // long-lived SPA session crosses midnight, and deriving it means the number stays
  // correct without a release.
  founded: string;
  // When the image was built, RFC3339 UTC. Absent on an un-stamped build.
  built_at?: string;
  // Full 40-char source SHA; consumers truncate for display so the stored value
  // stays greppable. Absent on an un-stamped build.
  commit?: string;
  // Commits in the history the image was built from (PRD #175 M3). Independently
  // droppable — every consumer must render correctly without it.
  commits?: number;
  // Completed / active PRD counts in the source tree the image was built from
  // (#245). Stamped only on a publish build, like `commits`; absent otherwise.
  prds_done?: number;
  prds_open?: number;
  // How long the process has been serving. A pointer server-side because 0 is a
  // legitimate uptime in a process's first second, so absent means UNKNOWN here and
  // must not be rendered as "up 0s".
  uptime_seconds?: number;
  // Upstream-release check (PRD #836). These mirror the api DTO fields M3 added to
  // apitypes.BuildInfoDTO and obey the same OMITTED-when-not-stamped, never
  // zero-valued convention: the server omits all three (and the nested `latest`
  // object) when the release check has not run or the feature is disabled. That
  // keeps three distinct states — absent (unknown / disabled), false (checked, up
  // to date) and true (behind) — which is why `update_available`/`far_behind` are
  // optional booleans here rather than defaulting to false. The pip and popover row
  // render ONLY from these server-derived values; the web never compares versions
  // itself (the semver trap lives server-side, in one place).
  latest?: {
    // The `v`-prefixed release tag (e.g. "v0.66.0"), already prefixed by the
    // server. displayVersion is idempotent for a leading-`v` string, so it is safe
    // to pass through without producing "vv".
    version: string;
    name?: string;
    published_at?: string;
    notes_url?: string;
    security?: boolean;
  };
  latest_rc?: {
    version: string;
    name?: string;
    published_at?: string;
    notes_url?: string;
    security?: boolean;
  };
  // Uzi tag each public Homebrew tap formula installs; an absent key means
  // unknown. Not consumed by the web (the CLI reads it).
  homebrew_formulas?: {
    uzi_cli?: string;
    uzi_cli_rc?: string;
  };
  update_available?: boolean;
  far_behind?: boolean;
}

// ReleaseCheckStatus is the ADMIN release-check surface (PRD #836 M5): the response
// of both admin release-check endpoints (`GET`/`POST /admin/release-check`) and the
// data source for the admin Updates card. It mirrors `apitypes.ReleaseCheckStatusDTO`
// byte-for-byte (snake_case JSON tags). Unlike the world-readable BuildInfo.latest,
// this is served ONLY to a cookie-authenticated admin, so it carries the full
// persisted release `body` — the RAW release markdown the card excerpts (rendered as
// PLAIN TEXT, never HTML) and scans for the `### Security` heading. That field is
// admin-only and must never migrate onto an unauthenticated response.
//
// The three derived booleans are plain (never omitted) because `status`
// ("disabled" | "never" | "ok" | "error") already carries the "has a check run?"
// distinction — this endpoint always returns the complete picture. The omitempty
// facts are optional here; the required config/version/status fields are always
// present. No token is ever serialized.
export interface ReleaseCheckStatus {
  // The two runtime toggles + poll cadence, read live from settings.
  release_check_enabled: boolean;
  release_check_banner_enabled: boolean;
  interval: string;
  // This instance's own served version (bare, "dev" on an un-stamped build) — the
  // left-hand side of the update delta the card renders.
  running_version: string;
  // The persisted remote facts, omitted until a check has run. `body` is the RAW
  // release markdown (admin-only).
  latest_tag?: string;
  latest_name?: string;
  body?: string;
  notes_url?: string;
  published_at?: string;
  checked_at?: string;
  // Read-time derivations over the facts + running_version (PRD #836 M1).
  update_available: boolean;
  far_behind: boolean;
  security: boolean;
  // banner_snoozed is true iff a snooze tag is set AND equals latest_tag (PRD #836 M6):
  // the escalation banner (surface 4) stays hidden after a Dismiss. Because a newer
  // release changes latest_tag, the snooze auto-expires when a newer release arrives.
  banner_snoozed: boolean;
  // "disabled" (master toggle off) | "never" (enabled, no check yet) | "ok" (facts
  // present) | "error" (the last check failed). message carries a token-scrubbed
  // reason on error, empty otherwise.
  status: string;
  message?: string;
  // Check now persisted stable facts, but the RC fetch failed.
  partial?: boolean;
}

// ── Instance maintenance mode (PRD #3454) ───────────────────────────────────

// QueueReason is why a queued run is held back, beyond waiting for a worker: instance
// maintenance, the owner's weekly usage reserve ("weekly_reserve", PRD #3522), or a temporary
// provider admission hold. Precedence is in that order.
export type QueueReason = "maintenance" | "weekly_reserve" | "codex_rate_limit" | "codex_overload";
export type CodexAdmissionClass = "rate_limit" | "overload";

// MaintenanceState is `GET /api/maintenance` (any signed-in user): whether intake is paused,
// since when, and the admin's plain-text reason. Render the reason via stripDisplayCell.
export interface MaintenanceState {
  active: boolean;
  since: string | null;
  reason: string | null;
}

// MaintenanceRunItem is one run in an admin readout category. tag says whether the run will
// finish on its own ("progressing") or needs its owner to act ("needs_owner"); null when the
// category does not tag (active, queued).
export interface MaintenanceRunItem {
  run_id: string;
  kind: string;
  status: string;
  owner_label: string;
  repo: string | null;
  since: string | null;
  tag: "progressing" | "needs_owner" | null;
  hold_id: string | null;
}

export interface MaintenanceIdleWorker {
  worker_id: string;
  owner_label: string;
  run_id: string;
  since: string | null;
}

// MaintenanceCategory: an exact count plus up to 50 items.
export interface MaintenanceCategory<T> {
  count: number;
  items: T[];
}

// MaintenanceReadout is the drain snapshot. clear = no active, held or custody blockers
// visible as of as_of; queued and idle_bound_workers are informational.
export interface MaintenanceReadout {
  as_of: string;
  clear: boolean;
  active: MaintenanceCategory<MaintenanceRunItem>;
  held: MaintenanceCategory<MaintenanceRunItem>;
  custody: MaintenanceCategory<MaintenanceRunItem>;
  queued: MaintenanceCategory<MaintenanceRunItem>;
  idle_bound_workers: MaintenanceCategory<MaintenanceIdleWorker>;
}

// AdminMaintenance is `GET`/`PUT /api/admin/maintenance` (admin): the state with who last
// changed it, plus the readout.
export interface AdminMaintenance {
  state: MaintenanceState & { by_label: string | null };
  readout: MaintenanceReadout;
}

// HealthDoc is the admin-health document (PRD #1484 M1): the response of
// `GET /api/admin/health` (RequireAdminRO). It mirrors `apitypes.HealthDocDTO`
// byte-for-byte (snake_case JSON keys). Admin-only by route — it carries owner and
// worker names — so it must never migrate onto an unauthenticated response.
export interface HealthDoc {
  // True when an instance-scoped check is danger.
  blocking: boolean;
  // Overall verdict: the worst check, "danger" then "warn", with unknown ranking as
  // warn. "ok" | "warn" | "danger" | "unknown".
  status: string;
  // Evaluation time (RFC3339 UTC); the card renders "Checked N s ago" from it.
  checked_at: string;
  // Per-severity tally over checks.
  counts: HealthCounts;
  // The caller's own banner snooze against the open episode, or null. Always null in
  // M1 (the episode/snooze machinery lands in M2).
  snoozed_until: string | null;
  // The open danger episode's id, or null. Always null in M1 (episodes are M2).
  episode_id: string | null;
  // The full registry in a stable order (never a subset).
  checks: HealthCheck[];
}

// HealthCounts is the per-severity tally. Mirrors `apitypes.HealthCountsDTO`.
export interface HealthCounts {
  ok: number;
  warn: number;
  danger: number;
  unknown: number;
  na: number;
}

// HealthCheck is one check's verdict plus its server-authored evidence and what-to-do
// line. Mirrors `apitypes.HealthCheckDTO`. id/group/severity are closed-enum strings.
export interface HealthCheck {
  // Server registry scope: instance | owner.
  scope: string;
  id: string;
  group: string;
  title: string;
  severity: string;
  // Presentation-only opt-in; does not affect severity, counts, blocking or episodes.
  attention_banner?: boolean;
  summary: string;
  // When the check first went non-ok, where the source has one, else null.
  since: string | null;
  // Labelled facts (always present, possibly empty).
  evidence: HealthEvidence[];
  // What-to-do line, a fixed-template diagnostic command, and a docs slug — each null
  // when the check has none.
  action: string | null;
  command: string | null;
  doc: string | null;
}

// HealthEvidence is one labelled fact under a check. Mirrors `apitypes.HealthEvidenceDTO`.
export interface HealthEvidence {
  label: string;
  value: string;
  run_id?: string;
  owner_id?: string;
}

// ── CLI tokens (PRD #64) ──────────────────────────────────────────────────
// A Bearer credential the `uzi` CLI presents (sha256 at rest). scope is a
// ceiling: 'user' is the owner's own authority, 'admin_ro' keeps the owner's
// own reads and writes plus read-only admin views (mintable only by an admin). The token VALUE is never a field — it is
// shown once at mint (CliTokenMint below) and never returned again.
export type CliTokenScope = "user" | "admin_ro";

// CliToken is the metadata-only view of a stored CLI token. token_prefix,
// last_used_at and last_used_ip are the ENTIRE forensic surface (Risk 8): there
// is no per-request audit log and a password change does not revoke these, so
// "which token is this, and was it used by someone who isn't me?" is answerable
// only from those three. They are not optional columns. All three of
// last_used_at/last_used_ip/expires_at are null until set (a never-used or
// never-expiring token). This mirrors the server's cliTokenDTO, which lives in
// handler/cli_tokens.go (not apitypes) — no CLI verb decodes it, the SPA does.
export interface CliToken {
  id: string;
  name: string;
  token_prefix: string;
  scope: CliTokenScope;
  revoked: boolean;
  created_at: string;
  last_used_at: string | null;
  last_used_ip: string | null;
  expires_at: string | null;
}

// AdminCliToken is one row of the factory-wide standing-credential inventory
// (apitypes.AdminCLITokenDTO, admin read-only): the per-user CliToken plus the owner
// attribution — user_id and owner_email — that the `uzi admin cli-tokens` CLI list
// carries. The token value and its hash appear in no field (the value is never stored;
// the hash is projected out server-side). The web SPA does not fetch this list today
// (only the CLI's `GET /admin/cli-tokens` does); this type exists so the api⇄SPA
// contract fixture (PRD #982) can pin the admin DTO's shape against a TS definition.
export interface AdminCliToken extends CliToken {
  user_id: string;
  owner_email: string;
}

// CliTokenMint is the POST /me/cli-tokens response: the plaintext token shown
// exactly once (only its hash is stored) plus the row's metadata, mirroring
// CreateWorker's {worker, token}. `token` is the only place the value ever
// appears — copy it now or lose it.
export interface CliTokenMint {
  token: string;
  cli_token: CliToken;
}

// ── Product tokens (PRD #1907) ──────────────────────────────────────────────
// A uzp_ Bearer a user mints for an admin-registered external product. It acts as
// that user on /api/v1 only (every internal /api route refuses it) and carries a
// non-empty subset of these scopes. Mirrors api/internal/apitypes/product_token.go.
export type ProductTokenScope = "jobs:run" | "jobs:read";

// The mint form's expiry choice (PRD #1907 D10). The server maps it to a stored
// timestamp ("never" is a null expires_at); the client never sends a timestamp.
export type ProductTokenExpiry = "30d" | "90d" | "1y" | "never";

// Product is one registered external product (apitypes.ProductDTO). deleted_at is
// null for a live product; a soft-deleted product is always disabled and stays listed
// for the audit trail. active_token_count counts MANUAL tokens neither revoked nor expired
// (the access tokens of OAuth connections are not counted); live_connection_count counts the
// product's live OAuth connections (PRD #1910 D5).
export interface Product {
  id: string;
  name: string;
  description: string;
  enabled: boolean;
  deleted_at: string | null;
  created_at: string;
  active_token_count: number;
  /** Live OAuth connections of the product (apitypes.ProductDTO.LiveConnectionCount, PRD #1910).
   *  OPTIONAL for the api/web rollout skew, like allowed_job_types: a mid-deploy api pod
   *  predating it omits the key, so every read falls back (`?? 0`). */
  live_connection_count?: number;
  /** Job types this product may create (apitypes.ProductDTO.AllowedJobTypes, PRD #1908);
   *  empty allows none (fail-closed). The mapper normalizes a nil slice to [], so it is
   *  never null on the wire. OPTIONAL for the api/web rollout skew (as Run.credential_override
   *  and outcome_pending): a mid-deploy api pod predating #1908 omits the key, so every read
   *  falls back (`?? []`, or hides the editor) instead of crashing the Products page. */
  allowed_job_types?: string[];
  /** The product's OAuth client registration (apitypes.ProductDTO.OAuthClient, PRD #1910).
   *  OPTIONAL for the api/web rollout skew, like allowed_job_types: a mid-deploy api pod
   *  predating #1910 omits it, so every read treats a missing value as "not a client". */
  oauth_client?: ProductOAuthClient;
}

// ProductOAuthClient is the OAuth-client half of a product (apitypes.ProductOAuthClientDTO,
// PRD #1910 D2). The client secret and its hash are never fields: has_secret says one exists,
// secret_prefix is its short display prefix ("" when none) and rotated_at when it last changed
// (null when never). is_client is the server's derived "can run the consent flow": a redirect
// URI, a scope list and a secret. redirect_uris and scopes are never null on the wire.
export interface ProductOAuthClient {
  redirect_uris: string[];
  scopes: ProductTokenScope[];
  has_secret: boolean;
  secret_prefix: string;
  rotated_at: string | null;
  is_client: boolean;
}

// RotateProductClientSecretResponse is POST /api/admin/products/{id}/oauth/secret
// (apitypes.RotateProductClientSecretResponse): the new plaintext client secret, shown exactly
// once (only its sha256 is stored), plus the updated product.
export interface RotateProductClientSecretResponse {
  client_secret: string;
  product: Product;
}

// ProductPatch is the PATCH /api/admin/products/{id} body: every field optional, an omitted
// one kept. The skills source (PRD #1909 M6): skills_repo_url "" clears it; skills_token is
// WRITE-ONLY (sealed, never read back) and clear_skills_token removes the stored one. Moving
// the repo URL to another origin drops the stored token server-side.
export interface ProductPatch {
  description?: string;
  enabled?: boolean;
  allowed_job_types?: string[];
  skills_repo_url?: string;
  skills_ref?: string;
  skills_token?: string;
  clear_skills_token?: boolean;
}

// ── Product skill sets (PRD #1909 M6, apitypes/product_skills.go) ──────────
// ProductEgressProfile is one site list a product is allowed to name on job create (PRD
// #1976), mirroring the handler's productEgressProfileDTO: GET/PUT
// /api/admin/products/{id}/egress-profiles. `description` is omitted when empty.
export interface ProductEgressProfile {
  name: string;
  description?: string;
  created_at: string;
}

// ProductSkill is one skill of a product's set: name, description and the SKILL.md body.
// Every field is UNTRUSTED text from the product's external repo: render as plain text.
export interface ProductSkill {
  name: string;
  description: string;
  body: string;
}

// ProductSkillDrop names a skill a sync did not stage and why. name is "" (and count set)
// only for the aggregated over_limit note of files past the read bound.
export interface ProductSkillDrop {
  name: string;
  reason: "invalid" | "too_large" | "duplicate" | "over_limit" | "secret" | (string & {});
  count?: number;
}

// ProductSkills is GET /api/admin/products/{id}/skills and the response of the sync and
// apply writes. The clone token is write-only: config.skills_token_set is all that is ever
// said about it. config.enabled is false when UZI_PRODUCT_SKILLS_ALLOWED_BASE_URLS is empty
// (the feature is off). applied.sha is "" and applied_at/applied_by null before a first
// apply; staged is null when nothing waits for approval. applied_by/staged_by are user ids.
export interface ProductSkills {
  config: {
    skills_repo_url: string;
    skills_ref: string;
    skills_token_set: boolean;
    enabled: boolean;
  };
  applied: {
    sha: string;
    applied_at: string | null;
    applied_by: string | null;
    skills: ProductSkill[];
  };
  staged: {
    sha: string;
    staged_at: string;
    staged_by: string | null;
    skills: ProductSkill[];
    dropped: ProductSkillDrop[];
    diff: { added: string[]; changed: string[]; removed: string[]; unchanged: string[] };
  } | null;
}

// AdminDeleteProductResponse is DELETE /api/admin/products/{id}
// (apitypes.AdminDeleteProductResponse): the soft-deleted product plus how many of its
// manual tokens and live OAuth connections the delete stopped (0 for each when the product
// was already disabled, since those were already refused).
export interface AdminDeleteProductResponse {
  product: Product;
  stopped_token_count: number;
  /** OPTIONAL for the api/web rollout skew, like Product.live_connection_count. */
  stopped_connection_count?: number;
}

// MintableProduct is one entry of the user mint picker, GET
// /api/me/product-tokens/products (apitypes.MintableProductDTO): an enabled, live
// product. Only the fields the picker shows; no counts, no creator.
export interface MintableProduct {
  id: string;
  name: string;
  description: string;
}

// ProductToken is the metadata-only view of one product token (the per-user list row,
// apitypes.ProductTokenDTO). As for CliToken, token_prefix + last_used_at +
// last_used_ip are the whole forensic surface; expires_at null means never expires.
// The token value is never a field here (see ProductTokenMint).
export interface ProductToken {
  id: string;
  product_id: string;
  product_name: string;
  name: string;
  token_prefix: string;
  scopes: ProductTokenScope[];
  revoked: boolean;
  created_at: string;
  last_used_at: string | null;
  last_used_ip: string | null;
  expires_at: string | null;
}

// AdminProductToken is one row of the admin product-credential inventory
// (apitypes.AdminProductTokenDTO): the per-user row plus owner attribution.
export interface AdminProductToken extends ProductToken {
  user_id: string;
  owner_email: string;
}

// ProductTokenMint is the mint response (apitypes.MintProductTokenResponse): the
// plaintext token shown exactly once, plus the new row's metadata.
export interface ProductTokenMint {
  token: string;
  product_token: ProductToken;
}

// V1Whoami is GET /api/v1/whoami (apitypes.V1WhoamiDTO): the caller's user, the
// product for a uzp_ caller (null for a uzc_ caller acting directly), and its scopes.
export interface V1Whoami {
  user: { id: string; display_name: string };
  product: { id: string; name: string } | null;
  scopes: ProductTokenScope[];
}

// ── CLI browser-login consent flow (PRD #64 M5/M6) ────────────────────────────
// The `/cli-auth` consent page reads a pending request and approves/denies it.
// status mirrors the server enum; a stale-but-pending row reports "expired".
export type CliAuthStatus =
  "pending" | "approved" | "denied" | "consumed" | "expired";

// CliAuthRequestMeta is GET /api/auth/cli/request/{id}. It carries client_desc +
// status + expiry and DELIBERATELY NOT the user_code: the human must type the
// code shown in their terminal, which is the anti-async-phishing property. The
// consent page therefore renders a code input, never a pre-filled value.
export interface CliAuthRequestMeta {
  client_desc: string;
  status: CliAuthStatus;
  expires_at: string;
}

// ── Admin-issued account reset link (PRD #3989) ───────────────────────────────
// kind says what redeeming does: "password" sets a new login password, "vault_only"
// (an SSO-only account, M2) only resets the vault. Both delete every model credential.
export type ResetLinkKind = "password" | "vault_only";

// AccountResetLink is the 201 of POST /api/admin/users/{id}/reset-link. The plaintext
// token appears here exactly once (only its hash is stored); the web composes
// `${origin}/reset#<token>` and never sends the token anywhere but a POST body.
export interface AccountResetLink {
  token: string;
  expires_at: string;
  kind: ResetLinkKind;
  target_is_admin: boolean;
}

// ResetLinkPreview is the 200 of POST /api/auth/reset/preview. Every invalid-link
// cause is one generic 404 instead.
export interface ResetLinkPreview {
  kind: ResetLinkKind;
  expires_at: string;
}

// Request bodies of the two unauthenticated reset endpoints. The token rides the
// body, never a path or query. password is required for kind=password and must be
// absent for kind=vault_only.
export interface ResetLinkPreviewRequest {
  token: string;
}
export interface ResetLinkRedeemRequest {
  token: string;
  password?: string;
}

// ── OAuth consent flow (PRD #1910 M2) ─────────────────────────────────────────
// The `/connect` consent page reads a pending authorize request and approves or denies it.

// OAuthRequestStatus mirrors oauth_authorize_requests.status; only "pending" can still be decided.
export type OAuthRequestStatus = "pending" | "approved" | "redeemed" | "denied" | "superseded";

// OAuthAuthorizeRequest is GET /api/oauth/requests/{id} (apitypes.OAuthAuthorizeRequestDTO).
// product_name and product_description are admin-written plain strings the page renders as TEXT,
// never Markdown or HTML. redirect_host is the host (and port) the browser is sent to afterwards.
// The code challenge, the redirect URI list and every hash are deliberately absent.
export interface OAuthAuthorizeRequest {
  product_name: string;
  product_description: string;
  redirect_host: string;
  scopes: ProductTokenScope[];
  status: OAuthRequestStatus;
  expires_at: string;
}

// OAuthRedirect is the approve / deny response (apitypes.OAuthRedirectResponse): the URL the page
// navigates to, built by the server from the product's registered redirect URI. It is the ONLY
// URL the consent page ever navigates to; nothing from the page's own query string is used.
export interface OAuthRedirect {
  redirect_url: string;
}

// OAuthConnection is one live OAuth connection (grant) of the caller, from GET
// /api/me/oauth-connections (apitypes.OAuthConnectionDTO). connected_at is the latest consent,
// created_at the first one; last_used_at is the later of the refresh token's last use and the
// latest use of any access token (null if never used); refresh_issued_at is null until the
// authorization code is exchanged. A connection is listed while it is live, whatever the state of
// its access tokens. Never carries a token or a hash.
export interface OAuthConnection {
  id: string;
  product_id: string;
  product_name: string;
  scopes: ProductTokenScope[];
  connected_at: string;
  created_at: string;
  last_used_at: string | null;
  refresh_issued_at: string | null;
}

// AdminOAuthConnection is one live OAuth connection of a product, from GET
// /api/admin/products/{id}/connections (apitypes.AdminOAuthConnectionDTO): the connecting user
// (id and email, as the admin token inventory shows an owner), the approved scopes and the
// timestamps. connected_at is the latest consent, created_at the first one; last_used_at is null
// if never used. Never carries a token or a hash.
export interface AdminOAuthConnection {
  id: string;
  user_id: string;
  owner_email: string;
  scopes: ProductTokenScope[];
  connected_at: string;
  created_at: string;
  last_used_at: string | null;
}

// ── Agent memory (PRD #90) ────────────────────────────────────────────────
// A durable per-(user, repo) learning an agent saved on a prior run, read back
// into a future run as inert, nonce-fenced, advisory context. The webui surfaces
// it because the owner's ability to SEE and PURGE a (possibly poisoned) entry is
// a security control, not a nicety: a bad entry can outlive the repo injection
// that planted it. The server derives (user_id, repo_id) from the run claim on
// write and owner-scopes every read/delete — the client never sends identity.
// repo_name is the human path (e.g. "vtmocanu/uzi") the list groups by; run_id is
// the provenance run that wrote the entry — OPTIONAL: it is `omitempty` in Go and
// set NULL when its run is pruned (FK ON DELETE SET NULL), so it can be absent.
//
// basis is writer-declared provenance (PRD #266): "observed" — the claim was backed
// by a tool result, command output, or a file:line the writer could name — vs
// "inferred", an untested guess. It is always present on read; legacy rows and any
// missing/unknown value read as "inferred" so an unverified fact is never rendered as
// verified. evidence is an OPTIONAL short pointer to the observation, agent-supplied
// free text (render it through stripUnsafeChars like title/body).
export type MemoryBasis = "observed" | "inferred";
export interface Memory {
  id: string;
  repo_id: string;
  repo_name: string;
  title: string;
  body: string;
  run_id?: string;
  created_at: string;
  basis: MemoryBasis;
  evidence?: string;
}

// ── Scheduled runs (PRD #241) ─────────────────────────────────────────────
// A time-driven run origin alongside manual and autopilot. A schedule is an
// owner-scoped intent to create run(s) at future time(s). Mirrors the Go
// apitypes.ScheduleDTO — snake_case, byte-for-byte.

export type ScheduleTarget = "issue" | "sweep" | "prompt" | "self_improve" | "ci_watch";
export type ScheduleTiming = "once" | "recurring";
// active — armed; fired — a `once` schedule that has already fired (terminal);
// error — parked because its owner/token/repo is gone (surfaced, not dropped).
export type ScheduleStatus = "active" | "fired" | "error";

// The closed set of reasons a schedule fire started no run for a candidate (PRD #308).
// The authoritative source is Go's schedsvc.SkipReason; scheduleSkipReasons.test.ts is a
// cross-language drift guard that reddens if Go gains a reason this union lacks.
export type ScheduleSkipReason =
  | "config_not_supported"
  | "not_eligible"
  | "already_running"
  | "description_too_large"
  | "fetch_failed"
  | "consumer_gate_busy"
  | "vault_locked"
  | "self_improve_mr_cap_reached"
  | "open_mr_exists"
  | "codex_override_conflict"
  | "harness_label_conflict"
  | "harness_label_invalid"
  | "schedules_paused"
  | "no_usable_credential"
  | "credential_disabled"
  | "codex_pool_unavailable"
  | "provider_source_unusable"
  | "provider_lane_unsupported"
  | "provider_model_unmapped"
  | "provider_binding_stale"
  | "provider_destination_not_allowed"
  | "provider_not_granted"
  | "schedule_dispatch_stale"
  | "credential_override_provider_source"
  | "ci_green"
  | "ci_already_handled"
  | "ci_halted_no_progress"
  | "ci_halted_attempt_cap"
  | "ci_watched_not_seen"
  | "ci_unsupported"
  | "no_default_branch"
  | "ci_capacity"
  | "ci_evidence_limited"
  | "ci_not_failed"
  | "ci_config_changed";

// One run a persisted fire actually created; issue_iid is null for a prompt schedule.
export interface LastFireStarted {
  label_removed?: boolean;
  label_remove_failed?: boolean;
  selector_label?: string;
  issue_iid: number | null;
  run_id: string;
  title: string;
  // Forge issue URL snapshotted at fire time (PRD #411). Optional + nullable so pre-#411
  // persisted fires and existing mock entries degrade gracefully to a plain number.
  web_url?: string | null;
}

// One candidate a persisted fire considered but started nothing for, with its typed
// reason (never free text).
export interface LastFireSkip {
  detail?: string;
  issue_iid: number | null;
  title: string;
  reason: ScheduleSkipReason;
  // Forge issue URL snapshotted at fire time (PRD #411). Optional + nullable so pre-#411
  // persisted fires and existing mock entries degrade gracefully to a plain number.
  web_url?: string | null;
}

// The structured summary of a schedule's most recent persisted fire (PRD #308). matched
// == started.length + skips.length balances.
export interface ScheduleCapacityCheck {
 in_flight: number;
 limit: number;
 room_needed: number;
 room: number;
 blocked: boolean;
}

export interface LastFire {
 capacity?: ScheduleCapacityCheck;
  fired_at: string;
  matched: number;
  capped: boolean;
  // Label sweeps only (issue #1543): open issues matching the selector but not eligible
  // (no configured uzi label, not assigned to the bot), counted over the whole backlog.
  // Absent on older fires and non-label sweeps — that means UNKNOWN, not zero.
  ineligible_matched?: number | null;
  started: LastFireStarted[];
  skips: LastFireSkip[];
}

// The outcome of a manual run-now fire (PRD #308). created/run_ids are retained for
// back-compat and derivable from started; matched/capped/started/skips carry the full
// per-candidate outcome.
export type RunNowResponse = {
 capacity?: ScheduleCapacityCheck;
  created: number;
  run_ids: string[];
  matched: number;
  capped: boolean;
  // Same meaning as LastFire.ineligible_matched; absent = unknown / not a label sweep.
  ineligible_matched?: number | null;
  started: LastFireStarted[];
  skips: LastFireSkip[];
  // PRD #3454: set when the fire started runs while uzi is in maintenance mode.
  notice?: string | null;
};

export interface CIEpisodeDTO {
  workflow_key: string;
  last_handled_run_id: number | null;
  observed_created_at: string | null;
  observed_updated_at: string | null;
  observed_run_id: number | null;
  last_signature: string | null;
  attempts: number;
  halted_reason: "no_progress" | "attempt_cap" | null;
  updated_at: string;
}

export interface CIEpisodePage {
  episodes: CIEpisodeDTO[];
  next_cursor: string | null;
}

export interface Schedule {
  /** A saved UUID or "none". Omitted means account inheritance. */
  provider?: string;
  provider_name?: string;
  ci_artifacts?: string[];
  ci_workflows?: string[];
  ci_episodes?: CIEpisodePage;
  remove_label_on_dispatch: boolean;
 capacity_limit: number | null;
 capacity_room_needed: number | null;
  id: string;
  repo_id: string;
  // Best-effort display path ("vtmocanu/uzi"); "" when the repo can no longer be
  // resolved (disconnected or no longer owned).
  repo_path: string;
  target: ScheduleTarget;
  // Set only for target "issue"; null otherwise.
  issue_iid: number | null;
  /** The issue tracker key ("ABC-12") of issue_iid on a repo linked to an issue tracker
   *  (PRD #4173 M6); absent on an unlinked repo and for a schedule with no issue. */
  issue_key?: string;
  // Sweep label selector; null (empty) ⇒ the PRD label at fire time (Decision 9).
  labels: string[] | null;
  // Stored prompt for target "prompt"; "" otherwise (Decision 10).
  prompt: string;
  timing: ScheduleTiming;
  // 5-field cron for a recurring schedule; "" for a once schedule.
  cron_expr: string;
  // The single fire instant (RFC3339) for a once schedule; null for recurring.
  run_at: string | null;
  timezone: string;
  next_fire_at: string | null;
  last_fired_at: string | null;
  // The structured summary of the most recent persisted fire (PRD #308); null = never
  // fired (or a parked/transient fire left the prior summary — or none — in place, since
  // only the success/benign advance path persists).
  last_fire: LastFire | null;
  // Issue #2519: the last (up to 10) scheduled fires that did something (matched > 0),
  // newest first, each shaped like last_fire. last_fire stays the latest persisted tick,
  // so it can be a capacity-blocked tick (matched 0) newer than recent_fires[0]. The
  // server always emits an array; OPTIONAL and nullable because an older server omits it
  // (and the zero fixture carries null). Absent or null reads as empty, so the row falls
  // back to last_fire exactly as before.
  recent_fires?: LastFire[] | null;
  /** PRD #1247 M1 (D5): the schedule's per-run credential override. null = inherit (the
   *  fired run follows the worker binding), else the {mode, label} a fired run stamps onto
   *  itself. Twin of Run.credential_override; null for every schedule until M6 wires it.
   *  OPTIONAL for the same api/web rollout skew as Run.credential_override. */
  credential_override?: CredentialOverride | null;
  /** PRD #1429 M4a (D2): the schedule's stored harness pin. null = implicit — the fired
   *  run resolves through D11 at fire time (the schedule fire path already honors this) —
   *  a value ("claude"|"codex") is an explicit pin frozen onto every fired run, never
   *  falling back to the other harness. The schedule-side twin of Run.harness. */
  harness?: Harness | null;
  auto_approve: boolean;
  wait_on_limit: boolean;
  /** PRD #841: per-schedule MR-review-rework override, tri-state. null = inherit (the
   *  default), so runs this schedule fires follow the owner's global setting unless an
   *  explicit true/false override is set. Mirrors the run-level nullable shape. */
  mr_rework_enabled?: boolean | null;
  // Per-sweep upper bound on issues fanned out per fire, oldest-first; null =
  // unlimited. Sweep target only (null for issue/prompt).
  max_issues: number | null;
  // Optional owner guidance steering HOW a run approaches the task (the issue body
  // stays the task); null = none. Issue and sweep targets only (null for prompt,
  // which already carries its own prompt text). Capped at 8192 bytes server-side.
  // For a default SWEEP row (issue #675) this is the owner OVERLAY (null until set);
  // the resolved catalog guidance for that row travels separately in `baked_guidance`.
  guidance: string | null;
  // Resolved catalog guidance for a default SWEEP row (issue #675), shown read-only in
  // the modal. Null for prompt/self_improve/user rows. `guidance` carries the owner
  // overlay appended at fire time. Mirrors apitypes.ScheduleDTO.baked_guidance.
  baked_guidance: string | null;
  // Per-schedule model override; null = inherit the owner's per-user Worker model.
  // Applies to ALL targets (prompt/issue/sweep), unlike guidance which is issue/sweep-only.
  model: string | null;
  // PRD #929 M1: per-schedule output mode for prompt-target schedules; 'mr' opens a
  // merge request from an idea file, 'issues' files issues. null = inherit the
  // catalog/job default. Only meaningful for target === 'prompt'.
  output_mode: string | null;
  // PRD #305: "apply model also to agents" — when true, the run's model overrides
  // every subagent's pin (lead + all subagents on one model). Default false.
  override_subagent_model: boolean;
  enabled: boolean;
  status: ScheduleStatus;
  // Origin (PRD #589): 'user' for an owner-authored schedule, 'default' for one
  // enabled from the builtin schedtmpl catalog. A default row is catalog-owned: its
  // prompt/labels/guidance/target come from the catalog and are read-only in the UI
  // (edit the cadence/model/run-flags, or clone to a user row to edit the rest).
  origin: ScheduleOrigin;
  // The catalog slug a default row was seeded from; null for a user row (including a
  // cloned default, whose prompt/labels are baked in with catalog_slug cleared).
  catalog_slug: string | null;
  // True once a default row's editable fields have drifted from the catalog values,
  // so the UI shows a "customized" indicator and makes Reset prominent. Always false
  // for a user row.
  customized: boolean;
  // Display-only sibling grouping key (PRD #636). Purely a view-grouping tag for custom
  // (origin='user') rows — the analog of catalog_slug for defaults — carrying no
  // behavior: editing one sibling never touches another. null = standalone row (the
  // common single-repo case); a non-null id is shared by ≥2 live rows. The Schedules page
  // lists each sibling as its own row (PRD #1645 D2). Owner-scoped, so it can only ever
  // group the caller's own rows.
  sibling_group_id: string | null;
  created_at: string;
  updated_at: string;
  // The live "next N fires" preview (up to 3), computed server-side from the same
  // cron logic the modal preview uses so the list and the modal agree.
  next_fires: string[] | null;
}

// A schedule's provenance (PRD #589): owner-authored vs enabled from the catalog.
export type ScheduleOrigin = "user" | "default";

// SchedulePauseDTO (apitypes.SchedulePauseDTO, PRD #1093 D7): the user-level pause-all
// state returned by GET/PUT/DELETE /api/schedules/pause. `paused` is the NORMALIZED live
// decision (an expired `until` reads false). `until` is the auto-resume instant, or null
// for an indefinite pause ("until I resume") — nullable, NOT optional (the zero-marshal
// check flags an optional field, since the Go DTO always emits the key).
export interface SchedulePauseDTO {
  paused: boolean;
  until: string | null;
}

// CatalogEntry is one builtin default scheduled job (apitypes.CatalogEntryDTO, PRD
// #589): its shipped, read-only shape so the web can render the enable-a-default UI.
// For a prompt entry guidance/labels are empty and max_issues is 0; for a sweep entry
// prompt is empty and the body maps to guidance. auto_approve/wait_on_limit are the
// fixed run flags every default is seeded with, not per-entry.
export interface CatalogEntry {
  remove_label_on_dispatch: boolean;
  capacity_limit: number | null;
  capacity_room_needed: number | null;
  slug: string;
  name: string;
  description: string;
  // "prompt", "sweep", or "self_improve" in practice; typed as ScheduleTarget for reuse.
  target: ScheduleTarget;
  cron: string;
  timezone: string;
  // Per-entry model override; "" = inherit the owner's Worker default.
  model: string;
  // PRD #929 M1: per-entry output mode for prompt entries; 'mr'/'issues', "" = the
  // job default. Empty for non-prompt entries.
  output_mode: string;
  // Baked prompt for a prompt entry; "" for a sweep entry.
  prompt: string;
  // Sweep selector labels; null for an assigned sweep (selects by assignee), [] for a prompt entry.
  labels: string[] | null;
  // Baked per-issue guidance for a sweep entry; "" for a prompt entry.
  guidance: string;
  // Sweep fan-out cap; 0 for a prompt entry.
  max_issues: number;
  auto_approve: boolean;
  wait_on_limit: boolean;
  /** PRD #767 M4: a sweep entry's selector kind — "label" (the default) selects by
   *  `labels`, "assigned" selects issues assigned to the uzi-bot account (and carries no
   *  labels). Empty/"label" for every non-assigned entry, so the enable-UI/CLI can describe
   *  an assigned sweep honestly rather than rendering its empty labels as a label selector.
   *  OPTIONAL here only to avoid forcing mock-object updates; the server always sends it. */
  selector_kind?: string;
  /** PRD #841 M2: the per-schedule MR-rework override a default is seeded with — null =
   *  inherit the owner default (the catalog default), so the enable-a-default UI reflects
   *  that a default job follows the user's global setting unless explicitly set. Tri-state
   *  (`boolean | null`), unlike wait_on_limit's plain bool. OPTIONAL here only to avoid
   *  forcing mock-object updates. */
  mr_rework_enabled?: boolean | null;
}

// CatalogEnablement records that the caller already has `slug` enabled on `repo_id`
// (apitypes.CatalogEnablementDTO, PRD #589): presence means enabled, absence means
// not. It surfaces the backing schedule id (to deep-link the row) and its pause flag.
export interface CatalogEnablement {
  repo_id: string;
  slug: string;
  schedule_id: string;
  enabled: boolean;
}

// ScheduleCatalog is the GET /api/schedule-catalog view: the builtin catalog plus the
// caller's per-repo enablement state (apitypes.ScheduleCatalogResponse, PRD #589).
export interface ScheduleCatalog {
  entries: CatalogEntry[];
  enablements: CatalogEnablement[];
}

// ScheduleInput is the create/patch body (apitypes.ScheduleRequest). On create,
// omitted flags take their server defaults (auto_approve=true per Decision 4,
// wait_on_limit=true, enabled=true). On PATCH a field present is applied and an
// absent one is left unchanged, so a per-row enable toggle sends just { enabled }.
export interface ScheduleInput {
  /** A name or ID, "none" for vendor credentials, or null to restore inheritance. */
  provider?: string | null;
  // Omitted preserves PATCH selectors; null or [] fetches no artifacts.
  ci_artifacts?: string[] | null;
  // Omitted preserves PATCH selectors; null or [] watches all workflows.
  ci_workflows?: string[] | null;
  remove_label_on_dispatch?: boolean;
 capacity_limit?: number | null;
 capacity_room_needed?: number | null;
  target?: ScheduleTarget;
  issue_iid?: number | null;
  labels?: string[];
  prompt?: string;
  timing?: ScheduleTiming;
  cron_expr?: string;
  run_at?: string | null;
  timezone?: string;
  auto_approve?: boolean;
  wait_on_limit?: boolean;
  /** PRD #841: per-schedule MR-review-rework override, tri-state. Present true/false is
   *  applied, present null clears back to inherit, absent leaves it unchanged (PATCH
   *  semantics). The modal always sends it on create (null = inherit the owner default). */
  mr_rework_enabled?: boolean | null;
  // Sweep cap (oldest-first); explicit null clears to unlimited. Sweep target only.
  max_issues?: number | null;
  // Owner guidance for issue/sweep targets; explicit null/"" clears to none.
  // Omitted on the prompt target so the server never rejects it.
  guidance?: string | null;
  // Model override for runs this schedule fires (all targets); explicit null/"" clears
  // to inherit. Unlike guidance it is sent on every target.
  model?: string | null;
  // PRD #929 M1: per-schedule output mode for the prompt target; 'mr'/'issues', explicit
  // null clears to the catalog default. Omitted on non-prompt targets so the server never
  // sees a stray field.
  output_mode?: string | null;
  // PRD #305 opt-in; omitted ≡ false (server replace-semantics). The modal always sends it.
  override_subagent_model?: boolean;
  enabled?: boolean;
  // Repoint the schedule to another repo (PATCH only, PRD #344). A non-empty value moves
  // the schedule to that repo; the create path ignores it (repo comes from the URL). An
  // issue-target schedule cannot be repointed (server 422).
  repo_id?: string;
  // Sibling group tag (create-only, PRD #636 Decision 4). A multi-repo create fans out N
  // independent createSchedule calls that all carry ONE client-generated uuid here, so the
  // rows share a display group. A single-repo create omits it (standalone → NULL). The
  // server validates it (malformed → 400) and ignores it on PATCH (UpdateRunSchedule's SET
  // list omits it), mirroring RepoID's create-vs-PATCH asymmetry. `interface Schedule`
  // carries the read-side `sibling_group_id` (M3) separately; this is the write-side input.
  sibling_group_id?: string;
  // PRD #1247 M6/M7: the schedule's per-run Anthropic credential override (D5). The
  // write shape is {mode, secret_id?}, distinct from the read-side `Schedule.credential_override`
  // ({mode,label}). Request-presence semantics: OMIT the field to leave the stored override
  // unchanged (seed-and-keep on PATCH); send {mode:"inherit"} to clear it; a pinned mode
  // carries secret_id. The server 409s any explicit override on a self_improve lane.
  credential_override?: { mode: string; secret_id?: string } | null;
  // PRD #1429 M4a (D2): the schedule's per-run harness pin. Presence semantics mirror
  // credential_override above: OMIT to leave the stored pin unchanged (seed-and-keep on
  // PATCH); send null to clear it back to implicit D11 resolution at fire time; a value
  // ("claude"|"codex") pins it. Use lib/harnessSelection.ts's scheduleHarnessPatch to
  // shape this from a HarnessSelection + a touched flag.
  harness?: Harness | null;
}

// SchedulePreviewInput asks for a live "next fires" preview from a timing spec
// that need not correspond to a stored schedule (the modal computes it as the user
// types). n is clamped to [1,10] server-side (default 3).
export interface SchedulePreviewInput {
  timing: ScheduleTiming;
  cron_expr?: string;
  run_at?: string | null;
  timezone: string;
  n?: number;
}

// ── Agent runtime (PRD #4) ────────────────────────────────────────────────

/** One entry of a worker's reported active-run snapshot (PRD #1390 M2c): a run the worker
 *  says it is executing, with the phase it sees it in and the exact generation it was
 *  claimed at. phase is a closed server enum (running | awaiting_approval | awaiting_input |
 *  awaiting_followup). Nested in Worker.reported_runs. */
export interface WorkerReportedRun {
  run_id: string;
  phase: string;
  claim_generation: number;
  /** Issue #1994: true when this entry is a PENDING OUTCOME, not a live execution: the run's
   *  outcome is journaled on the worker but not yet delivered to the api. phase still reads
   *  "running" for such an entry, so a consumer counting running work must exclude it.
   *  Optional for api/web version skew: an older api omits it, which reads as false. */
  terminal_pending?: boolean;
  /** Issue #1994: RFC3339 instant the worker first reported this pending entry at this claim
   *  generation; null (or absent on an older api) for a live entry. */
  terminal_pending_since?: string | null;
}

/** One run's disk size on a worker (PRD #1809 M6, D8): the bytes under the run's HOME and, of
 *  those, the rebuildable caches. truncated means the worker's size walk was cut short, so both
 *  numbers are lower bounds. sampled_at is when the worker's measurement finished (not when the
 *  heartbeat carrying it arrived); entries measured more than 15 minutes ago are dropped. Nested
 *  in Worker.run_disk, largest HOME first. */
export interface WorkerRunDisk {
  run_id: string;
  home_bytes: number;
  cache_bytes: number;
  truncated: boolean;
  sampled_at: string;
}

/**
 * Controller's retained uzi.dev/image-roll evidence for one hosted worker (issue #4385).
 * state "unknown" means no fresh report (older controller, expired, or not reported, e.g. while
 * hibernating); "unavailable" means the controller's cluster snapshot failed; "absent" is a
 * positively observed "no marker". observed_at is the API's receipt time ("last observed").
 */
export interface WorkerRollMarker {
  state: "present" | "unreadable" | "absent" | "unavailable" | "unknown" | (string & {});
  canary: boolean | null;
  completed: boolean | null;
  target_version: string | null;
  coverage_group: string | null;
  reservation: boolean | null;
  blocked: string | null;
  observed_at: string | null;
}

// Fresh, read-only controller diagnostics. The Go DTO carries opaque JSON;
// members are optional for skew and its recorded empty-object contract fixture.
export interface WorkerRollPacing {
  state?: "active" | "held" | "waiting_evidence" | "override";
  target_image?: string;
  target_version?: string;
  canary_id?: string;
  blocking_worker_id?: string;
  blocking_reason?: string;
  retained_image?: string;
  retained_version?: string;
}

/** Advisory owner-only snapshot; expiry never verifies forge recovery or grants authority. */
export interface ForgeOriginCooldown {
  origin: string;
  cooled_until: string;
  half_open_run_id: string | null;
  state: "cooling" | "half_open" | "retry_eligible_unverified" | "legacy_serialized_until_upgrade" | "reserved_unverified";
  detail: string;
  /** Unverified evidence surfaces on this origin: "git" and/or "api". Absent on APIs predating it. */
  surfaces?: string[];
}

export interface WorkerHibernationCleanup {
  state: "none" | "cleaning" | "unknown" | "settled";
  outcome: "pruned" | "skipped" | "failed" | null;
  reason: string | null;
}

export interface Worker {
  forge_origin_cooldowns?: ForgeOriginCooldown[];
  // Optional for compatibility with APIs predating manual owner cordons.
  manual_cordoned_at?: string | null;
  manual_cordoned_by?: string | null;
  manual_cordoned_by_label?: string | null;
  manual_cordon_reason?: string | null;
  effective_cordoned?: boolean;
  // Worker hibernation (PRD #4205), always sent. Check hibernation_state before
  // upgrade_status or cordon state: a non-"none" worker reports upgrade_status "unknown" and
  // is never outdated/rolling.
  hibernation_state: "none" | "preparing" | "hibernated" | "waking";
  hibernation_reason: string | null;
  hibernated_at: string | null;
  wake_requested_at: string | null;
  wake_error: string | null;
  // The automatic hibernation pass's recorded blocker (issue #4385): the workersvc reason code,
  // when this reason started holding (restarts only when the reason changes) and when it was
  // last observed. Null when unset; optional for older APIs.
  hibernation_blocked_reason?: string | null;
  hibernation_blocked_since?: string | null;
  hibernation_blocked_at?: string | null;
  // Hibernation cache cleanup (PRD #4206). The key is always sent by a current api, null when
  // no attempt was made; optional here for older APIs and bare fixtures.
  hibernation_cleanup?: WorkerHibernationCleanup | null;
  // Omitted when absent, invalid or older than the API's independent receipt TTL.
  roll_pacing?: WorkerRollPacing;
  // Controller's retained roll-marker evidence (issue #4385), hosted workers only; absent for
  // external workers and older APIs. Display-only.
  roll_marker?: WorkerRollMarker;
  id: string;
  name: string;
  status: string; // "offline" | "online"
  // Hosted workers (PRD #58). kind is never null — the column is NOT NULL DEFAULT
  // 'external' — so every worker carries one and a pre-#58 row reports "external".
  // hosted_size is the size name (lowercase on the wire; the builtins are s, m, l and
  // l-highmem, and admins edit what each buys, PRD #4213) and is null for an external worker.
  // hosted_generation is deliberately not here: it is controller-internal and the DTO does
  // not carry it.
  kind: "external" | "hosted";
  hosted_size: string | null;
  // hosted_size's resolved integers (PRD #4213), so an admin-edited size shows its real
  // quantities. Omitted for an external worker and when no size row of that name exists.
  hosted_size_spec?: WorkerSizeSpec;
  // Whether this hosted worker carries the rootless-DinD sidecar (PRD #83 M3).
  // Absent/undefined or null for an external worker (docker is not applicable),
  // false for a hosted worker without the sidecar, true for a docker-capable one.
  // The wire sends null (not just absent) for an external worker — boolPtrValue on the
  // nil *bool (handler/workers.go:201) — so this is `boolean | null`, not just optional.
  docker?: boolean | null;
  // Auto-provisioned, run-bound throwaway hosted worker (PRD #529/#649): the api
  // provisions it on demand for a run needing a capability no online worker has and
  // removes it after that run finishes and any lease (PRD #2006,
  // ephemeral_lease_expires_at below) ends. true marks such a worker; absent/false for a
  // normal hosted or an external worker. Optional so existing literals need no edit.
  ephemeral?: boolean;
  // PRD #2006: when a finished ephemeral worker is held warm for same-branch follow-up
  // work, the RFC3339 instant its lease ends. Present only while the lease is live; the
  // worker is otherwise idle. Absent on every other worker.
  ephemeral_lease_expires_at?: string;
  // Server-authoritative capability set (PRD #84 M1): the Filter-ed union of the
  // worker's self-reported caps and its template-derived caps, v1 vocabulary
  // {docker, jvm}. Read-only display. Optional so an older response (or a test
  // fixture) without the field reads as "none".
  capabilities?: string[];
  busy: boolean; // derived: holds ANY run of ANY kind, so a chat-only worker is busy:true with active_runs:0 — NOT active_runs > 0
  // Bounded concurrency (PRD #42 Decision 10). active_runs is the live count of the
  // worker's claimed/running/awaiting_approval run-lane work, excluding chat and
  // dedicated cross-checks; busy covers every lane.
  // max_concurrent_runs is the worker's advertised slot cap, null when it advertises
  // none (an older image, or before the M2 agent sends it). Together they drive the
  // "N/M runs" saturation badge (workerRunBadge in lib/workerRuns.ts).
  active_runs: number;
  max_concurrent_runs: number | null;
  // Dedicated lane only; legacy cross-checks still count toward active_runs.
  active_cross_checks: number;
  // null: older worker, 0: disabled, positive: advertised dedicated capacity.
  max_cross_check_slots: number | null;
  // reported_runs (PRD #1390 M2c): what this worker SAYS it is executing, from its latest
  // active-run snapshot — one entry per run, each with the phase the worker sees it in and the
  // generation it was claimed at. The api ALWAYS sends the key: the list/patch handlers overlay
  // it from the DB and the DTO builders seed it to [], so a worker the snapshot table has no row
  // for arrives as []. Distinct from active_runs (a bare count off run rows) — this is the
  // worker's own report, so the two can differ (e.g. during an api outage it rode out). Optional
  // in TS (`?`), exactly like the outbox_* overlay fields below and retaining_unpublished_work
  // above: it is a handler-overlaid field a mock or older payload may omit, so `?` lets those
  // literals compile while the wire contract stays a never-null array (pinned by the api-contract
  // parity check against the recorded fixtures).
  reported_runs?: WorkerReportedRun[];
  // Issue #2009: API-fresh evidence aggregate, independent of the listed snapshot rows.
  // Explicit zero is authoritative; omitted on an unavailable/failed evidence query.
  pending_outcome_count?: number;
  // Fresh overflow evidence, not the historical worker flag. Explicit false is known;
  // omission means unavailable. True means more outcomes may be pending beyond the count.
  pending_overflow?: boolean;
  // True for ANY open custody hold, healthy live runs included. Protects local source
  // through deletion, cleanup and hosted-quota safety guards; independent of owner decisions.
  // Optional in TS (mocks/older payloads may omit it); the api always sends it.
  retaining_unpublished_work?: boolean;
  // List-only owner decision count; explicit zero on success, absent on a failed read.
  custody_decisions_needed?: number;
  // disk_pressure_threshold (PRD #1809 D5): the api's UZI_DISK_PRESSURE_THRESHOLD, set only
  // on the worker's own heartbeat response (the worker derives its reclaim/admission and hard-stop
  // thresholds from it); absent from every list/admin response.
  disk_pressure_threshold?: number;
  // Worker template (PRD #18): the choice recorded at issuance and the value the
  // worker self-reports at register. Either may be null (no choice / older
  // image); a mismatch is surfaced as a drift badge, never a rejection.
  template_declared: string | null;
  template_reported: string | null;
  version: string | null;
  // Derived upgrade health (PRD #113), computed by the api at read time from `version`
  // against the control plane's release — never stored, so it cannot disagree with the
  // row it describes. upgrade_detail is the sentence behind the badge ("running 0.11.0,
  // target 0.11.7"), null in the steady up_to_date case where there is nothing to say.
  //
  // The api derives only three states from a version comparison:
  // up_to_date / outdated / unknown. "upgrading" and "upgrade_failed" require the
  // controller's roll report, because `version` is written ONLY at register — a worker
  // stuck offline mid-roll keeps reporting its OLD version and cannot self-report that
  // it is stuck. The roll-health fold also distinguishes capacity blocks and initial
  // provisioning / provisioning_failed from an upgrade of an existing worker.
  //
  // "unknown" is the honest answer, not an error: an unstamped image, an unparseable
  // report, or a "dev" control plane all land here, and none of them should raise an
  // alert.
  upgrade_status:
    "up_to_date" | "outdated" | "unknown" | "upgrading" | "upgrade_failed" |
    "capacity_blocked" | "provisioning" | "provisioning_failed";
  upgrade_detail: string | null;
  // The coordinate this worker was compared AGAINST: the controller's rolled tag for a
  // hosted worker with a fresh report, otherwise the control plane's own version. "" when
  // the control plane has no version stamp — SERVER-SIDE classification is genuinely off
  // in that case, and this field is the api's own, so the phrase is accurate here.
  //
  // Not to be confused with the Fleet panel's arm for a cpVersion the SPA could not
  // fetch, which used to say the same words and no longer does (PRD #175): there,
  // classification had already happened server-side and only the SPA's copy of the
  // release was missing. Same phrase, opposite situation — a grep for the retired
  // wording lands here first.
  //
  // Rendered by the Fleet panel when it differs from the control-plane version. That
  // divergence is a supported operation — values.yaml may pin the worker image — and it is
  // also the shape a compromised controller would use to suppress every alert in the fleet
  // by reporting the fleet's own stale version as the target. The api cannot tell them
  // apart, so the UI states it rather than judging it.
  upgrade_target: string;
  // The blocking container and validated reason behind a failed roll, provisioning,
  // or scheduler capacity block. Null on responses with no roll-health join (register,
  // heartbeat, create). The reason only — `message` is never sent, being free text that
  // carries paths and Secret names.
  // Absent on older APIs; null when the current report has no validated cause.
  upgrade_blocking_kind?: string | null;
  upgrade_blocking_container: string | null;
  upgrade_blocking_reason: string | null;
  // The blocking container's last exit code, null when it never terminated (a different
  // fact from "exited 0"). A seed-nix failure can result from permissions or a full
  // volume; the exit code alone does not distinguish those causes.
  upgrade_last_exit_code: number | null;
  last_heartbeat_at: string | null;
  // api-owned anchor of when the worker became online (null offline); uptime = now − this, derived client-side.
  online_since?: string | null;
  // Set (to when it was cordoned) while a hosted worker is draining/cordoned: it
  // finishes its in-flight runs but claims nothing new (PRD #422/#496). null for a
  // worker that will claim normally. Hosted-only by construction. draining is derived
  // client-side as draining_since != null; it is ORTHOGONAL to upgrade_status/busy.
  draining_since: string | null;
  created_at: string;
  // Latest container resource sample (PRD #49), all null until the worker reports
  // one (and re-nulled if it stops). stats_cpu_pct is a percentage of the worker's
  // ALLOWED CPUs (100 = fully using its quota); null on the worker's first tick.
  // stats_mem_bytes is working-set bytes; stats_mem_limit_bytes is the container
  // limit in bytes, null when unlimited or unknown (process fallback) — the UI then
  // shows absolute usage with no percentage bar. stats_source is "cgroup" (container-
  // wide, covers children) or "process" (this worker process only; the UI labels it).
  // Freshness is last_heartbeat_at — an offline worker's stats are last-known, dimmed.
  stats_cpu_pct: number | null;
  stats_mem_bytes: number | null;
  stats_mem_limit_bytes: number | null;
  stats_source: string | null;
  // Latest worker disk-space sample (PRD #837), all null until the worker reports it.
  // Two volumes are tracked as used/total byte pairs: /nix (the shared read-only store)
  // and /data (the writable work area). Each pair is reported together (used implies
  // total); a volume the worker does not report leaves both its fields null. The UI
  // renders a percentage bar per reported volume (used/total), danger tone at ≥85%.
  stats_disk_nix_bytes: number | null;
  stats_disk_nix_total_bytes: number | null;
  stats_disk_data_bytes: number | null;
  stats_disk_data_total_bytes: number | null;
  // Docker-tier DinD data root (issue #1759): the `dind-data` volume the sidecar docker
  // daemon writes images/layers/containers to, as used/total bytes AND used/total inodes
  // (overlay layers exhaust inodes before bytes). All null until a docker-tier worker
  // reports a sample; a plain worker never does. Display-only: the UI adds a "Disk dind"
  // bar filled to the fuller of the two ratios.
  stats_disk_dind_bytes: number | null;
  stats_disk_dind_total_bytes: number | null;
  stats_disk_dind_inodes: number | null;
  stats_disk_dind_total_inodes: number | null;
  // Data-volume inodes (PRD #1809 M6, D8): used/total inodes of /data, null until the worker
  // reports them. Optional so a pre-M6 fixture stays valid. Display-only.
  stats_disk_data_inodes?: number | null;
  stats_disk_data_total_inodes?: number | null;
  // run_disk (PRD #1809 M6, D8): the worker's largest runs by HOME size (at most 5, largest
  // first) from its latest heartbeat. A handler overlay like reported_runs, so optional; [] on
  // the real wire when the worker reports none.
  run_disk?: WorkerRunDisk[];
  // Which Anthropic credential this worker's RUN-lane claims spend (PRD #104 M3).
  // Both null means unbound: the worker spends its owner's default token, which is
  // every worker's state until someone binds one. The label rides alongside the id
  // so a row can say "spends: console-key" without a second lookup — a name, never
  // the credential.
  //
  // Caveat worth knowing at the call site: a bound worker's CHAT runs still spend
  // the DEFAULT (D1) — the binding covers the run lane only.
  anthropic_secret_id: string | null;
  anthropic_secret_label: string | null;
  /** How this worker's run-lane claims choose a credential (PRD #111 M3):
   *  "default" (the owner's default), "pinned" (the id above), or "auto" (uzi picks
   *  per claim from the owner's opted-in pool, by the server's auto-select order).
   *
   *  🔴 It is the EFFECTIVE mode, not the stored column. Deleting a pinned token
   *  nulls the worker's id server-side and leaves the stored mode alone, so the
   *  database legitimately holds "pinned" with no id — a worker that resolves as
   *  default. The API applies that rule before answering, so "pinned" here always
   *  has an id beside it and no client needs to re-derive it. */
  anthropic_bind_mode: BindMode;
  // Outbox depth this worker last reported on its heartbeat (PRD #1391 M5), summed
  // across the runs it holds. All null until the worker reports a non-empty outbox
  // (and re-nulled on the next empty report, when the backlog has drained) — the api
  // overlays them from an in-process, restart-losing tracker, never from the DB, the
  // same "null until reported, last-known otherwise" contract as the stats_ fields.
  //
  // outbox_pending_messages is the count of message frames buffered on the worker
  // waiting to replay to the api (the visible symptom of an api outage the worker rode
  // out). outbox_pending_terminal is the count of write-ahead terminal outcomes still
  // to send (always 0 in Run A — terminal journaling is Run B). outbox_stale_retired
  // counts frames a re-claim forced the worker to retire locally (D11). outbox_blocked
  // is the oldest permanent-refusal reason across the worker's runs (never set in Run
  // A; forward-compat for Run B), or null when nothing is blocked.
  //
  // Optional in TS (`?`), exactly like retaining_unpublished_work above and for the
  // same reason: the api ALWAYS sends these keys (overlaid to null when the worker has
  // no tracked depth), but they are overlay fields a mock or an older payload may omit,
  // so `?` lets those literals compile while the wire contract stays `X | null`. The
  // api-contract parity check pins the null/value shape against the recorded fixtures.
  outbox_pending_messages?: number | null;
  outbox_pending_terminal?: number | null;
  outbox_stale_retired?: number | null;
  outbox_blocked?: string | null;
  // The worker's own self-reported run id for the oldest blocked outcome (the entry
  // outbox_blocked describes), shown to the worker's owner. Untrusted worker text: never
  // joined to a run's title or status.
  outbox_blocked_run_id?: string | null;
  /** Worker-global root diagnostic, distinct from per-run arbitration. */
  outbox_root_unusable?: string | null;
  // The worker's residue-quarantine latch (issue #2213): it found an unreadable,
  // unattributed process running as its own uid, so it claims nothing and starts no
  // forge-credentialed git and no new Claude/Codex turn until its container restarts.
  // Both null unless the worker's last heartbeat reported the latch; the api overlays
  // them from an in-process tracker, the same optional-overlay convention as outbox_*.
  // residue_quarantined_at is when the worker latched (worker clock).
  // residue_quarantine_cause is UNTRUSTED worker self-report (api-sanitized, bounded):
  // render it as plain text only (WorkerQuarantineBadge).
  residue_quarantined_at?: string | null;
  residue_quarantine_cause?: string | null;
  // memory_authority_lost_at is when the api (api clock, RFC3339) began withholding
  // guard-bound runs from this worker (its first gated claim, not necessarily when the
  // worker lost memory authority) because its claims did not report it (issue #3142);
  // null when it has not. In-process api state, so it is lost on an api restart. The
  // operator action is to restart the worker container (WorkerMemoryAuthorityBadge).
  memory_authority_lost_at?: string | null;
}

/** The closed set of worker bind modes (PRD #111 M3), mirroring the server's CHECK. */
export type BindMode = "default" | "pinned" | "auto";

/** 200 body of POST /admin/workers/{id}/hibernate and /wake (PRD #4205). */
export interface HibernationResult {
  worker_id: string;
  state: "none" | "preparing" | "hibernated" | "waking";
  op_id?: string;
}

export interface AdminWorker extends Worker {
  owner_email: string;
  disk_pressure_volumes: string[];
  cleanup_pending: boolean;
}

/**
 * Operator-set hosting policy (PRD #58 M2, GET /workers/hosted/config). enabled is
 * the instance kill-switch; quota is the per-user hosted-worker allowance, reported
 * even when enabled is false. A client reading enabled: false renders nothing hosted
 * regardless of the number beside it (Decision 12). quota 0 disables SELF-SERVICE
 * only — hosted workers the user already holds stay listed and deletable.
 */
export interface HostedConfig {
  // Older APIs omit the tier flag; absence hides the ephemeral Docker option.
  docker_enabled?: boolean;
  enabled: boolean;
  quota: number;
  // Whether the instance admin gate permits ephemeral auto-provisioning (PRD #649),
  // independent of `quota`, which governs manual self-service.
  ephemeral_enabled: boolean;
  // Admin-chosen size the provision form preselects (PRD #4212). Optional: an older API
  // omits it, and an unknown name is ignored by the form.
  default_size?: string;
  // Every size a worker can be provisioned at, in display order, with its resolved
  // integers (PRD #4213). Optional: an older API omits it, and the form then falls back to
  // the builtin sizes.
  sizes?: HostedConfigSize[];
}

/**
 * A hosted worker size's six resolved integers (PRD #4213): CPU in millicores, memory in
 * MiB, disks in GiB. Every size display reads these; no client parses a quantity string.
 */
export interface WorkerSizeSpec {
  cpu_request_millicores: number;
  cpu_limit_millicores: number;
  memory_request_mib: number;
  memory_limit_mib: number;
  data_gib: number;
  dind_data_gib: number;
}

/** One entry of HostedConfig.sizes: a size name plus its integers. */
export interface HostedConfigSize extends WorkerSizeSpec {
  name: string;
}

/** One row of GET /admin/worker-sizes. shipped is the builtin default, null for an admin-added size. */
export interface AdminWorkerSize extends WorkerSizeSpec {
  name: string;
  display_order: number;
  builtin: boolean;
  customized: boolean;
  shipped: WorkerSizeSpec | null;
  updated_at: string;
}

/** A binding ceiling: the smallest applicable integer and the chart value that moves it. */
export interface WorkerSizeCeiling {
  value: number;
  chart_path: string;
}

/** The ceilings sizes are validated against. A null entry means no chart ceiling applies. */
export interface WorkerSizeCeilings {
  cpu_limit_millicores: WorkerSizeCeiling | null;
  memory_limit_mib: WorkerSizeCeiling | null;
  data_gib: WorkerSizeCeiling | null;
  dind_data_gib: WorkerSizeCeiling | null;
  // workers.docker.dindDataSize overrides the per-size DinD claim, so dind_data_gib has no ceiling.
  dind_overridden: boolean;
  // Tiers the ceilings were minimized over; null when the api does not know.
  enabled_tiers: string[] | null;
}

/** A non-blocking note on a size write. */
export interface WorkerSizeWarning {
  kind: string; // "disk_lowered"
  field: string;
  message: string;
}

/**
 * A quota advisory for one size and tier. quota_unavailable means the api cannot compare,
 * never that the size fits. tier is "" when the enabled tiers are unknown.
 */
export interface WorkerSizeAdvisory {
  size: string;
  tier: string;
  kind: "quota_unavailable" | "quota_zero" | "quota_exceeded";
  field: string;
  message: string;
}

/**
 * A worker the cluster would not run at its size (PRD #4213): the controller refused the
 * size (size_refused, e.g. above a controller ceiling) or the cluster rejected one of its
 * volume claims (pvc_rejected). reason is the controller's own text.
 */
export interface WorkerSizeRefusal {
  size: string;
  worker_id: string;
  worker_name: string;
  kind: "size_refused" | "pvc_rejected";
  reason: string;
  reported_at: string;
}

/** GET /admin/worker-sizes. */
export interface AdminWorkerSizes {
  sizes: AdminWorkerSize[];
  ceilings: WorkerSizeCeilings;
  editable: boolean;
  read_only_reason: string | null;
  read_only_code: string | null;
  advisories: WorkerSizeAdvisory[];
  max_sizes: number;
  /**
   * At most three details per size and sixteen sizes. Always an array on a current api;
   * absent from an older one, which reads as none.
   */
  refusals?: WorkerSizeRefusal[];
  /**
   * Per size present in refusals, the true count of fresh refusals before the three-per-size
   * cap. Always an object on a current api; absent from an older one.
   */
  refusal_totals?: Record<string, number>;
}

/** PUT /admin/worker-sizes/{name} and POST /admin/worker-sizes/{name}/reset. */
export interface AdminWorkerSizeWrite {
  size: AdminWorkerSize;
  warnings: WorkerSizeWarning[];
  advisories: WorkerSizeAdvisory[];
}

/**
 * The 409 body of DELETE /admin/worker-sizes/{name}: a builtin size (reset it instead), or a
 * size still in use by hosted workers and/or named by a stored default-size setting key.
 */
export interface WorkerSizeDeleteRefusal {
  error: string;
  reason: "builtin" | "in_use";
  used_by?: { workers: number; settings: string[] };
}

export type RunStatus =
  | "queued"
  | "claimed"
  | "running"
  | "awaiting_approval"
  /** PRD #88: parked on an agent-initiated clarification question, awaiting the
   *  owner's answer. A distinct status from awaiting_approval rather than a sub-state
   *  of it, because the two resume through different guards and mean different things
   *  to the person who owes the run an action. M1 lands the type; the badge, tone and
   *  composer are M2. */
  | "awaiting_input"
  /** PRD #517: an interactive task run parked awaiting the owner's next
   *  follow-up. NON-terminal — deliberately absent from TERMINAL_RUN_STATUSES
   *  below — but unlike limit_wait it does NOT resume on its own; it needs the
   *  user. Distinct from awaiting_input (a clarification question) because a
   *  follow-up park is the run's turn-taking pause, not an unanswered question. */
  | "awaiting_followup"
  /** Parked until the owner's Anthropic usage window reopens (PRD #35).
   *  NON-terminal — deliberately absent from TERMINAL_RUN_STATUSES below. */
  | "limit_wait"
  /** Issue #754: an `auto`-lane run parked because the owner's Anthropic token
   *  pool is genuinely EMPTY. NON-terminal — deliberately absent from
   *  TERMINAL_RUN_STATUSES below. Unlike limit_wait this is NOT a usage-limit park:
   *  it carries no reset window and no countdown. It resumes automatically the
   *  moment a token is opted into the pool, and can be resumed on demand via
   *  `resumeRunNow` (POST /runs/{id}/resume-now). */
  | "pool_wait"
  /** Issue #1197: a transient-recovery park. A run parks here when a resumed SDK
   *  turn came back positively empty (zero turns, no model activity) and the bounded
   *  in-process retries were exhausted. NON-terminal — deliberately absent from
   *  TERMINAL_RUN_STATUSES below. Like pool_wait it carries no reset window and no
   *  countdown and it ships with no dedicated DTO fields. It auto-resumes on a capped
   *  exponential backoff until the run recovers or the owner cancels it; unlike
   *  pool_wait there is no resume-now verb (the backoff is server-owned). */
  | "recovery_wait"
  /** PRD #1190: a run its OWNER paused on demand. In the wait family beside limit_wait
   *  and pool_wait (In Progress on the board, exempt from the timeout sweep, never
   *  health-flagged, HOME never reclaimed), but UNLIKE those two it resumes ONLY on
   *  demand (POST /runs/{id}/resume-now, widened by D14) and spends no budget while
   *  parked (the clock stops; budget_paused_seconds banks the pause on resume).
   *  NON-terminal — deliberately absent from TERMINAL_RUN_STATUSES below. A PENDING
   *  pause is a FLAG on a still-`running` run (pause_requested_at), never this status. */
  | "paused"
  | "completed"
  | "failed"
  | "cancelled";

// StopKind is the server-stamped stop signal (PRD #33, widened by PRD #108 M5):
// "cancelled" or "plan_rejected" for a deliberate HUMAN stop, "auto_stopped" when
// the SERVER stopped a run whose updates could not be saved, and null for a run
// that stopped for any other reason (a genuine failure, a timeout, or is still
// going). isStoppedRun reads this — never the free-text failure_reason — so a
// live-poller plan reject carrying the user's verbatim reason is still recognised.
//
// It does NOT treat every value alike, and that distinction is the point: only the
// two human kinds are styled as a calm "stopped". See isStoppedRun.
//
// This union crosses a JSON decode boundary, so an unlisted member is a silent lie
// rather than a type error — TypeScript cannot catch a missing value here, only a
// test can.
// PRD #517 M4: "stopped" is stamped on a completed interactive run that was
// gracefully stopped (board.go). It is NOT a human-stopped failure/cancel — the
// run lands status="completed" (green success) — so it is deliberately NOT in
// runBadge's HUMAN_STOP_KINDS; see the note there.
// PRD #634 M3: "scope_capped" is stamped on a completed run an operator scope-ceiling
// directive truncated. PRD #1227 M2: "scope_reduced" is stamped on a completed run whose
// owner `partial` decision deferred part of its frozen scope. Both land
// status="completed" (green success), so — like "stopped" — neither is a HUMAN_STOP_KIND.
// "branch_moved" is stamped on ci_fix or mr_rework runs when a concurrent same-branch
// advance is proved before publication or after a push rejection. This benign supersession
// lands status="cancelled", so
// isStoppedRun already renders it calm regardless of stop_kind — it is NOT a HUMAN_STOP_KIND
// (those govern the status="failed" case only).
export type StopKind =
  | "cancelled"
  | "plan_rejected"
  | "auto_stopped"
  | "stopped"
  | "scope_capped"
  | "scope_reduced"
  | "branch_moved";

// RunHealth is the server-side run-health flag (PRD #47): a non-terminal,
// self-clearing signal that a run looks stuck, looping, or close to its timeout. "ok"
// is the healthy default. It is orthogonal to RunStatus and never kills a run — the
// existing timeouts remain the only liveness backstops. runBadge renders the warn
// variant only while the run is in a flaggable status. PRD #1170 kept the `slow` enum
// value (D1) but repurposed it: it now means "near timeout" (has used most of its
// wall-clock budget while running), not the old bare wall-clock timer.
/** The judge's verdict on a run (PRD #46). Mirrors run_reviews.verdict's CHECK. */
export type JudgeVerdict = "ideal" | "ok" | "issues";

export type RunHealth =
  "ok" | "stalled" | "looping" | "slow" | "waiting_worker" | "approval_idle" | "waiting_account_cooldown" | "publication_withheld";

// FixVerdict is a ci_fix run's outcome (PRD #6): verified/fix_failed are stamped
// server-side from the post-fix pipeline; not_code is the agent's "not a code
// problem" verdict; null means the fix is not yet verified.
export type FixVerdict = "verified" | "fix_failed" | "not_code";

// RunPriority is the run's queue-priority CLASS (PRD #320 D8), computed server-side
// from the runs.priority rank + the run's kind + its demotion/grace state — never a
// raw column the web sets. "normal" is an interactive run at normal rank; "background"
// is a judge/self_improve run currently DEMOTED so it yields to interactive work;
// "expedited" is a run the owner bumped to the FRONT of the queue; "restored" is a
// demoted run that aged past the background grace and no longer yields. It is
// orthogonal to RunStatus (only a QUEUED run carries a non-normal class), and like
// StopKind it crosses a JSON decode boundary, so an unlisted member is a silent lie a
// test catches, not a type error. priorityBadge (lib/runBadge.ts) is the single map to
// its pill; "normal"/absent renders no pill.
export type RunPriority = "normal" | "background" | "expedited" | "restored";

// PRD #209: how a run's plan_md was produced. "agent" — the worker planned it at the
// gate (every pre-feature run, via the server's NOT NULL DEFAULT). "seeded" — the user
// supplied the plan at create time; the run skips planning and the approval gate. Not
// exported: the run view keys the seeded-plan surface on a string-literal compare, so
// nothing consumes the name yet (export it when a cross-file consumer appears — the
// convention here, mirroring FixVerdict/AgentSource, which ARE imported elsewhere).
type PlanSource = "agent" | "seeded";

/** PRD #2602: the run progress estimate (RunDTO.progress). `state` is a closed set; treat an
 *  unknown value as "none". `pct` is set only when state is "percent". `phase` is
 *  implement|review|validate or "" (set only where current_activity is). */
export interface RunProgress {
  state: "percent" | "waiting" | "parked" | "queued" | "stalled" | "planning" | "none";
  pct: number | null;
  milestone_done: number;
  milestone_total: number;
  active_milestone_id: string;
  phase: "implement" | "review" | "validate" | "";
  // GetRun only, while awaiting_input: a live run of the same owner and repo the open
  // question mentions as #<issue>. A hint from untrusted text, not a recorded dependency.
  maybe_blocked_by_run_id?: string;
  // GetRun only (PRD #2603): the newest model-written one-sentence summary for the active
  // milestone, present only while state is "percent" and the run owner's setting is on.
  // `text` is model-authored UNTRUSTED plain text (render as text, never Markdown); `at` is
  // when the worker posted it.
  now_note?: { text: string; at: string } | null;
}

// Milestone is one item of a milestone-structured run (PRD #122): a stable id and a
// human title. The title is REPO/agent-authored UNTRUSTED text — safe as JSX (React
// escapes it) but it must never be rendered through <Markdown> or interpolated into an
// HTML/URL sink, the same rule RepoAgent descriptions follow.
export interface Milestone {
  id: string;
  title: string;
}

// MilestoneAgent is one entry of a run's per-in-progress-milestone agent attribution
// (PRD #1224): the milestone id, the acting agent's validated kebab-case identifier
// (byte-exact so it matches current_activity.agent for the live-enrichment join), and an
// optional short display label. `agent_label` is model-authored UNTRUSTED display text a
// consumer sanitizes before rendering, the same rule RunActivity.agent_label and Milestone
// titles follow.
export interface MilestoneAgent {
  id: string;
  agent: string;
  agent_label: string;
}

// MilestoneLane is one LIVE lane on an in-progress milestone (PRD #1353): a single live
// subagent working that milestone right now, folded from its newest tool_use frame and
// back-joined to the lead's Agent dispatch by `agent_instance`. `agent`/`agent_instance`/
// `agent_label`/`tool`/`detail` are model-authored UNTRUSTED display text a consumer sanitizes
// before rendering, the same rule RunActivity and MilestoneAgent follow; `agent_instance` is the
// dispatch tool_use id that identifies the lane and rides RAW on the wire (the write-side strips
// only NUL); `at` is the frame's created_at (a wire string).
export interface MilestoneLane {
  agent: string;
  agent_instance: string;
  agent_label: string;
  tool: string;
  detail: string;
  at: string;
}

// MilestoneLive is the set of LIVE lanes on one in-progress milestone (PRD #1353), server-
// derived and web-consumed (never client-re-derived). A milestone with no live lane is omitted.
export interface MilestoneLive {
  milestone_id: string;
  lanes: MilestoneLane[];
}

/** The create-entrypoint family that started a run (server column `trigger_source`,
 *  a closed 14-value enum). Mirrors the Go CHECK constraint / RunDTO. */
export type RunTriggerSource =
  | "manual"
  | "autopilot"
  | "schedule"
  | "self_improve"
  | "ci_fix"
  | "mr_rework"
  | "chat"
  | "task"
  | "task_review"
  | "then_fix"
  | "judge"
  | "judge_rerun"
  | "resume"
  | "cross_check";

/** PRD #1227 M1: one owner-deferred (out-of-scope) milestone on a revised completion contract —
 *  the milestone id, the owner's reason, and the contract revision the deferral was recorded at. */
export interface CompletionDeferred {
  milestone_id: string;
  reason: string;
  revision: number;
}

/** PRD #1227 M1: one owner-accepted unmet criterion on a revised completion contract — the exact
 *  criterion id, its milestone id and text, the owner's reason, and the revision it was accepted at. */
export interface CompletionAccepted {
  id: string;
  milestone_id: string;
  text: string;
  reason: string;
  revision: number;
}

// Harness is a run's execution harness (PRD #1429 M1 / D2), the closed runs.harness
// vocabulary. A client should treat an unrecognised value honestly (the API is deployed
// separately, so a newer server can ship a harness this build has not heard of); the union is
// a compile-time hint, not a runtime guarantee.
export type Harness = "claude" | "codex";

// CostStatus is a run's folded cost-observability marker (PRD #1429 M1 / D7): metered rows
// carry a recorded API-equivalent estimate; subscription means no estimate recorded.
// Unreported run cost is unavailable (aggregates retain recorded partials), so a reader keys on this
// rather than reading a placeholder cost_usd 0 as a real total. Same forward-compat rule as
// Harness — render an unrecognised value honestly.
export type CostStatus = "metered" | "subscription" | "unreported";

/** PRD #1798: one size-line bucket's line counts. */
export interface PrDescriptionSizeBucket {
  added: number;
  deleted: number;
}

/** PRD #1798 D3: the deterministic size line as data. `unavailable` marks the case where the
 *  worker could not classify the diff; its buckets are zero and must not be rendered. */
export interface PrDescriptionSize {
  unavailable: boolean;
  files: number;
  code: PrDescriptionSizeBucket;
  tests: PrDescriptionSizeBucket;
  docs: PrDescriptionSizeBucket;
  config: PrDescriptionSizeBucket;
  generated: PrDescriptionSizeBucket;
  vendored: PrDescriptionSizeBucket;
}

/** PRD #1798: the api-sanitized description fields. UNTRUSTED display text. */
export interface PrDescriptionFields {
  summary: string;
  changes: string[];
  scope_notes: { kind: string; text: string }[];
  review_pointers: string[];
  verification: { command: string; result: string; verified_at_sha: string }[];
  diagram?: {
    kind: string;
    title: string;
    nodes: { key: string; label: string }[];
    edges: { from: string; to: string; label: string }[];
  };
}

/** PRD #1798: `Run.pr_description`, the published version of the run's PR. */
export interface RunPrDescription {
  mr_iid: number;
  source: string;
  fields: PrDescriptionFields;
  size: PrDescriptionSize | null;
  base_sha: string;
  head_sha: string;
  target_branch: string;
  published_at: string | null;
  diagram_published: boolean;
}

/** Frozen maintainer obligations; authorization does not verify completion. */
export interface CompletionPendingDTO {
  version: number;
  contract_revision: number;
  criteria: {
    criterion_id: string;
    milestone_id: string;
    kind: "maintainer";
    text: string;
    reason: string;
    conditions: string[];
    verification_steps: string[];
    authorization_revision: number;
    status: "unverified";
  }[];
}

/** One source comparison inside a drift observation (Go SemanticDriftSource): hashes, refs
 *  and enums only, never source text. `checkbox_only` marks an issue whose text differs only
 *  in task-list checkbox state; it is still a contradiction. */
export interface SemanticDriftSource {
  source_id: string;
  frozen_hash: string;
  observed_hash?: string;
  ref?: string;
  outcome: "unchanged" | "changed" | "unknown";
  reason?: "missing" | "truncated" | "unreadable" | "denied" | "invalid" | "timeout";
  checkbox_only?: boolean;
}

/** A stored PRD #1230 D5 drift observation (Go SemanticDriftObservation). Detection only. */
export interface SemanticDriftObservation {
  phase: "presentation" | "publication";
  candidate_digest?: string;
  gate_revision?: number;
  pushed_sha?: string;
  observed_at: string;
  issue: SemanticDriftSource;
  prds: SemanticDriftSource[];
  links_added: string[];
  links_removed: string[];
  links_truncated?: boolean;
}

/** Owner-only drift projection (Go SemanticDriftDTO). `contradiction` is true when any stored
 *  source is changed or unknown; it never marks a criterion satisfied. */
export interface SemanticDriftDTO {
  observations: SemanticDriftObservation[];
  dropped: number;
  contradiction: boolean;
}

/** Issue #1324: the active write-ahead publication intent of a run. No URL, path or
 *  credential. `original_head` and `candidate` are shortened object ids; `candidate` is
 *  null until a candidate commit exists and `mr_iid` until the merge request exists. */
export interface PublicationIntent {
  branch: string;
  mr_iid: number | null;
  original_head: string;
  candidate: string | null;
  state: string;
  enrollment_seq: number;
}

/** PRD #3244: one recorded lead-config row. Model strings are untrusted worker-attested text. */
export interface LeadPhaseConfig {
  phase: "plan" | "implement";
  phase_entry: number;
  seq: number;
  harness: "claude" | "codex";
  requested_model: string | null;
  requested_model_source: LeadModelSource;
  requested_model_fixed_at: "create" | "claim";
  requested_effort: string | null;
  requested_effort_mode: "explicit" | "runtime_default";
  requested_effort_source: LeadEffortSource;
  requested_effort_fixed_at: "create" | "claim";
  /** Issue #5115: true only when the provider model's entry sets effort off, so no effort is sent;
   *  omitted otherwise. Configured fact, never observed evidence. */
  provider_effort_off?: boolean;
  observed_model: string | null;
  observed_model_evidence: "claude_init" | "codex_thread_response" | "unknown" | null;
  observed_effort: string | null;
  observed_effort_evidence:
    | "claude_init"
    | "claude_get_settings"
    | "codex_sent"
    | "codex_runtime_default"
    | "unknown"
    | null;
  truncated: boolean;
  reported_at: string;
}

export type LeadModelSource =
  | "run_override"
  | "schedule_pin"
  | "user_planning_default"
  | "user_default"
  | "template"
  | "builtin";

export type LeadEffortSource =
  | "run_override"
  | "user_planning_default"
  | "user_default"
  | "template"
  | "builtin";

/** PRD #3244: Run.lead_config. phases holds the highest-seq row per phase of the highest claim
 *  generation that has rows, plan first; claim_generation is 0 when none. */
export interface RunLeadConfig {
  applicable: boolean;
  claim_generation: number;
  current: boolean;
  phases: LeadPhaseConfig[];
}

/** Stored creation-time evidence; null on legacy or redacted run responses. */
export interface HarnessDecision {
  preferred: string;
  chosen: string;
  reason: string;
  preferred_score: number | null;
  other_score: number | null;
  preferred_measured: number | null;
  other_measured: number | null;
  preferred_held: boolean;
  other_held: boolean;
  /** Weekly reset of the preferred (auto_*: Claude) / other (auto_*: Codex) account; null when unknown or pre-change rows. */
  preferred_weekly_reset_at: string | null;
  other_weekly_reset_at: string | null;
}

/** PRD #4416 M2: one variable delivered to a run's current claim; never a value. */
export interface RunInjectedEnvVar {
  name: string;
  scope: string;
  secret: boolean;
}

/** PRD #4123: one allowlisted action in a weekly-limit block (Go WeeklyLimitFixDTO). `command`
 *  is rendered once by the server, the same string on every surface; it is absent with
 *  command_unavailable "label" when the target label is not command-safe, and absent for a
 *  Settings-only fix (edit_reserve). target_label is OWNER text: render as plain text. */
export interface WeeklyLimitFix {
  kind: "set_token" | "auto_select" | "pool_on" | "resume_reserve" | "edit_reserve";
  target_id?: string;
  target_label?: string;
  command?: string;
  command_unavailable?: "label";
}

/** PRD #4123: the owner-only weekly-limit block on run detail (Go WeeklyLimitDTO), computed
 *  on read by the server; the web renders it and derives nothing. Labels are owner text. */
export interface WeeklyLimit {
  credential_label: string;
  /** Owner-scoped grouping identity ("anthropic:<secret id>" / "codex:<account id>"), never shown. */
  credential_key: string;
  harness: string;
  /** Weekly utilisation in percent; null when no fresh reading exists. */
  pct: number | null;
  /** The reserve when set, else 100. */
  effective_limit: number;
  resets_at: string | null;
  /** warning when the run itself has a fix, else notice. */
  tier: "warning" | "notice";
  /** A workersvc NextClaimReason: pinned | not_auto | can_switch | selection_unchanged |
   *  headroom_outside_pool | pool_exhausted | no_alternative | account_bound | switch_pending |
   *  unknown. Typed as string so a future value degrades to the unknown wording. */
  reason: string;
  alternative_label?: string;
  /** Advice for runs created afterwards. */
  future_runs: WeeklyLimitFix[];
  /** Advice for this run. */
  fix: WeeklyLimitFix[];
  wait: "waits" | "fails" | "reserve_pause" | "unknown";
}

/** PRD #4123: the compact projection on a run summary row (Go WeeklyLimitSummaryDTO). */
export interface WeeklyLimitSummary {
  tier: "warning" | "notice";
  credential_key: string;
  credential_label: string;
}

/** Issue #4918: the closed set of adoption-refusal evidence reasons. */
export type RecoveryWaitReason =
  | "finding_on_source"
  | "restricted_root_reachable"
  | "restricted_root_on_related_tip"
  | "proof_unavailable";

/** Issue #4918: the one redacted finding record of an adoption-refusal park (Go RecoveryWaitFindingDTO). */
export interface RecoveryWaitFinding {
  commit: string;
  detector?: "gitleaks_rule" | "exact_value";
  rule_id?: string;
  attribution?: "commit_hit" | "object_history" | "scanned_tip" | "path_change" | "detector_commit";
  variable?: string;
  more?: number;
}

export interface Run {
  /** PRD #4416 M2: the variables the current claim delivered (names only, owner-only). */
  injected_env?: RunInjectedEnvVar[];
  /** PRD #4123: owner-only weekly-limit block; absent unless the run's credential is parked on its weekly
   *  limit (and, from M2, near it). */
  weekly_limit?: WeeklyLimit;
  policy_hold?: {
    preserve_required: boolean;
    pending_fresh: boolean;
    outcome_id: string;
    continuation_mode: "same_conversation" | "fresh_from_saved_work";
    resolved_at: string | null;
    applying_worker_id: string | null;
    applying_generation: number;
    source_generation: number;
    refusal_count: number;
    policy_tag: "cyberPolicy" | "misalignmentPolicyViolation" | null;
    phase: "planning" | "implementation" | null;
    correlation_id: string | null;
    published: boolean | null;
    captured_head?: string | null;
    /** Issue #3607: why the latest episode was held. A closed server enum (see
     * policyHoldWording's causes), typed as string so an unknown future cause degrades to
     * the unknown_cause wording; null for an episode recorded before the field, absent
     * from older APIs. */
    hold_cause?: string | null;
    /** Owner resume modes this exact episode accepts right now; [] (never null) unless the
     * run is paused on an unresolved codex_policy_hold. Absent from older APIs. */
    resume_modes?: string[];
    /** A required recovery head is recorded for the run. */
    recovery_required?: boolean;
    /** The worker holding the current claim generation verified the required recovery head. */
    recovery_verified_this_claim?: boolean;
  };
  forge_origin_cooldown?: ForgeOriginCooldown;
  capability_provenance?: {
    hints_known: boolean;
    inference_known: boolean;
    capabilities: {
      capability: string;
      sources: string[];
      required: boolean;
      inference_ignored: boolean;
      triggers: { path: string; reason: string }[];
      truncated: boolean;
    }[];
  };
  /** PRD #4320: the custom model provider this run was bound to; null for a vendor (Anthropic)
   *  run. Owner-scoped DTOs only; optional so a build talking to an older server reads absent as null. */
  provider_id?: string | null;
  /** The provider's name for display. null for a vendor run OR when the provider has since been
   *  deleted (provider_id is then still set). UNTRUSTED user text: render as escaped plain text. */
  provider_name?: string | null;
  /** Explicit provider or vendor-only choice. Omitted for inherited selection. */
  provider_choice?: "named" | "none";
  /** Repo display path on detail reads; absent on older servers, empty when unavailable. */
  repo_path?: string;
  /** Frozen repo inference policy; explicit requirements take precedence. */
  ignored_inferred_capabilities?: string[];
  completion_pending?: CompletionPendingDTO;
  semantic_gate?: import("./semanticGate").SemanticGateDTO;
  semantic_drift?: SemanticDriftDTO;
  id: string;
  /** Nullable since PRD #39: a chat run has no repo (issue/ci_fix runs always do). */
  repo_id: string | null;
  /** The run's forge ("gitlab"|"forgejo"|"github"), for the per-run MR/PR noun + reference
   *  sigil (PRD #65 D2). "" on worker/create DTO paths (no browser MR affordance);
   *  set on the list/detail reads. The web defaults an empty/unknown value to
   *  GitLab's vocabulary. */
  forge_type: string;
  /** Run kind (PRD #6): one of the RunKind union in lib/runKind.ts, pinned to
   *  fixtures/run-kinds/registry.json. */
  kind: RunKind;
  /** The worked issue for an issue run; null for a ci_fix or chat run (no issue). */
  issue_iid: number | null;
  /** The issue tracker key ("ABC-12") of issue_iid on a repo linked to an issue tracker
   *  (PRD #4173 M6); absent on an unlinked repo and for a run with no issue. Optional for
   *  older API responses. */
  issue_key?: string;
  /** Optional for older API responses; task continuation metadata, separate from issue_iid. */
  continued_issue_iid?: number | null;
  issue_title: string;
  issue_description: string;
  /** The run's ACTUAL execution harness (PRD #1429 M1 / D2), the stored runs.harness.
   *  Always present (NOT NULL DEFAULT 'claude' server-side, so every current run reads
   *  "claude"). The web marks every run with its provider chip (HarnessBadge, PRD #1653
   *  D-W5), and keys the model/effort vocabulary on it (M4). */
  harness: Harness;
  harness_decision: HarnessDecision | null;
  /** Chat conversation title (PRD #39), first-message derived; null for other kinds
   *  and until derived. resume_of_run_id points a continued chat at the ended one. */
  title: string | null;
  resume_of_run_id: string | null;
  status: RunStatus;
  /** Current episode allowance plus historic exhaustion evidence; no current availability promise. */
  worker_recovery?: {
    episode: number;
    automatic_requeue_limit: number;
    episode_used: number;
    episode_remaining: number;
    evidence: {
      checkpoint_tip: string | null;
      available_capture: boolean;
      publication_uncertain: boolean;
      capture_uncertain: boolean;
      custody_uncertain: boolean;
      unknown: boolean;
      recorded_at: string;
    } | null;
  };
  /** Persisted memory intervention allowance for an owner-only memory hold; distinct from requeues. */
  memory_hold?: {
    episode: number;
    used: number;
    max: number | null;
    remaining: number | null;
  };
  requeue_count: number;
  iteration_count: number;
  /** issue #321: server-computed planning-phase display flag — true only while a run is
   *  in its pre-approval PLANNING turn (running, iteration 0, no persisted plan yet;
   *  chat/judge excluded). Derived, not a real runs.status value. OPTIONAL for the SAME
   *  api/web rollout skew as plan_source: a mid-deploy api pod that predates the field
   *  omits the key, and an absent value reads as not-planning (isPlanningRun requires
   *  `=== true`). RunListItem extends Run, so list rows inherit it. */
  is_planning?: boolean;
  /** issue #750/#2760: server-computed plan-revise display flag — true while the run's
   *  latest {plan, plan_revising} message is a plan_revising (a "revise" replan in
   *  flight). Meaningful only with status awaiting_approval: isRevisingRun combines the
   *  two. OPTIONAL for the SAME rollout skew as is_planning: a pre-feature api pod omits
   *  the key, and an absent value reads as not-revising. */
  is_revising?: boolean;
  /** PRD #2602: server-derived progress estimate; null for a terminal run. OPTIONAL for the
   *  same api/web rollout skew as is_planning: a pre-feature api omits the key, and absent
   *  renders no progress. */
  progress?: RunProgress | null;
  /** PRD #19: an autopilot run (poller-started, plan auto-approved). Drives the
   *  "autopilot" badge; a manually-started run is false. */
  auto_approve: boolean;
  /** Stored creation history, independent of current status or approval controls.
   *  A current API sends [] / null; older payloads may omit these fields. */
  auto_approve_blocked_reasons?: string[];
  issue_input_reason?: string | null;
  /** The run's snapshot of the owner's plan cross-check setting. */
  plan_cross_check_required: boolean;
  /** Independent creation-time code-check consent snapshot. */
  code_cross_check_required?: boolean;
  /** PRD #3708: "checked before your review" snapshot. The server omits it when false,
   *  and older servers never send it. */
  plan_cross_check_gated?: boolean;
  /** Persisted forced-gate reason; optional for older server and mock responses. */
  plan_cross_check_gate_reason?: string | null;
  /** Live plan/code cross-check presence, shared by the run list and single-run detail.
   *  Older APIs omit it; null or absent means no visible live check. */
  cross_check_active?: "plan" | "code" | null;
  /** Planning-diff refusal sub-code; set only while the gate reason is planning_diff_refused. */
  plan_cross_check_diff_refusal?: string | null;
  /** Owner detail only. Historical findings describe an earlier plan. */
  plan_cross_check_summary?: PlanCrossCheckSummary;
  /** Owner-only persisted code evidence, independent of plan approval. */
  code_cross_check_summary?: CodeCrossCheckSummary;
  /** issue #857: what/how/who started the run (manual, autopilot, schedule,
   *  self_improve, ci_fix, mr_rework, chat, task, task_review, then_fix, judge,
   *  judge_rerun, resume, cross_check). A NOT NULL server column (DEFAULT 'manual'), so it is
   *  always present on a live read; OPTIONAL here only to avoid forcing mock-object
   *  updates. RunListItem extends Run, so list rows inherit it. */
  trigger_source?: RunTriggerSource;
  worker_id: string | null;
  branch: string | null;
  /** The model frozen onto this run at create time: chosen when the run was started
   *  (model_source run_override, PRD #3250) or pinned by the schedule that created it
   *  (schedule_pin, PRD #300); null = the run inherits the owner's worker model at claim. */
  model: string | null;
  /** PRD #3250: the reasoning effort chosen when the run was started, frozen at create;
   *  null = the claim-time setting applies. OPTIONAL here only to avoid forcing mock-object
   *  updates (like trigger_source); the server always sends it. */
  effort?: string | null;
  /** Writer of `model`: run_override or schedule_pin; null for no model and for a legacy
   *  row (display reads a model with no source as schedule_pin). */
  model_source?: "run_override" | "schedule_pin" | null;
  /** Writer of `effort`: run_override; null when there is no effort. */
  effort_source?: "run_override" | null;
  /** PRD #305: the frozen "apply model also to agents" flag; true means this run's
   *  model was applied to every subagent (overriding pins), false is the default. */
  override_subagent_model: boolean;
  mr_iid: number | null;
  /** Forge-supplied MR/PR web URL persisted by the worker at creation (PRD #65 D8),
   *  null on runs created before it landed. Rendered directly through isHttpsUrl; a
   *  null falls back to a forge-aware reconstruction (forgeUrls.ts) that picks the
   *  path segment per forge_type. */
  mr_web_url: string | null;
  /** Forge-supplied issue web URL (PRD #411), null for issue-less runs or when the
   *  issue is no longer cached. Rendered through isHttpsUrl into the #<iid> link. */
  issue_web_url: string | null;
  /** Confirmed issues created by a scheduled prompt; detail read only. */
  created_issues?: { iid: number; issue_key?: string; title: string; web_url: string }[];
  /** PRD #764 M2: whether the run's issue links a `prds/*.md` file, so the run view can
   *  show a neutral "PRD" presence badge. OPTIONAL for api/web rollout skew: a pre-#764
   *  api pod omits the key, and an absent value reads as no PRD (the badge stays hidden). */
  has_prd_link?: boolean;
  /** Last MR state the PRD #24 watcher observed for mr_iid
   *  (opened|closed|merged|locked), null when never observed. Display-only hint
   *  (PRD #33); frozen per run, so a superseded run's value can be stale. */
  mr_state: string | null;
  /** PRD #841: this run's per-run MR-review-rework override, tri-state and nullable.
   *  `undefined`/absent (older api pod) and `null` both mean "inherit" — the watcher
   *  resolves the effective value live as `run.mr_rework_enabled ?? owner default`, so
   *  a null here follows the user's own Settings default. An explicit true/false is a
   *  per-run override. Kept `boolean | null` (never `any`) to preserve the
   *  omitted-vs-null-vs-value distinction, exactly like mr_state's nullability. */
  mr_rework_enabled?: boolean | null;
  /** Issue #4617: this run's per-run CI-autofix override. null/absent = inherit the owner's
   *  Settings default; an explicit true/false overrides it for this run's branch. */
  ci_autofix_enabled?: boolean | null;
  /** PRD #1202 D11: the OWNER-ONLY view of the automatic rework loop guard, so the owner
   *  can see why the watcher stopped. `mr_rework_auto_cycles` is the automatic cycles spent
   *  (0 when none), `mr_rework_auto_cap` the live admin cap. Both are populated only on the
   *  run-detail read, for the run's owner, on a completed issue/prompt/self_improve run with
   *  an open MR; `null` (or absent on an older api pod) everywhere else. */
  mr_rework_auto_cycles?: number | null;
  mr_rework_auto_cap?: number | null;
  failure_reason: string | null;
  /** Server-stamped stop or scope disposition (see StopKind). isStoppedRun reads
   *  status and this enum, not failure_reason: cancelled runs, including branch_moved,
   *  render calmly; on failed runs only the human stop kinds do. */
  stop_kind: StopKind | null;
  /** Optional operator cancel reason or server-composed stop diagnostics, stamped beside
   *  stop_kind. This DTO is owner/admin-scoped, so it rides
   *  unconditionally (like failure_reason). Untrusted free text — via stripUnsafeChars. */
  stop_reason: string | null;
  /** Run-health flag (PRD #47). This owner-scoped DTO carries health_reason
   *  unconditionally (the run view is owner/admin only); health_since drives the
   *  header's "stuck for Xm". */
  health: RunHealth;
  health_reason: string | null;
  health_since: string | null;
  // deadline_at (PRD #1170): the server-computed wall-clock deadline for a RUNNING run,
  // null for a non-running/chat/judge/interactive run. Optional for the same api/web
  // rollout skew as is_planning: a pre-feature api pod omits the key.
  deadline_at?: string | null;
  /** Read-time queue hold (see LatestRun.queue_reason). Optional for rollout skew. */
  queue_reason?: QueueReason | null;
  /** PRD #3522: why the weekly usage reserve holds this queued run (e.g. "weekly usage reserve:
   *  72% >= 70%"); absent when not held or not queued. */
  reserve_hold_reason?: string | null;
  /** PRD #3522: RFC3339 end of the owner's manual-resume override of the weekly usage reserve
   *  (the next weekly reset); absent/null when no override is active. */
  reserve_exempt_until?: string | null;
  // Read-time owner projection; foreign/admin shared reads redact account details.
  // Eligibility includes the per-run spread and is not a promised start time.
  codex_admission_class?: CodexAdmissionClass | null;
  codex_admission_eligible_at?: string | null;
  /** Owner-only active account cooldown; eligibility includes server spread, not dispatch time. */
  account_cooldown_class?: CodexAdmissionClass | null;
  account_cooldown_eligible_at?: string | null;
  /** PRD #320 D8: the run's queue-priority CLASS, computed server-side (see RunPriority).
   *  Only a QUEUED run is ever non-"normal"; a running/terminal run renders no pill. It
   *  rides the shared run embed (RunListItemDTO embeds RunDTO), so it is present on BOTH
   *  the list and detail reads, like fix_verdict/report_only. OPTIONAL only for the SAME
   *  api/web rollout skew as report_only/plan_source/prd_done_path — a pre-#320 api pod
   *  omits the key, and an ABSENT value MUST be treated as "normal" (priorityBadge maps
   *  both to null, so a normal row stays quiet). */
  priority?: RunPriority;
  /** ci_fix (PRD #6): the failing ref, the failing pipeline's web URL (from the
   *  snapshot), and the fix verdict. All null on an issue run. */
  pipeline_ref: string | null;
  pipeline_web_url: string | null;
  fix_verdict: FixVerdict | null;
  /** issue #279: true when this completed run is a report-only / evidence run that
   *  intentionally opened no merge request; its deliverable is report_md + the transcript.
   *  Rides the shared run embed (RunListItemDTO embeds RunDTO), so it is present on BOTH the
   *  detail and list reads, like fix_verdict/plan_md. OPTIONAL only for rollout-skew — a
   *  pre-#279 api omits it, and a truthy guard treats absent as false. */
  report_only?: boolean;
  /** issue #279: the run's persisted findings summary, server-scrubbed. Non-null only on a
   *  report_only completion; rides the same embed (rendered only on the detail run view).
   *  UNTRUSTED — render as escaped plain text, never <Markdown>. */
  report_md?: string | null;
  /** PRD #377: the worker-preserved branch diff on a workflow-scope failure — a GitHub run
   *  whose branch touched `.github/workflows/**` cannot be pushed by the bot's `repo`-only PAT,
   *  so the run ends `failed` and the agent's (scrubbed, size-capped) unified diff is preserved
   *  here for a human to land as a PR. Non-null only on such a failed run; rides the same embed.
   *  UNTRUSTED worker-authored text — render as escaped plain text through stripUnsafeChars,
   *  never <Markdown>, exactly like report_md/failure_reason. */
  preserved_patch?: string | null;
  /** issue #974: the run's typed `fail_origin` (already coerced/allowlisted server-side at
   *  write time), surfaced read-only so a diagnosis can key on a stable typed field instead
   *  of matching a forge's free-text rejection message. Null when the run never set one. */
  fail_origin?: string | null;
  /** issue #1418: server-derived, read-only landing bucket for a failed run whose committed
   *  work is human-landable — "needs_landing" (an available recovery capture or a preserved
   *  patch exists), "unrecoverable" (neither), or "none" (default). Typed string, not a union,
   *  to match the recorded contract fixtures' ""/"x" values. */
  landing_state?: string;
  /** PRD #1867: the failed-run checkpoint salvage fields, the bounded archive copy of the
   *  run's last published checkpoint at `refs/uzi-salvage/<run-id>`. All null when the run
   *  has no salvage row; populated only on the single-run detail read of a failed run (list
   *  reads leave them null). OPTIONAL for api/web rollout skew. `salvage_state` is pending,
   *  promoted, unavailable, refused, failed, skipped_secret, expired or disabled (typed string
   *  to match the recorded fixtures). `salvage_ref` is set only while promoted (the copy exists
   *  and has not expired). The copy is the last PUBLISHED checkpoint and may be behind the
   *  run's final local work: say "checkpointed commits saved", never "recovered".
   *  `salvage_last_error` is a bounded, server-scrubbed forge error: render as escaped plain
   *  text through stripUnsafeChars, never <Markdown>. */
  salvage_state?: string | null;
  salvage_ref?: string | null;
  salvage_tip?: string | null;
  salvage_expires_at?: string | null;
  salvage_last_error?: string | null;
  /** issue #150: the repo-relative path the run declared it moved a completed PRD to
   *  (e.g. `prds/done/72-x.md`), and the RFC3339 instant its PRD-completion patch settled.
   *  Both null on a run that moved no PRD. OPTIONAL for the SAME api/web rollout skew as
   *  plan_source/milestones — a mid-deploy api pod that predates these fields omits the keys.
   *  `prd_done_path` is WORKER-DECLARED untrusted text: render as escaped plain text through
   *  stripUnsafeChars, never <Markdown> or into a URL sink. `prd_patch_settled_at` is
   *  API/CLI audit metadata and is not rendered in the web UI. */
  prd_done_path?: string | null;
  prd_patch_settled_at?: string | null;
  plan_md: string | null;
  /** PRD #209: where plan_md came from — `"agent"` for a normal run whose worker wrote
   *  the plan at the gate, `"seeded"` for a run created WITH a user-authored plan that
   *  skips planning + the approval gate. The run view reads it to surface a seeded run's
   *  plan (SeededPlanPanel) and to show the roster-pending state, both otherwise
   *  unreachable because the approval UI never renders for a seeded run. Server-side the
   *  column is `NOT NULL DEFAULT 'agent'` so the current api always sends it; OPTIONAL
   *  here for the SAME api/web rollout skew that makes pending_judge optional — a mid-deploy
   *  api pod that predates this field omits the key. It is only ever compared with `===`,
   *  never dereferenced, so an absent value reads as not-seeded and the seeded surfaces
   *  simply do not render (no `?? null` normalization needed, unlike pending_judge). */
  plan_source?: PlanSource;
  /** PRD #1795: the run's current plan-gate revision, allocated by the server when it
   *  published the gate whose plan_md this run carries. A client that shows the plan sends
   *  it back as expected_gate_revision. The api omits it (Go omitempty) while it is 0, i.e.
   *  for a run with no gate published under a revision-allocating api. */
  gate_revision?: number;
  /** Owner-only consent binding for an explicit milestone reset. */
  reset_state_digest?: string;
  /** Bounded owner-only reconciliation history; stored records retain full detail. */
  milestone_reconciliations?: Record<string, unknown>[];
  /** Fetch older history using reconciliation_before_gate_revision. */
  milestone_reconciliations_next_before_gate_revision?: number;
  /** PRD #212: the git-status porcelain lines the plan turn wrote to the worktree,
   *  surfaced at the approval gate. `[]`/absent renders nothing. UNTRUSTED
   *  repo-controlled paths — render as escaped plain text through stripUnsafeChars,
   *  never <Markdown> or into a URL sink. Optional `?` for api/web rollout skew
   *  (a mid-deploy api pod predating the field omits the key), same as plan_source. */
  plan_changed_files?: string[];
  /** PRD #362: plain-English run summaries. `summary_intent` ("what this run will
   *  implement") lands early in `running`; `summary_plan` ("what the proposed plan will
   *  do") and `summary_deltas` (how the plan diverged from the ask) land at the plan gate.
   *  All null until the worker generates and posts them, and null forever on any
   *  generation failure — summaries are advisory and the UI falls back to the issue title.
   *  UNTRUSTED, model-authored text: render as escaped plain text, never <Markdown>. A
   *  malformed `summary_deltas` is tolerated server-side and arrives as null ("no
   *  deltas"). OPTIONAL for the SAME api/web rollout skew as plan_source — a mid-deploy api
   *  pod that predates these fields omits the keys. */
  summary_intent?: string | null;
  summary_plan?: string | null;
  summary_deltas?: { kind: string; text: string }[] | null;
  /** PRD #1798: the PUBLISHED plain-English description of the run's PR (the version whose
   *  region is on the forge) and the PR's last description-write outcome
   *  (published|skipped_human_edit|skipped_no_region|skipped_malformed|
   *  skipped_snapshot_moved|write_failed). Set only by the run-detail read, best-effort;
   *  null for a run with no PR record. The fields are api-sanitized but still UNTRUSTED:
   *  render as escaped plain text, never <Markdown>. Optional for api/web rollout skew. */
  pr_description?: RunPrDescription | null;
  pr_description_outcome?: string | null;
  /** PRD #37: the roster the worker detected in the clone's `.claude/agents/`
   *  or `.codex/agents/` (each element's optional `folder` says which).
   *  null = no worker reported (a pre-feature run); `[]` = detection ran and found
   *  none (the plan gate's repo card is inert, NOT the same as null). Names +
   *  descriptions only — REPO-SUPPLIED, untrusted text; render as plain JSX. */
  repo_agents: RepoAgent[] | null;
  repo_agent_source_commit?: string | null;
  /** PRD #37: which roster the run's subagents came from, once a selection is made
   *  (at the gate, or an autopilot run's resolved default). null before then. */
  agent_source: AgentSource | null;
  /** PRD #37: the names excluded from the chosen source. null before a selection. */
  agent_exclusions: string[] | null;
  agent_source_requested?: AgentSource | null;
  agent_source_requested_basis?: AgentSourceRequestedBasis | null;
  plan_agent_source?: AgentSource | null;
  /** PRD #37 M4-fix: the owner's OWN-source subagent roster (name + description) —
   *  exactly the allocation-resolved templates the worker runs for source="own",
   *  lead already stripped. The plan gate's "My agent templates" card is built from
   *  this, so an excludable chip always matches what approve accepts and the count is
   *  exact. Populated only on the run-detail read (getRun); null on list rows. */
  own_agents: RepoAgent[] | null;
  /** PRD #122: milestone-structured run fields. All six land together across an
   *  api/web deploy boundary — the Go read DTO adds them in parallel — so they are
   *  OPTIONAL here for the SAME rollout-skew reason plan_source is: a mid-deploy api
   *  pod that predates the feature omits the keys. A run that was never milestone-
   *  planned sends them all null. Either way every milestone surface hides and the UI
   *  falls back to the `iteration N` badge, so a null-milestone run renders EXACTLY as
   *  it did before this feature.
   *
   *  `milestones` is the FROZEN approved list — the denominator N. `milestones_completed`
   *  is the monotone union of ids reported complete (it can name an id no longer in the
   *  frozen set, so a badge counts only members — see milestoneBadge). `milestones_in_progress`
   *  is a snapshot of the ids currently in progress. `milestones_candidate` is the
   *  PRE-APPROVAL candidate list, shown ONLY at the plan gate.
   *
   *  Both milestone lists carry human titles that are REPO/agent-authored UNTRUSTED text:
   *  render as PLAIN JSX, never <Markdown> (same rule as repo_agents), so an
   *  attacker-authored title cannot become a link in an approval dialog. */
  milestones?: Milestone[] | null;
  milestones_completed?: string[] | null;
  milestones_in_progress?: string[] | null;
  /** PRD #1224: the validated per-in-progress-milestone agent attribution — the subset of the
   *  lead's declaration whose ids survived membership + in-progress validation. Optional and
   *  nullable for the same rollout-skew reason as the other milestone fields; null ⇒ no
   *  effective attribution ⇒ render exactly as today. Each `agent_label` is UNTRUSTED display
   *  text a consumer sanitizes. */
  milestones_agents?: MilestoneAgent[] | null;
  /** PRD #1353: the server-derived per-in-progress-milestone LIVE LANES — the subagents
   *  working each milestone right now. Server-authoritative and web-consumed, NEVER
   *  client-re-derived; populated ONLY on the run-detail read for a non-terminal run (null on
   *  list/board and terminal runs). Optional and nullable for the same rollout-skew reason as
   *  the other milestone fields; null ⇒ render exactly as today. Additive to
   *  `milestones_agents`. Each lane's `agent_label`/`detail` is UNTRUSTED display text. */
  milestones_live?: MilestoneLive[] | null;
  milestones_candidate?: Milestone[] | null;
  budget_max_iterations?: number | null;
  budget_wall_seconds?: number | null;
  /** PRD #1189: the run's wall-clock EXTENSION contract, all four OPTIONAL for api/web
   *  rollout skew (an older api pod omits them) — and that fallback is load-bearing, not
   *  cosmetic: an absent `budget_extension_cap_seconds` reads as "unknown", so the header
   *  falls back to plain elapsed and the Extend button does NOT render, whereas a real `0`
   *  means extending is turned off. Never conflate the two.
   *
   *  `budget_extension_seconds` is the owner-granted extension added ON TOP of the frozen
   *  budget (0 when never extended). `budget_extension_cap_seconds` is the effective admin
   *  PER-REQUEST maximum (run_extension_cap_seconds; each Extend must be <= it; 0 = disabled), served here so the Extend chooser needs
   *  no separate admin-settings read.
   *
   *  `budget_total_seconds` is COALESCE(budget_wall_seconds, RUN_TIMEOUT) + extension, so a
   *  client never has to know RUN_TIMEOUT; null for a kind/state with no wall deadline (not
   *  running, chat/judge, interactive, or no started_at) — the SAME predicate deadline_at
   *  uses, so the total and the deadline can never disagree. `budget_used_seconds` is the
   *  ACTIVE time so far (now − started_at − paused, clamped ≥0), the paused-aware "used" the
   *  header measures against the budget — NOT raw wall elapsed; null when the run never
   *  started. Age it client-side for a RUNNING run against deadline_at (used = total − time
   *  left) so it agrees with the same-header deadline. */
  budget_extension_seconds?: number;
  budget_extension_cap_seconds?: number;
  /** PRD #1497 M1: the one-time finalize allowance the Stop action grants a wall-parked milestone
   *  issue run (0, or 1800 once granted). It lives OUTSIDE budget_extension_seconds (the owner
   *  extension never includes it) and is the THIRD term of budget_total_seconds. Optional for
   *  rollout skew: a pre-feature api pod omits the key. */
  budget_finalize_seconds?: number;
  budget_total_seconds?: number | null;
  budget_used_seconds?: number | null;
  claimed_at: string | null;
  started_at: string | null;
  /** Issue #2004: when the run FIRST started; never reset. started_at is the timeout/budget
   *  anchor and is cleared on limit/recovery/pool resumes, so it covers only the last leg.
   *  Whole-run duration displays read this, falling back to started_at. Optional for rollout
   *  skew: an older api omits the key; null before the run first starts. */
  first_started_at?: string | null;
  /** PRD #3166: the claim generation of the run's CURRENT attempt (runs.claim_generation); the server
   *  sends 0 before the first claim. Cross-check activity markers and summaries carry the generation that produced
   *  them, so this is what separates the current attempt's capture from an earlier one's. Optional
   *  for rollout skew: null/absent only means an older api. */
  claim_generation?: number | null;
  finished_at: string | null;
  created_at: string;
  updated_at: string;
  /** Issue #1727: when the run entered its CURRENT status (runs.status_since). The column
   *  is backfilled and NOT NULL, so a current server always sends it; null only
   *  defensively, and an older server omits the key. Read it through a fallback to
   *  `updated_at`, which moves on unrelated writes (an extend, for example). */
  status_since?: string | null;
  /** PRD #111 M1: which Anthropic credential this run's claim actually spent —
   *  what run_usage alone could never say. Both null for a run claimed before the
   *  feature landed, and for a run not yet claimed.
   *
   *  They go null INDEPENDENTLY and that is the design, not a bug to defend
   *  against: the label is a snapshot taken at claim time and survives the token
   *  being renamed or deleted, while the id goes null when the token is deleted
   *  (ON DELETE SET NULL). So `anthropic_secret_id === null` with a non-null label
   *  is the normal shape of a historical run — render the label, and treat the id
   *  as a link target only when it is there.
   *
   *  The label is USER-AUTHORED text. It is safe as JSX (React escapes it) but must
   *  never be interpolated into HTML or a URL unescaped. */
  anthropic_secret_id: string | null;
  anthropic_secret_label: string | null;
  /** PRD #111 M5: the MODE that named that credential, and the measured headroom of
   *  an auto pick (D20). The label alone could never answer the user's question,
   *  because an auto pick and a default fallback can name the SAME token — and PRD
   *  #104's compatibility path creates a row labelled literally `default`, so the
   *  label is not even a reliable hint at the mode.
   *
   *  Three INDEPENDENT nullabilities across the four fields, so branch per field and
   *  never on the group: the label outlives the id, the reason is present on every
   *  run claimed since M1, and the headroom only on an auto pick (and not on D14's
   *  retry, where the reading described the credential that would not open).
   *
   *  🔴 RENDER THE REASON; NEVER RE-DERIVE IT. Same rule as AutoStatus and for the
   *  same reason: it is the server's own record of what its selector did, and a UI
   *  that reconstructed it from the other fields would eventually disagree with the
   *  thing that actually spent the money. */
  anthropic_select_reason: SelectReason | string | null;
  anthropic_headroom_pct: number | null;
  /** PRD #40: the run's rolled-up token/cost totals (greatest-wins per model,
   *  summed across models — the server's run_usage_totals view). Present only when
   *  the run has usage rows; absent/null for a pre-feature run, so the UI shows
   *  nothing rather than a fabricated 0. On both the list rows and the detail read.
   *  Since PRD #111 M1 it can be read together with the credential above: what the
   *  run cost, and which account it cost it against. */
  usage?: RunUsage | null;
  /** Issue #2014 (ADR-2014): the ESTIMATED usage of model calls no SDK result frame covered
   *  (the tail of an interrupted Claude session). Omitted when the run has none. Always shown
   *  APART from `usage` and never added to it. */
  usage_estimated_tail?: UsageTail | null;
  /** PRD #35: this run's usage-limit opt-in — on a sustained usage limit
   *  the run parks at status "limit_wait" and resumes when the window reopens,
   *  instead of failing. Present on every run from creation, so it is what a "will
   *  retry on limit" affordance renders BEFORE any park has happened. */
  wait_on_limit: boolean;
  /** PRD #35: when the exhausted window reopens, as REPORTED by the worker off the
   *  SDK frame, and when the server will actually promote the run back to queued.
   *
   *  🔴 THESE ARE NOT THE SAME INSTANT AND THE COUNTDOWN READS `retry_not_before`.
   *  That is when work resumes. It carries jitter, is clamped to RUN_LIMIT_MAX_PARK,
   *  is cross-checked against the owner's own rate-limit gauge, and is POOL-AWARE —
   *  a user whose second credential still has headroom is promoted early, so
   *  retry_not_before is routinely EARLIER than limit_resets_at, not merely offset
   *  from it. Render limit_resets_at as context ("the five-hour window reopens at
   *  …") and never compute the countdown from it.
   *
   *  Both null for a run that has never parked. ISO-8601 strings, like every other
   *  timestamp on this type. */
  limit_resets_at: string | null;
  retry_not_before: string | null;
  /** PRD #35: how many times this run has parked (0 if never), capped server-side
   *  by RUN_LIMIT_MAX_WAITS. The CAP is deliberately not on this type — it is one
   *  server constant and does not belong on every row of a list response — so render
   *  "attempt N", not "attempt N/M", unless the denominator is fetched from /api/me. */
  limit_wait_count: number;
  /** PRD #35: which window rejected the run ("five_hour", "seven_day", …). Already
   *  allowlisted against the SDK union server-side, with anything unrecognised
   *  coerced to "unknown", so it is a safe enum here and never worker free text —
   *  but render an unrecognised value honestly rather than dropping it, since the
   *  vocabulary is the SDK's and a newer server can ship a member this build has not
   *  heard of. Null for a run that has never parked. */
  rate_limit_type: string | null;
  /** PRD #1392 M1: the TYPED cause of a `recovery_wait` park. Null is the LEGACY/untyped
   *  park — the empty-turn park (#1197) writes null, so render null as the generic
   *  "waiting to recover" wording, NOT as any particular cause. Known non-null values:
   *  "forge_unreachable" (the forge could not be reached: at clone or fetch, during publication, or, for a started run, by the api's guardrail read at claim, issue #4689), "codex_account_unavailable"
   *  (PRD #1590: held on its Codex account) and "vault_locked" (issue #1766: a Codex
   *  credential refresh or release found the run owner's vault locked; the run resumes at its
   *  next retry, `recovery_retry_not_before`, once the vault is unlocked, and waits `queued`
   *  while it stays locked), and "data_volume_full" (PRD #1809 M5: the worker's data volume
   *  was full or about to fill; explicit null retry timing holds for the owner,
   *  a finite timestamp schedules a retry, see disk_park_count);
   *  "provider_outage" is a counted provider interruption with a scheduled retry;
   *  "retained_recovery_exhausted" can be timed or owner-held (see recovery_retry_not_before);
   *  "retained_recovery_adoption_failed" is an integrity hold: retained adoption or a predecessor
   *  remediation record refused source use, or independent restore refused an unsupported
   *  predecessor before source effects (canonical, hosted or no boundary record, when earlier
   *  checks pass). The agent did not start; always owner-held with local work and custody
   *  preserved, no automatic retry. An unsupported predecessor proves no adoption or quiescence.
   *  Only the owner can Resume or Cancel, through the existing owner authorization.
   *  "retained_continuation_unwitnessed" (issue #3859) means a retained-custody continuation's
   *  claimed worker flight was never witnessed starting or departing within a bounded window;
   *  the claim was released, local work and custody are kept, and only the owner can Resume or
   *  Cancel. Owner-held with no automatic retry, and not an integrity refusal.
   *  "anthropic_spend_limit" (issue #3767) means a Claude run's Anthropic API key hit its
   *  organization or workspace spend limit, or (issue #4426) ran out of prepaid credit.
   *  Owner-held, recovery_retry_not_before is null and nothing resumes it automatically.
   *  The owner can Resume (the next claim re-selects the
   *  credential through the run's own selection, which may pick the capped token again),
   *  switch token (switchable kinds only) or Cancel. A queued run can keep this value stale
   *  after set-token, so also require status === "recovery_wait".
   *  "empty_turn" remains reserved. Render an unrecognised value honestly (a
   *  newer server may ship a cause this build has not heard of), the same rule as
   *  rate_limit_type. */
  recovery_wait_cause: string | null;
  /** Issue #4177: closed-set classification of a `retained_recovery_adoption_failed` hold,
   *  set only for status `recovery_wait` with that cause. "source_end_declined": an earlier
   *  flight declined source-use end; Resume with unchanged worker registration is refused (409).
   *  Only after a different registration can the owner request a guarded attempt; Cancel remains
   *  available. This does not establish source usability. "secret_remediation_active": the
   *  retained source is held under an active secret-scan remediation, so Resume cannot succeed
   *  unchanged (the server refuses it with a 409). "remediation_proof_unknown": the remediation
   *  proof could not be verified; a retry may help. Null, absent or any other value selects the
   *  generic adoption-failure copy and never permits adoption. Never render the raw string. */
  recovery_wait_detail?: "source_end_declined" | "secret_remediation_active" | "remediation_proof_unknown" | null;
  /** Issue #4918: diagnostics-only evidence of an adoption-refusal park, run owner only on the
   *  single-run read (never a list, a summary or a card). `recovery_wait_reason` says which proof
   *  stopped adoption; it pairs with `recovery_wait_detail` ("proof_unavailable" with
   *  "remediation_proof_unknown", the other three with "secret_remediation_active"). Render a known
   *  value and ignore an unknown one; never print a raw string. Nothing is decided from it. */
  recovery_wait_reason?: RecoveryWaitReason;
  /** Issue #4918: one redacted finding record for the three active reasons. Never a path.
   *  `commit` is a 12-character lowercase hex prefix. `detector`, `rule_id` and `attribution`
   *  come together or not at all (a commit alone is a restricted root); `variable` names a secret
   *  run environment variable and never a value; `more` counts further findings (1 to 999). */
  recovery_wait_finding?: RecoveryWaitFinding;
  /** Issue #1324: which part of the run a `recovery_wait` park interrupted. "publication"
   *  is a forge outage met while publishing: the run keeps its publication intent and
   *  resumes publication only. Null for every other park. Render an unrecognised value
   *  honestly. */
  recovery_wait_phase?: string | null;
  /** Issue #1324 publication park diagnostics, present only while the run holds an active
   *  publication intent. `publication_wait_started_at` is when the current owner episode's
   *  wait began (absent between episodes); `publication_wait_limit_seconds` is the elapsed
   *  limit (absent when the hold is disabled); `publication_hold_reason` names an owner hold
   *  ("publication_retry_exhausted", "publication_custodian_unavailable", ...). */
  publication_wait_started_at?: string;
  publication_wait_limit_seconds?: number;
  publication_hold_reason?: string;
  publication_first_wait_at?: string;
  publication_park_total?: number;
  publication_episode?: number;
  publication_intent?: PublicationIntent;
  /** PRD #1590 D6: what a run held on its Codex subscription account needs next. Non-null
   *  only for a `recovery_wait` run whose recovery_wait_cause is "codex_account_unavailable";
   *  derived at read time from the run's frozen binding and never persisted. Known values:
   *  "reconciling" (the account recovers on its own), "relogin_required" (the owner must log
   *  in again), "verifying_login" (a new login is being verified) and "resuming" (usable
   *  again; the run resumes on the next sweep tick). Null on any other run, or when the
   *  server's best-effort derivation failed. Render an unrecognised value honestly, the same
   *  rule as recovery_wait_cause. */
  codex_account_action: string | null;
  /** The run's bound Codex alias ID; null when the alias was deleted or never bound. */
  codex_secret_id: string | null;
  /** The run's OWN snapshotted Codex alias label, available independently of
   * codex_account_action on owner/admin run reads. User-authored: render as text
   * through sanitizeLabel, never as markup. */
  codex_secret_label: string | null;
  /** Why the run's Codex alias was chosen (issue #3719); a closed server enum (see
   *  CodexSelectReason). Null for a run created before auto-selection and for a non-Codex run.
   *  Render an unrecognised value honestly: the API deploys separately from the web bundle. */
  codex_select_reason: CodexSelectReason | string | null;
  /** PRD #1392 M1: when the server will promote a `recovery_wait` run back to queued — the
   *  retry stamp the forge-park surface counts down to ("retry at HH:MM"), and (issue #1766)
   *  the next retry a `vault_locked` park resumes at once the vault is unlocked. The
   *  recovery-park analog of retry_not_before (the usage-limit park's stamp) and a SEPARATE
   *  field: a run parks on at most one of the two at a time. Null for a run that has never
   *  recovery-parked. For forge_unreachable and retained_recovery_exhausted, explicit null means owner-held;
   *  a valid timestamp means timed retry (including when already due). Missing or invalid
   *  timing is unknown. For retained_recovery_adoption_failed this is always null and must
   *  never produce a retry countdown, even if a malformed response supplies a timestamp;
   *  the same holds for retained_continuation_unwitnessed.
   *  ISO-8601 string, like every other timestamp on this type. */
  recovery_retry_not_before?: string | null;
  /** PRD #1392 M1: how many times this run has forge-parked in its lifetime — the
   *  FORGE-ONLY counter the cap decides on. 0 for a run that has never forge-parked
   *  (including every empty-turn park, which never touches it). Rendered as the "N" in
   *  "N of MAX". */
  forge_park_count: number;
  /** PRD #1392 M1: the EFFECTIVE forge-park cap (RUN_FORGE_UNREACHABLE_MAX_PARKS),
   *  server-computed and surfaced so the pill can render "N of MAX". 0 means UNLIMITED (the
   *  cap is disabled) — render it as "unlimited", never as a real ceiling of zero. Unlike
   *  limit_wait_count's cap it IS on the row because the forge wording ("N of MAX") needs
   *  the denominator inline. */
  forge_park_max: number;
  /** PRD #1809 M5: how many COUNTED `data_volume_full` parks this run has taken in its
   *  lifetime — the DISK-ONLY counter the UZI_RUN_DISK_PARK_MAX cap decides on, distinct
   *  from forge_park_count. A preventive disk park (the worker stopped the run before its
   *  data volume filled) does not count. 0 for a run that has never taken a counted disk park. */
  disk_park_count?: number;
  provider_park_count: number;
  provider_park_streak_started_at: string | null;
  /** PRD #1809 M6 (D8): the worker's report, on the run's latest park, of whether the checkpoint
   *  that park published contains the run's latest committed work. false: it does not (the worker
   *  keeps the latest work under its custody hold). Absent when not reported. The server clears
   *  it when the run is claimed again or reports running, so it only ever describes the park that
   *  reported it; a later park the worker did not report on (a server-side park) reads absent. */
  checkpoint_contains_latest?: boolean;
  /** PRD #1809 M6 (D8): the run's HOME size on its CURRENT worker and, of that, the rebuildable
   *  caches, from that worker's report measured within the last 15 minutes. Set on the single-run
   *  read (GET /api/runs/{id}) only, never on list rows; absent with no current worker or no fresh
   *  report. disk_truncated: the worker's size walk was cut short, so both sizes are lower bounds. */
  home_bytes?: number;
  cache_bytes?: number;
  disk_truncated?: boolean;
  /** PRD #3244: the lead agent's configured and runtime-reported model and effort. Set on the
   *  single-run read (GET /api/runs/{id}) for lead-lane runs only; absent on list rows and on runs
   *  without a lead agent. */
  lead_config?: RunLeadConfig;
  /** PRD #84 M4: the run's inferred/hinted scheduling requirements, surfaced RAW so the
   *  web derives the plan-gate readiness display from them plus the assigned worker's
   *  capabilities (there is no server-computed "capability_block" field — the 409 the
   *  approval gate returns is the authoritative enforcement). `required_capabilities` is
   *  the claim-gating set (M2 repo hint UNION plan-time inference); `required_tools` are
   *  DISPLAY-ONLY provisionable toolchain families that never block; `size_class` is the
   *  clamped s/m/l estimate ("" when plan-time inference never set it).
   *
   *  OPTIONAL + back-compat, mirroring RepoDTO.required_capabilities: a mid-deploy api pod
   *  that predates PRD #84 M4 omits the keys, and an absent value reads as "none inferred"
   *  so the readiness block simply does not render. The server Filter-s the capability set
   *  to the v1 vocabulary ({docker, jvm}), so a name here is always known. */
  required_capabilities?: string[];
  required_tools?: string[];
  size_class?: string;
  /** PRD #634 M2: the operator scope ceiling — the count of milestones the run may
   *  complete over the immutable frozen list; null = unbounded. Rides the running-report
   *  ACK and the claim payload (both built by runToDTO). OPTIONAL here only to avoid forcing
   *  mock-object updates; the server always sends it. */
  scope_ceiling?: number | null;
  /** PRD #1190: the pause wire contract, all five OPTIONAL for api/web rollout skew (a
   *  pre-feature api pod omits the keys) exactly like scope_ceiling / is_planning.
   *
   *  `pause_requested` is the SERVER-DECIDED, worker-facing ACK boolean that rides the
   *  running-report ACK / claim (built by runToDTO beside scope_ceiling): true when the
   *  boundary rule (D4) says the worker should park at its next boundary. The web reads
   *  the three owner-facing intent columns below, not this — but it is on the DTO, so it
   *  is typed here to match the recorded contract fixtures.
   *
   *  `pause_requested_at` / `pause_mode` / `pause_after_count` are the OWNER-ONLY intent
   *  columns (owner-gated on the wire like health_reason): a pending pause an owner asked
   *  for while the run was running. Non-null together while a request is pending; all
   *  cleared to null when the pause lands (→ status "paused"), is cancelled, fails, or the
   *  run goes terminal. `pause_mode` is "milestone" (park at the next milestone/turn
   *  boundary) or "now" (drop the turn in flight); `pause_after_count` is
   *  len(milestones_completed) captured at request time — the count milestone mode waits
   *  to exceed.
   *
   *  `checkpoint_tip_at` is when the run's forge checkpoint was last pushed (SetRunCheckpointTip
   *  stamps it), so a paused run can say how fresh the parked-on checkpoint is and the
   *  "Pause now" menu can name what an immediate park would discard. null before any
   *  checkpoint. */
  pause_requested?: boolean;
  /** PRD #1226 M4 (D3): `completion_budget_exhausted` is the SERVER-DECIDED, worker-facing ACK
   *  boolean that rides the running-report ACK beside `pause_requested` (built by runToDTO): true
   *  when the server stamped the run's completion budget as exhausted, steering a live post-attempt
   *  worker into the completion hold. The web does not act on it (like `pause_requested`), but it is
   *  on the DTO so it is typed here to match the recorded contract fixtures. OPTIONAL for api/web
   *  rollout skew exactly like `pause_requested`; the server always sends it. */
  completion_budget_exhausted?: boolean;
  pause_requested_at?: string | null;
  /** PRD #1497 M1 widens pause_mode with "wall": the system-authored wall-park request mode the
   *  timeout sweep stamps at the deadline (alongside the owner's "milestone"/"now"). */
  pause_mode?: "milestone" | "now" | "wall" | "reserve" | null;
  // PRD #3522: "reserve" is the system pause request the weekly usage reserve files; it parks
  // after the current milestone and cannot be withdrawn by the owner (cancel 409s).
  pause_after_count?: number | null;
  checkpoint_tip_at?: string | null;
  /** PRD #1226 M5 (D8): the honest-state completion fields — the wire contract the web + CLI
   *  render the completion-interlock states from. All OPTIONAL for api/web rollout skew (a
   *  pre-feature api pod omits the keys), exactly like the pause block above; the server always
   *  sends them.
   *
   *  `completion_interlock` is the discriminator: true iff this run runs the structural
   *  completion protocol (non-null completion_contract_version). A non-interlocked run (legacy,
   *  or the rollout OFF) carries every field below at its inert default and renders as today.
   *  `completion_attempts` is how many structural attempts it recorded (0 when none).
   *  `completion_unmet` is the bounded still-unmet milestone-id list from the LATEST attempt — a
   *  STABLE array, never null ([] when none), so read a length without a null guard. Its ids are
   *  server-validated milestone keys (not free text), but still sanitize before writing to a
   *  terminal (same rule as milestones).
   *
   *  `hold_reason` names why a `paused` run is server-held, else null: 'completion_blocked' for
   *  a completion hold, 'credential_disabled' for a run waiting on a disabled credential
   *  (PRD #1732 D14; resumes on Enable, never on a plain Resume), 'credentials_reset' for a run
   *  created before an account reset that waits for a new credential (PRD #3989; resumes
   *  automatically once one exists), 'budget_exhausted' for a
   *  wall-clock park (PRD #1497), and 'provider_unavailable' for a provider outage bound
   *  reached (PRD #1733; owner Resume, scoped Stop when permitted, or Cancel).
   *  Issue #3181: 'credential_switch_settling' when an owner token switch on a retained-recovery
   *  run could not prove the run's processes stopped and the worker is still finishing its own
   *  operations for the run (the server refuses Resume and another token switch with a 409 while
   *  that worker is live and finishing, and lifts the fence when it is lost, goes stale or
   *  re-registers, with this value unchanged; Cancel always works), and
   *  'credential_switch_unsettled' once the worker acknowledged it finished. That acknowledgement
   *  does not prove the processes stopped: held for the owner, work and custody kept on that
   *  worker; Resume requeues on the newly chosen token.
   *  Issue #3194: 'base_attestation_missing' for a --require-base run that adopted retained work no
   *  checkpoint attests to the planned base (issue #3194; the agent was not started, nothing
   *  automatic leaves the hold, Resume and extend are refused; recover or start a successor).
   *  'iteration_budget_exhausted' is a nonterminal iteration hold: owner Resume or Cancel,
   *  never completed-scope Stop. Extend wall time first only when remaining wall is spent;
   *  Extend leaves it paused, and credential changes never retry it automatically.
   *  Issue #3250: 'run_override_unavailable' is a nonterminal owner hold: the run's chosen model
   *  or effort cannot run on its harness; owner Resume retries only if the choice has become available
   *  on that harness, otherwise Cancel and start a new run with a different choice.
   *  PRD #4540 M2: 'provider_not_granted' is a nonterminal owner hold: the organization-funded provider key
   *  the run is bound to is no longer granted to its owner; it is never auto-promoted, owner Resume re-queues
   *  it once an admin restores access (the next claim decides again), otherwise Cancel.
   *  The non-completion holds (credential_disabled, credentials_reset, provider_unavailable,
   *  codex_policy_hold, base_attestation_missing, repo_agent_source_unavailable, the two token-switch
   *  holds, iteration_budget_exhausted, run_override_unavailable, provider_not_granted and phase_switch_unavailable
   *  (issue #3252: the runtime did not switch planning to implementation model or effort; owner
   *  Resume retries on a new claim, otherwise Cancel); NOT completion_blocked,
   *  budget_exhausted or weekly_reserve) form one set, NON_COMPLETION_HOLDS in lib/runBadge.ts, which owns their
   *  tone, label and owner-resumability (fixtures/hold-reasons/presentation.json).
   *  Render an unrecognised value honestly.
   *  `hold_context` is the constant "unavailable(same_worker_only)" ONLY while held, else null:
   *  the UI/CLI state the hold's durability HONESTLY from it — the hold is same-worker-only and
   *  must NOT be shown as cross-worker durable.
   *
   *  🔴 RENDER `completion_phase`; NEVER RE-DERIVE IT. It is the SINGLE server-computed label
   *  ("checking" | "reworking" | "blocked" | "") the web and CLI both render D8's three states
   *  from ("Checking completion" / "Reworking unmet milestones" / "Completion blocked"), so the
   *  two surfaces cannot disagree. "" for a non-interlocked run and any run not in one of the
   *  three live states. */
  completion_interlock?: boolean;
  completion_attempts?: number;
  completion_unmet?: string[];
  hold_reason?: string | null;
  hold_context?: string | null;
  /** PRD #1497 M1 (run detail): worker_name is the run's worker display name (null when it has
   *  none — a server-side wall park nulls worker_id on resume); can_stop_at_wall is the
   *  server-derived Stop gate (true iff a budget_exhausted wall park on a milestone issue run with
   *  a completed milestone and the finalize allowance unused). Both OPTIONAL for rollout skew. */
  worker_name?: string | null;
  can_stop_at_wall?: boolean;
  /** Server authorization/eligibility hint for scoped Stop at a provider hold; absent or
   *  false must never be treated as permission. Scope success precedes owner Resume. */
  can_stop_at_provider_hold: boolean;
  completion_phase?: "checking" | "reworking" | "blocked" | "";
  /** PRD #1227 M1: the owner-decision contract projection — contract-derived (no extra DB read),
   *  all OPTIONAL for api/web rollout skew exactly like the completion block above; the server
   *  always sends them.
   *
   *  `completion_revision` is the run's current contract_revision (null when the contract is not
   *  yet frozen); it bumps by 1 on each `partial`/`accept` owner decision.
   *  `completion_deferred` is the owner-deferred (out-of-scope) milestones a `partial` decision
   *  recorded; `completion_accepted` is the owner-accepted unmet criteria an `accept` decision
   *  recorded. Both are STABLE arrays, never null ([] when the run has no such decision or is not
   *  interlocked), so read a length without a null guard. */
  completion_revision?: number | null;
  completion_deferred?: CompletionDeferred[];
  completion_accepted?: CompletionAccepted[];
  /** PRD #400: the task/handoff source ref a kind='task' run branched from — null when it
   *  inherited the caller's local HEAD, and on every non-task run. For a handoff created
   *  without --base (issue #403 F3) it is the resolved SEED COMMIT sha the auto-review uses
   *  as its diff base. OPTIONAL here only to avoid forcing mock-object updates. */
  base_branch?: string | null;
  /** PRD #400: whether a kind='task' run's worker opens an MR at the end (false by default
   *  and for every non-task run — a plain handoff produces commits on the branch, not an
   *  MR). Always on the wire; OPTIONAL here only to avoid forcing mock-object updates. */
  open_mr?: boolean;
  /** PRD #517 M1: marks a long-lived, conversational task run — the worker keeps it alive
   *  (parking in awaiting_followup) after signal_done rather than terminating. Set at create
   *  from --interactive; false by default and for every non-task run. Always on the wire;
   *  OPTIONAL here only to avoid forcing mock-object updates. */
  interactive?: boolean;
  /** PRD #400 Decision 6: when the CLI stamped a task run's dispatch gate — the moment it
   *  became claimable, after its uzi/task/<id> branch was seeded. Null on every non-task run
   *  and on a task run not yet dispatched. OPTIONAL here only to avoid forcing mock updates. */
  dispatched_at?: string | null;
  /** issue #403 F1/F6: server-computed `uzi handoff rm` preconditions, stamped only on the
   *  owner/admin GetRun detail read for a kind='task' run — false on every non-task run and
   *  on the list/create/worker DTO paths. branch_has_active_run is true while ANY run on the
   *  shared uzi/task/<id> branch is non-terminal (rm would race a live push);
   *  branch_has_open_mr is true when the branch's owning task opened an MR (rm exempt — the
   *  MR needs its source branch). Always on the wire (bool); OPTIONAL here only to avoid
   *  forcing mock-object updates. */
  branch_has_active_run?: boolean;
  branch_has_open_mr?: boolean;
  /** PRD #1064 M2: the server-derived "now" line — the run's newest tool_use frame folded
   *  into {agent, agent_label, tool, detail, at, seq} by api/internal/runactivity, mirrored
   *  in TS by lib/runActivity.ts (M3) and pinned across the two by fixtures/run-activity.
   *  `null` for a terminal run (a finished run has no "now") and for a run with no tool_use
   *  frame, so a pre-feature run and a run that never ran a tool both read null and every
   *  surface renders exactly as before. On both the list rows and the detail read, via the
   *  RunListItemDTO embed. `agent_label`/`detail` are UNTRUSTED model-authored text —
   *  server-stripped and capped, but still render as escaped plain text (stripUnsafeChars),
   *  never <Markdown> or a URL sink. OPTIONAL here for the SAME api/web rollout skew as
   *  plan_source (a mid-deploy api pod predating the field omits the key). */
  current_activity?: RunActivity | null;
  /** PRD #1247 M1: the per-run Anthropic credential override + attribution journal.
   *  credential_override is null = inherit the worker binding (today's behaviour), else the
   *  {mode, label} the owner chose. credential_switch is the pending held-state switch:
   *  null | "requested" | "released". credential_epochs is the applied-switch history, one
   *  entry per claim, oldest first — [] over null via the DTO builder (mapper-normalized, so
   *  its null zero fixture is exempted in the contract test). All three read null/[] for a run
   *  with no override and for a pre-feature run. OPTIONAL for the same api/web rollout
   *  skew as current_activity/plan_changed_files: a mid-deploy api pod predating #1247
   *  omits the keys. credential_epochs is normalized to [] by runToDTO (mapper never-null),
   *  so its zero fixture null is exempted in the contract test like plan_changed_files. */
  credential_override?: CredentialOverride | null;
  credential_switch?: string | null;
  credential_epochs?: CredentialEpoch[];
  /** PRD #1391 M3 (D13): a finished outcome the run's OWNING worker is holding because the
   *  api permanently refused the terminal report — so the owner can see it and resolve it
   *  with a discarding cancel. null (today's contract) for every run with no held outcome.
   *  reason is one of a CLOSED, server-filtered set (completion_permit_mismatch |
   *  gap_unrecoverable | reserve_exhausted); the api drops any other value, so the web maps
   *  the known set to friendly text and renders an unrecognised value honestly. OPTIONAL for
   *  the same api/web rollout skew as credential_override: a mid-deploy api pod predating
   *  #1391 M3 omits the key. Overlaid on the single-run detail read only (never the list). */
  outcome_pending?: { reason: string } | null;
  /** PRD #1908 D-D: the job block of a kind='job' run (apitypes.RunDTO.Job, omitempty), so
   *  absent on every other run kind. Free-text members are untrusted display text. */
  job?: RunJob;
}

// RunJob is the job block of GET /api/runs/{id} (apitypes.RunJobDTO).
export interface RunJob {
  /** The closed job type enum (today "research"). */
  type: string;
  inputs: RunJobInput[];
  origin: RunJobOrigin;
  /** null until the job's result row exists. */
  result: RunJobResult | null;
}

// RunJobInput is one input of a job: its name and content size in bytes.
export interface RunJobInput {
  name: string;
  size_bytes: number;
}

// RunJobOrigin is the job's audit origin (apitypes.RunJobOriginDTO). requested_by_label is an
// UNTRUSTED end-user label (attribution only); product_name is null for a CLI-token job.
export interface RunJobOrigin {
  requested_by_label: string | null;
  product_name: string | null;
}

// RunJobResult is the stored result of a job run (apitypes.RunJobResultDTO).
export interface RunJobResult {
  status: string;
  report_md: string;
  findings: RunJobFinding[];
}

// RunJobFinding is one structured finding; the unused location members are null.
export interface RunJobFinding {
  severity: string;
  message_md: string;
  url: string | null;
  file: string | null;
  line: number | null;
}

/** CredentialOverride is a run's or schedule's per-run credential choice (PRD #1247 M1):
 *  mode is "pinned" | "auto" | "default", label is the pinned token's snapshotted name
 *  (null for auto/default or a deleted token). Rendered null-when-absent on Run and
 *  Schedule. */
export interface CredentialOverride {
  mode: string;
  label: string | null;
}

/** RunStartBody is the optional start-option part of POST /repos/{id}/runs (PRD #3250 M2),
 *  shaped by lib/startRun.ts's runStartBody, the one builder. Every key is OPTIONAL and sent
 *  only when present: an empty object is today's one-click body ({issue_iid} alone).
 *  credential_override mirrors the Go create handler's write shape ({mode, secret_id?}),
 *  harness is an explicit pick, and model / effort are sent verbatim (the server does not
 *  trim them). */
export interface RunStartBody {
  credential_override?: { mode: string; secret_id?: string };
  harness?: Harness;
  model?: string;
  effort?: string;
  /** Omit to use the account source. A provider ID selects a gateway; "none" uses vendor credentials. */
  provider?: string;
}

/** CredentialEpoch is one claim's credential attribution (PRD #1247 M1, D7): the
 *  generation, the token it spent (secret_id + label + select_reason, all null-tolerant for
 *  a deleted token's history), and when it was applied. claim_generation is a plain JSON
 *  number (int64 on the wire). secret_id is the STABLE switch key (a label can be renamed
 *  and reused, so switch detection keys on the id, not the label); null when the token was
 *  deleted. */
export interface CredentialEpoch {
  /** Nullable historical Codex snapshots are omitted rather than reconstructed. */
  codex_auth_mode?: string;
  codex_material_revision?: number;
  codex_account_key?: string;
  codex_account_id?: string;
  codex_claim_epoch?: number;
  claim_generation: number;
  secret_id: string | null;
  label: string | null;
  select_reason: string | null;
  applied_at: string;
  /** 0 (or absent on an older API) for a claim's base epoch; n >= 1 for the nth in-place
   *  switch inside that claim generation (issue #4201). Order epochs by
   *  (claim_generation, ordinal). */
  ordinal?: number;
  /** Seq of the run's credential_switch message for an in-place switch; omitted for a base epoch. */
  message_seq?: number;
  /** The epoch's own spend; omitted when the run recorded none. */
  usage?: CredentialEpochUsage;
}

/** CredentialSwitchMessagePayload is the body of a `credential_switch` run message (PRD #1247
 *  M9; api/internal/workersvc/secretchoice.go). label is user-authored (null when unlabelled);
 *  ordinal is n >= 1 for the nth in-place switch in a claim (issue #4201) and absent on a
 *  claim-time switch. */
export interface CredentialSwitchMessagePayload {
  label: string | null;
  select_reason: string;
  secret_id: string;
  ordinal?: number;
}

/** CredentialEpochUsage is one credential epoch's spend (issue #4201). */
export interface CredentialEpochUsage {
  input_tokens: number;
  output_tokens: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
  cost_usd: number;
}

// RunActivity is the server-derived "now" line for a run (PRD #1064 D3): who is acting,
// on what, right now, derived from the run's newest tool_use frame. See Run.current_activity
// for the nullability and trust rules; lib/runActivity.ts (M3) mirrors the selection+fold
// for the run view off the live WS frames.
export interface RunActivity {
  /** The acting lane's role: a subagent's role, "lead" for the orchestrator, or an Agent
   *  dispatch's subagent_type. */
  agent: string;
  /** The acting subagent's dispatch/parent tool_use id (absent for the lead or a bare
   *  orchestrator frame), mirroring the Go `json:"agent_instance,omitempty"`. It is
   *  COMPARED to match a live lane, never rendered, so it carries no display-sanitization
   *  obligation. */
  agent_instance?: string;
  /** The lane's task description (the dispatch's description); "" for a bare lead frame.
   *  UNTRUSTED model-authored text — render escaped, never <Markdown>. */
  agent_label: string;
  /** The tool name (Read, Edit, Bash, Agent, …). */
  tool: string;
  /** The tool's most identifying argument: the repo-relative file_path for a file tool, the
   *  description for Agent/Bash, "" otherwise — NEVER a Bash command. UNTRUSTED, render
   *  escaped. */
  detail: string;
  /** The frame's created_at (ISO-8601), from which surfaces compute a client-side age. */
  at: string;
  /** The frame's per-run seq — the deterministic tiebreak across interleaved subagents. */
  seq: number;
}

export interface PlanCrossCheckFinding {
  file: string;
  severity: string;
  summary: string;
  rationale: string;
}

export interface CodeCrossCheckCoverage {
  version: 1;
  entries: { path: string; status: "examined" | "excluded" | "unassessed"; reason: string; recorded_read: boolean }[];
  inventory_incomplete: boolean;
  omitted_paths: number;
  omitted_count_exact: boolean;
  unknown_judgments: number;
  invalid_judgments: number;
  omitted_judgments: number;
  activity_complete: boolean;
  reasons: string[];
}

export interface CodeCrossCheckSummary {
  /** Raw JSON from the API; the card validates it before rendering. */
  coverage?: unknown;
  custom_guidance_applied?: boolean;
  guidance_digest?: string;
  repo_instructions_enabled?: boolean;
  repo_instructions_digest?: string;
  repo_instructions_commit?: string | null;
  usage?: RunUsage | null;
  stage: string;
  round: number;
  candidate_generation: number;
  base_commit: string | null;
  head_commit: string | null;
  candidate_digest: string;
  checker_run_id: string | null;
  checker_harness: string | null;
  checker_model: string | null;
  checker_effort: string | null;
  outcome: string;
  reason_class: string | null;
  findings: unknown;
  /** Older APIs may omit this field; validate its untrusted contents before display. */
  dispositions?: unknown;
  interrupted_at: string | null;
  finalized_at: string | null;
  deadline_at: string;
}

export interface PlanCrossCheckSummary {
  round: number;
  verdict: string;
  reason_class: string | null;
  findings: { summary: string; items: PlanCrossCheckFinding[] | null } | null;
  checker_run_id: string | null;
  checker_model: string | null;
  checker_effort: string | null;
  checker_model_source: "pin" | "worker default" | null;
  checker_effort_source: "pin" | "worker default" | "cross-check default" | null;
  usage: RunUsage | null;
  historical: boolean;
  /** This candidate proceeded on exhausted REVISE; the checker verdict is still REVISE. */
  proceeded_on_exhausted?: boolean;
  /** PRD #3708: the newest five rounds, oldest first. Older servers omit it. */
  rounds?: PlanCrossCheckRound[];
  /** PRD #3708: the latest round's checker deadline, only while it is pending. */
  deadline_at?: string;
}

/** One checked round of the plan loop (PRD #3708). It never carries plan text. */
export interface PlanCrossCheckRound {
  round: number;
  verdict: string;
  reason_class: string | null;
  findings: { summary: string; items: PlanCrossCheckFinding[] | null } | null;
  decided_at: string | null;
  /** The lead's response to this round's findings, taken from the following candidate.
   *  Untrusted prose: claims, never a verified resolution. */
  response: { state: string; text: string };
}

// RunUsage is a run's server-rolled token/cost totals (PRD #40). The run VIEW
// derives its own richer per-phase/per-agent breakdown from the message stream
// (lib/runUsage.ts); this bundle is the cheap total the list row and detail strip
// read directly.
export interface RunUsage {
  input_tokens: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
  output_tokens: number;
  cost_usd: number;
  /** The run's folded per-run cost_status (PRD #1429 M1 / D7): render dollars only for
   *  "metered" (recorded API-equivalent); "subscription" means no estimate recorded; "unreported" shows tokens
   *  with cost unavailable. On a PER-RUN bundle (a run's usage) it is the real status; on a
   *  per-WINDOW aggregate (SelfUsage.lifetime/last_7_days) a single status does not apply and
   *  it is "" — the window's truth is the subscription/unreported counts on SelfUsage. */
  cost_status: CostStatus | "";
}

// UsageTail is the estimated usage outside the recorded total of an interrupted Claude session (issue
// #2014). cost_usd is null (never 0) when cost_status is "unpriced". coverage_reasons is a
// closed set today (see lib/usageTail.ts) but a newer server may add one: render unknown
// reasons honestly.
export interface UsageTailModel {
  model: string;
  input_tokens: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
  output_tokens: number;
  cost_usd: number | null;
  cost_status: "estimated" | "unpriced";
}

export interface UsageTail {
  input_tokens: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
  output_tokens: number;
  cost_usd: number | null;
  cost_status: "estimated" | "unpriced";
  price_table_version: string;
  coverage: "complete" | "partial";
  coverage_reasons: string[];
  models: UsageTailModel[];
}

/** Issue #4617: PUT /runs/{id}/ci-autofix response. The two optional-looking hints name
 *  OTHER runs on the same branch so the UI can tell the owner where the setting is read. */
export interface SetRunCiAutofixResponse {
  run: Run;
  /** The run whose override currently governs automatic CI fixes on this branch, or null. */
  ci_autofix_governing_run_id: string | null;
  /** CI-fix runs already in flight on this branch; they keep their own setting. */
  ci_autofix_inflight_fix_run_ids: string[];
}

// RunListItem is a run row for the index + admin overview: the run plus display
// context. owner_email is present only on the admin (all-users) list.
// RunListItem is the LIST row — GET /api/runs. It extends Run, and that inheritance is a
// trap worth naming: here, a field added to `Run` is silently inherited by RunListItem,
// so putting a list-only field at the wrong level compiles fine and quietly claims that
// GET /runs/{id} returns something the API never sends. On the Go side RunListItemDTO
// EMBEDS RunDTO, so the list row carries every RunDTO key; the rule that still holds is
// that a field the API puts on RunListItemDTO alone belongs HERE, not on Run. (PRD #98
// M4's judge badge fields were caught doing exactly this, by tsc via the run-view
// fixtures.) The compact projection of this row is RunSummaryItem (?view=summary).
export interface RunListItem extends Run {
  /** Judge badge (PRD #98 M4). judge_verdict is the run's review verdict, null when
   *  the run was never judged — rendered as NO badge, never a neutral one, since
   *  "unjudged" and "judged fine" are different facts. judge_todo_count is the run's
   *  still-to-triage recommendation count, bucketed server-side by the ONE shared
   *  BucketOf ladder (never a SQL tally), so it agrees with the Judge page and the nav
   *  badge by construction. 0 for both an unjudged and a fully-triaged run; the row
   *  appends it only when > 0. */
  judge_verdict: JudgeVerdict | null;
  judge_todo_count: number;

  /** PRD #4040: a one-line, sanitized excerpt (at most 280 characters plus " (+N more)")
   *  of the newest pending question, set only on the viewer's own awaiting_input rows of
   *  GET /api/runs. Absent otherwise, and never on the admin list. Untrusted model text:
   *  render as plain text. */
  pending_question?: string;

  repo_path: string;
  worker_name: string | null;
  owner_email?: string;
}

/** The compact run-list row served by GET /api/runs?view=summary and
 *  GET /api/admin/runs?view=summary (Go RunSummaryItemDTO): exactly RunListItem minus the
 *  four heavy, detail-only text fields. Every list surface that renders badges, durations
 *  or ordering reads only these keys; the run detail page fetches the full Run. */
export type RunSummaryItem = Omit<
  RunListItem,
  "plan_md" | "repo_agents" | "repo_agent_source_commit" | "issue_description" | "preserved_patch" | "injected_env"
  | "recovery_wait_reason" | "recovery_wait_finding"
  | "reset_state_digest" | "milestone_reconciliations" | "milestone_reconciliations_next_before_gate_revision"
  | "semantic_gate" | "completion_pending" | "semantic_drift"
  | "capability_provenance" | "lead_config" | "created_issues"
  // PRD #3250: the start-time choice is on the run page and the list, not the polling shape.
  | "effort" | "model_source" | "effort_source"
  // PRD #4123: the summary row carries only the compact projection.
  | "weekly_limit"
> & {
  weekly_limit?: WeeklyLimitSummary;
};

/** The GET /api/runs/{id}/inputs response (Go RunInputsEnvelopeDTO, issue #4198): the steer
 *  queue plus, only on an admin run debug read of another user's run, admin_debug_read=true. */
export interface RunInputsEnvelope {
  inputs: SteerInput[];
  admin_debug_read?: boolean;
}

/** The GET /api/admin/runs?state=all response (Go AdminRunsDebugDTO, issue #4198 admin run
 *  debug listing): summary rows of every status, newest first. runs is always an array on the
 *  wire; truncated is true when more matching runs existed than the server's row cap. */
export interface AdminRunsDebug {
  runs: RunSummaryItem[];
  truncated: boolean;
  /** Echo of the applied ?status= filter. Absent when no filter was sent, and also from an
   *  older server that ignored the filter, so a client that asked for one can detect that. */
  status_filter?: string[];
}

// RunOutcomes is the failed-run rate aggregate for one scope+window (PRD #1293).
// Counted over `runs` directly, NOT the usage rollup (D1): a run that fails before
// spending a token has no usage row but must still count. All counts are always
// present (zeros, never null); older APIs omit base_diverged. Invariants the API guarantees (asserted server-side):
//   - finished === completed + cancelled + plan_rejected + (base_diverged ?? 0) + failed
//   - sum(fail_origins) === failed
// plan_rejected is split out of failed (rejecting a plan is the owner's decision, not a
// factory failure; D4). The rate the UI shows is client-computed (failed / finished),
// never sent, so web and CLI cannot disagree on rounding (D6). fail_origins keys are the
// failorigin.go vocabulary plus "unknown" (a NULL fail_origin, pre-migration 00126); an
// unrecognised future key renders with its raw name (failOriginLabel falls back). The map
// is always present — {} when empty, never null.
// needs_landing (issue #1418) is a server-computed SUB-CUT of failed: the failed runs whose
// committed work is human-landable and recoverable (per-run landing_state === needs_landing).
// It is always needs_landing <= failed and does NOT enter finished — the dashboard splits the
// `failed` bar into "failed" and "failed, needs landing" whose widths sum to the same failed.
export interface RunOutcomes {
  /** Lifetime-only recency; null without a failure and in last_7_days. */
  last_failed_at: string | null;
  last_failed_run_id: string | null;
  last_failed_origin: string | null;
  /** Factory-only owner attribution. */
  last_failed_user_id: string | null;
  completed_since_last_failure: number | null;
  finished: number;
  completed: number;
  cancelled: number;
  plan_rejected: number;
  /** Absent on older APIs; treat as zero. */
  base_diverged?: number;
  failed: number;
  needs_landing: number;
  fail_origins: Record<string, number>;
}

// SelfUsage is the caller's own consumption (GET /api/usage, PRD #40): lifetime and
// last-7-days totals plus the count of their primary work runs with recorded usage
// (issue #4209: helper runs add tokens and cost but not run_count). run_count === 0 alone no
// longer means "nothing yet": a helper-only user has spend. The card renders the empty state
// only when tokens, cost and run counts are all zero (hasRecordedUsage).
export interface SelfUsage {
  lifetime: RunUsage;
  last_7_days: RunUsage;
  run_count: number;
  // outcomes is the failed-run rate aggregate for this scope, both windows (PRD #1293).
  // Required (the API always sends it); the factory card reuses this type so it gets the
  // block for free. Note the two populations differ from run_count on purpose (D2): a run
  // that failed before spending has no usage row but is counted in outcomes.finished.
  outcomes: { lifetime: RunOutcomes; last_7_days: RunOutcomes };
  /** PRD #1429 M1 / D7: the per-window subscription/unreported run counts, so a mixed
   *  aggregate can disclose that a non-metered component makes the numeric dollar total
   *  incomplete rather than presenting a partial sum as complete. Recorded partial costs from
   *  unreported runs remain included. Subscription rows have no estimate. Lifetime AND last-seven. */
  lifetime_subscription_run_count: number;
  lifetime_unreported_run_count: number;
  last7_subscription_run_count: number;
  last7_unreported_run_count: number;
  /** Issue #3686: PRs uzi runs opened, each counted once for its earliest run's user and
   *  created_at window. Absent on older APIs: render no PR text, never a fabricated 0. */
  lifetime_pr_count?: number;
  last7_pr_count?: number;
}

// AdminUsageUser preserves lifetime figures and adds seven-day figures to the factory breakdown.
export interface AdminUsageUser {
  // Optional for older API deployments. The new handler always sends a usage bundle.
  last_7_days?: RunUsage;
  last7_run_count?: number;
  last7_outcomes?: RunOutcomes;
  last7_subscription_run_count?: number;
  last7_unreported_run_count?: number;
  user_id: string;
  email: string;
  usage: RunUsage;
  run_count: number;
  // outcomes is this user's LIFETIME failed-run rate aggregate (PRD #1293), matching the
  // row's lifetime usage. Required; a user present in the outcomes aggregate but absent
  // from usage (every run died before spending, D5) still gets a row, with zero usage.
  outcomes: RunOutcomes;
  /** PRD #1429 M1 / D7: the user's LIFETIME subscription/unreported run counts, so the admin
   *  per-user breakdown discloses a non-metered component like the factory total. */
  subscription_run_count: number;
  unreported_run_count: number;
  /** Issue #3686: this user's lifetime and seven-day PR counts. Absent on older APIs. */
  pr_count?: number;
  last7_pr_count?: number;
  /** Issue #3876: this user's lifetime and seven-day runs split by harness. The same primary
   *  work runs as run_count / last7_run_count, so each split sums to its window's count.
   *  Absent on older APIs. */
  harness_runs?: HarnessRuns;
  last7_harness_runs?: HarnessRuns;
}

// HarnessRuns counts runs per harness (issue #3876).
export interface HarnessRuns {
  claude: number;
  codex: number;
}

// AdminUsage is the factory-wide view (GET /api/admin/usage, admin-only): the
// factory totals plus the per-user breakdown. For the same snapshot and cutoff,
// each window's per-user rows sum to its factory totals; separate reads may differ.
export interface AdminUsage {
  factory: SelfUsage;
  users: AdminUsageUser[];
  /** ISO timestamp of the factory's earliest usage-bearing run's creation time (helper runs included;
   *  for the "since <date>" line); null when the factory has no usage yet (PRD #40). */
  earliest_run: string | null;
}

// ── Claude rate limits (PRD #53) ─────────────────────────────────────────────
// Anthropic enforces two account-wide windows (5-hour and 7-day); a server-side
// poller reads each user's own utilization with their stored token and the SPA
// renders meters in three places. The token never leaves the api container — the
// SPA only ever sees percentages (Decision 1). These shapes mirror the FROZEN DTO
// contract in prds/53-rate-limits.md, discriminated on `status`.

// RateLimitWindow is one window's utilization. pct is 0–100 (server floors +
// clamps the 0–1 fraction Anthropic reports). resets_at is epoch SECONDS, null
// when Anthropic did not report a reset; the SPA renders it as a live countdown
// (Decision 7).
export interface RateLimitWindow {
  pct: number;
  resets_at: number | null;
}

// Which source produced the reading:
//  - "usage_endpoint": the free usage endpoint (Decision 2).
//  - "header_probe": the ~1-token header probe fallback (Decision 2).
//  - "limit_report": a reading recorded at usage-limit park time from the
//    worker's limit report (PRD #217 M1). It is a 100%-consumed INFERENCE for the
//    window that just refused the run, NOT a live measurement — the park writes
//    the pct and nothing else. Because the park deliberately does not bump
//    `synced_at` (D3), this reading is NEWER than the `synced_at` shown beside it,
//    so a surface rendering "updated Xm ago" against a 100% bar must disclose that
//    the 100% was recorded at the park, after that timestamp.
// RATE_LIMIT_SOURCES is the vocabulary AT RUNTIME. RateLimitSource is derived from
// it (`(typeof RATE_LIMIT_SOURCES)[number]`) so the array IS the union — there is no
// hand-maintained second list to fall behind. This is what lets rateLimitSource.test.ts
// pin the union against migration 00109's CHECK, since a bare TS union erases at runtime.
export const RATE_LIMIT_SOURCES = ["usage_endpoint", "header_probe", "limit_report"] as const;
export type RateLimitSource = (typeof RATE_LIMIT_SOURCES)[number];

// MyRateLimits is the per-user reading, discriminated on status:
//  - "ok": a real reading (possibly stale — vault-locked users age silently, D3).
//  - "no_token": the user has no anthropic_token stored.
//  - "unavailable": token saved but no reading yet, probe disabled, or the
//    credential was refused.
export type MyRateLimits =
  | {
      status: "ok";
      /** Absent when the account has no 5-hour window (plans where Anthropic removed it). */
      five_hour?: RateLimitWindow;
      seven_day: RateLimitWindow;
      source: RateLimitSource;
      synced_at: string; // ISO-8601
      stale: boolean;
    }
  | { status: "no_token" }
  | { status: "unavailable" };

/** Why run creation bound the Codex alias it bound (issue #3719), mirroring
 *  codexselect.Reason. Closed server-side; the unions that carry it stay open (`| string`)
 *  so a newer server's reason renders honestly. */
export type CodexSelectReason =
  | "default"
  | "pool_empty"
  | "auto"
  | "best_of_pool"
  | "pool_stale"
  | "pool_exhausted";

/** The user's Codex account mode (issue #3719). */
export type CodexAccountMode = "default" | "auto";

// TokenRateLimits is ONE token's meter (PRD #104 M5): the credential's label and
// default flag — a name, never a value — plus the same status union PRD #53 froze.
// secret_id keys the row for a rebind or a delete.
/** AutoStatus is the server's answer to "could auto-selection pick this token right
 *  now, and if not why" (PRD #111 M2). A CLOSED set, mirroring autoselect.Status.
 *
 *  🔴 RENDER IT; NEVER RE-DERIVE IT. It comes from autoselect.Classify, the same
 *  single function the server's ranker gates candidates on, precisely so this page
 *  cannot promise a token is eligible that the selector silently skips (D21).
 *  Reconstructing it here from `limits` — a `100 - pct`, a synced_at comparison —
 *  reintroduces exactly the drift the field exists to remove, and nothing would fail
 *  when the two disagreed. */
/** SelectReason is WHY a run spent the credential it spent (PRD #111 M5, D20) — the
 *  MODE that named it. A CLOSED set of eight, mirroring autoselect.Reason in Go and
 *  migration 00089's CHECK in SQL; the "reason vocabulary is one vocabulary" suite in
 *  runCredential.test.ts (its `reasonsFromMigration()` helper) parses that migration
 *  and pins the three in step.
 *
 *  Typed as `SelectReason | string` on the wire rather than as the union alone: the
 *  API is deployed separately from this bundle, so a newer server can ship a ninth
 *  reason, and a union that lied about being total would make a renderer's exhaustive
 *  switch look safe while dropping it. The renderer handles the unknown case
 *  explicitly instead. */
export type SelectReason =
  | "default"
  | "pinned"
  | "judge"
  | "auto"
  | "best_of_pool"
  | "pool_empty"
  | "pool_stale"
  | "open_failed"
  | "run_pinned"
  | "run_default";

export type AutoStatus =
  | "eligible"
  | "not_pooled"
  | "no_reading"
  | "rejected"
  | "unmeasured"
  | "stale"
  | "below_threshold";

export interface TokenRateLimits {
  secret_id: string;
  label: string;
  is_default: boolean;
  /** The owner's pool opt-in, and the live eligibility it produces (PRD #111 M2).
   *  Not redundant: a token can be opted in while its gauge is unreadable or
   *  stale, or while Anthropic has rejected its credential. The status explains
   *  why it cannot be ranked or picked normally. */
  auto_eligible: boolean;
  auto_status: AutoStatus;
  limits: MyRateLimits;
}

// MyRateLimitsResponse is what GET /me/rate-limits returns since PRD #104 M5: an
// ARRAY of per-token meters, replacing PRD #53's single reading. An EMPTY array is
// the token-less signal — there is no per-token status to report when there is no
// token, so the "no_token" branch of MyRateLimits is now only ever produced
// client-side (see rateLimits.ts).
export interface MyRateLimitsResponse {
  tokens: TokenRateLimits[];
}

// AdminRateLimitUser is one row of the admin all-users view: every user appears,
// including token-less ones (whose `tokens` is empty). vault_locked flags a user
// whose dek-sealed tokens can't be opened right now (their readings age, marked
// stale). Since #104 M5 the row carries one meter PER TOKEN.
export interface AdminRateLimitUser {
  id: string;
  email: string;
  name: string;
  // Older rows omit mode; absence means protected, independently of lock state.
  vault_mode?: VaultMode;
  vault_locked: boolean;
  tokens: TokenRateLimits[];
}

export interface AdminRateLimits {
  users: AdminRateLimitUser[];
}

// ── Codex per-ACCOUNT rate limits (PRD #1209) ────────────────────────────────
// The Anthropic meter types above are flat (five_hour / seven_day); Codex reports a
// NESTED bucket shape — a set of named buckets, each with up to two windows — so it has
// its own mirror. These carry only labels, flags and the reading, never a token, login
// blob, or raw provider principal (account_id is uzi's own internal id, a safe client key).

// CodexRateLimitWindow is one utilization window of a Codex bucket. used_percent is
// 0–100 (null when Codex reported none); the reset is reported as seconds-until and/or an
// absolute epoch, either of which may be null. limit_window_seconds is the window length.
export interface CodexRateLimitWindow {
  used_percent: number | null;
  limit_window_seconds: number | null;
  reset_after_seconds: number | null;
  reset_at: number | null;
}

// CodexRateLimitBucket is one named Codex rate-limit bucket. id is the stable key;
// display_name is an optional human label (absent when Codex does not name it). allowed /
// limit_reached are the bucket's boolean signals (null when unreported). primary /
// secondary are the up-to-two windows (null when absent).
export interface CodexRateLimitBucket {
  id: string;
  display_name?: string;
  allowed: boolean | null;
  limit_reached: boolean | null;
  primary: CodexRateLimitWindow | null;
  secondary: CodexRateLimitWindow | null;
}

/** CodexRateLimitStatus is the server's derived per-account status (PRD #1209). A CLOSED
 *  set computed server-side — RENDER IT, never re-derive it from the reading. */
export type CodexRateLimitStatus =
  | "no_subscription"
  | "pending"
  | "no_reading"
  | "fresh"
  | "stale"
  | "vault_locked"
  | "credential_action_required"
  | "polling_disabled";

// CodexAccountRateLimit is one Codex subscription account's meter (PRD #1209): the
// account's uzi id (a client key, never the raw provider principal), the linked-alias
// labels naming WHICH account this is, whether it is the user's default codex credential,
// the derived status, the last successful reading time (absent until a first success), a
// stale flag (present only when a reading exists but has aged), and the nested buckets.
export interface CodexAccountRateLimit {
  account_id: string;
  aliases: string[];
  is_default: boolean;
  status: CodexRateLimitStatus;
  // reason names why a re-login-flagged account needs action (issue #1594):
  // "provider_rejected" means the provider rejected the saved login's refresh material, so
  // re-pasting the same file will not help. Sent under credential_action_required or
  // polling_disabled; absent under vault_locked, every other status, and a generic re-auth.
  reason?: "provider_rejected";
  last_success_at?: string;
  stale?: boolean;
  buckets: CodexRateLimitBucket[];
}

// CodexAdminRateLimitRow is one user's row on the admin Codex view (PRD #1209): identity +
// the live vault-lock state + one meter PER ACCOUNT. Mirrors AdminRateLimitUser.
export interface CodexAdminRateLimitRow {
  id: string;
  email: string;
  name: string;
  // Older rows omit mode; absence means protected, independently of lock state.
  vault_mode?: VaultMode;
  vault_locked: boolean;
  accounts: CodexAccountRateLimit[];
}

// MyCodexRateLimits is what GET /me/codex-rate-limits returns (PRD #1209 M3): ONE meter
// per LINKED subscription account. An EMPTY array is the no_subscription shape — a user
// with no linked Codex account (the server's EXISTS(linked) filter drops unlinked/API-key
// credentials, so an API-key-only default supplies no implicit subscription meter). The
// Codex sibling of MyRateLimitsResponse.
export interface MyCodexRateLimits {
  accounts: CodexAccountRateLimit[];
}

// AdminCodexRateLimits is the GET /admin/codex-rate-limits envelope (PRD #1209 M3): every
// user with ≥1 linked Codex account, one row each, grouped by user then account. The Codex
// sibling of AdminRateLimits.
export interface AdminCodexRateLimits {
  users: CodexAdminRateLimitRow[];
}

// ── Run judge review (PRD #46 M4) ────────────────────────────────────────────
// The judge's retrospective of a finished run: a verdict + structured
// recommendations. Every free-text field (summary_md, each rationale_md, target)
// was validated + capped + secret-scrubbed at the review POST and is UNTRUSTED
// judge/worker output — the run page renders it as escaped text (never markdown/
// HTML), through lib/safeText's stripUnsafeChars. Escaping alone is NOT the whole
// guarantee (issue #124): the browser honours Cf bidi overrides, which were persisted
// by two IsControl-only ingest scrubbers until those learned Cf too — so rows written
// before that still need the renderer-side strip.
// verdict/category/confidence are closed enums.
export type ReviewVerdict = "ideal" | "ok" | "issues";
export type ReviewStatus = "complete" | "failed";
export type RecommendationCategory =
  | "enable_tool"
  | "install_worker_tool"
  | "adjust_template"
  | "improve_agent"
  | "add_agent"
  | "improve_uzi"
  | "cost_efficiency";

export interface ReviewRecommendation {
  id: string;
  category: RecommendationCategory;
  target: string;
  rationale_md: string;
  confidence: "" | "low" | "medium" | "high";
  created_at: string;
}

// FiledIssue is a SETTLED recommendation→forge-issue link (PRD #68 M4). The panel
// matches it to a recommendation by (category, target) and renders the filed row (issue
// link) instead of the File-issue button; filed_at < review.updated_at flags a stale link
// ("filed for an earlier version"). Only settled links appear.
export interface FiledIssue {
  category: RecommendationCategory;
  target: string;
  issue_iid: number;
  issue_url: string;
  filed_at: string;
}

// Disposition is the user's triage verdict on a recommendation (PRD #94): done, or
// dismissed with a reason (wont_do / not_an_issue = false positive). Coordinate-keyed
// (category, target) like FiledIssue, so it matches a recommendation the same way and
// survives a re-judge. Only coordinates with a current matching recommendation appear.
// `stale` is server-computed (a rationale-hash compare, D#3) — RENDER it, never
// recompute it in TS; the browser never sees a hash.
export interface Disposition {
  category: string;
  target: string;
  status: "done" | "dismissed";
  reason: "" | "wont_do" | "not_an_issue";
  set_at: string;
  stale: boolean;
  // The disposition's PROVENANCE (PRD #1184 M4), mirroring JudgeOccurrence.set_via so the
  // run-page DispositionChip can render "Done via #N" (issue_close) and "Done by an admin"
  // (a cross-user admin Mark done) instead of a bare "Done". Absent means a PERSON set it.
  // omitempty on the wire, so OPTIONAL here; typed as a literal union like JudgeOccurrence,
  // which narrows harder than Go's `SetVia string` and falls safe to the plain chip on an
  // unrecognised value. "denied_cli" is included for parity though a run-page disposition is
  // never a system CLI auto-dismissal (that is a dismissed occurrence, not a done disposition).
  set_via?: "issue_close" | "denied_cli" | "admin";
}

// TriageCounts is the bucketed tally the server computes with ONE Go helper (the
// D#2 ladder dismissed > done > filed > todo), so the per-review bar and the global
// strip cannot drift. false_positives is the not_an_issue sub-count of dismissed. The
// web renders these DIRECTLY — never re-derived from the rows on screen (D#7/D#8).
export interface TriageCounts {
  total: number;
  todo: number;
  filed: number;
  done: number;
  dismissed: number;
  false_positives: number;
}

// JudgeCategoryStats is GET /me/judge/category-stats (PRD #270): the per-category GROUP
// count for the Judge filter chips, now a bucket-keyed MATRIX. `counts_by_bucket` maps each
// triage bucket (always exactly `todo`, `filed`, `done`, `dismissed`, `all` — all five
// present, each an object, possibly `{}`) to a per-category count, where the inner map keys
// each raw recommendation category to the number of distinct groups in that bucket. `all`
// is the whole-backlog per-category count and equals `todo+filed+done+dismissed` per
// category. It is a real server aggregate over an UNCAPPED load, NOT a tally of the
// on-screen groups: those are capped-before-grouping and bucket-filtered, so a chip can
// honestly read 6 while the truncated list shows 4 cards. The matrix is TAB-SCOPED
// (the page indexes it by the active bucket) and TRIAGE-VARIANT: a mark-done moves a group
// between buckets, so it is refetched on every disposition/undo/file mutation and on a
// run-anchor change — NOT fetched once, NOT triage-invariant. It is anchor-aware (respects
// `?run=`) but never category-filtered. A SEPARATE endpoint from the nav-badge stats. A
// nested MAP, not a fixed-field struct, so a category the client has no chip for does not
// break the wire — the client reads `counts_by_bucket[bucket][cat] ?? 0` per chip.
export interface JudgeCategoryStats {
  counts_by_bucket: Record<string, Record<string, number>>;
}

export interface RunReview {
  id: string;
  target_run_id: string;
  verdict: ReviewVerdict;
  summary_md: string;
  judge_model: string;
  status: ReviewStatus;
  created_at: string;
  updated_at: string;
  recommendations: ReviewRecommendation[];
  filed_issues: FiledIssue[];
  // PRD #94: the caller's triage dispositions (coordinate-keyed) + the bucketed
  // per-review counts, both server-computed. The panel mirrors dispositions into a
  // dispByCoord map (like filedByCoord) and renders `triage` verbatim.
  dispositions: Disposition[];
  triage: TriageCounts;
  // PRD #69 M6: the judge run's OWN timing + token/cost usage, for the panel's
  // time/tokens/cost strip. Omitted (absent) when there is no judge-run detail; `usage`
  // is null for a pre-feature judge that posted no result frame (render NO strip, never a
  // fabricated 0). Duration is finished_at - started_at.
  judge_run?: {
    judge_run_id: string;
    claimed_at: string | null;
    started_at: string | null;
    finished_at: string | null;
    usage: RunUsage | null;
  };
}

// PendingJudge is the ACTIVE judge run for a target (PRD #119) — "a verdict is already
// coming". It is the fact `review: null` alone cannot express: an unjudged run whose
// auto-judge is already queued and one that was never judged at all look identical
// through the review field, and the panel used to offer a Run-judge button in both —
// a button whose only possible outcome in the first case is a 409 from the
// one-active-judge-per-target index. This says which of the two it is.
//
// `state` is a CLOSED union here because the server normalizes it with a total mapper
// (handler.pendingJudgeState): `queued` → "scheduled", every other status in the index's
// active set (claimed, running, awaiting_approval, and anything a future migration adds)
// → "running". The raw runs.status set is wider than these two and is allowed to grow;
// learning that is the server's job, not a client's, so nothing here should widen the
// union or default an unknown value. enqueued_at is the judge run's created_at.
export interface PendingJudge {
  state: "scheduled" | "running";
  enqueued_at: string;
}

// JudgeSkip is the recorded reason the AUTOMATIC judge of a run was skipped (issue #3257,
// apitypes.JudgeSkipDTO): the judge could not start. The reasons are no_usable_credential,
// credential_disabled, codex_pool_unavailable, provider_lane_unsupported (no longer recorded:
// older Claude and Codex rows are historical, since both judges now run on providers),
// provider_source_unusable and
// provider_model_unmapped. A third sibling key on
// the review envelope, always present and null when nothing was skipped; the server sets it
// only when `review` and `pending_judge` are both null (read precedence review > pending >
// skip). `harness` and `reason` are fixed server codes, typed as strings on purpose: the panel
// maps each KNOWN code to fixed copy and renders generic fixed copy for anything else, so a
// future code never reaches the page as raw text. `at` is when the skip was recorded.
export interface JudgeSkip {
  harness: string;
  reason: string;
  at: string;
}

// IssueDraft is the templated, human-editable draft for filing a forge issue from a
// recommendation (PRD #68 M2/M4). The body is server-rendered + sanitized (fenced/
// stripped/scanned), but the panel treats title/description as INERT text (never Markdown)
// like ProposalCard — the load-bearing controls re-run server-side at the POST. A blank
// default_repo_id means no default resolved (empty picker, mock state D); default_note is
// the picker hint / no-default reason; provenance names whose worker produced the text.
export interface IssueDraft {
  default_repo_id: string;
  title: string;
  description: string;
  labels: string[];
  provenance: string;
  default_note: string;
}

// ── Judge menu — cross-run recommendation backlog (PRD #98) ──────────────────
// The Judge page reads the caller's recommendations deduped by (category, target)
// across all their runs, and disposes a whole group in one call. Every free-text
// field below (rationale_preview, run_title, target) is UNTRUSTED judge/worker
// output, shipped as PLAIN TEXT and rendered as escaped React text (never Markdown /
// dangerouslySetInnerHTML) and stripped of Cc/Cf by lib/safeText (issue #124) — both
// guarantees are CLIENT-side, matching RunView's handling of the same fields.

// The ?bucket= filter matches the GROUP rollup, not a member. "all" is unfiltered;
// the other four are the #94 ladder's rungs. Default is "todo".
export type JudgeBacklogBucket =
  "todo" | "filed" | "done" | "dismissed" | "all";

// Disposition scope for the bulk fan-out (PRD #98 Decision 3). "open" (default) only
// touches members the ladder buckets as todo — a filed/settled member is left alone;
// "all" re-asserts across every member.
export type JudgeDispositionScope = "open" | "all";

// JudgeFiledIssueRef is the settled forge issue a single occurrence was filed as
// (PRD #98 M1). Present only on a settled link; absent for a never-filed or in-flight
// coordinate. Coordinate-free — the enclosing group carries (category, target).
export interface JudgeFiledIssueRef {
  issue_iid: number;
  issue_url: string;
  filed_at: string;
}

// JudgeOccurrence is one run's instance of a deduped recommendation (PRD #98
// Decision 2). Triage state stays PER-COORDINATE, so each occurrence carries its own
// bucket and its own filed link. rec_id + run_id are what the per-recommendation
// File-issue draft (#68) needs from the occurrence expander.
export interface JudgeOccurrence {
  run_id: string;
  run_title: string;
  review_id: string;
  rec_id: string;
  verdict: ReviewVerdict;
  confidence: "" | "low" | "medium" | "high";
  bucket: JudgeBacklogBucket;
  // judged_at is rv.updated_at, the review's last-judging time and the backlog sort key
  // (PRD #1183 M2): it lets the Judge page pick the newest open occurrence and compute the
  // stale-link warning. OPTIONAL on the wire type by rollout-skew precedent — the server
  // (non-omitempty) always sends it, but keeping it optional lets existing occurrence
  // literals in tests and mocks compile without it.
  judged_at?: string;
  // The disposition's PROVENANCE (PRD #98 Decision 6). Absent means a PERSON set it;
  // "issue_close" means the M6 poller sync did when the filed issue was closed. Both are
  // bucket "done", so the bucket alone cannot tell them apart and a client that ignores
  // this renders "I decided this was done" and "the system inferred it" identically — two
  // different claims, only one of them the user's.
  //
  // Typed as a literal union, not `string`: that is what makes `set_via === "issue_close"`
  // compiler-guarded here. (A raw string comparison would be the one client-side shape that
  // fails silently — see isBucket, the one site tsc does not guard.)
  //
  // NOTE this NARROWS HARDER THAN THE WIRE GUARANTEES. Go ships `SetVia string`, so a future
  // server-side provenance value is a state this type calls impossible. It fails safe — an
  // unrecognised value falls through to the plain chip (a bare "✓ Done" or "Dismissed")
  // rather than mis-labelling — but the guarantee lives in Go's SQL writers, not in this
  // declaration. The third value is "denied_cli" (issue #167): a system auto-dismissal of a
  // recommendation whose target names a credential-bearing CLI that policy permanently bars
  // (glab, gh, aws, az, …). The fourth is "admin" (PRD #1184 M4): a cross-user admin Mark done,
  // rendered "Done by an admin". Widen the union here when a further value is added server-side.
  set_via?: "issue_close" | "denied_cli" | "admin";
  filed_issue?: JudgeFiledIssueRef;
}

// JudgeRecommendationGroup is one (category, target) coordinate deduped across every
// run it recurs in (PRD #98 Decisions 1/2) — the Judge menu's row. open_count is the
// number of members whose bucket is todo; run_count is the DISTINCT run count ("seen
// in N runs", the frequency signal the backlog ranks by); bucket is the group rollup
// (todo whenever open_count >= 1, else the highest member rung).
export interface JudgeRecommendationGroup {
  category: RecommendationCategory;
  target: string;
  bucket: JudgeBacklogBucket;
  open_count: number;
  run_count: number;
  rationale_preview: string;
  occurrences: JudgeOccurrence[];
}

// JudgeBacklog is GET /api/me/judge/recommendations (PRD #98 M1). `bucket` echoes the
// applied filter and `run` the ?run= anchor (""" when absent). `triage` is the
// canonical GET /me/judge/stats aggregate — NEVER tallied from `groups` — so the page
// tabs and the nav badge cannot drift; it survives both filters and
// truncation. `truncated` says the hard row cap bit: when true a SURVIVING group's
// counts/rollup may be understated, so a truncated page is never authoritative.
export interface JudgeBacklog {
  bucket: JudgeBacklogBucket;
  run: string;
  groups: JudgeRecommendationGroup[];
  truncated: boolean;
  triage: TriageCounts;
}

// JudgeDispositionCoord is one requested (category, target) coordinate for the bulk
// fan-out. It is the caller's REQUEST — nothing here is written; the server writes off
// the resolved rows.
export interface JudgeDispositionCoord {
  category: RecommendationCategory;
  target: string;
}

// JudgeDispositionResult is the response to the bulk group disposition (PRD #98 M2).
// `updated` counts member (review_id, category, target) TRIPLES, so it can be LOWER
// than the recommendations a group visibly spans — "dismissed a group of 5, said 4"
// is correct, not a bug. `groups` are the acted-on coordinates RE-READ at bucket=all,
// so a group that just left To triage still returns with its new rollup and the row
// re-renders rather than vanishing. `truncated`: past the cap a settled coordinate can
// fall outside the read window and have NO group here — treat a missing group as
// UNKNOWN, not settled.
// `settled` names the members this call ACTUALLY wrote, as (run, rec) addresses for the
// per-recommendation disposition route. Undo MUST revert these and never a set the client
// computed itself: with scope=open, membership is decided server-side at write time, so a
// member settled since the page last loaded is "open" in the client's view and outside the
// action. Undoing from that stale view deletes dispositions the action never created — and
// for an M6 issue-close auto-done that is IRREVERSIBLE (close_synced_at is stamped and the
// poller is edge-triggered, so it never re-fires and the provenance is gone). `updated` is
// a bare count and cannot substitute: a count cannot say WHICH.
export interface JudgeSettledMember {
  run_id: string;
  rec_id: string;
}

export interface JudgeDispositionResult {
  updated: number;
  settled: JudgeSettledMember[];
  groups: JudgeRecommendationGroup[];
  truncated: boolean;
  triage: TriageCounts;
}

// ── Judge menu — admin "All users" aggregate (PRD #1184) ─────────────────────
// The admin-only cross-user view: every user's recommendations deduped by (category, target)
// with attribution HIDDEN. It mirrors the owner backlog's shape but the occurrence and group
// DTOs deliberately carry NO identifier — no run_id/run_title/review_id/rec_id, no owner/user
// id — because a run id/title names a run and a rec/review id is an address into one user's
// data (Success Criterion #2). What survives is how WIDESPREAD a coordinate is (a distinct
// user_count and run_count) and how SETTLED it is (bucket + provenance), never whose it is.

// JudgeScope is the Judge PAGE scope for an admin (PRD #1184 M4): "mine" is the owner backlog
// (/me/judge/*), "all" is the cross-user aggregate (/admin/judge/*). It is a SEPARATE concept
// from JudgeDispositionScope ("open" | "all"), which is the bulk fan-out's member scope — the
// two share the word "all" and nothing else, so they are distinct types.
export type JudgeScope = "mine" | "all";

// JudgeAdminOccurrence is one run's instance in the admin aggregate — the attribution-hidden
// cousin of JudgeOccurrence. No run_id/run_title/review_id/rec_id: an admin occurrence names no
// run, so the expander renders "A run, judged <time>" with a verdict + state chip and no link.
// `set_via` widens to include "admin" (a cross-user admin Mark done), rendered "Done by an
// admin". judged_at is always present on the wire; kept optional here by this file's convention
// for an always-present field.
export interface JudgeAdminOccurrence {
  judged_at?: string;
  verdict: ReviewVerdict;
  bucket: JudgeBacklogBucket;
  set_via?: "issue_close" | "denied_cli" | "admin";
}

// JudgeAdminGroup is one (category, target) coordinate deduped across EVERY user's runs. It
// adds `user_count` (the distinct owner count — the "K users" evidence chip) to the owner
// group's shape and carries attribution-hidden occurrences. The backlog ranks by user_count,
// then run_count, then open_count. rationale_preview is plain text rendered as escaped text
// (the no-raw-render guarantee is client-side), exactly like the owner group.
export interface JudgeAdminGroup {
  category: RecommendationCategory;
  target: string;
  bucket: JudgeBacklogBucket;
  open_count: number;
  run_count: number;
  user_count: number;
  rationale_preview: string;
  occurrences: JudgeAdminOccurrence[];
}

// JudgeAdminBacklog is GET /api/admin/judge/recommendations (PRD #1184 M1): the cross-user
// aggregate backlog. Like JudgeBacklog minus the `run` echo (there is no ?run= anchor on the
// admin path — an anchor names a run). `triage` is the canonical all-users tally from the
// separate stats query, never tallied from `groups`; `truncated` carries the same
// pre-grouping-cut caveat as the owner backlog.
export interface JudgeAdminBacklog {
  bucket: JudgeBacklogBucket;
  groups: JudgeAdminGroup[];
  truncated: boolean;
  triage: TriageCounts;
}

// JudgeAdminDispositionResult is the response to the admin cross-user Mark done / Undo (PRD
// #1184 M2). It is the attribution-hidden cousin of JudgeDispositionResult and carries NO
// `settled` list: the admin write has no run address (the fan-out spans every user's rows, and
// the admin Undo is BY COORDINATE, not by a (run, recommendation) pair). `updated` counts the
// coordinates actually written (an ON CONFLICT DO NOTHING skip does not count); `groups` are
// the affected coordinates re-read at bucket=all; `triage` is the recomputed all-users tally.
export interface JudgeAdminDispositionResult {
  updated: number;
  groups: JudgeAdminGroup[];
  truncated: boolean;
  triage: TriageCounts;
}

// ── Incidental Findings (PRD #333 M7) ────────────────────────────────────────
// The web mirror of the server DTOs in api/internal/apitypes/finding.go. These are
// hand-maintained interfaces whose JSON keys must match the Go `json:"…"` tags exactly.

// IncidentalFindingBucket is the GET /api/findings ?bucket= filter (D7). The default
// (`to_file`) is the backlog's reason to exist — what still needs filing.
export type IncidentalFindingBucket = "to_file" | "filed" | "done" | "dismissed" | "all";

// FindingOccurrence is one run's report of a finding coordinate (PRD #1183 M3): the finding
// twin of JudgeOccurrence. `run_title` and `reported_at` mirror the run's issue_title and the
// evidence row's created_at; `confidence` is the agent-supplied confidence string. All four keys
// are always present. `run_title` is agent-adjacent text — render it as escaped text through
// stripUnsafeChars, never markdown/HTML.
export interface FindingOccurrence {
  run_id: string;
  run_title: string;
  reported_at: string;
  confidence: string;
}

// IncidentalFinding is one (repo, location) coordinate in the per-repo Findings backlog,
// deduped across every run it recurs in (mirrors apitypes.IncidentalFindingDTO, D7).
//
// `disposition_id` is the coordinate's finding_dispositions.id — the ALWAYS-PRESENT id the
// bulk-dismiss (POST /findings/dismiss {ids}, PRD #1183 M3), bulk Mark done (POST /findings/done
// {ids}) and undo (DELETE /findings/{id}/disposition) endpoints key on (issue #1723). It is
// distinct from `finding_id`: a dismissed/done coordinate always has a disposition_id even when
// its evidence is gone, which is exactly why Mark done and undo key on it.
//
// `finding_id` is the latest evidence row's id — the id the file/dismiss actions drive on
// (M5). It is UNDEFINED (omitempty) on a filed/dismissed coordinate whose evidence rows were
// cascaded away with a deleted run (D12): the coordinate still appears (the read is
// disposition-driven) and `last_title` keeps it legible, but there is no evidence row to file
// or dismiss, so a nil finding_id means "no File/Dismiss from here" (Mark done still applies).
//
// `dismiss_reason` (wont_do | not_an_issue), `set_via` (issue_close on the sync's done; absent on
// a human Mark done, issue #1723), `evidence_preview` (the
// newest evidence row's description_md, plain text, capped) and `occurrences` (newest-first,
// capped at 20) are the PRD #1183 M3 additions — all OPTIONAL for api/web rollout skew. Like the
// judge's rationale_preview, `evidence_preview` and every occurrence's `run_title` MUST be
// rendered as escaped text through stripUnsafeChars, never markdown/HTML.
//
// `location`, `repo_path` and `last_title` are agent-authored, already-sanitised (inert at
// rest) — but like the judge's rationale_preview EVERY consumer renders them as escaped text
// through stripUnsafeChars, never markdown/HTML (issue #124 hardening).
export interface IncidentalFinding {
  // Always present on the wire, but kept OPTIONAL following this file's convention for an
  // always-present field (avoids forcing every mock/test object to add it, and covers api/web
  // rollout skew) — the same reason finding_id and the M3 additions below are optional.
  disposition_id?: string;
  finding_id?: string;
  group_operation_id?: string;
  location: string;
  repo_id: string;
  repo_path: string;
  status: string;
  last_title: string;
  seen_in_runs: number;
  dismiss_reason?: string;
  set_via?: string;
  filed_issue_iid?: number;
  // filed_issue_key is the issue tracker key ("ABC-12") of filed_issue_iid on a repo linked to
  // an issue tracker (PRD #4173 M6); absent on an unlinked repo.
  filed_issue_key?: string;
  // filed_issue_url is the stored forge URL a filed coordinate produced (stamped at settle
  // time). It is the DTO-carried source the backlog links "Filed #<iid>" through — present for a
  // backlog-loaded filed row too, not just one filed this session — and is undefined until
  // filed. Rendered as a link only when it is a real https URL.
  filed_issue_url?: string;
  resolved_at?: string;
  evidence_preview?: string;
  occurrences?: FindingOccurrence[];
}

// IncidentalFindingBacklog is GET /api/findings (D7/D8). `bucket`/`repo`/`run` echo the
// applied filters ("" when a filter is absent). `open_count` is the D8 nav-badge count that
// rides on this response meta (the judge pattern), scoped by the same ?repo= filter. `findings`
// is never null on the wire (an empty backlog encodes []).
export interface IncidentalFindingBacklog {
  bucket: string;
  repo: string;
  run: string;
  open_count: number;
  findings: IncidentalFinding[];
}

// IncidentalFindingIssueDraft is GET /api/findings/{id}/issue-draft (D4): the deterministic,
// human-editable draft. Every field is already inert; `labels` seed the editable selection
// (the server-mandated marker is added at file time, D5, never here).
export interface IncidentalFindingIssueDraft {
  title: string;
  description: string;
  location: string;
  labels: string[];
  provenance: string;
}

// IncidentalFindingFiledIssue is the real forge issue POST /api/findings/{id}/issue created
// (mirrors the handler's createdIssueDTO): only what the click produced.
export interface IncidentalFindingFiledIssue {
  iid: number;
  /** The issue tracker key of iid on a linked repo (PRD #4173 M6); absent otherwise. */
  issue_key?: string;
  web_url: string;
  title: string;
}

// Optional properties allow client omission; null also mirrors the Go request wire.
export interface FileFindingRequest {
  title?: string | null;
  description?: string | null;
  labels?: string[] | null;
  send_to_uzi?: boolean;
}

export interface FindingGroupFileRequest {
  ids: string[] | null;
  title?: string | null;
  description?: string | null;
  labels?: string[] | null;
  send_to_uzi?: boolean;
}

// IncidentalFindingFileResult is the POST /api/findings/{id}/issue response (M5): the created
// forge issue plus a non-empty `warning` when the issue WAS created but its local disposition
// could not settle (created-with-warning — a success, never a retry signal).
export interface IncidentalFindingFileResult {
  issue: IncidentalFindingFiledIssue;
  warning?: string;
}

// FindingGroupDraft is GET /api/findings/issue-draft?ids=... (issue #1724): the deterministic,
// human-editable draft for filing several findings of ONE repo as one issue. `disposition_ids`
// echoes the deduped selection in the order the server composed the draft.
export interface FindingGroupDraft {
  repo_id: string;
  disposition_ids: string[];
  title: string;
  description: string;
  labels: string[];
}

// FindingGroupFileResult is the POST /api/findings/issue response (issue #1724). 201 carries
// `issue` (phase settled or a settled-with-warning); 202 omits it when the forge outcome is
// uncertain or stopped, and `warning` then says to inspect the forge before releasing this operation.
export interface FindingGroupFileResult {
  operation_id: string;
  disposition_ids: string[];
  phase: string;
  issue?: IncidentalFindingFiledIssue;
  warning?: string;
}

// RunMessage is one persisted, seq-numbered event in a run's stream.
export interface RunMessage {
  seq: number;
  kind: string;
  agent: string | null;
  // agent_instance is the subagent INVOCATION id (the SDK's per-frame
  // parent_tool_use_id, PRD #99), agent_label the task description that
  // invocation was given. Both null when the frame carried no
  // `parent_tool_use_id` — the orchestrator's own turns, infra frames, and every
  // pre-migration message. NOT the same as `agent === "lead"`: a repo may ship an
  // agent NAMED lead, which is a real subagent and does carry an id.
  // Consumers fall back to `agent`.
  agent_instance: string | null;
  agent_label: string | null;
  payload: unknown;
  created_at: string;
  // payload_truncated is true only when a ?payload_max= trim actually removed bytes
  // from this message's payload (PRD #1137). Absent on every untrimmed message; the
  // web SPA never sends payload_max, so it never sees this key.
  payload_truncated?: boolean;
}

/** PRD #88 adds "answer": the reply to an ask_user question. Unlike every other kind
 *  its body is JSON — `{ question_id, answers }` — because an answer has to name the
 *  question it answers; the api rejects one that names a question which is no longer
 *  open, and one submitted while the run is not parked at all. */
export type RunInputKind =
  | "follow_up"
  | "approve_plan"
  | "reject_plan"
  | "revise_plan"
  | "cancel"
  /** Server-side milestone ceiling; body is the completed milestone count. */
  | "scope"
  | "answer"
  /** PRD #1190: an owner's pause request (`pause`, body = the mode "milestone"|"now")
   *  and its withdrawal (`pause_cancel`), both POSTed to /runs/{id}/inputs. `resume` is
   *  NOT a kind here — resume is the widened POST /runs/{id}/resume-now endpoint (D14),
   *  so there is exactly one resume mechanism. */
  | "pause"
  | "pause_cancel"
  /** PRD #1189: an owner's wall-clock extension (`extend`, body = whole seconds), POSTed to
   *  /runs/{id}/inputs like `scope`. Server-only (drained by the sweep/health arm and the
   *  worker's served wall, never routed to the worker's steering channel), owner-gated, and
   *  refused with 409 on a kind/state that never times out. */
  | "extend";

// SteerInput is one steer-queue entry (PRD #95, extended by PRD #634), from
// GET /api/runs/{id}/inputs. `kind` is "follow_up" or "scope" (an operator
// scope-ceiling directive). Delivery status is derived client-side per kind:
//   - a follow_up derives its state from its receipt timestamps (consumed_at null ⇒
//     Queued; set ⇒ Received; applied_at set ⇒ Routed; included_at set ⇒ Included in a
//     prompt) and its disposition is always null;
//   - a scope row is NEVER consumed (consumed_at always null); its state lives
//     ENTIRELY in disposition ("applied" | "declined" | "superseded" | null pending).
// body is nullable to match the wire, though every entry carries one in practice.
export interface SteerInput {
  id: number;
  body: string | null;
  created_at: string;
  // When the worker received the input (Received). Null while it is still Queued.
  consumed_at: string | null;
  // When steering routed the input (Routed); null until then.
  applied_at: string | null;
  // When the turn carrying the input reached the model (Included in a prompt); null until then.
  // Only meaningful when inclusion_reported is true.
  included_at: string | null;
  // True when the receiving worker reports prompt inclusion. False for legacy rows and old
  // workers, where a null included_at means "cannot say", not "left out".
  inclusion_reported: boolean;
  // "follow_up" | "scope" (PRD #634). Scope rows carry disposition; follow_up
  // rows derive their state from the receipt timestamps (disposition always null).
  kind: string;
  // For a scope row: "applied" | "declined" | "superseded" | null (pending).
  // Always null for a follow_up row.
  disposition: string | null;
}

// AgentSource is which roster a run's subagents come from (PRD #37): the repo's
// own agent folder (.claude/agents/ or .codex/agents/), or the user's uzi templates. The lead orchestrator is
// always uzi's builtin and is never selectable.
export type AgentSource = "repo" | "own";
export type AgentSourceRequestedBasis = "explicit" | "repo_default";

// RepoAgent is one agent the worker detected in the cloned repo's .claude/agents/
// or .codex/agents/
// (PRD #37): names + descriptions ONLY (the prompt bodies never leave the worker).
// These are REPO-SUPPLIED, untrusted text — the plan gate renders them as plain
// JSX, never through <Markdown>, so an attacker-authored link can't be clickable
// inside the approval panel.
export interface RepoAgent {
  name: string;
  description: string;
  /** The folder the worker read the roster from; all elements of one roster share it.
   *  Absent for a pre-feature run or when the worker/api pair did not negotiate the
   *  feature: absent means ".claude/agents". Never set on `own_agents`. */
  folder?: ".claude/agents" | ".codex/agents";
}

// AgentSelectionInput is the plan-gate agent choice submitted with approve_plan
// (PRD #37). The server validates it against the run's real roster and writes its
// own canonical body; the client never composes the worker-bound body itself.
export interface AgentSelectionInput {
  source: AgentSource;
  exclusions: string[];
}

// WsEvent is a live frame from /api/ws. A "message" carries a persisted message
// (rendered directly, deduped by seq); "state" signals a status change, "health" a
// run-health flag change (PRD #47), and "input" a steer-queue change (PRD #95). For
// "state", "health", and "input" the client re-reads over REST — WS is never the
// source of truth, so the (owner-gated) flag reason / steer text never rides the
// socket. The "input" frame is data-less and a FAST-PATH only: the queue also
// reconciles by REST refetch (mount/reconnect/state/health), so a dropped frame
// self-heals — its handling lands in M3.
export interface WsEvent {
  // "refresh" (PRD #3244) is data-less like "health": a stored lead-config row changed, so re-read.
  type: "message" | "state" | "health" | "input" | "refresh";
  seq?: number;
  kind?: string;
  agent?: string | null;
  // PRD #99: the live frame carries the lane identity itself — useRunStream
  // builds its RunMessage straight from the frame with no REST re-read, so a
  // subagent message can only land in the right lane if the frame says which
  // invocation produced it. Omitted (not "") when absent, exactly like `agent`.
  agent_instance?: string | null;
  agent_label?: string | null;
  payload?: unknown;
  created_at?: string;
  status?: string;
}

// ── Chat (PRD #39) — PROVISIONAL wire shapes ────────────────────────────────
// Chat rides the run machinery: a conversation IS a run row (runs.kind='chat'),
// so its LIVE VIEW reuses the existing stream verbatim — pass a Chat.id to
// getRun / getRunMessages / createRunSocket. Only the conversation-level verbs
// below (create/list/message/end/continue and the two proposal actions) are new.
// These types + the seven realApi methods mirror the PRD #39 endpoint contracts
// reconciled to M1's landed wire (Phase 3, per the wire catalog).

// A chat conversation's lifecycle reuses the run state machine
// (queued → claimed → running → … → completed/failed/cancelled); a terminal chat
// is an ended conversation (Continue starts a fresh one, Decision 11).
export type ChatStatus = RunStatus;

// Chat is the unified CLIENT VIEW of a conversation the page components consume.
// The API returns two shapes: GET /api/chats returns this shape per item (plus a
// max_turns envelope constant); POST /api/chats and .../continue return a full
// runDTO under `run`. `chatFromRun` (lib/chat.ts) maps a runDTO into this view, so
// the components never branch on which endpoint produced it. Note: max_turns is
// NOT here — it is an instance constant carried on the list envelope.
export interface Chat {
  // The chat run id. This is what the streaming machinery keys on.
  id: string;
  // First-message-derived conversation title; null until the worker derives one.
  title: string | null;
  status: ChatStatus;
  // Server-counted user turns (persisted follow_ups incl. the seeded first
  // message) — preferred over the stream-derived count for the turn-cap gate.
  turn_count: number;
  // Set when this chat continues an ended one (Decision 11); null otherwise.
  resume_of_run_id: string | null;
  // Newest message time — drives list ordering + the "last activity" label; null
  // before the worker emits one.
  last_message_at: string | null;
  created_at: string;
  updated_at: string;
}

// ChatListResponse is the GET /api/chats envelope: the conversations plus the
// instance-wide turn cap (a constant, not per-chat).
export interface ChatListResponse {
  chats: Chat[];
  max_turns: number;
}

// CreatedIssue is the confirm response (200 {issue}): the real forge issue the
// human's Create click produced. The card renders its link (https-guarded).
export interface CreatedIssue {
  iid: number;
  /** The issue tracker key of iid on a linked repo (PRD #4173 M6); absent otherwise. */
  issue_key?: string;
  web_url: string;
  title: string;
}

export type ProposalStatus = "pending" | "confirmed" | "dismissed";

// IssueProposal is the payload of a `proposal`-kind run message (Decision 8): the
// chat agent's issue draft. Its title/description/labels are MODEL-authored and
// untrusted, so the card renders them as plain inert text (never Markdown, no
// clickable model links). The forge write happens only on the human's Create
// click; the created-issue link comes from the confirm response (CreatedIssue),
// NOT from this payload. The internal repo_id UUID is intentionally absent: the
// worker only handles the human-readable repo_path (Decision 7), which is what the
// card shows, and repo_path is worker-computed at emit time, so it is optional here.
export interface IssueProposal {
  id: string;
  run_id: string;
  // Worker-computed display path; absent when the worker could not resolve it.
  repo_path?: string;
  title: string;
  description: string;
  labels: string[];
  status: ProposalStatus;
  created_at: string;
}

// RunRequest is the payload of a `run_request`-kind run message (PRD #191 M5): the
// chat agent's REQUEST to start a run on an existing issue. repo_path/issue_iid are
// what the human confirms; title is a model-authored (untrusted) hint shown inert.
// Nothing is started until the human's Start click, which re-resolves and re-reads
// everything server-side (gated exactly as the board start button).
export interface RunRequest {
  repo_path: string;
  issue_iid: number;
  title?: string;
}

// CancelRequest is the payload of a `cancel_request`-kind run message (PRD #322): the
// chat agent's REQUEST to cancel a live run. run_id is UNTRUSTED and re-resolved
// server-side; nothing is cancelled until the human's Cancel click.
export interface CancelRequest {
  run_id: string;
}

// SteerRequest is the payload of a `steer_request`-kind run message (PRD #322): the
// chat agent's PROPOSED follow-up to steer a live issue run. run_id + message are
// untrusted; nothing is sent until the human reviews/edits the message and clicks Send,
// which routes to SubmitInput(follow_up) server-side.
export interface SteerRequest {
  run_id: string;
  message: string;
}

// RunSocketLike is the exact socket surface useRunStream drives — satisfied by
// a real WebSocket and by the timer-driven MockRunSocket.
export interface RunSocketLike {
  onopen: (() => void) | null;
  onmessage: ((ev: { data: string }) => void) | null;
  onclose: (() => void) | null;
  onerror: (() => void) | null;
  close(): void;
}

// ── Forge views (PRD #1255): open pulls + CI runs, read-through the api ──────────
// Every string field here is FORGE-AUTHORED UNTRUSTED text (titles, branch/check/job
// names, logins, descriptions, URLs) — sanitize before rendering. Times are RFC3339
// strings. checks/reviews/jobs/steps are never null on the wire (the api normalizes an
// empty forge result to []), which is why the contract test exempts them from the
// zero-fixture null check even though json.Marshal of the zero Go struct emits null.

// Pull is one open PR/MR on the `pulls` list. conflicts is a tri-state (null = the
// forge has not computed mergeability yet). run_id is the newest uzi run that opened
// this PR (the `↳ run` link), null when none.
export interface Pull {
  iid: number;
  title: string;
  author: string;
  source_branch: string;
  target_branch: string;
  head_sha: string;
  draft: boolean;
  conflicts: boolean | null;
  review_decision: string;
  web_url: string;
  additions: number;
  deletions: number;
  commits: number;
  created_at: string;
  updated_at: string;
  run_id: string | null;
}

// Check is one status/check for a PR's head sha. status is the run phase
// (queued/in_progress/completed); conclusion is meaningful once completed and "" while
// running. source is the reporting app slug or "status" for a commit-status surface.
export interface Check {
  name: string;
  status: string;
  conclusion: string;
  description: string;
  web_url: string;
  started_at: string;
  completed_at: string;
  source: string;
}

// PullReview is one per-reviewer review. state is the RAW forge review state
// (approved/changes_requested/commented/dismissed/… — forge-specific vocabulary), except
// that a review Forgejo flags as dismissed reads DISMISSED.
export interface PullReview {
  author: string;
  state: string;
  submitted_at: string;
}

// MergeState is the PR's merge readiness. conflicts is the tri-state (null = unknown).
// mergeable_state is the raw coarse forge state (may be ""). blocked_reason is derived
// by the api (conflicts / changes requested / checks failing / waiting on checks / "").
export interface MergeState {
  conflicts: boolean | null;
  mergeable_state: string;
  blocked_reason: string;
  required_checks_passed: boolean;
}

// PullDetail is the PR drill-in: the Pull scalars plus the head sha's checks, the
// per-reviewer reviews, and the derived merge state.
export interface PullDetail extends Pull {
  checks: Check[];
  reviews: PullReview[];
  merge: MergeState;
}

// CIRun is one CI run on the `ci` list (a GitHub Actions run, a GitLab pipeline, or a
// Forgejo Actions run). status is the run phase and conclusion the terminal outcome
// where the forge splits them (GitHub); GitLab/Forgejo fold everything into status and
// leave conclusion "". jobs_done/jobs_total are best-effort (0 unless filled for a
// running row).
export interface CIRun {
  id: number;
  name: string;
  number: number;
  event: string;
  branch: string;
  sha: string;
  status: string;
  conclusion: string;
  title: string;
  actor: string;
  web_url: string;
  created_at: string;
  updated_at: string;
  started_at: string;
  jobs_done: number;
  jobs_total: number;
}

// CIStep is one step of a CI job (GitHub Actions only; GitLab/Forgejo jobs have no
// steps). number is the 1-based step index.
export interface CIStep {
  name: string;
  status: string;
  conclusion: string;
  number: number;
  started_at: string;
  completed_at: string;
}

// CIJob is one job of a CI run with its steps (steps is [] on GitLab/Forgejo).
export interface CIJob {
  id: number;
  name: string;
  status: string;
  conclusion: string;
  web_url: string;
  started_at: string;
  finished_at: string;
  steps: CIStep[];
}

// CIRunDetail is the CI-run drill-in: the CIRun scalars plus the run's jobs. unsupported
// is a non-empty sentence only when the forge version lacks the Actions endpoint (jobs
// is then empty and the sentence is shown instead of an error).
export interface CIRunDetail extends CIRun {
  jobs: CIJob[];
  unsupported: string;
}

// ── Durable run recovery (PRD #1296 M1) ───────────────────────────────────────
// The owner-facing recovery metadata the run page and `uzi run export` render. Raw
// archive bytes never appear here (D6) — only metadata. The Go source is
// api/internal/apitypes/recovery.go; the api-contract fixtures pin the two in lockstep.

// RecoveryArchive is one owner-visible capture's metadata. Optional fields are absent
// until the capture reaches the relevant lifecycle stage: attempted_head_sha (H') is
// absent when no publish was attempted; byte_size/checksum are absent until the manifest
// is bound; expires_at is absent until the artifact is available.
export interface RecoveryPrerequisiteClosure {
  state: string;
  reason?: string;
  pin_ref: string;
  pin_tip?: string;
  absence_unconfirmed: boolean;
  cleanup_exhausted: boolean;
  updated_at: string;
}

export interface RecoveryArchive {
  prerequisite_closure?: RecoveryPrerequisiteClosure;
  id: string;
  run_id: string;
  hold_id: string;
  state: string;
  source_sha: string;
  attempted_head_sha?: string;
  byte_size?: number;
  checksum?: string;
  reason?: string;
  prerequisite_shas?: string[];
  created_at: string;
  expires_at?: string;
}

// RecoveryArchiveStateCounts is the closed per-state capture tally on a run's recovery
// summary. Every state key is always present.
export interface RecoveryArchiveStateCounts {
  preparing: number;
  uploading: number;
  available: number;
  needs_action: number;
  expired: number;
  discarded: number;
}

// RecoveryArchiveSummary is the per-run recovery aggregate M5 renders WITHOUT gating on
// archives.length: supported is true iff recovery was ever armed for the run (its absence
// is the legacy/unsupported case, surfaced as legacy); has_open_hold is the pending signal.
// archives is ALWAYS an array on the wire (the summary endpoint returns [] for a run with
// none), so it is typed never-null — the nil-slice zero fixture is exempted in the contract
// test, the same as CIRunDetail.jobs.
export interface RecoveryArchiveSummary {
  supported: boolean;
  legacy: boolean;
  has_open_hold: boolean;
  counts: RecoveryArchiveStateCounts;
  archives: RecoveryArchive[];
  /** True only on an admin run debug read of another user's run (issue #4198); omitted otherwise. */
  admin_debug_read?: boolean;
}

// ── Owner-facing custody holds (PRD #1349 M1) ─────────────────────────────────
// The owner-visible custody-hold surface the Workers view and `uzi run recovery` render.
// The Go source is api/internal/apitypes/recovery.go; the api-contract fixtures pin the two
// in lockstep. Raw provenance (original_worker_identity) never appears here (D7) — only the
// opaque worker_id and a bounded worker_name.

// RecoveryCustodyHold is one owner-visible custody hold. attention is a SERVER-DERIVED
// action/attention state DISTINCT from state (its vocabulary: active | capturing |
// archive_ready | needs_action | source_only | released | discarded); M4/M5 compute it and
// M1 leaves it "". worker_name/capture_state are absent when empty; released_at is absent
// while the hold is open. has_available_capture is true when a ready archive covers the hold.
// checkpoint_ref/checkpoint_tip/checkpoint_state (PRD #1810) name where the run's retained
// checkpoint lives on origin: the branch checkpoint ref, or refs/uzi-recovery/<run id> once
// superseded; all three are absent when the run has no live retention record.
export interface RecoveryCustodyHold {
  // Publication proof is independent of capture coverage and physical retirement.
  // Older servers omit both fields.
  completed_publication_receipt?: {
    hold_id: string;
    run_id: string;
    owner_id: string;
    worker_id: string;
    generation: number;
    final_head: string;
    repo_id: string;
    connection_id: string;
    project_id: number;
    forge_type: string;
    base_url: string;
    branch: string;
    mr_iid: number | null;
    observed_branch_head: string;
  };
  completed_publication_reason?: string;
  inventory_guarded: boolean;
  final_receipt?: { kind: string; capture_id?: string; publication_id?: string; source_sha?: string; coverage_digest: string };
  terminal_record_rejection?: string;
  id: string;
  run_id: string;
  generation: number;
  state: string;
  attention: string;
  worker_id: string;
  worker_name?: string;
  has_available_capture: boolean;
  capture_state?: string;
  created_at: string;
  updated_at: string;
  released_at?: string;
  checkpoint_ref?: string;
  checkpoint_tip?: string;
  checkpoint_state?: string;
  // Issue #2545: a hold released by held publication names its publication and forge ref.
  final_publication_id?: string;
  held_ref?: string;
  // Server-derived admission membership of an OPEN hold (issue #2970). Absent means the
  // server did not report it (older server, or a non-open hold); absent is never false.
  counts_toward_admission?: boolean;
  // Why the server counts or excludes the hold; a closed vocabulary rendered through
  // admissionReasonLabel, never raw.
  admission_reason?: string;
}

// RecoveryCustodyAggregate is the owner-level custody summary the Overview Held work card and the
// one-per-episode Slack DM read. Counts are numeric (0 is meaningful).
// admission_counted_holds is optional for compatibility with older servers.
export interface RecoveryCustodyAggregate {
  open_holds: number;
  admission_counted_holds?: number;
  custody_hold_limit: number;
  decision_needed: number;
  blocked_runs: number;
  // #4628: how many admission units are fresh-resume reservations rather than holds; the
  // per-hold counted flags plus this sum to admission_counted_holds. Optional for older servers.
  fresh_reserved_units?: number;
}

// HeldPublication is one held-work publication of a failed run (issue #2545), mirroring
// apitypes.HeldPublicationDTO. state is a server enum (prepared, invoked, created,
// create_unknown, refused, acknowledged, delete_unknown, deleted, abandoned); treat an
// unknown value as opaque. Every optional field is omitted by the server when unset.
export interface HeldPublication {
  id: string;
  run_id: string;
  generation: number;
  ref: string;
  tip: string;
  state: string;
  created_at: string;
  ref_created_at?: string;
  acknowledged_at?: string;
  expires_at?: string;
  owner_expired_at?: string;
  deleted_at?: string;
  last_error?: string;
  refusal_reason?: string;
}

// HeldPublications is the owner GET /api/runs/{id}/held-publications response, also served to
// an admin_ro token on another user's run as an audited admin debug read (admin_debug_read).
// publications is always an array on the wire, never null.
export interface HeldPublications {
  publications: HeldPublication[];
  /** True only on an admin run debug read of another user's run (issue #4198); absent otherwise. */
  admin_debug_read?: boolean;
}

// RecoveryCustodyHolds is the owner GET /api/recovery/holds response (M5 populates the
// endpoint; the shape is frozen in M1). holds is ALWAYS an array on the wire, never null.
export interface RecoveryCustodyHolds {
  aggregate: RecoveryCustodyAggregate;
  holds: RecoveryCustodyHold[];
  /** Whose holds these are; present only when the request named ?user= or ?run= (admin run debug). */
  owner_id?: string;
}

/** Explicit owner consent; null binds legacy runs with no completion contract. */
export interface MilestoneResetOptions {
  reconciliation: {
    mode: "reset";
    reason: string;
    expected_completion_revision: number | null;
  };
  expected_reset_state_digest: string;
}

/** Issue #3607: the owner resume modes a Codex policy hold can offer (policy_hold.resume_modes). */
export type PolicyHoldResumeMode = "preserve" | "fresh_from_saved_work" | "fresh_one_claim";

/** Issue #3607: the POST /api/runs/{id}/resume-now body for a Codex policy hold. The other
 * holds keep posting no body. expected_episode_id is policy_hold.outcome_id, so a hold that
 * changed under the owner 409s instead of resuming the wrong episode; guidance is optional,
 * at most 16,000 UTF-8 bytes, and never contains NUL. */
export interface PolicyHoldResumeRequest {
  mode: PolicyHoldResumeMode;
  expected_episode_id: string;
  guidance?: string;
}

/** replay:true means this exact request was already applied (a lost response). */
export interface PolicyHoldResumeResponse {
  run: Run;
  replay?: true;
}

// ── Fresh resume (issue #4628) ────────────────────────────────────────────────
// The Go source is api/internal/apitypes/fresh_resume.go. GET /api/runs/{id}/fresh-resume answers
// 200 for every status; only "available" carries a selection token.
export type FreshResumeStatus =
  | "available" | "disabled" | "no_destination" | "custody_limit" | "no_evidence" | "expired"
  | "unbound" | "prereq_unproven" | "ambiguous" | "in_progress" | "ineligible";

export interface FreshResumePreview {
  status: FreshResumeStatus;
  selection_token?: string;
  /** The claim generation the evidence was saved under (Ge). */
  evidence_generation?: number;
  /** The run's latest claim generation. */
  claim_generation?: number;
  kind?: "capture" | "checkpoint_ref";
  capture_id?: string;
  checkpoint_ref?: string;
  sha?: string;
  /** Generations after the evidence's that saved nothing; never null on the wire. */
  uncovered_generations: number[];
  notes: string[];
}

export interface FreshResumeStartRequest {
  selection_token: string;
  /** Client-generated UUID, one per confirm action. */
  request_id: string;
}

export interface FreshResumeStart {
  id: string;
  run_id: string;
  request_id: string;
  state: string;
  replay: boolean;
  evidence_generation: number;
  kind: string;
  capture_id?: string;
  checkpoint_ref?: string;
  sha: string;
  admission_deadline: string;
}

// ── Scoped usage analytics (issue #4684) ─────────────────────────────────────
// Mirrors api/internal/apitypes/analytics.go: GET /api/analytics/{options,spend} and
// GET /api/admin/analytics/{options,spend}. Timestamps are UTC RFC 3339 strings. Dollar
// amounts are numbers (a recorded-spend figure, not a bill). A rate or ratio that is null
// always travels with a reason. Slices are never null on the real wire (the handler emits
// []), even though the recorded zero fixtures carry null for them.

export interface AnalyticsScopeDTO {
  /** "owner" (the caller's own runs) or "admin". */
  route: string;
  /** "all" on an admin response spanning every user, else a user id. */
  user: string;
}

export interface AnalyticsBucketDTO {
  label: string;
  start: string;
  end: string;
  partial: boolean;
}

export interface AnalyticsRollingDTO {
  start: string;
  end: string;
  partial: boolean;
}

export interface AnalyticsEnvelopeDTO {
  scope: AnalyticsScopeDTO;
  generated_at: string;
  /** 7d, 30d, 90d or all. */
  window: string;
  timezone: string;
  from: string;
  to: string;
  /** Absent for window=all. */
  previous_from?: string;
  previous_to?: string;
  /** Null when the scope has no matching run. */
  history_start: string | null;
  /** 1 for day buckets; 7 times the week count for window=all. */
  bucket_width_days: number;
  buckets: AnalyticsBucketDTO[];
  rolling: AnalyticsRollingDTO[];
}

export interface AnalyticsRepoOptionDTO {
  id: string;
  path: string;
}

export interface AnalyticsRepoOptionsDTO {
  items: AnalyticsRepoOptionDTO[];
  truncated: boolean;
}

export interface AnalyticsUserOptionDTO {
  id: string;
  email: string;
}

export interface AnalyticsUserOptionsDTO {
  items: AnalyticsUserOptionDTO[];
  truncated: boolean;
}

export interface AnalyticsOptionsDTO {
  scope: AnalyticsScopeDTO;
  generated_at: string;
  /** "all" for an admin response spanning every user, else the user id. */
  selected_user: string;
  repos: AnalyticsRepoOptionsDTO;
  /** Null with users_reason "not_applicable" on the owner route. */
  users: AnalyticsUserOptionsDTO | null;
  users_reason: string | null;
  windows: string[];
  kinds: string[];
  harnesses: string[];
  splits: string[];
  breakdowns: string[];
}

export interface AnalyticsDisclosureDTO {
  metered: number;
  subscription: number;
  unreported: number;
  missing: number;
  incomplete: boolean;
}

export interface AnalyticsCoverageDTO {
  metered: number;
  applicable: number;
  /** Null with a reason for an empty population. */
  value: number | null;
  reason: string | null;
}

export interface AnalyticsSpendBlockDTO {
  cost_usd: number;
  input_tokens: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
  output_tokens: number;
  runs: number;
  disclosure: AnalyticsDisclosureDTO;
  coverage: AnalyticsCoverageDTO;
}

export interface AnalyticsSpendCellDTO extends AnalyticsSpendBlockDTO {
  index: number;
}

export interface AnalyticsSpendTotalsDTO {
  current: AnalyticsSpendBlockDTO;
  /** Absent for window=all. */
  previous?: AnalyticsSpendBlockDTO;
}

export interface AnalyticsSplitGroupDTO {
  rank: number;
  is_other: boolean;
  key: string | null;
  label: string | null;
  id: string | null;
  totals: AnalyticsSpendBlockDTO;
  buckets: AnalyticsSpendCellDTO[];
}

export interface AnalyticsSplitDTO {
  dimension: string;
  non_additive: boolean;
  groups: AnalyticsSplitGroupDTO[];
}

export interface AnalyticsRatioDTO {
  numerator_usd: number;
  denominator: number;
  value: number | null;
  reason: string | null;
  disclosure: AnalyticsDisclosureDTO;
}

export interface AnalyticsRatioCellDTO extends AnalyticsRatioDTO {
  index: number;
}

export interface AnalyticsRatioPanelDTO {
  current: AnalyticsRatioDTO;
  /** Absent for window=all. */
  previous?: AnalyticsRatioDTO;
  buckets: AnalyticsRatioCellDTO[];
  rolling: AnalyticsRatioCellDTO[];
}

export interface AnalyticsCacheReadDTO {
  cache_read_tokens: number;
  input_tokens: number;
  cache_creation_tokens: number;
  denominator: number;
  value: number | null;
  reason: string | null;
  disclosure: AnalyticsDisclosureDTO;
}

export interface AnalyticsTopRunDTO {
  run_id: string;
  kind: string;
  harness: string;
  run_status: string;
  usage_status: string;
  primary_model: string;
  created_at: string;
  cost_usd: number;
  input_tokens: number;
  cache_read_tokens: number;
  cache_creation_tokens: number;
  output_tokens: number;
  /** The repo id, "no_repo" or "inaccessible_repo". */
  repo_key: string;
  repo_id: string | null;
  repo_path: string | null;
  /**
   * Null = withheld (inaccessible_repo: all three; no_repo: the numbers) or none recorded.
   * The internal issue number; links go through the issue-key/URL contract.
   */
  issue_iid: number | null;
  /** The run's stored title, untruncated ("" when stored empty). Render as plain text. */
  issue_title: string | null;
  /** The run's MR number; null for an unbound CI fix or when withheld. */
  mr_iid: number | null;
  user_id: string;
  user_email: string;
}

export interface AnalyticsNullableNumberDTO {
  value: number | null;
  reason: string | null;
}

export interface AnalyticsOutcomesDTO {
  completed: number;
  cancelled: number;
  plan_rejected: number;
  base_diverged: number;
  failed: number;
}

export interface AnalyticsBreakdownRowDTO extends AnalyticsSpendBlockDTO {
  rank: number;
  is_other: boolean;
  key: string | null;
  label: string | null;
  id: string | null;
  finished: number;
  outcomes: AnalyticsOutcomesDTO;
  failure_rate: AnalyticsNullableNumberDTO;
  completion_ratio: AnalyticsNullableNumberDTO;
  cost_share: AnalyticsNullableNumberDTO;
  elapsed_p50_seconds: AnalyticsNullableNumberDTO;
  elapsed_p90_seconds: AnalyticsNullableNumberDTO;
  merged_prs: number;
}

export interface AnalyticsBreakdownDTO {
  dimension: string;
  rows: AnalyticsBreakdownRowDTO[];
}

/**
 * One series of one bucket (issue #4892): value is null exactly when reason is set ("not_recorded" or
 * "retention_trimmed"). coverage is one of "complete" (complete within the known recording
 * boundaries), "partial" (the bucket holds history_start or, for closes, the retention horizon),
 * "pre_tracking" (the bucket ends at or before history_start, so it can be an undercount),
 * "retention_trimmed" (a close bucket wholly before the retention horizon) or "not_recorded" (no PR in
 * scope has a history head).
 */
export interface AnalyticsPROutcomeCountDTO {
  value: number | null;
  reason: string | null;
  coverage: string;
}

/** One bucket of PR outcomes, aligned with the envelope buckets by index. */
export interface AnalyticsPROutcomeBucketDTO {
  index: number;
  /** PRs whose first merge is dated in the bucket. */
  merged: AnalyticsPROutcomeCountDTO;
  /** PRs with at least one close in the bucket. */
  closed: AnalyticsPROutcomeCountDTO;
}

/** A counted total split by where the event time came from. */
export interface AnalyticsPRTimeSourcesDTO {
  provider: number;
  observation_fallback: number;
}

/** Observation-only bootstrap events excluded from the series (their time is when watching started). */
export interface AnalyticsPRBootstrapWithoutTimeDTO {
  merged: number;
  closed: number;
}

/**
 * PR merge and close history of a window (issue #4892). Absent on a stored all-time document built
 * before the upgrade: that means "not yet computed", never zero. limitations is the closed set of
 * coverage limit codes and always names retention_policy_history_unknown.
 */
export interface AnalyticsPROutcomesDTO {
  /** First observation over the PRs in scope; null when none has a history head. */
  history_start: string | null;
  /** The later of history_start and the retention horizon; null when history_start is null. */
  closed_start: string | null;
  buckets: AnalyticsPROutcomeBucketDTO[];
  merged_time_sources: AnalyticsPRTimeSourcesDTO;
  closed_time_sources: AnalyticsPRTimeSourcesDTO;
  bootstrap_without_time: AnalyticsPRBootstrapWithoutTimeDTO;
  limitations: string[];
}

export interface AnalyticsSpendDTO extends AnalyticsEnvelopeDTO {
  /** "all" for an admin response spanning every user, else the user id. */
  selected_user: string;
  untracked_chat_runs: number;
  totals: AnalyticsSpendTotalsDTO;
  /** series[i] is the ungrouped spend of buckets[i]. */
  series: AnalyticsSpendCellDTO[];
  split: AnalyticsSplitDTO;
  cost_per_completed_run: AnalyticsRatioPanelDTO;
  cost_per_merged_pr: AnalyticsRatioPanelDTO;
  cache_read: AnalyticsCacheReadDTO;
  top_runs: AnalyticsTopRunDTO[];
  breakdown: AnalyticsBreakdownDTO;
  /** PR merge and close history of the window; absent in a stored document built before the upgrade. */
  pr_outcomes?: AnalyticsPROutcomesDTO;
}

/** Snapshot metadata of a stored admin all-users all-time document (Spend #4771; Reliability, Capacity, Quality and Flow #4837). */
export interface AnalyticsSnapshotMetaDTO {
  /** When the build that produced the document took its snapshot (RFC 3339). */
  generated_at: string;
  /** True once the document is older than twice the configured build interval. */
  stale: boolean;
}

/** The admin all-users all-time Spend response: the live Spend body plus a snapshot member. */
export type AnalyticsSpendSnapshotDTO = AnalyticsSpendDTO & { snapshot: AnalyticsSnapshotMetaDTO };

// ── Reliability analytics (issue #4685) ──────────────────────────────────────
// Mirrors the Reliability types of api/internal/apitypes/analytics.go: GET
// /api/analytics/reliability and GET /api/admin/analytics/reliability. It reuses the envelope,
// outcome classes and nullable number above. A failure rate is failed / finished; a breakdown
// row or rolling point over fewer than five finished runs is null with insufficient_runs and
// keeps its raw counts.

export interface AnalyticsReliabilityBlockDTO {
  finished: number;
  outcomes: AnalyticsOutcomesDTO;
  failure_rate: AnalyticsNullableNumberDTO;
  requeued_runs: number;
}

export interface AnalyticsReliabilityTotalsDTO {
  current: AnalyticsReliabilityBlockDTO;
  /** Absent for window=all. */
  previous?: AnalyticsReliabilityBlockDTO;
}

export interface AnalyticsReliabilityCellDTO {
  /** Zero-based position in the response's buckets array. */
  index: number;
  finished: number;
  outcomes: AnalyticsOutcomesDTO;
}

export interface AnalyticsReliabilityCauseDTO {
  rank: number;
  is_other: boolean;
  /** Null for the Other row. */
  origin: string | null;
  runs: number;
  share: number;
}

export interface AnalyticsReliabilityCausesDTO {
  failed: number;
  items: AnalyticsReliabilityCauseDTO[];
}

export interface AnalyticsReliabilityPointDTO {
  /** Zero-based position in the response's rolling array. */
  index: number;
  finished: number;
  failed: number;
  /** Null with a reason: insufficient_runs below five finished runs, or not_applicable. */
  value: number | null;
  reason: string | null;
}

export interface AnalyticsReliabilityHarnessSeriesDTO {
  harness: string;
  points: AnalyticsReliabilityPointDTO[];
}

export interface AnalyticsReliabilityRollingDTO {
  overall: AnalyticsReliabilityPointDTO[];
  harnesses: AnalyticsReliabilityHarnessSeriesDTO[];
}

export interface AnalyticsReliabilityRowDTO {
  rank: number;
  is_other: boolean;
  key: string | null;
  /** User email or repo path; null otherwise and for a repo the caller may not see. */
  label: string | null;
  id: string | null;
  /** The row's finished runs. */
  n: number;
  outcomes: AnalyticsOutcomesDTO;
  failure_rate: AnalyticsNullableNumberDTO;
  requeued_runs: number;
}

export interface AnalyticsReliabilityBreakdownDTO {
  dimension: string;
  rows: AnalyticsReliabilityRowDTO[];
}

export interface AnalyticsReliabilityLatestFailureDTO {
  failed_at: string;
  origin: string;
  run_id: string;
  user_id: string;
  completed_since_last_failure: number;
}

export interface AnalyticsReliabilityNeedsLandingDTO {
  runs: number;
  /** Always "work_may_already_have_landed". */
  caveat: string;
}

/** The supporting run kinds that carry a failure panel (issue #4898), in the server's fixed order. */
export type AnalyticsSupportingRunKind = "cross_check" | "judge" | "chat" | "eval_trial" | "eval_grade" | "eval_holdout";

/** One supporting kind's lifetime latest failure (not bounded by the window). */
export interface AnalyticsReliabilitySupportingLatestDTO {
  failed_at: string;
  run_id: string;
  origin: string;
  user_id: string;
}

/**
 * One supporting kind's failures. finished and failed count the window's terminal runs of the
 * kind and are never part of a delivery figure; latest is null when the scope has no failure.
 */
export interface AnalyticsReliabilitySupportingKindDTO {
  kind: AnalyticsSupportingRunKind;
  finished: number;
  failed: number;
  latest: AnalyticsReliabilitySupportingLatestDTO | null;
}

/** The supporting kinds the request's kind filter selects; empty when it selects none. */
export interface AnalyticsReliabilitySupportingFailuresDTO {
  kinds: AnalyticsReliabilitySupportingKindDTO[];
}

export interface AnalyticsReliabilityDTO extends AnalyticsEnvelopeDTO {
  /** "all" for an admin response spanning every user, else the user id. */
  selected_user: string;
  /** False, with reason "supporting_kinds_only", when the kind filter selects no delivery kind. */
  applicable: boolean;
  reason: string | null;
  totals: AnalyticsReliabilityTotalsDTO;
  /** series[i] is the outcome cell of buckets[i]. */
  series: AnalyticsReliabilityCellDTO[];
  causes: AnalyticsReliabilityCausesDTO;
  rolling_failure_rate: AnalyticsReliabilityRollingDTO;
  breakdown: AnalyticsReliabilityBreakdownDTO;
  /** Null when the scope has no failure. */
  latest_failure: AnalyticsReliabilityLatestFailureDTO | null;
  needs_landing: AnalyticsReliabilityNeedsLandingDTO;
  /**
   * Per-supporting-kind failures (issue #4898), never folded into a delivery figure. Present on
   * every live response; absent on a stored all-time document built before it existed.
   */
  supporting_failures?: AnalyticsReliabilitySupportingFailuresDTO;
}

// ── Capacity analytics (issue #4731) ─────────────────────────────────────────
// GET /api/analytics/capacity and GET /api/admin/analytics/capacity. Every slice is
// non-null on the wire. A null value always travels with a reason from a closed set; the sampled
// worker slots (issue #4893) add no_samples, no_capacity_samples, no_use_samples, zero_denominator,
// outside_retention and before_first_sample to it, and worker_samples_not_attributable on its scope.

export interface AnalyticsCapacityFiltersDTO {
  /** The authorized repo filter, null when none was given. */
  repo: string | null;
  harness: "claude" | "codex" | null;
  /** The run kinds the measures cover; chat is never listed. */
  kinds: string[];
}

export interface AnalyticsCapacityPopulationDTO {
  /** Sum of with_interval, without_start and invalid_interval. */
  candidates: number;
  with_interval: number;
  without_start: number;
  invalid_interval: number;
  end_from_status_since: number;
  ongoing: number;
  cross_check_kind_included: number;
}

/** The closed set of occupancy limitation codes the server emits. */
export type AnalyticsCapacityLimitationCode =
  | "elapsed_envelope_includes_waits"
  | "claim_and_resume_history_not_recovered"
  | "lane_assignment_history_limited"
  | "missing_start_excluded"
  | "invalid_interval_excluded"
  | "end_from_status_since"
  | "ongoing_end_is_generated_at"
  | "cross_check_kind_not_on_lane_included";

export interface AnalyticsCapacityLimitationDTO {
  code: AnalyticsCapacityLimitationCode;
  /** Runs the limit applies to; null when it describes the method. */
  runs: number | null;
}

export interface AnalyticsCapacityOccupancyCellDTO {
  run_seconds: number;
  duration_seconds: number;
  /** Null with a reason when the duration is zero. */
  average_concurrent_runs: number | null;
  reason: "zero_duration_bucket" | "zero_duration_range" | null;
}

export interface AnalyticsCapacityOccupancyBucketDTO extends AnalyticsCapacityOccupancyCellDTO {
  index: number;
}

export interface AnalyticsCapacityOccupancyDTO {
  time_basis: "interval_overlap";
  unit: "average_concurrent_runs";
  population: AnalyticsCapacityPopulationDTO;
  limitations: AnalyticsCapacityLimitationDTO[];
  window: AnalyticsCapacityOccupancyCellDTO;
  buckets: AnalyticsCapacityOccupancyBucketDTO[];
}

export interface AnalyticsCapacityUsageWaitCellDTO {
  count: number;
  n: number;
  /** Null with no_applicable_runs when n is zero. */
  share: number | null;
  reason: "no_applicable_runs" | null;
}

export interface AnalyticsCapacityUsageWaitBucketDTO extends AnalyticsCapacityUsageWaitCellDTO {
  index: number;
}

export interface AnalyticsCapacityUsageWaitDTO {
  time_basis: "created_at";
  cohort: "creation";
  basis: "limit_wait_count";
  current: AnalyticsCapacityUsageWaitCellDTO;
  buckets: AnalyticsCapacityUsageWaitBucketDTO[];
}

export interface AnalyticsCapacityNotTrackedDTO {
  /**
   * "slot_count" and "utilization" appear only in a stored all-time document built before the
   * sampled worker slots existed (issue #4893); a current response lists "historical_provider_headroom"
   * and "parked_duration" only.
   */
  measure: "historical_provider_headroom" | "slot_count" | "utilization" | "parked_duration";
  /** Always null. */
  value: number | null;
  reason: "not_tracked";
}

export interface AnalyticsCapacityEffectiveScopeDTO {
  user: string;
  provider: "anthropic" | "codex";
  /** The request selectors the gauge could not honor, in the order repo then kind. */
  unattributed_selectors: ("repo" | "kind")[];
  /** "shared_quota_not_attributable" when the list is not empty. */
  reason: "shared_quota_not_attributable" | null;
}

export interface AnalyticsCapacityGaugeBaseDTO {
  provider: "anthropic" | "codex";
  status: "available" | "unavailable" | "not_selected";
  /** Null when available. */
  reason: "gauge_unavailable" | "vault_status_unavailable" | "not_selected" | null;
  time_basis: "current_observation";
  effective_scope: AnalyticsCapacityEffectiveScopeDTO;
  truncated: boolean;
  /** Null unless available; identities are cut at 200. */
  set_state: "empty" | "complete" | "truncated" | null;
}

export interface AnalyticsCapacityAnthropicIdentityDTO {
  secret_id: string;
  label: string;
  is_default: boolean;
  /** user_id and email are set on an admin all-users response, null otherwise. */
  user_id: string | null;
  email: string | null;
  limits: MyRateLimits;
}

export interface AnalyticsCapacityAnthropicGaugeDTO extends AnalyticsCapacityGaugeBaseDTO {
  identities: AnalyticsCapacityAnthropicIdentityDTO[];
}

export interface AnalyticsCapacityCodexIdentityDTO extends CodexAccountRateLimit {
  user_id: string | null;
  email: string | null;
}

export interface AnalyticsCapacityCodexGaugeDTO extends AnalyticsCapacityGaugeBaseDTO {
  vault_state_basis: "live_observation";
  identities: AnalyticsCapacityCodexIdentityDTO[];
}

export interface AnalyticsCapacityGaugesDTO {
  anthropic: AnalyticsCapacityAnthropicGaugeDTO;
  codex: AnalyticsCapacityCodexGaugeDTO;
}

/**
 * Why a sampled-slots bucket has no value at all (every value null): the bucket has no duration
 * (`zero_duration_bucket`), is wholly older than the retention horizon (`outside_retention`), is
 * wholly before the earliest visible sample (`before_first_sample`, which does not say whether that
 * is pre-tracking or retention), or simply has no sample (`no_samples`).
 */
export type AnalyticsCapacitySlotsGapReason =
  | "zero_duration_bucket"
  | "outside_retention"
  | "before_first_sample"
  | "no_samples";

/**
 * Which request selectors worker samples cannot be partitioned by, and whose workers the series
 * covers. user is "all" for an admin response spanning every user, else the user id.
 */
export interface AnalyticsCapacitySlotsEffectiveScopeDTO {
  user: string;
  /** The carried selectors, in the order repo, harness, kind. Never null. */
  unattributed_selectors: ("repo" | "harness" | "kind")[];
  /** "worker_samples_not_attributable" when the list is not empty. */
  reason: "worker_samples_not_attributable" | null;
}

/**
 * What a bucket's means leave out, by cause. unattributed and unknown_cap count online samples
 * (unattributed: known cap, unknown occupancy, so out of use only; unknown_cap: no recorded cap, so
 * out of both). capacity_unknown_slots and occupancy_unknown_slots count five-minute grid points a
 * sample of those kinds kept out of online_slots and out of the occupancy and use measures.
 */
export interface AnalyticsCapacitySlotsExcludedDTO {
  unattributed: number;
  unknown_cap: number;
  capacity_unknown_slots: number;
  occupancy_unknown_slots: number;
}

/**
 * The sampled-slot measure of the envelope bucket at index. A capacity sample is an online sample
 * with a known cap; a use sample is a capacity sample that is also owner-attributed, so its
 * occupancy counts are known. An online sample with a known cap is either a use sample or an
 * unattributed one (never both); stale and offline samples are in neither class and add 0 capacity.
 * A null value always has a reason, and the counters are always the observed values.
 */
export interface AnalyticsCapacitySlotsBucketDTO {
  /** The index of the envelope bucket this entry describes. */
  index: number;
  /** Five-minute grid points with start <= g < min(end, now). */
  bucket_slots: number;
  /** Grid points with a sample of any freshness in scope; coverage is sampled_slots / bucket_slots. */
  sampled_slots: number;
  /** Worker samples in the bucket. */
  samples: number;
  /** Mean of the summed caps of the capacity samples over the capacity grid points. */
  online_slots: number | null;
  online_slots_reason: AnalyticsCapacitySlotsGapReason | "no_capacity_samples" | null;
  /** Mean ordinary active runs over the use grid points. */
  ordinary_occupancy: number | null;
  /** Mean cross-check-lane active runs over the use grid points; never mixed into ordinary. */
  cross_check_lane_active: number | null;
  /** Mean chat active runs over the use grid points; never mixed into ordinary. */
  chat_active: number | null;
  /** The one reason the three occupancy means are null. */
  occupancy_reason: AnalyticsCapacitySlotsGapReason | "no_use_samples" | null;
  /** 100 times summed ordinary active over summed cap of the same use samples; never clamped. */
  slot_use_pct: number | null;
  slot_use_pct_reason: AnalyticsCapacitySlotsGapReason | "no_use_samples" | "zero_denominator" | null;
  /** Stale and offline samples, which add 0 capacity. */
  stale_or_offline: number;
  excluded: AnalyticsCapacitySlotsExcludedDTO;
}

/**
 * The sampled worker-slot series of the Capacity response (issue #4893): one entry per envelope
 * bucket, read from the five-minute worker capacity samples. A worker that never sampled at a point
 * is a gap the series does not invent. Visibility is half-open: a sample at or after the request
 * clock is never read. Samples before the first bucket, or of a scope with no runs (no buckets),
 * are not bucketed; they are counted in outside_calendar_samples.
 */
export interface AnalyticsCapacitySlotsDTO {
  time_basis: "sampled_5m";
  /** The earliest visible sample in scope (RFC 3339 UTC), null when there is none. */
  history_start: string | null;
  effective_scope: AnalyticsCapacitySlotsEffectiveScopeDTO;
  /** True when outside_calendar_samples is above zero. */
  outside_calendar: boolean;
  outside_calendar_samples: number;
  /** Samples of ephemeral workers, which the series includes. */
  ephemeral_samples: number;
  /** Samples of isolated-lane workers, which the series includes. */
  isolated_lane_samples: number;
  buckets: AnalyticsCapacitySlotsBucketDTO[];
}

export interface AnalyticsCapacityDTO extends AnalyticsEnvelopeDTO {
  /** "all" for an admin response spanning every user, else the user id. */
  selected_user: string;
  filters: AnalyticsCapacityFiltersDTO;
  /** "chat" when kind=chat was requested (outside the population), else null. */
  excluded_kind_selected: "chat" | null;
  occupancy: AnalyticsCapacityOccupancyDTO;
  usage_wait: AnalyticsCapacityUsageWaitDTO;
  /**
   * The sampled worker slots. Absent (never null) on a stored all-time document built before it
   * existed: absent means not yet computed.
   */
  slots?: AnalyticsCapacitySlotsDTO;
  not_tracked: AnalyticsCapacityNotTrackedDTO[];
  gauges: AnalyticsCapacityGaugesDTO;
}

// Issue #4730: the Quality response (GET /api/analytics/quality and
// /api/admin/analytics/quality). Mirrors api/internal/apitypes/analytics_quality.go.

/** Applicability header of one Quality measure; reason is null when applicable. */
export interface AnalyticsQualitySectionDTO {
  applicable: boolean;
  reason: string | null;
  time_basis: string;
}

export interface AnalyticsQualityReworkGroupsDTO {
  zero: number;
  one: number;
  two: number;
  three_plus: number;
}

export interface AnalyticsQualityReworkBucketDTO {
  index: number;
  prs: number;
  groups: AnalyticsQualityReworkGroupsDTO;
}

export interface AnalyticsQualityReworkDTO extends AnalyticsQualitySectionDTO {
  applicable_prs: number;
  groups: AnalyticsQualityReworkGroupsDTO;
  buckets: AnalyticsQualityReworkBucketDTO[];
  unwitnessed_prs: number;
  unverified_links: number;
  shared_external_prs: number;
  shared_detection_unavailable: number;
  /** Always "retained_runs_only". */
  retention: string;
  /** First merges in the window per day with a merge, from the recorded PR history; null with reason "no_merge_history" when none is counted (a stored all-time document built before the upgrade keeps its pre-upgrade null reason until the next build). */
  merge_day_activity: AnalyticsNullableNumberDTO;
  /** The p50 of the seconds from the latest delivery run (same scope and filters) that ended at or before a PR's first merge to that merge (Flow's run_end_to_merge.p50_seconds); null with reason "no_merge_history" when no merge in the window has such a run end (a stored all-time document built before the upgrade keeps its pre-upgrade null reason until the next build). */
  run_end_to_merge_seconds: AnalyticsNullableNumberDTO;
}

export interface AnalyticsQualityCIFixBucketDTO {
  index: number;
  runs: number;
  finished: number;
  in_flight: number;
  outcomes: AnalyticsOutcomesDTO;
}

export interface AnalyticsQualityCIFixDTO extends AnalyticsQualitySectionDTO {
  runs: number;
  finished: number;
  in_flight: number;
  outcomes: AnalyticsOutcomesDTO;
  buckets: AnalyticsQualityCIFixBucketDTO[];
}

export interface AnalyticsQualityPlanResultsDTO {
  approve: number;
  revise: number;
  block: number;
  failed: number;
}

export interface AnalyticsQualityCodeResultsDTO {
  completed: number;
  failed: number;
}

export interface AnalyticsQualityClassesDTO {
  passed: number;
  raised_issues: number;
  didnt_finish: number;
  replaced: number;
  unclassified: number;
}

export interface AnalyticsQualityCheckerHarnessDTO {
  claude: number;
  codex: number;
  unknown: number;
}

export interface AnalyticsQualityPlanBucketDTO {
  index: number;
  decided: number;
  stored_result: AnalyticsQualityPlanResultsDTO;
  classes: AnalyticsQualityClassesDTO;
}

export interface AnalyticsQualityCodeBucketDTO {
  index: number;
  decided: number;
  stored_result: AnalyticsQualityCodeResultsDTO;
  classes: AnalyticsQualityClassesDTO;
}

export interface AnalyticsQualityPlanUndatedDTO {
  /** Always "not_applied". */
  window: string;
  count: number;
  stored_result: AnalyticsQualityPlanResultsDTO;
}

export interface AnalyticsQualityCodeUndatedDTO {
  /** Always "not_applied". */
  window: string;
  count: number;
  stored_result: AnalyticsQualityCodeResultsDTO;
}

export interface AnalyticsQualityPlanStageDTO extends AnalyticsQualitySectionDTO {
  decided_in_window: number;
  stored_result: AnalyticsQualityPlanResultsDTO;
  classes: AnalyticsQualityClassesDTO;
  checker_harness: AnalyticsQualityCheckerHarnessDTO;
  undated: AnalyticsQualityPlanUndatedDTO;
  buckets: AnalyticsQualityPlanBucketDTO[];
}

export interface AnalyticsQualityCodeStageDTO extends AnalyticsQualitySectionDTO {
  decided_in_window: number;
  stored_result: AnalyticsQualityCodeResultsDTO;
  classes: AnalyticsQualityClassesDTO;
  checker_harness: AnalyticsQualityCheckerHarnessDTO;
  undated: AnalyticsQualityCodeUndatedDTO;
  buckets: AnalyticsQualityCodeBucketDTO[];
}

export interface AnalyticsQualityEffectiveFiltersDTO {
  /** Null when no repo filter was applied. */
  repo: string | null;
  /** Null when no harness filter was applied. */
  harness: string | null;
  kinds: string[];
}

export interface AnalyticsQualityPendingDTO extends AnalyticsQualitySectionDTO {
  /** Always "not_applied". */
  window: string;
  total: number;
  plan: number;
  code: number;
  effective_filters: AnalyticsQualityEffectiveFiltersDTO;
}

export interface AnalyticsQualityCrossCheckDTO {
  plan: AnalyticsQualityPlanStageDTO;
  code: AnalyticsQualityCodeStageDTO;
  pending: AnalyticsQualityPendingDTO;
}

export interface AnalyticsQualityJudgeCandidatesDTO {
  total: number;
  completed: number;
  failed: number;
}

export interface AnalyticsQualityJudgeCompleteDTO {
  total: number;
  ideal: number;
  ok: number;
  issues: number;
}

export interface AnalyticsQualityJudgeEligibleDTO {
  total: number;
  unreviewed: number;
  unreviewed_skipped: number;
  failed: number;
  complete: AnalyticsQualityJudgeCompleteDTO;
}

export interface AnalyticsQualityJudgeExcludedDTO {
  cancelled: number;
  in_flight: number;
  skip_origin: number;
  reviewed_excluded: number;
}

export interface AnalyticsQualityJudgeBucketDTO {
  index: number;
  eligible: number;
  complete: number;
  /** Null with reason "no_applicable_runs" when eligible is zero. */
  coverage: AnalyticsNullableNumberDTO;
}

export interface AnalyticsQualityJudgeDTO extends AnalyticsQualitySectionDTO {
  candidates: AnalyticsQualityJudgeCandidatesDTO;
  eligible: AnalyticsQualityJudgeEligibleDTO;
  excluded: AnalyticsQualityJudgeExcludedDTO;
  coverage: AnalyticsNullableNumberDTO;
  buckets: AnalyticsQualityJudgeBucketDTO[];
  /** Always "retained_target_properties". */
  selection: string;
  limitations: string[];
}

export interface AnalyticsQualityDTO extends AnalyticsEnvelopeDTO {
  /** "all" for an admin response spanning every user, else the user id. */
  selected_user: string;
  rework: AnalyticsQualityReworkDTO;
  ci_fix: AnalyticsQualityCIFixDTO;
  cross_check: AnalyticsQualityCrossCheckDTO;
  judge: AnalyticsQualityJudgeDTO;
  /** PR merge and close history of the window; absent in a stored document built before the upgrade. */
  pr_outcomes?: AnalyticsPROutcomesDTO;
}

// Issue #4729: the scoped run Flow response (GET /api/analytics/flow and
// /api/admin/analytics/flow). Every list is an array, never null; every block except
// run_end_to_merge (issue #4892: no time_basis or population) carries time_basis and
// population; a null percentile always travels with a reason (run_end_to_merge's is
// no_merge_history). The response names no repo id or path beyond the caller's own repo selector echoed in filters.
export interface AnalyticsFlowFiltersDTO {
  repo: string | null;
  harness: string | null;
  kinds: string[];
}

export interface AnalyticsFlowWaitStateDTO {
  state: string;
  count: number;
  oldest_status_since: string | null;
  oldest_age_seconds: number | null;
}

export interface AnalyticsFlowWaitingDTO {
  time_basis: string;
  population: string;
  states: AnalyticsFlowWaitStateDTO[];
  total: number;
}

export interface AnalyticsFlowCreatedCellDTO {
  index: number;
  count: number;
}

export interface AnalyticsFlowCreatedDTO {
  time_basis: string;
  population: string;
  total: number;
  buckets: AnalyticsFlowCreatedCellDTO[];
}

export interface AnalyticsFlowOutcomeCountsDTO {
  completed: number;
  cancelled: number;
  plan_rejected: number;
  base_diverged: number;
  failed: number;
  total: number;
}

export interface AnalyticsFlowFinishedCellDTO extends AnalyticsFlowOutcomeCountsDTO {
  index: number;
}

export interface AnalyticsFlowFinishedDTO {
  time_basis: string;
  population: string;
  excluded_kinds: string[];
  total: AnalyticsFlowOutcomeCountsDTO;
  buckets: AnalyticsFlowFinishedCellDTO[];
}

export interface AnalyticsFlowActivityDTO {
  created: AnalyticsFlowCreatedDTO;
  finished: AnalyticsFlowFinishedDTO;
}

export interface AnalyticsFlowFirstStartDTO {
  time_basis: string;
  population: string;
  approximate: boolean;
  limitations: string[];
  observed: number;
  not_started: number;
  invalid: number;
  p50_seconds: AnalyticsNullableNumberDTO;
  p90_seconds: AnalyticsNullableNumberDTO;
}

export interface AnalyticsFlowResponseReasonsDTO {
  ambiguous: number;
  no_presentation: number;
  invalid_chronology: number;
  excluded_disposition: number;
  reconciliation_only: number;
  legacy_unbound: number;
}

export interface AnalyticsFlowUnknownDTO {
  total: number;
  reasons: AnalyticsFlowResponseReasonsDTO;
}

export interface AnalyticsFlowPlanResponseDTO {
  time_basis: string;
  population: string;
  approximate: boolean;
  n: number;
  p50_seconds: AnalyticsNullableNumberDTO;
  p90_seconds: AnalyticsNullableNumberDTO;
  unknown: AnalyticsFlowUnknownDTO;
  not_approved: number;
}

export interface AnalyticsFlowStagesDTO {
  created: number;
  plan_settled: number;
  completed: number;
  pr_present: number;
  merged: number;
}

export interface AnalyticsFlowPlanningDTO {
  settled_human: number;
  settled_auto: number;
  skipped: number;
  rejected: number;
  in_progress: number;
  failed: number;
  cancelled: number;
  unknown: number;
}

export interface AnalyticsFlowOutcomesDTO {
  completed: number;
  failed: number;
  cancelled: number;
  plan_rejected: number;
  base_diverged: number;
  in_progress: number;
}

export interface AnalyticsFlowFunnelDisclosureDTO {
  historical_approval_only: number;
  ambiguous_current: number;
  legacy_evidence: number;
}

export interface AnalyticsFlowPRUnitCellDTO {
  index: number;
  present: number;
  merged: number;
}

export interface AnalyticsFlowPRUnitsDTO {
  present: number;
  merged: number;
  buckets: AnalyticsFlowPRUnitCellDTO[];
}

export interface AnalyticsFlowFunnelDTO {
  time_basis: string;
  population: string;
  applicable: boolean;
  reason: string | null;
  stages: AnalyticsFlowStagesDTO;
  planning: AnalyticsFlowPlanningDTO;
  outcomes: AnalyticsFlowOutcomesDTO;
  disclosure: AnalyticsFlowFunnelDisclosureDTO;
  pr_units: AnalyticsFlowPRUnitsDTO;
}

export interface AnalyticsFlowApprovalReasonsDTO {
  ambiguous: number;
  legacy_unbound: number;
  historical_approval_only: number;
  no_evidence: number;
}

export interface AnalyticsFlowApprovalUnknownDTO {
  total: number;
  reasons: AnalyticsFlowApprovalReasonsDTO;
}

export interface AnalyticsFlowApprovalDTO {
  time_basis: string;
  population: string;
  applicable: boolean;
  reason: string | null;
  total: number;
  human: number;
  auto_approve_configured: number;
  unknown: AnalyticsFlowApprovalUnknownDTO;
}

export interface AnalyticsFlowHistogramBinDTO {
  lower_seconds: number;
  /** null for the last, open-ended bin. */
  upper_seconds: number | null;
  count: number;
}

export interface AnalyticsFlowElapsedCellDTO {
  index: number;
  /** The calendar's marker: the bucket still open at generated_at. */
  partial: boolean;
  n: number;
  unfinished: number;
  invalid: number;
  incomplete: boolean;
  p50_seconds: AnalyticsNullableNumberDTO;
  p90_seconds: AnalyticsNullableNumberDTO;
}

export interface AnalyticsFlowElapsedDTO {
  time_basis: string;
  population: string;
  applicable: boolean;
  reason: string | null;
  n: number;
  unfinished: number;
  invalid: number;
  incomplete: boolean;
  p50_seconds: AnalyticsNullableNumberDTO;
  p90_seconds: AnalyticsNullableNumberDTO;
  histogram: AnalyticsFlowHistogramBinDTO[];
  buckets: AnalyticsFlowElapsedCellDTO[];
}

export interface AnalyticsFlowDTO extends AnalyticsEnvelopeDTO {
  /** "all" for an admin response spanning every user, else the user id. */
  selected_user: string;
  filters: AnalyticsFlowFiltersDTO;
  waiting_now: AnalyticsFlowWaitingDTO;
  activity: AnalyticsFlowActivityDTO;
  first_start_delay: AnalyticsFlowFirstStartDTO;
  plan_response: AnalyticsFlowPlanResponseDTO;
  delivery_funnel: AnalyticsFlowFunnelDTO;
  approval: AnalyticsFlowApprovalDTO;
  issue_elapsed: AnalyticsFlowElapsedDTO;
  /** Run end to merge of the PRs first merged in the window; absent in a stored all-time document built before the upgrade (never zero). */
  run_end_to_merge?: AnalyticsFlowRunEndToMergeDTO;
}

/** Seconds from a PR's latest delivery run end (at or before the merge) to its first merge. Percentiles are null with reason "no_merge_history" exactly when measured is 0; measured + no_run_end is the number of counted first merges. */
export interface AnalyticsFlowRunEndToMergeDTO {
  p50_seconds: AnalyticsNullableNumberDTO;
  p90_seconds: AnalyticsNullableNumberDTO;
  measured: number;
  no_run_end: number;
  time_sources: AnalyticsPRTimeSourcesDTO;
}

// ── Evals (PRD #4814): the owner-scoped eval API ─────────────────────────────
// Mirrors api/internal/evalsvc (report.go, service.go, grading.go, holdout.go,
// publication_policy.go) and api/internal/handler/{evals,eval_holdout}.go. A field the
// Go struct marks omitempty is optional here; a pointer without omitempty is `T | null`.

/** An eval's lifecycle. completed, cancelled and failed are terminal. */
export type EvalStatus = "draft" | "running" | "grading" | "completed" | "cancelled" | "failed";

/** GET /api/evals row. repo_id and issue_iid are the frozen source (no issue title is carried). */
export interface EvalListItem {
  id: string;
  repo_id: string;
  issue_iid: number;
  created_at: string;
  status: EvalStatus;
  revision: number;
  failure_reason?: string;
}

/** GET /api/evals: 50 rows per page, newest first; next_cursor is opaque and absent on the last page. */
export interface EvalListPage {
  evals: EvalListItem[];
  next_cursor?: string;
}

/** GET /api/evals/compare accepts exactly one selector. IDs retain their request order. */
export type EvalComparisonSelector = { ids: readonly string[]; fingerprint?: never } | { fingerprint: string; ids?: never };

export interface EvalComparison {
  pass_rate_difference_status: string;
  fingerprint: string;
  eval_ids: string[];
  excluded_evals: { eval_id: string; reason: string }[];
  candidates: [EvalComparisonCandidate, EvalComparisonCandidate];
  quality: EvalComparisonMetric;
  cost_usd: EvalComparisonMetric;
  active_ms: EvalComparisonMetric;
  trade_off: {
    descriptive: boolean;
    non_dominated: string[];
    unknown_cost: string[];
    unavailable_quality: string[];
  };
  composite: {
    descriptive: boolean;
    status: string;
    weight_source: string;
    weights: EvalWeights;
    effective_weights: EvalWeights;
    dropped_terms: string[];
    scores: [number | null, number | null];
  };
}

export interface EvalComparisonCandidate {
  label: string;
  fingerprint: string;
  passes: number;
  n: number;
  ungraded: number;
  pending: number;
  pass_rate: number | null;
  pass_interval: EvalInterval | null;
  infrastructure_failures: string[] | null;
  stopped_trials: { id: string; reason: string }[] | null;
  quality_excluded_trials: string[] | null;
  estimates: Record<"quality" | "cost_usd" | "active_ms", EvalEstimate>;
}

export interface EvalComparisonMetric {
  n: number;
  mean: number | null;
  interval: EvalInterval | null;
  status: string;
  better_candidate?: string;
}

export interface EvalInterval {
  lower: number;
  upper: number;
}

export interface EvalWeights {
  quality: number;
  cost: number;
  active_time: number;
}

interface EvalEstimate {
  value: number | null;
  n: number;
}

/** The holdout outcome a trial row carries once its holdout settled. */
export interface EvalTrialHoldout {
  verdict: string;
  reason?: string;
  elapsed_ms?: number;
  artifact_digest?: string;
  tree_sha?: string;
}

/** One trial row. A draft lists every row as not_started with no run_id. */
export interface EvalTrial {
  holdout?: EvalTrialHoldout;
  model_verdict?: string;
  joined_verdict?: string;
  disagree?: boolean;
  id: string;
  /** The candidate label, "a" or "b". */
  candidate: string;
  ordinal: number;
  run_id?: string;
  status: "not_started" | "running" | "completed" | "failed" | "infra_failure" | "cancelled";
  failure_reason?: string;
  queue_ms?: number;
  active_ms?: number;
  elapsed_ms?: number;
  limit_wait_count?: number;
  cost_status?: string;
  cost_usd?: number;
  patch_size?: number;
  /** Set on a running trial whose wall deadline is stamped; absent on every other trial. */
  time_limit?: EvalTrialTimeLimit;
}

/** Where an owner's extension stands: pending until the worker of each live running trial (held, or queued for a reclaim) acknowledges it. */
export type EvalExtensionDelivery = "pending" | "applied" | "failed";

/** A running trial's time limit and how much of it is used (issue #5142). */
export interface EvalTrialTimeLimit {
  /** The first claim: the deadline less wall_seconds, so setup and limit waits count. */
  started_at: string;
  deadline_at: string;
  /** The base limit plus every extension this trial carries. */
  wall_seconds: number;
  /** Whole percent of the limit used so far, 0 to 100. */
  used_percent: number;
  near_limit: boolean;
  /** The newest extension at the trial's current claim; absent when the trial is not live or none targets that claim. */
  extension_delivery?: EvalExtensionDelivery;
}

/** One extension of the trial time limit, as the owner's ledger lists it (oldest first). */
export interface EvalWallExtension {
  id: string;
  seconds: number;
  created_at: string;
  /** The eval's effective trial wall once this extension counted. */
  wall_seconds_after: number;
  delivery: EvalExtensionDelivery;
}

/** The body of POST /api/evals/{id}/extend: seconds is 60 to 2147483647, the key 1 to 256 bytes. */
export interface EvalExtendRequest {
  seconds: number;
  idempotency_key: string;
}

/** A candidate as the owner requests it. provider_id names an organization-funded provider. */
export interface EvalCandidate {
  label: string;
  harness: string;
  model: string;
  effort?: string;
  provider_id?: string;
  trials: number;
}

export interface EvalAdmissionCandidate extends EvalCandidate {
  provider_revision?: number;
}

/** A reviewer request. The provider key is `provider`, not `provider_id`. */
export interface EvalReviewer {
  harness: string;
  model: string;
  effort?: string;
  provider?: string;
}

/** The grading consent the draft discloses; each endpoint needs its own confirmation. */
export interface EvalGradingConsent {
  lead_reviewer: EvalReviewer;
  endpoint: string;
  lead_provider_revision?: number;
  cross_reviewer?: EvalReviewer;
  cross_endpoint?: string;
  cross_provider_revision?: number;
  rubric_version: number;
  admission_notice: string;
  max_pairwise_runs?: number;
  max_runs: number;
}

/** A required publication check; app_id is the forge app that reports it. */
export interface EvalExpectedCheck {
  app_id: number;
  name: string;
}

/** The resolved publication mode the draft discloses. The pairs ride `expected_check_pairs`. */
export interface EvalPublicationDisclosure {
  mode: "local" | "draft_pr";
  reason?: string;
  repo_id: string;
  repository?: string;
  policy_revision: number;
  audience?: string;
  target_ref?: string;
  implicit_base?: boolean;
  base_sha?: string;
  max_drafts: number;
  automation_notice?: string;
  review_lifetime_seconds?: number;
  expected_check_pairs?: EvalExpectedCheck[];
}

/** The canonical admission summary the owner reviews before confirming. */
export interface EvalAdmissionSummary {
  publication?: EvalPublicationDisclosure;
  max_iterations?: number;
  plan_max_revisions?: number;
  repo_devbox_opt_in?: boolean;
  tool_packages?: string[];
  issue_digest: string;
  base_sha: string;
  max_trials: number;
  trial_wall_seconds: number;
  /** Null when any candidate has no cost history; never zero. */
  estimated_spend_usd: number | null;
  spend_threshold_usd?: number;
  capacity_notice: string;
  spend_notice: string;
  has_repo_env: boolean;
  /**
   * The frozen admission mode: true admits each ordinal round's A and B trials together, false
   * one trial at a time. Always present on a current server; older servers omit it (sequential).
   */
  paired?: boolean;
  provider_revision?: number;
  candidate?: EvalCandidate;
  candidates?: EvalAdmissionCandidate[];
  grading?: EvalGradingConsent;
}

/** GET /api/evals/{id} and the body of create, confirm (when it answers 200), cancel and extend. */
export interface EvalView {
  finished_at?: string;
  trials?: EvalTrial[];
  id: string;
  repo_id: string;
  issue_iid: number;
  revision: number;
  status: EvalStatus;
  failure_reason?: string;
  admission_summary: EvalAdmissionSummary;
  trial_id?: string;
  /** The owner's extensions, oldest first. A Go-zero view carries null where a served view carries []. */
  wall_extensions: EvalWallExtension[] | null;
  /** The base limit plus every extension: what a trial that starts now is stamped with. */
  effective_trial_wall_seconds: number;
  /** The live warning threshold; 0 means a trial's near_limit is never set. */
  near_limit_percent: number;
}

/** GET /api/evals/{id}/report embeds the frozen view and owner-visible evidence. */
export interface EvalReport extends EvalView {
  publications?: EvalReportPublication[];
  publication_reason?: string;
  publication_reservation_pending?: boolean;
  publication_ci_notice?: string;
  preferences?: EvalReportPreference[];
  preference_tallies?: EvalReportPreferenceTally[];
  grades?: EvalReportGrade[];
  candidate_counts: EvalReportCandidate[] | null;
  cost_notice: string;
  timing_notice: string;
}

export interface EvalReportCandidate {
  label: string;
  passes: number;
  denominator: number;
  infrastructure_failures: number;
  ungraded?: number;
  pending?: number;
  all_trials_passed?: "yes" | "no" | "unavailable";
  timing_notice?: string;
}

export interface EvalReportPublication {
  trial_id: string;
  stage: string;
  reason?: string;
  rename_cleanup?: {
    publication_id: string;
    source_ref: string;
    repository_id: string;
    forge_origin: string;
  };
  ci_on_live_target?: {
    pr_id: number | string;
    pr_number: number | string;
    repository_id: number | string;
    source_ref?: string;
    target_ref?: string;
    head_sha?: string;
    published_base_sha?: string;
    checks: {
      app_id: number | string;
      name: string;
      status: string;
      awaiting_observation?: boolean;
      check_run_id?: number | string;
      observed_at?: string;
      observed_base_sha?: string;
    }[];
  };
}

export interface EvalPublicationCleanupVerification {
  publication_id: string;
  stage: "released";
}

export type EvalReportUsage = Partial<Omit<RunUsage, "cost_usd">>;

export interface EvalReportGrade {
  trial_id: string;
  reviewer: string;
  reviewer_shares_model?: boolean;
  reviewer_model_identity?: string;
  usage: EvalReportUsage | null;
  cost_usd?: number;
  result?: {
    rubric_version: number;
    verdict: "pass" | "fail" | "unknown";
    criteria?: Record<string, { score: number | null; evidence: string }>;
    findings?: string[];
    reason?: string;
  };
}

export interface EvalReportPreference {
  ordinal: number;
  reviewer: string;
  outcome: string;
  reason?: string;
  orders: {
    order: number;
    x_trial_id?: string;
    y_trial_id?: string;
    run_id?: string;
    skip_reason?: string;
    result?: { rubric_version: number; preference: "X" | "Y" | "tie" | "unknown"; reason?: string };
    usage?: EvalReportUsage | null;
    cost_usd?: number;
  }[];
}

export interface EvalReportPreferenceTally {
  reviewer: string;
  compared: number;
  requested: number;
  outcomes: Record<string, number>;
}

/** POST /api/evals. A changed form needs a new idempotency_key; a retried submit reuses it. */
export interface EvalCreateRequest {
  /** "local" or "draft-pr"; omitted lets the repository's publication policy decide. */
  publish?: "local" | "draft-pr";
  repo_id: string;
  issue_iid: number;
  base_sha?: string;
  idempotency_key: string;
  spend_threshold_usd?: number;
  candidates: EvalCandidate[];
  lead_reviewer?: EvalReviewer;
  cross_reviewer?: EvalReviewer;
  /**
   * Admit each round's A and B trials together. Send it only when true: an older server rejects
   * the unknown field, so a sequential create omits it.
   */
  paired?: boolean;
  /**
   * Per-trial wall-clock limit in whole seconds (1800 up to the instance maximum). Omit it for the
   * 7200 default: an older server rejects the unknown field, so the default create leaves it out.
   */
  trial_wall_seconds?: number;
}

/** POST /api/evals/{id}/confirm. */
export interface EvalConfirmRequest {
  revision: number;
  confirm_grading: boolean;
  confirm_cross_grading: boolean;
  confirm_pairwise_grading?: boolean;
}

/** The verification state of the latest holdout bundle version. */
export type EvalHoldoutVerification =
  | "unverified"
  | "pending"
  | "active"
  | "revoked"
  | "red"
  | "green"
  | "ungradable";

/** The holdout metadata every holdout route returns (never the bundle itself). */
export interface EvalHoldoutMetadata {
  attempt_id?: string;
  version: number;
  /** The eval revision after the call (an upload bumps it; a verify request does not). */
  revision: number;
  bundle_digest: string;
  image_digest: string;
  base_sha: string;
  verification: EvalHoldoutVerification;
  reason?: string;
  elapsed_ms?: number;
}

/** GET/PUT /api/evals/publication/{repo}. omitted expected_checks on a PUT keeps them; [] clears. */
export interface EvalPublicationPolicy {
  repo_id: string;
  revision: number;
  draft_pr_enabled: boolean;
  expected_checks: EvalExpectedCheck[];
}

/** PUT /api/evals/publication/{repo}. */
export interface EvalPublicationPolicyInput {
  revision: number;
  draft_pr_enabled: boolean;
  expected_checks?: EvalExpectedCheck[];
}

/** GET /api/admin/holdout-images: the approved suite image digests, sorted. */
export interface HoldoutImageList {
  digests: string[];
}
