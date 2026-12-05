/** Fixed worker-authored diagnostics. Provider data never participates in classification. */
const DIAGNOSTICS = Object.freeze({
  provider_error: "Cross-check incomplete: provider reported an error.",
  checker_error_result: "Cross-check incomplete: checker returned an unsuccessful result.",
  transport_ended: "Cross-check incomplete: checker event stream ended without a terminal result.",
  no_complete_verdict: "Cross-check incomplete: terminal result contained no complete verdict.",
  tool_budget_exceeded: "Cross-check incomplete: Codex checker exceeded its tool-call budget.",
  unknown_execution_error: "Cross-check incomplete: execution error; specific cause not recorded.",
  // PRD #4322: the provider-bound key guards. Each is its own code so a log or test can tell the guard that refused.
  provider_redaction_withheld: "Cross-check incomplete: checker result could not be screened for the provider key.",
  provider_key_residual: "Cross-check incomplete: checker result carried the provider key in an encoded form.",
  provider_key_sink: "Cross-check incomplete: provider key found in checker output at delivery.",
  provider_frame_bound: "Cross-check incomplete: checker event frame exceeded its size or nesting bound.",
  provider_stdout_refused: "Cross-check incomplete: checker output stream was refused.",
  // PRD #4322 D38: the provider key's shape, refused before any model or gateway request (providerKeyShapeRefusal). The text names the rule, never the key or the clause the key broke.
  // `uzi run logs` renders a diagnostic cell cut at 200 runes (api/cmd/uzi/run_render.go, capCell): keep the text under it so no clause is lost.
  provider_key_shape: "Cross-check incomplete: the provider key cannot be screened safely. Use 16-4096 visible ASCII characters without quote, backslash, comma, colon, bracket or brace; not only number characters.",
});
type DiagnosticCode = keyof typeof DIAGNOSTICS;
/** The codes whose check never reached a model: the checker is unavailable, not failed. Every other code is a model error. */
const CHECKER_UNAVAILABLE: ReadonlySet<DiagnosticCode> = new Set<DiagnosticCode>(["provider_key_shape"]);
// Pinned SDKAssistantMessageError literals: worker-pinned, never provider text.
const PROVIDER_CLASSES = Object.freeze([
  "authentication_failed", "oauth_org_not_allowed", "account_on_hold", "verification_required",
  "billing_error", "rate_limit", "overloaded", "invalid_request", "model_not_found",
  "server_error", "unknown", "max_output_tokens", "cloud_credential_error",
] as const);
type ProviderClass = typeof PROVIDER_CLASSES[number];
const trusted = new WeakMap<object, { code: DiagnosticCode; providerClass?: ProviderClass }>();

/** The pinned literal equal to `value`, else undefined. Returns the pinned copy, never the input. */
export function providerClassOf(value: unknown): ProviderClass | undefined {
  return typeof value === "string" ? PROVIDER_CLASSES.find((c) => c === value) : undefined;
}

/** A provider_error branded with the pinned class of `value` (when it is one). Reads no property of `value`. */
export function crossCheckProviderError(value: unknown): Error {
  const error = new Error("cross-check model error");
  const providerClass = providerClassOf(value);
  trusted.set(error, providerClass === undefined ? { code: "provider_error" } : { code: "provider_error", providerClass });
  return error;
}

/** Only worker-created errors carry a diagnostic; copying properties or prototypes cannot brand one. */
export function crossCheckExecutionError(code: DiagnosticCode): Error {
  // Internal messages are worker-authored; emitted diagnostics use only DIAGNOSTICS.
  const messages: Record<DiagnosticCode, string> = {
    provider_error: "cross-check model error",
    checker_error_result: "cross-check model error: terminal turn unsuccessful",
    transport_ended: "cross-check ended without a result or terminal turn",
    no_complete_verdict: "cross-check terminal turn has no complete verdict",
    tool_budget_exceeded: "cross-check cumulative tool budget exceeded",
    unknown_execution_error: "cross-check execution error",
    provider_redaction_withheld: "cross-check provider redaction withheld the verdict",
    provider_key_residual: "cross-check verdict carries the provider key in an encoded form",
    provider_key_sink: "cross-check output carries the provider key at delivery",
    provider_frame_bound: "cross-check event frame exceeds its bound",
    provider_stdout_refused: "cross-check output stream refused",
    provider_key_shape: "cross-check provider key shape refused",
  };
  const error = new Error(messages[code]);
  trusted.set(error, { code });
  return error;
}

/** Read no properties of an untrusted throw. Passing undefined forces the unknown pair. */
export function crossCheckDiagnostic(error: unknown, stage: "plan" | "code", harness: "claude" | "codex") {
  const brand = ((typeof error === "object" && error !== null) || typeof error === "function") ? trusted.get(error) : undefined;
  const code = brand?.code ?? "unknown_execution_error";
  const reasonClass: "model_error" | "checker_unavailable" = CHECKER_UNAVAILABLE.has(code) ? "checker_unavailable" : "model_error";
  const providerClass = code === "provider_error" && harness === "claude" ? brand?.providerClass : undefined;
  return Object.freeze({
    event: "cross_check_diagnostic" as const, stage, harness, reason_class: reasonClass,
    code, ...(providerClass === undefined ? {} : { provider_class: providerClass }),
    text: DIAGNOSTICS[code],
  });
}
