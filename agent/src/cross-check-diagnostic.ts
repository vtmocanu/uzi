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
});
type DiagnosticCode = keyof typeof DIAGNOSTICS;
const trusted = new WeakMap<object, DiagnosticCode>();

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
  };
  const error = new Error(messages[code]);
  trusted.set(error, code);
  return error;
}

/** Read no properties of an untrusted throw. Passing undefined forces the unknown pair. */
export function crossCheckDiagnostic(error: unknown, stage: "plan" | "code", harness: "claude" | "codex") {
  const code = ((typeof error === "object" && error !== null) || typeof error === "function")
    ? trusted.get(error) ?? "unknown_execution_error" : "unknown_execution_error";
  return Object.freeze({
    event: "cross_check_diagnostic" as const, stage, harness, reason_class: "model_error" as const,
    code, text: DIAGNOSTICS[code],
  });
}
