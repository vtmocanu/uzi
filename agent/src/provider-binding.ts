// PRD #4320 modules 5-7 (agent half): the provider binding a provider-bound claim carries.
//
//   - decodeProviderBinding: the fail-closed claim decoder. The api is the destination authority
//     (operator allowlist); the worker validates only the binding's SHAPE and its exclusivity with
//     any vendor credential. A claim that fails it is malformed: the claim loop treats the throw
//     like every other malformed claim (nothing starts, nothing is spent).
//   - sdkCredentialFromBinding: the one place a decoded binding becomes the SdkCredential every
//     spawn site hands to buildSdkEnv.
//   - resolveProviderModel: model resolution through the bound map. An unmapped alias or a full
//     vendor model ID is a typed refusal; nothing is ever rewritten.

import { codexBuiltinEffortSlug } from "./codex/builtin-effort-slugs.js";
import { CODEX_MODEL_IDS } from "./codex/model-vocabulary.js";
import type { EmittedMessage } from "./executor.js";
import { isHarnessEffort, PROVIDER_MODEL_EFFORTS, type HarnessEffort, type ProviderModelEffort } from "./harness.js";
import type { ClaimProviderBinding, ClaimClaudeProviderBinding, ClaimCodexProviderBinding, ClaimProviderModel } from "./protocol.js";
import type { SdkCredential } from "./sdk-env.js";

/** The protocol capability a worker must advertise (at register) to accept a provider-bound claim. */
export const CLAUDE_PROVIDER_CAPABILITY = "claude_provider_v1";

/** The additional protocol capability a worker must advertise (at register) to accept a Claude
 *  provider-bound JUDGE claim (PRD #4322 M1a): this image runs the provider judge path (typed raw-frame
 *  limit settlement, exact-key redaction). The api places a provider-bound judge only on a worker
 *  advertising it, and client.ts requireProviderCapability refuses one on a registration that did not. */
export const CLAUDE_PROVIDER_JUDGE_CAPABILITY = "claude_provider_judge_v1";

/** The additional protocol capability a worker must advertise (at register) to accept a Claude
 *  provider-bound JOB claim (PRD #4322 M1b): this image runs the provider job path (job-runner.ts:
 *  exact-key redaction of results and output files, staged capture, typed gateway-limit settlement).
 *  The api places a provider-bound job only on a worker advertising it, and client.ts
 *  requireProviderCapability refuses one on a registration that did not. */
export const CLAUDE_PROVIDER_JOB_CAPABILITY = "claude_provider_job_v1";

/** The additional protocol capability a worker must advertise (at register) to accept a Claude
 *  provider-bound JOB claim that is also profile-bound, i.e. carries `isolated_fetch` (PRD #4322 M3:
 *  the operator-listed model channel): this image runs the provider job path on the isolated lane
 *  (job-runner.ts lane mode with the provider-mode preflight and the fetch-request key screen).
 *  Advertised only under the isolated-lane caps' own guard (worker.ts); the api places such a job only
 *  on a worker advertising it, and client.ts requireProviderCapability refuses one on a registration
 *  that did not. An ordinary (non-isolated) provider job is gated by CLAUDE_PROVIDER_JOB_CAPABILITY alone. */
export const CLAUDE_PROVIDER_ISOLATED_CAPABILITY = "claude_provider_isolated_v1";

/** The protocol capability a worker must advertise (at register) to accept a Codex provider-bound
 *  claim. Advertised only together with the Codex harness and runtime v2 capabilities (worker.ts),
 *  and the api admits a Codex provider claim only on provider, harness and runtime v2. */
export const CODEX_PROVIDER_CAPABILITY = "codex_provider_v1";

/** The additional protocol capability a worker must advertise (at register) to accept a Codex
 *  provider-bound JUDGE claim (issue #4574): this image runs the Codex provider judge path
 *  (judge-runner.ts judgeCodexProvider). Advertised under the same gate as CODEX_PROVIDER_CAPABILITY;
 *  the api places a Codex provider judge only on a worker advertising it, and client.ts
 *  requireProviderCapability refuses one on a registration that did not. */
