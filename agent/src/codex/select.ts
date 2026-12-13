// PRD #1171 (M3, item 6 "Dark selection and secret registration") — the pure,
// fail-closed discriminator that turns a claim's optional Codex secret block into a
// run-time selection DECISION.
//
// The load-bearing rule (PRD §6, §Success 7): presence of a COMPLETE server-owned
// Codex binding selects Codex; a present-but-BROKEN binding fails closed BEFORE any
// model work and NEVER silently falls back to Claude; only true ABSENCE of the block
// takes the exact Claude path. This module is that decision and nothing else — it is
// pure (no I/O, no logging), and it never echoes the access token or capability into
// an error, since both are secrets.
//
// This pass delivers the TYPE + the DECISION only. Wiring the decision into
// makeExecutor / runner.ts / main.ts is a separate later unit.

import type { ClaimCodexProviderBinding, ClaimProviderModel } from "../protocol.js";
import { codexEffortOffUnenforceableSlug, decodeProviderBinding, PROVIDER_EFFORT_OFF_UNENFORCEABLE, ProviderBindingError, ProviderLaneUnsupportedError } from "../provider-binding.js";

// --- Branded validated binding ------------------------------------------------
// A module-private brand: the ONLY way to obtain a `CodexBinding` is through
// {@link selectCodexBinding}'s validator, so downstream credential-bridge code can
// never manufacture one from an unvalidated object literal. Branding is compile-time
// only; at runtime a binding is a plain object.
declare const codexBindingBrand: unique symbol;

/**
 * A validated Codex binding. Carries only the fields the credential bridge (M4)
 * needs, in the worker's own naming:
 *
 *   * `authMode` — the discriminator; "subscription" is the only mode that may
 *     refresh, "api_key" can never refresh.
 *   * `accessToken` / `capability` — non-empty, server-owned; SECRETS (never logged).
 *   * `generation` — present IFF subscription (the worker's initial observedGeneration
 *     for coordinated refresh); ABSENT for api_key.
 *   * `chatgptAccountId` / `chatgptPlanType` — subscription-only, server-owned inputs for
 *     pinned app-server. The callback's previousAccountId is an untrusted hint.
 *
 * Obtainable only via {@link selectCodexBinding}; the brand blocks object-literal
 * forgery.
 */
interface CodexBindingBase {
  readonly [codexBindingBrand]: true;
  readonly accessToken: string;
  readonly capability: string;
}

export type CodexBinding = CodexBindingBase &
  (
    | {
        readonly authMode: "subscription";
        readonly generation: number;
        readonly chatgptAccountId: string;
        readonly chatgptPlanType: null;
      }
    | {
        readonly authMode: "api_key";
        readonly generation?: never;
        readonly chatgptAccountId?: never;
        readonly chatgptPlanType?: never;
      }
  );

declare const codexProviderAuthorityBrand: unique symbol;

/** Separate from vendor CodexBinding: no vendor capability or credential mode.
 * The destination, model map and key form one immutable execution snapshot. */
export interface CodexProviderExecutionAuthority {
  readonly [codexProviderAuthorityBrand]: true;
  readonly authMode: "provider";
  readonly providerBinding: Readonly<Omit<ClaimCodexProviderBinding, "model_map">> & {
    readonly model_map: Readonly<{ default: Readonly<ClaimProviderModel> } &
      Partial<Record<keyof ClaimCodexProviderBinding["model_map"], Readonly<ClaimProviderModel>>>>;
  };
}

export type CodexExecutionAuthority = CodexBinding | CodexProviderExecutionAuthority;

/** Mint from a decoded provider claim, defensively revalidating and copying before freezing.
 * Exclusivity with vendor secrets remains the claim decoder caller's responsibility. */
export function createCodexProviderExecutionAuthority(
  binding: ClaimCodexProviderBinding,
): CodexProviderExecutionAuthority {
  const snapshot = decodeProviderBinding({ provider: binding });
  if (snapshot?.engine !== "codex") throw new ProviderBindingError("expected codex engine");
  // Issue #5115 (O1): fail closed, before any send, on an `off` entry the runtime cannot honour. Every Codex
  // consumer mints its authority here; main.ts turns this refusal into a FailClosedExecutor.
  const unenforceable = codexEffortOffUnenforceableSlug(snapshot.model_map);
  if (unenforceable !== undefined) throw new CodexSelectionError("provider_effort_off_unenforceable", unenforceable);
  for (const entry of Object.values(snapshot.model_map)) Object.freeze(entry);
  Object.freeze(snapshot.model_map);
  Object.freeze(snapshot);
  return Object.freeze({ authMode: "provider", providerBinding: snapshot }) as CodexProviderExecutionAuthority;
}

