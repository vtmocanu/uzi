import { RequestError, StateReportUnappliedError, CodexRequestFailure, CodexOperationAdmissionError } from "./client.js";
import { CrossCheckMalformedError } from "./codex/cross-check.js";
import { CrossCheckCheckerUnavailableError } from "./codex/model-rejection.js";
import { CrossCheckConfinementError } from "./cross-check-confinement.js";
import { CodexTransportError } from "./codex/transport.js";
import { TrustedExecutionRefusal } from "./trusted-execution-refusal.js";
import { CodexLaunchError, SupervisedChildExitTimeoutError, RunnerCommandNotStartedError } from "./codex/launcher.js";
import { CodexAppServerAuthError } from "./codex/appserver-auth.js";

/**
 * Issue #4897: a worker-log identity for a cross-check failure that can never carry error text. Every
 * value is a fixed literal chosen by exact prototype match or a validated number or allowlisted code;
 * `.constructor`, `.message` and an own or inherited `.name` property are never read (a genuine
 * DOMException's name comes only from the native getter), so a hostile error cannot put its own
 * text into the log. The class is a bounded hint, not an authenticated identity: an object built on
 * a recognised prototype (Object.create) reports that class. The prototype is read once and the same
 * snapshot selects both the name and whether a status may be read.
 */
export interface CrossCheckErrorIdentity {
  readonly error_name: string;
  readonly local_abort: boolean;
  readonly http_status?: number;
  readonly error_code?: string;
}

const NAMES = new Map<unknown, string>([
  [Error.prototype, "Error"], [SyntaxError.prototype, "SyntaxError"], [TypeError.prototype, "TypeError"],
  [RangeError.prototype, "RangeError"],
  [RequestError.prototype, "RequestError"], [StateReportUnappliedError.prototype, "StateReportUnappliedError"],
  [CodexRequestFailure.prototype, "CodexRequestFailure"], [CodexOperationAdmissionError.prototype, "CodexOperationAdmissionError"],
  [CrossCheckMalformedError.prototype, "CrossCheckMalformedError"],
  [CrossCheckCheckerUnavailableError.prototype, "CrossCheckCheckerUnavailableError"],
  [CrossCheckConfinementError.prototype, "CrossCheckConfinementError"],
  [CodexTransportError.prototype, "CodexTransportError"], [TrustedExecutionRefusal.prototype, "TrustedExecutionRefusal"],
  [CodexLaunchError.prototype, "CodexLaunchError"], [SupervisedChildExitTimeoutError.prototype, "SupervisedChildExitTimeoutError"],
  [RunnerCommandNotStartedError.prototype, "RunnerCommandNotStartedError"],
  [CodexAppServerAuthError.prototype, "CodexAppServerAuthError"],
]);

const STATUS_CLASSES = new Set<unknown>([RequestError.prototype, StateReportUnappliedError.prototype, CodexOperationAdmissionError.prototype]);

const CODES = new Set([
  "ECONNRESET", "ECONNREFUSED", "ECONNABORTED", "ETIMEDOUT", "EPIPE", "ENOTFOUND", "EAI_AGAIN", "EHOSTUNREACH", "ENETUNREACH",
  "ABORT_ERR", "ERR_STREAM_PREMATURE_CLOSE", "UND_ERR_SOCKET", "UND_ERR_CONNECT_TIMEOUT", "UND_ERR_HEADERS_TIMEOUT", "UND_ERR_BODY_TIMEOUT",
]);

function ownData(obj: unknown, key: string): unknown {
  if (typeof obj !== "object" || obj === null) return undefined;
  const d = Object.getOwnPropertyDescriptor(obj, key);
  return d && "value" in d ? d.value : undefined;
}

function nameOf(error: object, proto: unknown): string {
  if (proto === DOMException.prototype) {
    const getter = Object.getOwnPropertyDescriptor(DOMException.prototype, "name")?.get;
    const native: unknown = getter?.call(error);
    return native === "AbortError" || native === "TimeoutError" ? native : "DOMException";
  }
  return NAMES.get(proto) ?? "other";
}

export function crossCheckErrorIdentity(error: unknown, localAbort: boolean): CrossCheckErrorIdentity {
  try {
    if (typeof error !== "object" || error === null) return Object.freeze({ error_name: "other", local_abort: localAbort });
    const proto: unknown = Object.getPrototypeOf(error);
    const status = STATUS_CLASSES.has(proto) ? ownData(error, "status") : undefined;
    const httpStatus = typeof status === "number" && Number.isInteger(status) && status >= 100 && status <= 599 ? status : undefined;
    let code = ownData(error, "code");
    if (typeof code !== "string") code = ownData(ownData(error, "cause"), "code");
    const errorCode = typeof code === "string" && CODES.has(code) ? code : undefined;
    return Object.freeze({
      error_name: nameOf(error, proto), local_abort: localAbort,
      ...(httpStatus !== undefined ? { http_status: httpStatus } : {}),
      ...(errorCode !== undefined ? { error_code: errorCode } : {}),
    });
  } catch {
    return Object.freeze({ error_name: "other", local_abort: localAbort });
  }
}

type Subreason = NonNullable<ConstructorParameters<typeof CrossCheckMalformedError>[1]>;
// Keep in sync with CrossCheckMalformedSubreason in codex/cross-check.ts; the Record type makes a
// missing or extra member a compile error.
const SUBREASON_TABLE: Record<Subreason, true> = {
  invalid_json: true, verdict_schema: true, finding_schema: true, findings_cap: true, code_findings: true, result_cap: true,
  unknown: true, foreign_item: true, delta_after_completion: true, invalid_item_identity: true, stream_cap: true,
  completion_invalid: true, stream_mismatch: true, invalid_phase: true, structured_output_retries: true,
};
const SUBREASONS: ReadonlySet<unknown> = new Set(Object.keys(SUBREASON_TABLE));

export interface CrossCheckMalformedDetails {
  readonly subreason: string;
  readonly finalTextShape?: { final_text_bytes: number; final_text_empty: boolean; final_text_starts_with_code_fence: boolean };
}

export function crossCheckMalformedDetails(err: unknown): CrossCheckMalformedDetails {
  try {
    const sub = ownData(err, "subreason");
    const subreason = SUBREASONS.has(sub) ? (sub as string) : "unknown";
    const shape = ownData(err, "finalTextShape");
    const bytes = ownData(shape, "final_text_bytes");
    const empty = ownData(shape, "final_text_empty");
    const fence = ownData(shape, "final_text_starts_with_code_fence");
    if (typeof bytes === "number" && Number.isSafeInteger(bytes) && bytes >= 0 && typeof empty === "boolean" && typeof fence === "boolean") {
      return Object.freeze({ subreason, finalTextShape: Object.freeze({
        final_text_bytes: bytes, final_text_empty: empty, final_text_starts_with_code_fence: fence }) });
    }
    return Object.freeze({ subreason });
  } catch {
    return Object.freeze({ subreason: "unknown" });
  }
}