export const CODEX_PROVIDER_JUDGE_CAPABILITY = "codex_provider_judge_v1";

/** The additional protocol capability a worker must advertise (at register) to accept a Codex
 *  provider-bound CROSS-CHECK claim (issue #4574 M2): this image runs the provider checker path
 *  (cross-check-runner.ts / codex/cross-check.ts). Advertised only with the Codex harness and a
 *  cross-check slot and runner; the api places a Codex provider checker only on a worker
 *  advertising it, and client.ts requireProviderCapability refuses one on a registration that did not. */
export const CODEX_PROVIDER_CHECKER_CAPABILITY = "codex_provider_checker_v1";

/** The protocol capability that marks a build carrying the provider-key screening of issue #4947 (the
 *  key-shape refusal on the cross-check path, providerKeyShapeRefusal in cross-check-runner.ts, and the
 *  per-serialization key screening on the message, checkpoint and log sinks), which is what makes a worker
 *  safe to hold an organization-funded key (PRD #5028 D4). Advertised under the Codex
 *  harness gate next to CODEX_PROVIDER_CAPABILITY, not in the cross-check slots block. The api requires it
 *  (mode-conditionally) for a Codex run bound to an organization-funded provider, on every lane; the
 *  worker never sees the key mode, and the claim shape is unchanged, so nothing in this image reads it. */
export const CODEX_PROVIDER_OPERATOR_CAPABILITY = "codex_provider_operator_v1";

/** The additional protocol capability a worker must advertise (at register) to accept a Claude
 *  provider-bound CROSS-CHECK claim (PRD #4322 M2): this image runs the provider checker path
 *  (cross-check-runner.ts provider branch with the final provider-key sinks). Advertised with a
 *  cross-check slot and runner, whatever the default harness (no Codex harness gate); the api
 *  places a Claude provider checker only on a worker advertising it, and client.ts
 *  requireProviderCapability refuses one on a registration that did not. Claude eval grading is
 *  gated by CLAUDE_PROVIDER_JUDGE_CAPABILITY, not by this one. */
export const CLAUDE_PROVIDER_CHECKER_CAPABILITY = "claude_provider_checker_v1";

/** The protocol capability that marks a build applying a provider model map's per-model `effort` (issue #5115):
 *  the claim's binding `model_map` entries may carry an `effort`, which this image resolves per model call
 *  (the precedence rule below). The api offers a provider-bound run whose pinned revision has ANY `effort` key
 *  (whatever its value) only to a worker advertising it, at claim, placement, count and reap sites, and
 *  client.ts requireProviderCapability refuses an effort-bearing binding on a registration that did not
 *  advertise it: an older image would drop the key and run the engine at its own default. Advertised
 *  UNCONDITIONALLY (worker.ts), next to the engine's provider capability. */
export const PROVIDER_MODEL_EFFORT_CAPABILITY = "provider_model_effort_v1";

/** The reason a claim whose lane cannot serve a provider reports (the server refuses these lanes
 *  first; this is the worker's second layer). */
export const PROVIDER_LANE_UNSUPPORTED = "provider_lane_unsupported";

/** The reason a provider model refusal carries. */
const PROVIDER_MODEL_UNMAPPED = "provider_model_unmapped";

/** The limit-park detail a terminal 429/529 from a provider gateway is reported with (PRD #4320 D11). */
export const PROVIDER_GATEWAY_LIMIT = "provider_gateway_limit";

const MAX_BASE_URL_BYTES = 2048;
const MIN_CREDENTIAL = 16;
const MAX_CREDENTIAL = 4096;
const MODEL_PATTERN = /^[A-Za-z0-9._:/@-]{1,256}$/;
const PRINTABLE_ASCII = /^[\x21-\x7e]+$/;
const MIN_CONTEXT_WINDOW = 8192;
const MAX_CONTEXT_WINDOW = 10_000_000;
const ALIASES = ["opus", "sonnet", "haiku", "fable"] as const;
type Alias = (typeof ALIASES)[number];

