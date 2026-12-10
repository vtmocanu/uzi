import { AsyncLocalStorage } from "node:async_hooks";
import { scanJsonText, verdictScanLimits } from "./bounded-json.js";
import type { EvalGradeClaim } from "./eval-grade-contract.js";
import { withLogGuard } from "./log.js";
import type { ClaimCodexProviderBinding } from "./protocol.js";
import { decodeProviderBinding } from "./provider-binding.js";
import { goHtmlEscaped, makeProviderKeyCheck, makeProviderRawCheck, providerKeyShapeRefusal } from "./provider-verdict-guard.js";
import { providerKeyForms } from "./redact.js";
import { RUN_ID_RE } from "./util.js";

export const CODEX_PROVIDER_OPERATOR_EVAL_CAPABILITY = "codex_provider_operator_eval_v1";

export class EvalOutputGuardError extends Error {
  constructor(code: "eval_output_guard_claim" | "eval_output_guard_key_shape" | "eval_output_guard_setup" | "eval_output_guard_refused" | "eval_output_guard_lead_config") {
    super(code);
    this.name = "EvalOutputGuardError";
  }
}

/** Initial claim assertion only. Direct callers re-decode the binding before installing the guard. */
export function validateEvalOutputGuard(claim: EvalGradeClaim, decoded = false): ClaimCodexProviderBinding | undefined {
  const marker = claim?.organization_output_guard_required;
  if (marker === undefined) return undefined;
  if (marker !== true || (claim.kind !== "eval_trial" && claim.kind !== "eval_grade") ||
      typeof claim.run_id !== "string" || !RUN_ID_RE.test(claim.run_id) ||
      !Number.isSafeInteger(claim.claim_generation) || claim.claim_generation! < 1 ||
      (claim.kind === "eval_trial" && (claim.eval_trial === undefined || claim.eval_grade !== undefined)) ||
      (claim.kind === "eval_grade" && (claim.eval_trial !== undefined || claim.eval_grade?.harness !== "codex" ||
        (claim.eval_grade.mode !== "single" && claim.eval_grade.mode !== "pairwise") ||
        claim.eval_grade.codex_capability !== undefined || claim.eval_grade.codex_auth_mode !== undefined))) {
    throw new EvalOutputGuardError("eval_output_guard_claim");
  }
  let provider;
  try {
    provider = decoded ? claim.secrets?.provider : decodeProviderBinding(claim.secrets);
  } catch {
    throw new EvalOutputGuardError("eval_output_guard_claim");
  }
  if (provider?.engine !== "codex") throw new EvalOutputGuardError("eval_output_guard_claim");
  if (providerKeyShapeRefusal(provider.credential)) throw new EvalOutputGuardError("eval_output_guard_key_shape");
  return provider;
}

const scope = new AsyncLocalStorage<EvalOutputGuard>();
// The eval JSON sinks fit below this cap (the batcher sends at most one 900 KiB
// frame plus its envelope). The scanner also bounds depth and node count.
const maxWireBytes = 4 * 1024 * 1024;

class EvalOutputGuard {
  readonly forms: readonly string[];
  private failure?: EvalOutputGuardError;
  private readonly decodedHit: ReturnType<typeof makeProviderKeyCheck>;
  private readonly rawHit: ReturnType<typeof makeProviderRawCheck>;

  constructor(readonly runId: string, readonly generation: number, key: string) {
    this.forms = providerKeyForms(key);
    this.decodedHit = makeProviderKeyCheck(this.forms);
    this.rawHit = makeProviderRawCheck(this.forms);
  }

  requireGeneration(generation: number | undefined): void {
    if (generation !== this.generation) this.refuse();
  }

  markRefused(): EvalOutputGuardError {
    return this.failure ??= new EvalOutputGuardError("eval_output_guard_refused");
  }

  refuse(): never {
    throw this.markRefused();
  }

  check(): void {
    if (this.failure) throw this.failure;
  }

  encode(serialize: () => string | undefined): string {
    this.check();
    try {
      // fetch converts a string body to UTF-8. Inspect the same text it will send.
      const encoded = serialize();
      if (encoded !== undefined && Buffer.byteLength(encoded) <= maxWireBytes) {
        const wire = Buffer.from(encoded).toString("utf8");
        const projected = goHtmlEscaped(wire);
        if (!this.rawHit(wire) && (projected === wire || !this.rawHit(projected)) &&
            scanJsonText(wire, {
              ...verdictScanLimits(maxWireBytes),
              maxDepth: 64,
              maxNodes: 65_536,
              dedupeMembers: true,
              visit: decoded => {
                // Raw grade JSON need not use the same escapes as Go's encoder.
                if (this.decodedHit(decoded) || this.rawHit(goHtmlEscaped(JSON.stringify(decoded)))) this.refuse();
              },
            }) === "ok") return wire;
      }
    } catch { /* Serialization and scan errors are fixed refusals. */ }
    return this.refuse();
  }
}

export function currentEvalOutputGuard(runId: string): EvalOutputGuard | undefined {
  const guard = scope.getStore();
  return guard?.runId === runId ? guard : undefined;
}

export function withEvalOutputGuard<T>(claim: EvalGradeClaim, key: string, action: () => T): T {
  let installed = false;
  try {
    const guard = new EvalOutputGuard(claim.run_id, claim.claim_generation!, key);
    // Shared helpers use their own loggers. The scope also protects those
    // records and follows work that outlives the immediate call.
    return scope.run(guard, () => withLogGuard({ forms: guard.forms, onRefusal: () => { guard.markRefused(); } }, () => {
      installed = true;
      return action();
    }));
  } catch (error) {
    if (installed) throw error;
    throw new EvalOutputGuardError("eval_output_guard_setup");
  }
}