/** The dark selection decision. `claude` is the exact legacy Claude path (absence);
 *  `codex` carries a validated binding (a complete server-owned Codex block). */
export type CodexSelection = { kind: "claude" } | { kind: "codex"; binding: CodexBinding };

/** Consumer selection validates credential exclusivity before choosing an engine. */
export function selectCodexExecutionAuthority(
  secrets: CodexClaimView & { readonly provider?: unknown; readonly anthropic_oauth_token?: string },
): { kind: "claude" } | { kind: "codex"; binding: CodexExecutionAuthority } {
  let provider;
  try { provider = decodeProviderBinding(secrets); }
  catch { throw new ProviderLaneUnsupportedError(); }
  if (provider?.engine === "codex") {
    return { kind: "codex", binding: createCodexProviderExecutionAuthority(provider) };
  }
  return selectCodexBinding(secrets);
}

// --- Bounded, secret-free failure ---------------------------------------------

/** The closed set of reasons a present Codex block is rejected. Programmatic and
 *  safe to surface; none of these ever carries a token/capability value. */
export type CodexSelectionErrorReason =
  | "not_an_object"
  | "invalid_auth_mode"
  | "invalid_access_token"
  | "invalid_capability"
  | "subscription_missing_generation"
  | "subscription_generation_not_finite"
  | "subscription_generation_not_safe_integer"
  | "subscription_generation_negative"
  | "subscription_invalid_account_id"
  | "subscription_invalid_plan_type"
  | "api_key_unexpected_subscription_fields"
  | "provider_effort_off_unenforceable";

/** Static, bounded messages. Nothing from the claim block is interpolated here: the
 *  access token and capability are secrets, and even the auth_mode is untrusted
 *  attacker-shaped data. The one addition is the optional closed-set `detail` the
 *  {@link CodexSelectionError} constructor appends for `provider_effort_off_unenforceable`:
 *  a pinned built-in slug the runtime ships, never a value read from the block. */
const REASON_MESSAGES: Record<CodexSelectionErrorReason, string> = {
  not_an_object: "Codex claim block is present but is not an object",
  invalid_auth_mode: "Codex claim block has a missing or unrecognized auth_mode",
  invalid_access_token: "Codex claim block is missing a valid access_token",
  invalid_capability: "Codex claim block is missing a valid capability",
  subscription_missing_generation: "Codex subscription claim is missing its generation",
  subscription_generation_not_finite: "Codex subscription claim generation is not a finite number",
  subscription_generation_not_safe_integer: "Codex subscription claim generation is not a safe integer",
  subscription_generation_negative: "Codex subscription claim generation must be nonnegative",
  subscription_invalid_account_id: "Codex subscription claim is missing its verified account id",
  subscription_invalid_plan_type: "Codex subscription claim plan type must be null",
  api_key_unexpected_subscription_fields: "Codex api_key claim must not carry subscription metadata",
  // Issue #5115 (O1): a frozen `off` entry on a gateway name the pinned runtime resolves to a built-in model.
  provider_effort_off_unenforceable: `${PROVIDER_EFFORT_OFF_UNENFORCEABLE}: a mapped model with effort off names a built-in Codex model whose default effort the runtime applies itself`,
};

/**
 * Thrown when a Codex block is PRESENT but not a complete, valid binding. This is the
 * fail-closed path: it fires before any model work and is never swallowed into a
 * Claude fallback. The message is a bounded static string; the machine-readable
 * {@link CodexSelectionErrorReason} is on `reason`. Neither carries the token or
 * capability value.
 */
export class CodexSelectionError extends Error {
  readonly reason: CodexSelectionErrorReason;
  /** `detail` is an optional closed-set name (never a value from the claim block): the pinned slug of
   *  {@link CodexSelectionErrorReason} `provider_effort_off_unenforceable`. */
  constructor(reason: CodexSelectionErrorReason, detail?: string) {
    super(detail === undefined ? REASON_MESSAGES[reason] : `${REASON_MESSAGES[reason]} ("${detail}")`);
    this.name = "CodexSelectionError";
    this.reason = reason;
  }
}