/** Thrown for a provider binding that fails the fail-closed decode. The message names the rule, never a value. */
export class ProviderBindingError extends Error {
  constructor(readonly rule: string) {
    super(`malformed provider binding on claim: ${rule}`);
    this.name = "ProviderBindingError";
  }
}

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

function isLoopbackHost(hostname: string): boolean {
  const h = hostname.toLowerCase().replace(/^\[|\]$/g, "");
  return h === "localhost" || h === "::1" || /^127(?:\.\d{1,3}){3}$/.test(h);
}

function decodeModel(v: unknown, what: string): { model: string; context_window?: number; effort?: ProviderModelEffort } {
  if (!isRecord(v)) throw new ProviderBindingError(`${what} is not an object`);
  const model = v.model;
  if (typeof model !== "string" || !MODEL_PATTERN.test(model)) throw new ProviderBindingError(`${what} model is outside the allowed form`);
  const out: { model: string; context_window?: number; effort?: ProviderModelEffort } = { model };
  if (v.context_window !== undefined) {
    const w = v.context_window;
    if (typeof w !== "number" || !Number.isInteger(w) || w < MIN_CONTEXT_WINDOW || w > MAX_CONTEXT_WINDOW) {
      throw new ProviderBindingError(`${what} context_window is outside ${MIN_CONTEXT_WINDOW}..${MAX_CONTEXT_WINDOW}`);
    }
    out.context_window = w;
  }
  // Presence-aware (issue #5115): a present `effort` must be one of the closed values; "", null and
  // non-strings are refused, and the message never echoes the value. Absent stays absent.
  if (Object.hasOwn(v, "effort")) {
    const e = v.effort;
    if (typeof e !== "string" || !(PROVIDER_MODEL_EFFORTS as readonly string[]).includes(e)) {
      throw new ProviderBindingError(`${what} effort is outside the allowed values`);
    }
    out.effort = e as ProviderModelEffort;
  }
  return out;
}

/**
 * The fail-closed decode of `claim.secrets.provider`. Returns undefined when the claim carries no
 * binding (a vendor claim), the decoded and re-built binding (no unknown fields survive) when it
 * does, and THROWS a {@link ProviderBindingError} for anything else: a binding next to a vendor
 * OAuth token or a Codex block, a non-https base URL (unless a loopback host AND this worker's own
 * `UZI_PROVIDER_ALLOW_LOOPBACK=true`), userinfo, an unknown engine, protocol or auth style, a model
 * map without its required slot or with an unknown slot, a model outside `[A-Za-z0-9._:/@-]{1,256}`, a
 * credential outside 16..4096 printable ASCII characters, an oversized base URL, or a context
 * window outside 8192..10000000.
 */
export function decodeProviderBinding(secrets: unknown, env: NodeJS.ProcessEnv = process.env): ClaimProviderBinding | undefined {
  if (!isRecord(secrets) || !Object.hasOwn(secrets, "provider")) return undefined;
  const raw = secrets.provider;
  if (!isRecord(raw)) throw new ProviderBindingError("provider is not an object");
  const oauth = secrets.anthropic_oauth_token;
  if (oauth !== undefined && oauth !== null && oauth !== "") throw new ProviderBindingError("provider next to an anthropic_oauth_token");
  if (secrets.codex !== undefined && secrets.codex !== null) throw new ProviderBindingError("provider next to a codex block");

  const { provider_id: providerId, revision, engine, protocol, base_url: baseUrl, auth_style: authStyle, credential } = raw;
  if (typeof providerId !== "string" || providerId === "") throw new ProviderBindingError("provider_id is missing");
  if (typeof revision !== "number" || !Number.isSafeInteger(revision) || revision < 1) throw new ProviderBindingError("revision is not a positive integer");
  if (engine !== "claude" && engine !== "codex") throw new ProviderBindingError("unknown engine");
  if (protocol !== (engine === "claude" ? "anthropic_messages" : "openai_responses")) throw new ProviderBindingError("unknown protocol");
  if (authStyle !== "bearer" && !(engine === "claude" && authStyle === "x_api_key")) throw new ProviderBindingError("unknown auth_style");

  if (typeof baseUrl !== "string" || baseUrl === "" || Buffer.byteLength(baseUrl, "utf8") > MAX_BASE_URL_BYTES) {
    throw new ProviderBindingError("base_url is missing or oversized");
  }
  let url: URL;
  try { url = new URL(baseUrl); } catch { throw new ProviderBindingError("base_url does not parse"); }
  if (url.username !== "" || url.password !== "") throw new ProviderBindingError("base_url carries userinfo");
  if (url.protocol !== "https:") {
    const loopbackOk = url.protocol === "http:" && isLoopbackHost(url.hostname) && env.UZI_PROVIDER_ALLOW_LOOPBACK === "true";
    if (!loopbackOk) throw new ProviderBindingError("base_url is not https");
  }

  if (typeof credential !== "string" || credential.length < MIN_CREDENTIAL || credential.length > MAX_CREDENTIAL || !PRINTABLE_ASCII.test(credential)) {
    throw new ProviderBindingError("credential is outside the allowed form");
  }

  const rawMap = raw.model_map;
  if (!isRecord(rawMap)) throw new ProviderBindingError("model_map is not an object");
  if (engine === "codex") {
    const ids = CODEX_MODEL_IDS;
    for (const key of Object.keys(rawMap)) {
      if (key !== "default" && !ids.some(id => id === key)) throw new ProviderBindingError("model_map has an unknown slot");
    }
    if (!Object.hasOwn(rawMap, "default")) throw new ProviderBindingError("model_map has no default");
    const modelMap: ClaimCodexProviderBinding["model_map"] = { default: decodeModel(rawMap.default, "mapped slot") };
    for (const id of ids) {
      if (Object.hasOwn(rawMap, id)) modelMap[id] = decodeModel(rawMap[id], "mapped slot");
    }
    return { provider_id: providerId, revision, engine, protocol: "openai_responses",
      base_url: baseUrl, auth_style: "bearer", credential, model_map: modelMap };
  }
  for (const k of Object.keys(rawMap)) if (!(ALIASES as readonly string[]).includes(k)) throw new ProviderBindingError("model_map has an unknown alias");
  if (rawMap.haiku === undefined) throw new ProviderBindingError("model_map has no haiku");
  const modelMap: ClaimClaudeProviderBinding["model_map"] = { haiku: decodeModel(rawMap.haiku, "haiku") };
  for (const alias of ["opus", "sonnet", "fable"] as const) {
    if (rawMap[alias] !== undefined) modelMap[alias] = decodeModel(rawMap[alias], alias);
  }

  return {
    provider_id: providerId,
    revision,
    engine: "claude",
    protocol: "anthropic_messages",
    base_url: baseUrl,
    auth_style: authStyle,
    credential,
    model_map: modelMap,
  };
}

/** Execution refusal shared by claim admission and the Claude SDK boundary. */
export class ProviderLaneUnsupportedError extends Error {
  readonly reason = PROVIDER_LANE_UNSUPPORTED;
  constructor() {
    super(PROVIDER_LANE_UNSUPPORTED);
    this.name = "ProviderLaneUnsupportedError";
  }
}

/** The SdkCredential of a decoded binding. */
export function sdkCredentialFromBinding(b: ClaimProviderBinding): SdkCredential {
  if (b.engine !== "claude") throw new ProviderLaneUnsupportedError();
  return { kind: "provider", baseUrl: b.base_url, authStyle: b.auth_style, key: b.credential, modelMap: b.model_map };
}

/**
 * PRD #4320 P7: a provider run reports usage tokens but never cost. The SDK prices with the vendor
 * table, so a mapped gateway model has no valid basis; the result frame's `total_cost_usd` and each
 * `modelUsage` entry's `costUSD` are removed before the frame is emitted (the api then reads cost as
 * unreported). Returns the message unchanged when it carries neither.
 */