// --- The decision -------------------------------------------------------------

/** The minimal claim shape this discriminator reads. The codex block is typed
 *  `unknown` on purpose: it arrives from untrusted JSON, so it is validated at
 *  run time rather than trusted from a compile-time type. A real
 *  {@link import("../protocol.js").ClaimSecrets} is assignable to this. */
export interface CodexClaimView {
  readonly codex?: unknown;
}

/**
 * The dark selection decision.
 *
 *   * codex block ABSENT (key missing / `undefined`) → `{ kind: "claude" }`. Absence
 *     is normal and is NEVER an error — this is the exact legacy Claude path.
 *   * codex block PRESENT and a complete, valid binding → `{ kind: "codex", binding }`.
 *   * codex block PRESENT but malformed/incomplete → THROW {@link CodexSelectionError}
 *     (fail closed; never a silent Claude fallback).
 */
export function selectCodexBinding(claim: CodexClaimView): CodexSelection {
  const raw = claim.codex;
  if (raw === undefined) {
    // True absence: the ordinary Claude claim. No error, ever.
    return { kind: "claude" };
  }
  // Present ⇒ it MUST validate to a complete binding, or we fail closed. Anything
  // that is not a complete server-owned binding (including a stray `null`, a
  // non-object, or an object missing/mistyping a field) throws here rather than
  // degrading to Claude.
  return { kind: "codex", binding: validateCodexBinding(raw) };
}

/** Validate an untrusted, present codex block into a branded {@link CodexBinding} or
 *  throw {@link CodexSelectionError}. The only mint point for the brand. */
function validateCodexBinding(raw: unknown): CodexBinding {
  if (typeof raw !== "object" || raw === null || Array.isArray(raw)) {
    throw new CodexSelectionError("not_an_object");
  }
  const record = raw as Record<string, unknown>;

  const authMode = record.auth_mode;
  if (authMode !== "subscription" && authMode !== "api_key") {
    throw new CodexSelectionError("invalid_auth_mode");
  }

  const accessToken = record.access_token;
  if (typeof accessToken !== "string" || accessToken.length === 0) {
    throw new CodexSelectionError("invalid_access_token");
  }

  const capability = record.capability;
  if (typeof capability !== "string" || capability.length === 0) {
    throw new CodexSelectionError("invalid_capability");
  }

  if (authMode === "subscription") {
    const generation = record.generation;
    if (typeof generation !== "number") {
      throw new CodexSelectionError("subscription_missing_generation");
    }
    if (!Number.isFinite(generation)) {
      throw new CodexSelectionError("subscription_generation_not_finite");
    }
    if (!Number.isSafeInteger(generation)) {
      throw new CodexSelectionError("subscription_generation_not_safe_integer");
    }
    if (generation < 0) {
      throw new CodexSelectionError("subscription_generation_negative");
    }
    const chatgptAccountId = record.chatgpt_account_id;
    if (typeof chatgptAccountId !== "string" || chatgptAccountId.length === 0) {
      throw new CodexSelectionError("subscription_invalid_account_id");
    }
    if (record.chatgpt_plan_type !== null) {
      throw new CodexSelectionError("subscription_invalid_plan_type");
    }
    return {
      authMode,
      accessToken,
      capability,
      generation,
      chatgptAccountId,
      chatgptPlanType: null,
    } as CodexBinding;
  }

  // api_key carries no subscription generation/account/plan fields. Any presence is
  // malformed, including an explicit null: reject rather than silently ignore it.
  if (
    record.generation !== undefined ||
    record.chatgpt_account_id !== undefined ||
    record.chatgpt_plan_type !== undefined
  ) {
    throw new CodexSelectionError("api_key_unexpected_subscription_fields");
  }
  return { authMode, accessToken, capability } as CodexBinding;
}

// --- Structural accessors (for the M4 credential bridge) ----------------------

/** The validated binding's auth mode. */
export function mode(binding: CodexBinding): "subscription" | "api_key" {
  return binding.authMode;
}

/** True only for a subscription binding. The credential bridge (M4) uses this to
 *  enforce structurally that an api_key run never invokes refresh. */
export function canRefresh(binding: CodexBinding): boolean {
  return binding.authMode === "subscription";
}