export function stripProviderCost(em: EmittedMessage): EmittedMessage {
  const p = em.payload;
  const hasTotal = Object.hasOwn(p, "total_cost_usd");
  const mu = p["modelUsage"];
  const muHasCost = isRecord(mu) && Object.values(mu).some((e) => isRecord(e) && Object.hasOwn(e, "costUSD"));
  if (!hasTotal && !muHasCost) return em;
  const payload: Record<string, unknown> = { ...p };
  delete payload["total_cost_usd"];
  if (muHasCost) {
    payload["modelUsage"] = Object.fromEntries(
      Object.entries(mu as Record<string, unknown>).map(([model, e]) => {
        if (!isRecord(e)) return [model, e];
        const { costUSD: _drop, ...rest } = e;
        return [model, rest];
      }),
    );
  }
  return { ...em, payload };
}

/** Whether a terminal HTTP status from a provider gateway is a gateway limit (429 rate limit, 529 overload). */
export function isGatewayLimitStatus(status: number | null | undefined): boolean {
  return status === 429 || status === 529;
}

/** The typed refusal of a model the bound map does not carry. Names the model; never rewrites it. */
export class ProviderModelUnmappedError extends Error {
  readonly reason = PROVIDER_MODEL_UNMAPPED;
  constructor(readonly model: string) {
    super(`${PROVIDER_MODEL_UNMAPPED}: model ${JSON.stringify(model)} is not in the provider's model map`);
    this.name = "ProviderModelUnmappedError";
  }
}

/**
 * Resolve a requested model through a provider's map. Allowed: a Claude alias the map carries
 * (`opus`, `sonnet`, `haiku`, `fable`) or exactly one of the mapped target model strings. An empty
 * or unset model, or the SDK's `inherit`, means the CLI default slot, which is the `sonnet` alias. Anything else throws
 * {@link ProviderModelUnmappedError}. The returned string is what the SDK `model` option receives:
 * the alias or mapped target as given, never a rewrite.
 */
export function resolveProviderModel(model: string | undefined, modelMap: Readonly<Partial<Record<string, ClaimProviderModel>>>): string {
  const effective = model === undefined || model.trim() === "" || model === "inherit" ? "sonnet" : model;
  if ((ALIASES as readonly string[]).includes(effective)) {
    if (modelMap[effective as Alias] !== undefined) return effective;
    throw new ProviderModelUnmappedError(effective);
  }
  for (const alias of ALIASES) if (modelMap[alias]?.model === effective) return effective;
  throw new ProviderModelUnmappedError(effective);
}

/** Whether a decoded binding's model map carries an `effort` on any entry (issue #5115): the presence test the
 *  api applies to the pinned revision (fn_provider_effort_protocol_admits), so a binding the api offered only to a
 *  worker advertising PROVIDER_MODEL_EFFORT_CAPABILITY is refused on a registration that did not. decodeModel has
 *  already refused a malformed value, so here a present key is a closed-set value. */
export function providerBindingHasEffort(binding: ClaimProviderBinding): boolean {
  return Object.values(binding.model_map).some(entry => entry !== undefined && Object.hasOwn(entry, "effort"));
}

/** The slice of a Claude model map the effort rule reads. Both the claim wire type and the SDK credential's map satisfy it. */
export type EffortModelMap = Readonly<Partial<Record<string, { model: string; effort?: ProviderModelEffort }>>>;

/**
 * Issue #5115: the model-map entry the SDK will route `model` to. `model` is what the SDK receives: a
 * Claude alias (`opus`) or a mapped gateway id, as {@link resolveProviderModel} returns it. The alias key
 * is tried first, then the gateway model compared case-insensitively (the CLI lowercases the name it
 * applies a capability to). An empty, unset or `inherit` model is the CLI default slot, `sonnet`.
 * Undefined when the map does not carry it; that is not a refusal here (resolveProviderModel refuses).
 */
function providerModelEntry(modelMap: EffortModelMap, model: string | undefined): { model: string; effort?: ProviderModelEffort } | undefined {
  const effective = model === undefined || model.trim() === "" || model === "inherit" ? "sonnet" : model;
  if ((ALIASES as readonly string[]).includes(effective)) return modelMap[effective];
  const wanted = effective.toLowerCase();
  for (const alias of ALIASES) {
    const entry = modelMap[alias];
    if (entry !== undefined && entry.model.toLowerCase() === wanted) return entry;
  }
  return undefined;
}

/** Whether the call's model resolves to a map entry whose effort is `off`: no effort may be sent for it.
 *  The CLI's capability is keyed by the lowercased gateway model, so the model is off when ANY entry that
 *  names the same gateway model (case-insensitively) is off, not only the first one found. The server
 *  already requires such entries to agree; this keeps the worker safe if they ever do not. */
export function providerEffortOff(modelMap: EffortModelMap | undefined, model: string | undefined): boolean {
  if (modelMap === undefined) return false;
  const entry = providerModelEntry(modelMap, model);
  if (entry === undefined) return false;
  const wanted = entry.model.toLowerCase();
  return ALIASES.some((alias) => {
    const other = modelMap[alias];
    return other !== undefined && other.model.toLowerCase() === wanted && other.effort === "off";
  });
}

/**
 * Issue #5115 (D3): what the provider model-map rule did to one model call's effort, for the per-path
 * run notice. `requested` is the effort as resolved before the rule (undefined: none was requested, so the
 * engine's own default would have applied).
 */
export type ProviderEffortChange =
  | { readonly kind: "off"; readonly requested: HarnessEffort | undefined }
  | { readonly kind: "mapped"; readonly requested: HarnessEffort | undefined; readonly mapped: HarnessEffort };

/** The effort one model call sends after the provider rule, plus what changed (absent: nothing did). */
export interface ProviderEffortDecision<E extends string> {
  readonly effort: E | HarnessEffort | undefined;
  readonly change?: ProviderEffortChange;
}

/**
 * Issue #5115 (D3): the one precedence rule for a provider model-map entry's `effort`, applied per model call.
 * - `off`: send nothing. Reported as a change when a level was requested or the request was uzi's built-in
 *   default (including a pass that sends nothing and lets the engine apply its own default).
 * - a level: replaces the request only when `requestedIsBuiltin` (the claim's `*_builtin` flag, or a pass
 *   whose effort uzi chooses itself); an explicit request (run override, template pin, eval
 *   candidate pin, explicit reviewer effort, account level, account Runtime default) stands.
 * - absent (or no entry: a vendor run): no change.
 * Decide from the `*_builtin` flag; a cross-check checker, which has no flag, passes its
 *   `cross_check.effort_source === "cross-check default"` as `requestedIsBuiltin`, and a pass whose
 *   effort uzi chooses itself (summary, plan coverage) passes `true`.
 */
export function resolveProviderEffort<E extends string>(
  entry: { readonly effort?: ProviderModelEffort } | undefined,
  requested: E | undefined,
  requestedIsBuiltin: boolean,
): ProviderEffortDecision<E> {
  const mapped = entry?.effort;
  if (mapped === undefined) return { effort: requested };
  const before = isHarnessEffort(requested) ? requested : undefined;
  if (mapped === "off") {
    return requested !== undefined || requestedIsBuiltin ? { effort: undefined, change: { kind: "off", requested: before } } : { effort: undefined };
  }
  if (!requestedIsBuiltin) return { effort: requested };
  if (requested === mapped) return { effort: requested };
  return { effort: mapped, change: { kind: "mapped", requested: before, mapped } };
}

/** The run-notice text for a {@link ProviderEffortChange} on `model` (the gateway model or slot the call used). */
export function providerEffortNoticeText(model: string, change: ProviderEffortChange): string {
  const was = change.requested === undefined ? "the engine default" : `${change.requested} (uzi default)`;
  if (change.kind === "off") {
    const requested = change.requested === undefined ? "the engine default" : change.requested;
    return `provider model ${JSON.stringify(model)} is mapped with effort off: no reasoning effort sent (requested ${requested})`;
  }
  return `provider model ${JSON.stringify(model)} maps effort ${change.mapped}: it replaces ${was}`;
}

/** The SDK model-map entry a Claude call routes to, with the same-gateway-model `off` rule folded in: when any
 *  entry naming the same gateway model is `off`, the returned entry reads as `off`. */
export function sdkProviderEffortEntry(modelMap: EffortModelMap | undefined, model: string | undefined): { readonly model: string; readonly effort?: ProviderModelEffort } | undefined {
  if (modelMap === undefined) return undefined;
  const entry = providerModelEntry(modelMap, model);
  if (entry === undefined) return undefined;
  return providerEffortOff(modelMap, model) ? { model: entry.model, effort: "off" } : entry;
}

/** One run-notice a Claude model call's provider effort decision asks for: the gateway model the call
 *  routed to (the per-run dedup key) and the exact `status` text. */
export interface ProviderEffortNotice {
  readonly model: string;
  readonly text: string;
  /** What the rule made the call send (`off` or the mapped level). Two slots may share a gateway model at different
   *  levels, so {@link providerEffortNoticeOnce} dedups on the model AND this, never on the model alone. */
  readonly effort?: string;
}

/** A {@link ProviderEffortDecision} plus the run notice its `change` asks for. */
export interface SdkEffortDecision<E extends string> extends ProviderEffortDecision<E> {
  readonly notice?: ProviderEffortNotice;
}

/**
 * Issue #5115 (D3): a model-map `entry`'s effort rule applied to one model call, plus the run notice a `change`
 * asks for. The notice is keyed by the entry's gateway model (the dedup key). Both engines go through it: the
 * Claude SDK (via {@link sdkEffortDecision}) and every Codex turn sink (lead, child, advice, checker). No entry
 * (a vendor run, or a model the map does not carry): the request stands.
 */
export function providerEntryEffortDecision<E extends string>(
  entry: { readonly model: string; readonly effort?: ProviderModelEffort } | undefined,
  requested: E | undefined,
  requestedIsBuiltin: boolean,
): SdkEffortDecision<E> {
  const decision = resolveProviderEffort(entry, requested, requestedIsBuiltin);
  if (decision.change === undefined || entry === undefined) return decision;
  const effort = decision.change.kind === "off" ? "off" : decision.change.mapped;
  return { ...decision, notice: { model: entry.model, text: providerEffortNoticeText(entry.model, decision.change), effort } };
}

/**
 * Issue #5115 (D3, Claude): the one place a Claude SDK call turns its effort request into the effort it
 * sends. `requested` is the effort as resolved before the provider rule and `requestedIsBuiltin` says
 * whether uzi chose it itself (the claim's `*_builtin` flag, or a pass whose effort uzi picks). The
 * model's map entry (same-gateway-model `off` rule included) then decides per
 * {@link resolveProviderEffort}; a `change` also carries the notice text for the run. No map (a vendor
 * run) or no entry for the model: the request stands.
 */
export function sdkEffortDecision<E extends string>(
  modelMap: EffortModelMap | undefined,
  model: string | undefined,
  requested: E | undefined,
  requestedIsBuiltin: boolean,
): SdkEffortDecision<E> {
  return providerEntryEffortDecision(sdkProviderEffortEntry(modelMap, model), requested, requestedIsBuiltin);
}

/**
 * Issue #5115: a per-claim sink for provider-effort notices. The returned function emits `text` the first time
 * it sees a model (case-insensitively) at one effort outcome and ignores every later notice for the same pair, so a
 * claim says it once per model however many turns, phases or subagents call it (a resumed run gets a new claim,
 * which announces again). Slots sharing a gateway model at different levels each get their own, truthful notice
 * rather than the second being hidden by the first; the outcome is the notice's `effort`, never its text, so a
 * different "requested" wording for the same outcome stays one notice.
 */
export function providerEffortNoticeOnce(emit: (text: string) => void): (notice: ProviderEffortNotice | undefined) => void {
  const seen = new Set<string>();
  return (notice) => {
    if (notice === undefined) return;
    const key = `${notice.model.toLowerCase()}\u0000${notice.effort ?? ""}`;
    if (seen.has(key)) return;
    seen.add(key);
    emit(notice.text);
  };
}

/**
 * Resolve every explicit model of a subagent roster through a provider's map (PRD #4320 module 7:
 * templates and repo-sourced agents alike). An agent with no `model`, or `model: inherit`, inherits the lead's, which the
 * caller has already resolved; an unmapped one throws {@link ProviderModelUnmappedError} naming it.
 * Nothing is rewritten.
 */
export function assertAgentModelsMapped(
  agents: Record<string, { model?: string }>,
  modelMap: Readonly<Partial<Record<string, ClaimProviderModel>>>,
): void {
  for (const def of Object.values(agents)) {
    if (def.model !== undefined && def.model !== "" && def.model !== "inherit") resolveProviderModel(def.model, modelMap);
  }
}


/** The slice of a Codex model map the effort rule reads (the claim wire type satisfies it). */
type CodexEffortModelMap = Readonly<Partial<Record<string, { readonly model: string; readonly effort?: ProviderModelEffort }>>>;

/** Whether any slot of a Codex model map that names gateway model `model` is `off`: the runtime keys its
 *  behaviour on the gateway model name, so one `off` slot makes the model effortless. The server already
 *  requires slots naming the same gateway model to agree on `off`; this keeps the worker safe if they do not. */
function codexModelEffortOff(modelMap: CodexEffortModelMap, model: string): boolean {
  return Object.values(modelMap).some(entry => entry?.model === model && entry.effort === "off");
}

/**
 * Issue #5115: the effort entry a Codex call routed to map slot `slot` is governed by, with the
 * same-gateway-model `off` rule folded in (any slot naming the same gateway model that is `off` makes it
 * read as `off`). Undefined when the slot is absent. Children and advice passes resolve their own slot.
 */
export function codexSlotEffortEntry(modelMap: CodexEffortModelMap, slot: string): { readonly model: string; readonly effort?: ProviderModelEffort } | undefined {
  const entry = modelMap[slot];
  if (entry === undefined) return undefined;
  return codexModelEffortOff(modelMap, entry.model) ? { model: entry.model, effort: "off" } : entry;
}

/** Whether a Codex model map carries an effort on any slot (a map with none keeps every turn byte-identical to a
 *  run without the rule). */
export function codexModelMapHasEffort(modelMap: CodexEffortModelMap): boolean {
  return Object.values(modelMap).some(entry => entry?.effort !== undefined);
}

/** The typed reason a Codex provider binding is refused at claim admission when an `off` entry cannot be
 *  honoured by the pinned runtime (issue #5115, owner decision O1; fail closed, nothing is sent). */
export const PROVIDER_EFFORT_OFF_UNENFORCEABLE = "provider_effort_off_unenforceable";

/**
 * Issue #5115 (O1): the pinned built-in slug the first `off` entry of a Codex model map names, or undefined
 * when every `off` entry names a gateway model the runtime leaves effortless. The runtime injects its own
 * default effort for a built-in model name even when the worker sends none, so `off` cannot be honoured
 * there. Checks every slot, used or not: the api refuses the same maps at write time.
 */
export function codexEffortOffUnenforceableSlug(modelMap: Readonly<Partial<Record<string, { readonly model: string; readonly effort?: ProviderModelEffort }>>>): string | undefined {
  for (const entry of Object.values(modelMap)) {
    if (entry?.effort !== "off") continue;
    const slug = codexBuiltinEffortSlug(entry.model);
    if (slug !== undefined) return slug;
  }
  return undefined;
}

/** Internal Codex selections may use default; an explicit owner pin must have its own slot. */
export function resolveCodexProviderModelSlot(
  model: string | undefined,
  modelMap: ClaimCodexProviderBinding["model_map"],
  explicit = false,
): keyof ClaimCodexProviderBinding["model_map"] {
  if (model !== undefined && Object.hasOwn(modelMap, model)) return model as keyof typeof modelMap;
  if (explicit) throw new ProviderModelUnmappedError(model ?? "");
  return "default";
}
