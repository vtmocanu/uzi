// The Claude checker (PRDs #2460 and #2170): a read-only Claude SDK session that reviews a
// Codex lead's plan candidate or committed code. It is the mirror of codex/cross-check.ts (CodexCrossCheck) and is
// pluggable into CrossCheckRunner with the same `run` signature.
//
// Confinement is the isolated lane's, not a weaker copy (isolated-executor.ts):
//   1. `tools` (not `allowedTools`, which does not restrict under bypassPermissions) is exactly
//      Read, Grep, Glob; when the check requests structured output, the SDK's own end-turn
//      `StructuredOutput` carrier is additionally admitted by exact name in the gate, init check
//      and tool budget; `disallowedTools` names every shell, web, nested-agent and write tool.
//   2. A matcher-less PreToolUse gate denies any tool outside that set and EVERY tool until the
//      SDK's `system/init` frame has passed checkIsolatedInit (a latch that defaults to refuse).
//   3. The init check itself: tools, MCP servers, plugins, agents and skills must be exactly the
//      surface; guardIsolatedFrameRefusal refuses model output before a passing init.
//   4. ONE path guard (buildIsolatedPreToolUse -> buildPathGuardHook) rooted at the checkout,
//      worker credential paths and /run/uzi-secrets denied, plus Read of this session's own
//      authenticated SDK spill file (sdkHomeDir). The checker appends only a pattern guard for
//      the Glob `pattern` / Grep `glob` fields, which the path guard does not screen.
// The SDK child runs through spawnDetached (the runner uid under the uid split, a process-group
// kill on abort) with a full-replacement env.

import { claudeSdkSettings } from "./sdk-plugin-policy.js";
import path from "node:path";
import {
  EVAL_GRADE_BRIEF, EVAL_GRADE_CARRIER_LIMITS, EVAL_GRADE_REJECTIONS, EVAL_GRADE_RESULT_LIMIT, EVAL_GRADE_SCHEMA, InvalidEvalGradeResult,
  validateEvalGradeResult, type EvalGradeRejection,
} from "./eval-grade-contract.js";
import { extractToolPaths } from "./guardrails.js";
import { CODE_COVERAGE_LIMITS } from "./code-cross-check-coverage.js";
import type { ActivitySettle, CheckActivityRecorder } from "./cross-check-activity.js";
import type { EffortLevel, HookInput, HookJSONOutput, Options as SdkOptions, SpawnOptions, SpawnedProcess } from "@anthropic-ai/claude-agent-sdk";

import type { ClaimResponse } from "./protocol.js";
import { PROVIDER_LANE_UNSUPPORTED, resolveProviderModel, sdkCredentialFromBinding, sdkEffortDecision, stripProviderCost, type ProviderEffortNotice } from "./provider-binding.js";
import { makeTextRedactor, providerKeyForms, redactStrings, type TextRedactor } from "./redact.js";
import type { Logger } from "./log.js";
import type { Readable } from "node:stream";
import type { SdkQueryFn } from "./sdk-executor.js";
import { CODE_VERDICT_SCHEMA, PLAN_VERDICT_SCHEMA, codeCrossCheckBrief, codeCrossCheckBriefWithGuidance, codeGuidanceOf, planCheckerBrief, crossCheckPrompt, CrossCheckMalformedError, guardedProviderVerdict, validateCodeFindings, validateVerdict } from "./codex/cross-check.js";
import { boundedWalk, FRAME_WALK_LIMITS } from "./bounded-json.js";
import { ClaudeStdoutGuard } from "./claude-stdout-guard.js";
import { CrossCheckCheckerUnavailableError } from "./codex/model-rejection.js";
import {
  buildIsolatedPreToolUse,
  checkIsolatedInit,
  guardIsolatedFrameRefusal,
  isolateSdkEnv,
  isolatedDisallowedTools,
  STRUCTURED_OUTPUT_CARRIER,
  type InitGate,
  type IsolationSurface,
} from "./isolated-executor.js";
import { buildSdkEnv, type SdkCredential } from "./sdk-env.js";
import { crossCheckDiagnostic, crossCheckExecutionError, crossCheckProviderError, providerClassOf } from "./cross-check-diagnostic.js";
import { defaultQueryFn, isErrorResult, isResult, mapSdkMessage, promptStream } from "./sdk-messages.js";
import { killProcessGroup, killProcessGroupOnly, processGroupPresent, spawnDetached } from "./sdk-spawn.js";
import { CrossCheckConfinementError, priorCrossCheckFailure } from "./cross-check-confinement.js";
import { assertResidueQuarantineOpen } from "./residue-quarantine.js";

/** The checker's whole tool surface: read-only, no MCP, no plugin, no skill. */
const CHECKER_SURFACE: IsolationSurface = { tools: ["Read", "Grep", "Glob"], mcpServers: [], plugins: [], skills: [] };

/** The checker surface, with the structured-output carrier admitted only when the check sets `outputFormat`. */
export function checkerSurface(structured: boolean): IsolationSurface {
  return structured ? { ...CHECKER_SURFACE, structuredOutputCarrier: STRUCTURED_OUTPUT_CARRIER } : CHECKER_SURFACE;
}

/** The verdict is the result frame's structured_output (serialized) when present, else the final result text; anything larger is malformed.
 *  A provider-bound check or grade sets no outputFormat: its verdict is the raw result text only (providerVerdictText, providerGradeText).
 *  A vendor grade is the opposite: its structured_output only (vendorGradeText). */
const MAX_VERDICT_BYTES = 64 * 1024;
/** A bounded turn budget: a check is a handful of reads, never an open-ended session. */
const DEFAULT_MAX_TURNS = 60;
const EFFORTS: readonly string[] = ["low", "medium", "high", "xhigh", "max"];

const REASON_PATTERN = "denied: a Glob or Grep pattern must be relative to the checkout and must not contain '..'";
// An absolute or home-relative pattern, or a `..` segment, at the start or after a `/`, `{` or `,`
// (brace alternatives expand to separate patterns).
const ESCAPING_PATTERN = /(^|[{,])\s*[/\\~]|(^|[/\\{,])\.\.([/\\},]|$)/;
// Brace syntax can assemble a `..` segment from pieces of different alternatives (`{a,.}./*`
// expands to `../*`), so every expansion is screened. A pattern with unbalanced braces or more
// than MAX_BRACE_EXPANSIONS expansions is denied rather than screened partially.
const MAX_BRACE_EXPANSIONS = 256;

/** All brace expansions of `pattern`, or null when the braces are unbalanced or the expansion
 *  count exceeds the cap. Nested and sequential groups expand; `{x}` counts as one alternative. */
function expandBraces(pattern: string): string[] | null {
  const out: string[] = [];
  const walk = (s: string): boolean => {
    const open = s.indexOf("{");
    if (open < 0) {
      if (s.includes("}")) return false;
      out.push(s);
      return out.length <= MAX_BRACE_EXPANSIONS;
    }
    if (s.slice(0, open).includes("}")) return false;
    let depth = 0;
    let start = open + 1;
    const alternatives: string[] = [];
    for (let i = open; i < s.length; i++) {
      const c = s[i];
      if (c === "{") depth++;
      else if (c === "}" && --depth === 0) {
        alternatives.push(s.slice(start, i));
        const prefix = s.slice(0, open);
        const suffix = s.slice(i + 1);
        return alternatives.every(alt => walk(prefix + alt + suffix));
      } else if (c === "," && depth === 1) {
        alternatives.push(s.slice(start, i));
        start = i + 1;
      }
    }
    return false;
  };
  return walk(pattern) ? out : null;
}

/** Bounds before expanding, so the recursive walk stays shallow and cheap. */
const MAX_PATTERN_LENGTH = 1024;
const MAX_BRACE_GROUPS = 32;

// A backslash is denied outright: on Linux workers it is only an escape, and an escaped brace or
// comma would group alternatives differently from expandBraces. Any error denies (fail closed).
const escapesCheckout = (pattern: string): boolean => {
  try {
    if (pattern.length > MAX_PATTERN_LENGTH || pattern.includes("\\")) return true;
    if ((pattern.match(/\{/g)?.length ?? 0) > MAX_BRACE_GROUPS) return true;
    if (ESCAPING_PATTERN.test(pattern)) return true;
    const expansions = expandBraces(pattern);
    return expansions === null || expansions.some(e => ESCAPING_PATTERN.test(e));
  } catch {
    return true;
  }
};

/** Defense in depth for the one path the path guard cannot see: extractToolPaths screens only
 *  file_path/path/notebook_path, so a Glob `pattern` or Grep `glob` is screened here. A pattern
 *  that walks an in-checkout symlink is not caught; the real boundary is the runner uid and the
 *  path guard on `path`. */
function buildCheckerPatternGuard(log: Logger, grading?: boolean): (input: HookInput) => Promise<HookJSONOutput> {
  return async (input: HookInput): Promise<HookJSONOutput> => {
    if (input.hook_event_name !== "PreToolUse") return {};
    const toolInput = input.tool_input && typeof input.tool_input === "object" ? input.tool_input as Record<string, unknown> : {};
    const field = input.tool_name === "Glob" ? toolInput["pattern"] : input.tool_name === "Grep" ? toolInput["glob"] : undefined;
    const dotGit = (candidate: string) => /(?:^|[/\s{,])\.git(?:$|[/\s},])/i.test(candidate);
    const gradeDenied = grading && (extractToolPaths(toolInput).some(dotGit) ||
      (typeof field === "string" && dotGit(field)));
    // The CLI splits a Grep glob on whitespace after this hook runs, so each token is screened too.
    if (!gradeDenied && (typeof field !== "string" || !(escapesCheckout(field) || field.split(/\s+/).some(t => t !== "" && escapesCheckout(t))))) return {};
    log.warn("cross-check pattern guard denied a pattern", { tool: input.tool_name });
    return { hookSpecificOutput: { hookEventName: "PreToolUse", permissionDecision: "deny", permissionDecisionReason: REASON_PATTERN } };
  };
}

/**
 * Assemble the SDK options of a read-only Claude checker session. Pure, exported so the suite
 * asserts the confinement on the built options and the composed hook list with no live session,
 * and stage-neutral (no plan-specific input) so the code stage can reuse it. `gate` is the init
 * latch the caller opens through guardIsolatedFrameRefusal.
 */
export function buildClaudeCrossCheckOptions(input: {
  cwd: string;
  homeDir: string;
  oauthToken?: string;
  credential?: SdkCredential;
  log: Logger;
  secretPaths: readonly string[];
  gate: InitGate;
  /** The checker brief, appended to the claude_code preset. */
  brief: string;
  maxTurns?: number;
  model?: string;
  effort?: EffortLevel;
  /** Issue #5115: `effort` is uzi's own built-in default (a checker's `cross-check default`, or a grade claim's
   *  `default_effort_builtin`), so a mapped provider level may replace it. */
  effortBuiltin?: boolean;
  /** Issue #5115: told once when the provider effort rule changed the checker's effort (the caller dedups per check
   *  and model and owns the run message sink; it is not the usage callback). */
  onProviderEffortNotice?: (notice: ProviderEffortNotice) => void;
  spawn?: (opts: SpawnOptions) => SpawnedProcess;
  toolBudgetHook?: (input: HookInput) => Promise<HookJSONOutput>;
  /** JSON Schema of the final verdict; when set the session ends through the SDK's StructuredOutput carrier. */
  outputSchema?: Record<string, unknown>;
  grading?: boolean;
}): SdkOptions {
  const surface = checkerSurface(input.outputSchema !== undefined);
  const options: SdkOptions = {
    cwd: input.cwd,
    // A full replacement: only these keys reach the SDK child (sdk-env.ts).
    env: isolateSdkEnv(buildSdkEnv(input.credential ?? { kind: "oauth", token: input.oauthToken ?? "" }, input.homeDir)) as unknown as Record<string, string | undefined>,
    // Guardrail invariant #6 (semgrep/settings-sources-isolation.yml): nothing from disk, so a
    // cloned repo's .claude/ can grant the checker nothing. Keep this a LITERAL.
    settingSources: [],
    // Issue #1563: deliver the prompt as written. The CLI otherwise expands `@path`
    // mentions and dispatches a leading slash command before any PreToolUse hook runs.
    verbatimPrompts: true,
    settings: claudeSdkSettings({}, true),
    settingsDelivery: "argv",
    tools: [...surface.tools],
    disallowedTools: isolatedDisallowedTools(surface),
    mcpServers: {},
    strictMcpConfig: true,
    plugins: [],
    skills: [],
    agents: {},
    systemPrompt: { type: "preset", preset: "claude_code", append: input.brief },
    permissionMode: "bypassPermissions",
    allowDangerouslySkipPermissions: true,
    maxTurns: input.maxTurns ?? DEFAULT_MAX_TURNS,
    hooks: {
      PreToolUse: [
        // The isolated lane's gate, ONE path guard (with this session's spill Read) and write guard.
        ...buildIsolatedPreToolUse({
          surface, gate: input.gate, cwd: input.cwd, log: input.log,
          secretPaths: input.secretPaths, sdkHomeDir: input.homeDir,
        }),
        { matcher: input.grading ? "Read|Glob|Grep" : "Glob|Grep", hooks: [buildCheckerPatternGuard(input.log, input.grading)] },
        ...(input.toolBudgetHook ? [{ hooks: [input.toolBudgetHook] }] : []),
      ],
    },
    includePartialMessages: false,
    spawnClaudeCodeProcess: input.spawn ?? ((o) => spawnDetached(o) as unknown as SpawnedProcess),
  };
  if (input.model) options.model = input.model;
  // Issue #5115: the provider effort rule through a provider credential's map: `off` sends no options.effort,
  // a mapped level replaces a built-in request.
  const decision = sdkEffortDecision(input.credential?.kind === "provider" ? input.credential.modelMap : undefined, input.model, input.effort, input.effortBuiltin === true);
  if (decision.effort) options.effort = decision.effort;
  if (decision.notice) input.onProviderEffortNotice?.(decision.notice);
  if (input.outputSchema !== undefined) options.outputFormat = { type: "json_schema", schema: input.outputSchema };
  return options;
}

function asRecord(v: unknown): Record<string, unknown> | undefined {
  return v && typeof v === "object" && !Array.isArray(v) ? (v as Record<string, unknown>) : undefined;
}

/** Whether a top-level assistant frame carries real model or tool content (not an API-error stub). */
function hasContent(msg: Record<string, unknown>): boolean {
  const content = asRecord(msg["message"])?.["content"];
  return Array.isArray(content) && content.length > 0;
}

/** Hook reservations and assistant tool_use blocks share IDs, so each call counts once.
 * Root and nested frames both count; the latch refuses every call after exhaustion. */
export class CodeToolBudget {
  private readonly ids = new Set<string>();
  private readonly executed = new Set<string>();
  private readonly observed = new Set<string>();
  private readonly denied = new Set<string>();
  private exceeded = false;
  constructor(private readonly abort: AbortController, private readonly carrier?: string,
    private readonly onDenied?: (id: string) => void) {}
  /** Whether the budget hook refused this tool call (read-only; activity evidence maps it to `limit`). */
  wasDenied(id: string): boolean { return this.denied.has(id); }
  private admit(id: unknown, abortOnLimit = true): boolean {
    if (this.exceeded) return false;
    if (typeof id !== "string" || !id || (!this.ids.has(id) && this.ids.size >= 200)) {
      this.exceeded = true;
      if (abortOnLimit) this.abort.abort(new CrossCheckConfinementError("tool_budget"));
      return false;
    }
    this.ids.add(id);
    return true;
  }
  readonly hook = async (input: HookInput): Promise<HookJSONOutput> => {
    if (input.hook_event_name !== "PreToolUse") return {};
    const id = input.tool_use_id;
    // The carrier ends the turn and is neither a read nor an effect: it is not counted, but an
    // already exceeded budget still refuses it (falls through to the deny path below).
    if (!this.exceeded && this.carrier !== undefined && input.tool_name === this.carrier) return {};
    if (!this.executed.has(id) && this.admit(id, false)) { this.executed.add(id); return {}; }
    this.exceeded = true;
    if (typeof id === "string") {
      this.denied.add(id);
      // The abort closes provider stdout. Settle the pending call before its tool_result can be lost.
      this.onDenied?.(id);
    }
    this.abort.abort(new CrossCheckConfinementError("tool_budget"));
    return { hookSpecificOutput: { hookEventName: "PreToolUse", permissionDecision: "deny",
      permissionDecisionReason: "cross-check tool budget exceeded" } };
  };
  observe(frame: Record<string, unknown> | undefined): void {
    if (frame?.["type"] !== "assistant") return;
    const content = asRecord(frame["message"])?.["content"];
    if (Array.isArray(content)) for (const raw of content) {
      const block = asRecord(raw);
      if (block?.["type"] === "tool_use") {
        const id = block["id"];
        if (this.carrier !== undefined && block["name"] === this.carrier) continue;
        if (!CHECKER_SURFACE.tools.includes(String(block["name"]))) throw new CrossCheckConfinementError("tool_unallowed");
        if (typeof id === "string" && this.observed.has(id)) throw new CrossCheckConfinementError("tool_repeated");
        if (this.admit(id)) this.observed.add(id as string);
      }
    }
    this.assertWithinBudget();
  }
  assertWithinBudget(): void {
    if (this.exceeded) throw new CrossCheckConfinementError("tool_budget");
  }
}

function activityOp(tool: string): "read" | "search" | undefined {
  if (tool === "Read") return "read";
  return tool === "Grep" || tool === "Glob" ? "search" : undefined;
}

const ACTIVITY_PENDING_CAP = 256;
const ACTIVITY_ID_MAX_BYTES = 128;

function nonNegSafeInt(v: unknown): number | undefined {
  return typeof v === "number" && Number.isSafeInteger(v) && v >= 0 ? v : undefined;
}

/**
 * A Grep match count read only from the field its own mode defines, never another mode's.
 * Content mode reports output lines (context lines and `--` separators included), not matches,
 * so it yields a count only when nothing matched. An absent or unknown mode yields none.
 */
function grepMatches(structured: Record<string, unknown> | undefined): number | undefined {
  switch (structured?.["mode"]) {
    case "count": return nonNegSafeInt(structured?.["numMatches"]);
    case "files_with_matches": return nonNegSafeInt(structured?.["numFiles"]);
    case "content": return nonNegSafeInt(structured?.["totalLines"]) === 0 ? 0 : undefined;
    default: return undefined;
  }
}

function toolResultText(content: unknown): string {
  if (typeof content === "string") return content;
  if (!Array.isArray(content)) return "";
  let out = "";
  for (const raw of content) {
    const text = asRecord(raw)?.["text"];
    if (typeof text === "string") out += text + "\n";
  }
  return out;
}

/** Maps SDK assistant tool_use and user tool_result frames onto the activity recorder (PRD #3166).
 * Reads only ids, tool names, path fields and the structured result's counts: never a pattern,
 * glob or file content. Every recorder call is guarded so telemetry cannot fail the check. */
class ActivityMapper {
  private readonly begun = new Map<string, { tool: string; rawPath?: string }>();
  constructor(private readonly recorder: CheckActivityRecorder, private readonly checkout: string,
    private readonly budget: CodeToolBudget | undefined) {}

  observe(frame: Record<string, unknown> | undefined): void {
    try {
      if (frame?.["type"] === "assistant") this.onAssistant(frame);
      else if (frame?.["type"] === "user") this.onUser(frame);
    } catch { /* telemetry only */ }
  }

  settleDenied(id: string): void {
    if (!this.begun.delete(id)) return;
    try { this.recorder.settle(id, { outcome: "limit" }); } catch { /* telemetry only */ }
  }

  private onAssistant(frame: Record<string, unknown>): void {
    const content = asRecord(frame["message"])?.["content"];
    if (!Array.isArray(content)) return;
    for (const raw of content) {
      const block = asRecord(raw);
      if (block?.["type"] !== "tool_use") continue;
      const tool = String(block["name"]);
      const op = activityOp(tool);
      const id = block["id"];
      if (!op) continue;
      // Mirror the recorder bounds: an id it would refuse, or one past the cap, is not tracked here,
      // but it still reaches recorder.begin so the recorder counts it untracked (summary incomplete).
      if (typeof id !== "string") { this.recorder.begin(id, op); continue; }
      const idBytes = Buffer.byteLength(id);
      if (idBytes < 1 || idBytes > ACTIVITY_ID_MAX_BYTES || this.begun.size >= ACTIVITY_PENDING_CAP) {
        this.recorder.begin(id, op);
        continue;
      }
      const input = asRecord(block["input"]);
      const rawPath = tool === "Read" ? input?.["file_path"] : input?.["path"];
      this.begun.set(id, { tool, ...(typeof rawPath === "string" ? { rawPath } : {}) });
      this.recorder.begin(id, op, rawPath);
    }
  }

  private onUser(frame: Record<string, unknown>): void {
    const content = asRecord(frame["message"])?.["content"];
    if (!Array.isArray(content)) return;
    const blocks = content.map(asRecord).filter(b => b?.["type"] === "tool_result");
    // The frame-level structured result belongs to a single tool_result only.
    const structured = blocks.length === 1 ? asRecord(frame["tool_use_result"]) : undefined;
    for (const block of blocks) {
      const id = block?.["tool_use_id"];
      if (typeof id !== "string") continue;
      const info = this.begun.get(id);
      if (!info) continue;
      this.begun.delete(id);
      if (block?.["is_error"] !== true) { this.recorder.settle(id, this.okResult(info.tool, structured)); continue; }
      if (this.budget?.wasDenied(id)) { this.recorder.settle(id, { outcome: "limit" }); continue; }
      if (toolResultText(block["content"]).includes(REASON_PATTERN)) {
        this.recorder.settle(id, { outcome: "denied", category: "outside_checkout" });
      } else if (this.outsideCheckout(info.rawPath)) this.recorder.settle(id, { outcome: "denied" });
      else this.recorder.settle(id, { outcome: "error" });
    }
  }

  private okResult(tool: string, structured: Record<string, unknown> | undefined): ActivitySettle {
    if (tool === "Read") {
      const file = asRecord(structured?.["file"]);
      const start = nonNegSafeInt(file?.["startLine"]);
      const num = nonNegSafeInt(file?.["numLines"]);
      if (start !== undefined && num !== undefined && start >= 1 && num > 0) return { outcome: "ok", lines: [start, start + num - 1] };
      return { outcome: "ok" };
    }
    const matches = tool === "Grep" ? grepMatches(structured) : nonNegSafeInt(structured?.["numFiles"]);
    if (matches === undefined) return { outcome: "ok" };
    return tool === "Glob" && structured?.["truncated"] === true
      ? { outcome: "ok", matches, matchesTruncated: true } : { outcome: "ok", matches };
  }

  private outsideCheckout(rawPath: string | undefined): boolean {
    if (!rawPath) return false;
    const rel = path.relative(path.resolve(this.checkout), path.resolve(this.checkout, rawPath));
    return rel === ".." || rel.startsWith(".." + path.sep) || path.isAbsolute(rel);
  }
}

/** The members of a result frame the D33 frame walk leaves out: `result` is the verdict text (it has its own
 *  byte cap and scan, providerVerdictText) and `structured_output` is only ever tested for presence. */
const RESULT_FRAME_UNWALKED: readonly string[] = ["result", "structured_output"];

/**
 * PRD #4322 D33: whether a provider-bound init or result frame fits FRAME_WALK_LIMITS, answered BEFORE any
 * projection, cost stripping, redaction or serialisation of it. The walk covers the frame minus the `skip`
 * members: they are left out of a view of the frame's own members (member references only; no nested value
 * is read), and a frame with more members than the node budget is refused at the member that passes it.
 */
function frameWithinBound(frame: Record<string, unknown>, skip: readonly string[]): boolean {
  const view: Record<string, unknown> = Object.create(null);
  let members = 0;
  for (const key in frame) {
    if (!Object.hasOwn(frame, key) || skip.includes(key)) continue;
    if (++members > FRAME_WALK_LIMITS.maxNodes) return false;
    view[key] = frame[key];
  }
  return boundedWalk(view, FRAME_WALK_LIMITS).ok;
}

/**
 * PRD #4322 D33 and D34: the verdict text of a SUCCESSFUL provider-bound result frame. The request set no
 * outputFormat, so the verdict is the raw `result` text. It goes through guardedProviderVerdict (byte cap,
 * bounded scan, key mask, residual-key check) BEFORE any validator parses it, and the validators and the
 * returned text are the guarded (masked) one. A present `structured_output` is a frame this request cannot
 * have earned: it is refused by presence, never stringified.
 */
function providerVerdictText(resultFrame: Record<string, unknown>, code: boolean, forms: readonly string[]): string {
  if (resultFrame["structured_output"] !== undefined) {
    throw new CrossCheckMalformedError("cross-check provider result carries structured output", "completion_invalid");
  }
  const result = resultFrame["result"];
  // The byte cap is the guard's first step, so an oversized string is refused there as result_cap.
  if (typeof result !== "string") throw new CrossCheckMalformedError("cross-check requires one bounded complete verdict", "result_cap");
  const guarded = guardedProviderVerdict(result, code ? CODE_COVERAGE_LIMITS.verdictBytes : MAX_VERDICT_BYTES, forms);
  if (code) validateCodeFindings(guarded);
  else validateVerdict(guarded);
  return guarded;
}

/**
 * The forms of each protected value a VENDOR grade's serialization must not carry: the value and its JSON-escaped
 * spelling (a quote or a backslash in it), at any length. The text redactor skips a value under its length floor, so
 * the validator's own redaction pass cannot stand in for this check.
 */
function vendorGradeForms(values: readonly string[]): string[] {
  return [...new Set(values.flatMap(value => [value, JSON.stringify(value).slice(1, -1)]).filter(form => form !== ""))];
}

/**
 * A VENDOR grade (no provider binding): the SDK-decoded `structured_output` of the result frame, and nothing else. The
 * frame's `result` is never read, not even for its length. The carrier is walked against EVAL_GRADE_CARRIER_LIMITS
 * before anything serializes it, and the serialization is checked for the token before the validator reads it. Each
 * refusal names its class and, once the carrier is serialized, its byte length.
 */
function vendorGradeText(frame: Record<string, unknown>, forms: readonly string[], scrub: TextRedactor | undefined): string {
  const carrier = frame["structured_output"];
  if (carrier === undefined) throw new InvalidEvalGradeResult("missing_carrier", 0);
  if (!boundedWalk(carrier, EVAL_GRADE_CARRIER_LIMITS).ok) throw new InvalidEvalGradeResult("shape", 0);
  let text: unknown;
  try { text = JSON.stringify(carrier); } catch { throw new InvalidEvalGradeResult("shape", 0); }
  if (typeof text !== "string") throw new InvalidEvalGradeResult("shape", 0);
  const bytes = Buffer.byteLength(text);
  if (bytes > EVAL_GRADE_RESULT_LIMIT) throw new InvalidEvalGradeResult("shape", bytes);
  for (const form of forms) if (text.includes(form)) throw new InvalidEvalGradeResult("scrub", bytes);
  return validateEvalGradeResult(text, scrub);
}

/** A PROVIDER-BOUND grade: the raw `result` text only, whatever else the frame carries, checked for every key form first. */
function providerGradeText(frame: Record<string, unknown>, forms: readonly string[], scrub: TextRedactor | undefined): string {
  const text = frame["result"];
  if (typeof text !== "string") throw new InvalidEvalGradeResult("missing_carrier", 0);
  const bytes = Buffer.byteLength(text);
  if (bytes > EVAL_GRADE_RESULT_LIMIT) throw new InvalidEvalGradeResult("shape", bytes);
  if (forms.some(form => text.includes(form))) throw new InvalidEvalGradeResult("scrub", bytes);
  return validateEvalGradeResult(text, scrub);
}

/**
 * The one record a refused grade leaves in the worker log: the class and the byte length, built from the error's own
 * two fields (an allowlisted class, a non-negative safe integer) and never from the result. The check covers the
 * record's own content, `{level, msg, reason, bytes}`: it is written only when no lane form occurs in that content, at
 * any length, and the logger's own diagnostic redaction leaves it unchanged; a logger with no such redaction is not
 * given it. The logger adds its own `ts` and base fields to the line, which this check does not cover. Any failure of
 * the logger is swallowed: it never changes the outcome.
 */
function logGradeRejection(log: Logger, error: InvalidEvalGradeResult, forms: readonly string[]): void {
  try {
    const reason: EvalGradeRejection = (EVAL_GRADE_REJECTIONS as readonly string[]).includes(error.reason) ? error.reason : "shape";
    const bytes = Number.isSafeInteger(error.bytes) && error.bytes >= 0 ? error.bytes : 0;
    const probe = JSON.stringify({ level: "warn", msg: "eval grade result rejected", reason, bytes });
    if (forms.some(form => probe.includes(form))) return;
    if (typeof log.redactDiagnostic !== "function" || log.redactDiagnostic(probe) !== probe) return;
    log.warn("eval grade result rejected", { reason, bytes });
  } catch { /* a diagnostic never changes the outcome */ }
}

/**
 * A failure the worker itself classified: a typed class, or an error branded by `crossCheckExecutionError`, read from the
 * class and the brand and never from text. `transport_ended` is not one: it is the absence of a result, which a refusal
 * of the stream explains better.
 */
function workerClassified(error: unknown): boolean {
  if (priorCrossCheckFailure(error) !== "unknown") return true;
  const code = crossCheckDiagnostic(error, "plan", "claude").code;
  return code !== "unknown_execution_error" && code !== "transport_ended";
}

/** A timeout never certifies a still-pending reader shutdown. */
async function boundedCleanup<T>(work: Promise<T>, deadline: number): Promise<T> {
  let timer: NodeJS.Timeout | undefined;
  try {
    return await Promise.race([work, new Promise<never>((_, reject) => {
      timer = setTimeout(() => reject(new Error("cleanup deadline exceeded")), Math.max(1, deadline - Date.now()));
    })]);
  } finally { if (timer) clearTimeout(timer); }
}

/** What the checker needs of a spawned CLI: its pid, and (a provider-bound check) the stdout it wraps. */
type CheckerSpawn = (opts: SpawnOptions) => { pid?: number; stdout?: Readable | null };

export interface ClaudeCrossCheckOptions {
  /** Worker credential paths the path guard denies. Required and non-empty. */
  secretPaths: readonly string[];
  queryFn?: SdkQueryFn;
  spawn?: CheckerSpawn;
  kill?: (pid: number | undefined) => boolean;
  /** Code cleanup uses group-only signals, never a reused bare PID. */
  killGroupOnly?: (pgid: number) => boolean;
  groupPresent?: (pgid: number) => boolean | undefined;
  maxTurns?: number;
  /**
   * TEST ONLY: main.ts never sets it. Called with the stdout guard of every provider-bound spawn, as soon as it
   * is installed, so a test can read its `stats` and its stream state (the memory, work and backpressure pins).
   */
  stdoutGuardForTest?: (guard: ClaudeStdoutGuard) => void;
}

const ERROR_RESULTS = new Set<string>([
  "error_during_execution", "error_max_turns", "error_max_budget_usd",
]);

export class ClaudeCrossCheck {
  private readonly queryFn: SdkQueryFn;
  private readonly spawn: CheckerSpawn;
  private readonly kill: (pid: number | undefined) => boolean;

  constructor(private readonly log: Logger, private readonly opts: ClaudeCrossCheckOptions) {
    if (!opts?.secretPaths || opts.secretPaths.length === 0) {
      throw new Error("ClaudeCrossCheck requires a non-empty secretPaths (the worker-credential deny set)");
    }
    this.queryFn = opts.queryFn ?? defaultQueryFn;
    this.spawn = opts.spawn ?? spawnDetached;
    this.kill = opts.kill ?? killProcessGroup;
  }

  /** Same contract as CodexCrossCheck.run: returns the verdict JSON text or throws. */
  async run(claim: ClaimResponse, checkout: string, home: string, signal: AbortSignal,
    postUsage: (payload: Record<string, unknown>) => Promise<void>, confirmNativeCleanup?: () => void,
    /** Activity recorder (PRD #3166): fed paths, line ranges and counts from SDK frames, never queries or content. */
    activity?: CheckActivityRecorder,
    /** The logger of THIS claim, in place of the checker's own (PRD #4322 D33: a provider-bound claim hands its guarded one). */
    log?: Logger,
    /** Issue #5115: the run's provider-effort notice sink (a run `status` message; never the usage callback). */
    onProviderEffortNotice?: (notice: ProviderEffortNotice) => void): Promise<string> {
    return this.runChecker(claim, checkout, home, signal, postUsage, confirmNativeCleanup, activity, undefined, undefined, log, onProviderEffortNotice);
  }

  async runGrade(claim: ClaimResponse, prompt: string, checkout: string, home: string, signal: AbortSignal,
    postUsage: (payload: Record<string, unknown>) => Promise<void>, confirmNativeCleanup: () => void,
    observeModel?: (model: string) => void,
    /** The logger of THIS claim (the same slot as {@link CodexCrossCheck.runGrade}'s, so one call shape fits both checkers). */
    log?: Logger,
    /** Issue #5115: the grade run's provider-effort notice sink (its own `status` text message, never usage). */
    onProviderEffortNotice?: (notice: ProviderEffortNotice) => void): Promise<string> {
    return this.runChecker(claim, checkout, home, signal, postUsage, confirmNativeCleanup, undefined, prompt, observeModel, log, onProviderEffortNotice);
  }

  private async runChecker(claim: ClaimResponse, checkout: string, home: string, signal: AbortSignal,
    postUsage: (payload: Record<string, unknown>) => Promise<void>, confirmNativeCleanup?: () => void,
    activity?: CheckActivityRecorder, gradePrompt?: string, observeModel?: (model: string) => void, runLog?: Logger,
    onProviderEffortNotice?: (notice: ProviderEffortNotice) => void): Promise<string> {
    const log = runLog ?? this.log;
    const grading = gradePrompt !== undefined;
    if (claim.kind !== (grading ? "eval_grade" : "cross_check")) throw new Error("cross-check requires a cross_check claim");
    if (claim.secrets.codex) {
      if (grading) confirmNativeCleanup?.();
      throw new Error("cross-check Claude path refuses a Codex credential");
    }
    const provider = claim.secrets.provider;
    const token = claim.secrets.anthropic_oauth_token?.trim();
    // PRD #4322 M2: a Claude-engine provider binding with no OAuth token is the one provider claim this
    // lane runs, for a check or a grade; a Codex-engine binding, or one that also carries a token, is refused.
    if (provider && (provider.engine !== "claude" || token)) {
      if (grading) confirmNativeCleanup?.();
      throw new Error(PROVIDER_LANE_UNSUPPORTED);
    }
    if (!provider && !token) {
      if (grading) confirmNativeCleanup?.();
      throw new CrossCheckCheckerUnavailableError();
    }
    const prompt = gradePrompt ?? crossCheckPrompt(claim);
    const code = !grading && claim.cross_check?.stage === "code";
    const effort = claim.config?.default_effort;
    if (!grading && claim.cross_check?.effort_source === "pin" && !EFFORTS.includes(effort ?? "")) {
      throw new CrossCheckCheckerUnavailableError();
    }
    const model = claim.config?.default_model?.trim();
    const modelPinned = grading || claim.cross_check?.model_source === "pin";

    let credential: SdkCredential;
    let resolvedModel = model;
    try {
      credential = provider ? sdkCredentialFromBinding(provider) : { kind: "oauth", token: token! };
      if (provider) resolvedModel = resolveProviderModel(model, provider.model_map);
    } catch {
      confirmNativeCleanup?.();
      throw new CrossCheckCheckerUnavailableError();
    }
    const protectedValues = provider ? providerKeyForms(provider.credential) : [token!];
    for (const value of protectedValues) log.addSecret(value);
    const scrub = grading ? makeTextRedactor(protectedValues) : undefined;
    const vendorForms = grading && !provider ? vendorGradeForms(protectedValues) : [];
    const gradeUsage = (payload: Record<string, unknown>) => postUsage(scrub ? redactStrings(payload, scrub) : payload);
    const gate: InitGate = { passed: false };
    const abort = new AbortController();
    const onCancel = (): void => abort.abort(signal.reason);
    if (signal.aborted) abort.abort(signal.reason);
    else signal.addEventListener("abort", onCancel, { once: true });
    const pids = new Set<number>();
    let unknownSpawn = false;
    // PRD #4322 D33: set by `refuseStdout`, which the stdout guard of a provider-bound check calls when it
    // refuses the CLI's output and the seam calls (reason "not_guarded") when it cannot install the guard.
    // A local flag, because the SDK may replace the text of the stream error the refusal raises.
    let stdoutRefused = false;
    let iterator: AsyncIterator<unknown> | undefined;
    let readersStopped = false;
    let queryStarted = false;
    // Vendor grading requests the grade schema and reads the SDK-decoded carrier (vendorGradeText), which is
    // walked against EVAL_GRADE_CARRIER_LIMITS before anything serializes it. A provider-bound check AND a
    // provider-bound grade request no schema (PRD #4322 D34), so their raw result text is examined for the key
    // before any parse, which the carrier's decoded value would bypass: a check masks the key through the
    // provider verdict guard (providerVerdictText), while a grade refuses the whole result when any key form
    // occurs in it and otherwise validates the original text (providerGradeText). With no schema the carrier
    // leaves BOTH surface call sites (the options surface and the run loop's init check) and the read budget.
    const schema = provider ? undefined : grading ? EVAL_GRADE_SCHEMA : code ? CODE_VERDICT_SCHEMA : PLAN_VERDICT_SCHEMA;
    const surface = checkerSurface(schema !== undefined);
    let mapper: ActivityMapper | undefined;
    const budget = grading || code ? new CodeToolBudget(abort, schema !== undefined ? STRUCTURED_OUTPUT_CARRIER : undefined,
      provider && code && activity ? (id) => mapper?.settleDenied(id) : undefined) : undefined;
    // PRD #4322 D33: the frame bound and the guarded verdict apply to a provider-bound CHECK only; grading
    // and the vendor path are unchanged.
    const providerBound = provider !== undefined && !grading;
    // Record the refusal and abort the LOCAL controller: the `finally` below then stops the SDK readers and
    // kills or confirms the process group of every pid recorded in `pids`, exactly as for any other failure.
    const refuseStdout = (reason: string): void => {
      stdoutRefused = true;
      log.warn("cross-check Claude stdout refused", { reason });
      abort.abort(crossCheckExecutionError("provider_stdout_refused"));
    };
    mapper = activity ? new ActivityMapper(activity, checkout, budget) : undefined;
    let usageInit = false;
    let resultPosted = false;
    let failed = true;
    let completedText: string | undefined;
    let failure: { error: unknown } | undefined;
    let nativeClean = false;
    try {
      const options = buildClaudeCrossCheckOptions({
        cwd: checkout, homeDir: home, credential, log, secretPaths: this.opts.secretPaths, gate,
        grading, brief: grading ? EVAL_GRADE_BRIEF : code ? codeCrossCheckBriefWithGuidance("Read, Grep and Glob", codeGuidanceOf(claim)) : planCheckerBrief("Read, Grep and Glob", claim), maxTurns: this.opts.maxTurns,
        outputSchema: schema,
        ...(budget ? { toolBudgetHook: budget.hook } : {}),
        ...(resolvedModel ? { model: resolvedModel } : {}), ...(effort ? { effort } : {}),
        // Issue #5115: a checker's own default is built-in by its source token (it carries no flag); a grade
        // claim carries `default_effort_builtin`.
        ...((grading ? claim.config?.default_effort_builtin === true : claim.cross_check?.effort_source === "cross-check default") ? { effortBuiltin: true } : {}),
        ...(onProviderEffortNotice ? { onProviderEffortNotice } : {}),
        spawn: (spawnOpts) => {
          const proc = this.spawn(spawnOpts);
          // The pid is recorded first, so the stage's own cleanup in `finally` covers this process even when the guard fails to install.
          if (Number.isSafeInteger(proc.pid) && proc.pid! > 0) pids.add(proc.pid!);
          else unknownSpawn = true;
          if (providerBound) {
            // PRD #4322 D33: a structural bound on the raw stdout, ahead of the SDK's reader. The stream is
            // replaced ON the spawned object, so its live `killed`, `exitCode`, `signalCode`, `kill`, `on`
            // and `off` stay the SDK's to use. A child without a stdout cannot be bounded: fail closed.
            try {
              const stdout = proc.stdout;
              if (!stdout) throw new Error("no stdout");
              const guard = new ClaudeStdoutGuard(stdout, abort.signal, refuseStdout);
              proc.stdout = guard;
              this.opts.stdoutGuardForTest?.(guard);
            } catch {
              refuseStdout("not_guarded");
              throw crossCheckExecutionError("provider_stdout_refused");
            }
          }
          return proc as unknown as SpawnedProcess;
        },
      });
      options.abortController = abort;
      signal.throwIfAborted();
      let sawContent = false;
      let resultFrame: Record<string, unknown> | undefined;
      // issue #2213: the last statement before the credential-bearing provider spawn.
      assertResidueQuarantineOpen("provider_turn");
      queryStarted = true;
      iterator = this.queryFn({ prompt: promptStream(prompt), options })[Symbol.asyncIterator]();
      while (true) {
        const next = await iterator.next();
        if (next.done) { readersStopped = true; break; }
        const msg = next.value;
        signal.throwIfAborted();
        const frame = asRecord(msg);
        // PRD #4322 D33: the first thing done with an init or result frame of a provider-bound check, ahead
        // of the activity mapper, the init check, the projection and the cost stripping. An over-bound frame
        // is refused here, so none of them reads it.
        if (providerBound && frame) {
          const unwalked = isResult(msg) ? RESULT_FRAME_UNWALKED : frame["type"] === "system" && frame["subtype"] === "init" ? [] : undefined;
          if (unwalked && !frameWithinBound(frame, unwalked)) throw crossCheckExecutionError("provider_frame_bound");
        }
        // Before the budget latch can throw: a hook-denied call's tool_result must still settle as `limit`.
        mapper?.observe(frame);
        budget?.assertWithinBudget();
        const refusal = guardIsolatedFrameRefusal(msg, gate, surface);
        if (refusal) throw new CrossCheckConfinementError(refusal.code);
        budget?.observe(frame);
        if (frame?.["type"] === "system" && frame["subtype"] === "init") {
          // The validated init frame is the first evidence that the model session started.
          const observedModel = frame["model"];
          if (grading && typeof observedModel === "string" && !protectedValues.some(value => observedModel.includes(value))) {
            observeModel?.(observedModel);
          }
          try { activity?.modelStarted(); } catch { /* telemetry only */ }
          for (const em of mapSdkMessage(msg)) {
            if (em.payload["event"] === "init") { await gradeUsage({ ...em.payload, harness: "claude" }); usageInit = true; }
          }
          continue;
        }
        if (frame?.["type"] === "assistant" && (frame["parent_tool_use_id"] ?? null) === null) {
          const error = frame["error"];
          if (error !== undefined && error !== null) {
            // The SDK's typed assistant-frame classification (SDKAssistantMessageError). Only a
            // PINNED model rejected before any model content is the user's configuration; any
            // other error, or the same classification on a worker-default model, stays model_error.
            if (error === "model_not_found" && modelPinned && !sawContent) throw new CrossCheckCheckerUnavailableError();
            if (providerClassOf(error) !== undefined) throw crossCheckProviderError(error);
            throw new Error("cross-check model error");
          }
          if (hasContent(frame)) sawContent = true;
        }
        if (isResult(msg)) { resultFrame = frame; break; }
      }
      // A result without a passing init frame means the tool set was never verified.
      if (!gate.passed) throw new CrossCheckConfinementError("no_init");
      if (!resultFrame) throw crossCheckExecutionError("transport_ended");
      const retriesExhausted = resultFrame["subtype"] === "error_max_structured_output_retries";
      for (const em of mapSdkMessage(resultFrame)) {
        if (em.payload["event"] === "result") {
          resultPosted = true;
          const usage = provider ? stripProviderCost(em) : em;
          // On the retries-exhausted frame a grade's usage payload carries an empty errors[]: the SDK's text for an exhausted
          // retry (schema-validation messages) is not posted. Another failed grade subtype (error_during_execution,
          // error_max_turns) still posts the SDK's errors[], as it did before this change.
          await gradeUsage({ ...usage.payload, ...(grading && retriesExhausted ? { errors: [] } : {}), is_error: isErrorResult(resultFrame) });
        }
      }
      if (retriesExhausted && typeof resultFrame["is_error"] === "boolean") {
        // The thrown error carries a fixed message and only the fixed subreason, so the SDK's errors[]
        // text is not copied into it or into the malformed diagnostic; the grading usage payload above clears it.
        if (grading) throw new InvalidEvalGradeResult("shape", 0);
        throw new CrossCheckMalformedError("cross-check structured output retries exhausted", "structured_output_retries");
      }
      if (isErrorResult(resultFrame)) {
        if (typeof resultFrame["is_error"] === "boolean" && typeof resultFrame["subtype"] === "string"
          && ERROR_RESULTS.has(resultFrame["subtype"])) throw crossCheckExecutionError("checker_error_result");
        throw new Error("cross-check model error");
      }
      if (providerBound) {
        // D34 and D33: the raw result text, guarded (masked) before any validator, and the guarded text is the verdict.
        completedText = providerVerdictText(resultFrame, code, protectedValues);
      } else if (grading) {
        // The arm follows the claim, never the frame: a vendor grade has asked for the carrier and reads only it,
        // a provider-bound grade has asked for none and reads only its result text.
        completedText = provider ? providerGradeText(resultFrame, protectedValues, scrub) : vendorGradeText(resultFrame, vendorForms, scrub);
      } else {
        const structured = resultFrame["structured_output"];
        const text = structured !== undefined ? JSON.stringify(structured) : resultFrame["result"];
        if (typeof text !== "string" || Buffer.byteLength(text) > (code ? CODE_COVERAGE_LIMITS.verdictBytes : MAX_VERDICT_BYTES)) {
          throw new CrossCheckMalformedError("cross-check requires one bounded complete verdict", "result_cap");
        }
        if (code) validateCodeFindings(text);
        else validateVerdict(text);
        completedText = text;
      }
      failed = false;
    } catch (err) {
      failure = { error: err };
    } finally {
      signal.removeEventListener("abort", onCancel);
      abort.abort();
      // Stop query readers before certifying owned native groups. One shared 5s deadline,
      // no retry of reader shutdown; a failed group does not prevent sibling cleanup.
      const deadline = Date.now() + 5000;
      if (iterator && !readersStopped) {
        try {
          if (iterator.return) {
            const stopped = await boundedCleanup(iterator.return(), deadline);
            readersStopped = stopped.done === true;
          }
        } catch { readersStopped = false; }
      }
      let clean = !unknownSpawn && (!queryStarted || readersStopped);
      if (code || confirmNativeCleanup) {
        const present = this.opts.groupPresent ?? processGroupPresent;
        const kill = this.opts.killGroupOnly ?? killProcessGroupOnly;
        for (const pid of pids) {
          try {
            let state = present(pid);
            if (state === true) {
              kill(pid);
              while (state === true && Date.now() < deadline) {
                await new Promise(resolve => setTimeout(resolve, Math.min(25, Math.max(1, deadline - Date.now()))));
                state = present(pid);
              }
            }
            if (state !== false) clean = false;
          } catch { clean = false; }
        }
      } else for (const pid of pids) this.kill(pid);
      nativeClean = clean;
      try {
        if (usageInit && !resultPosted) {
          await postUsage({ event: "result", subtype: "cross_check", is_error: failed || signal.aborted, modelUsage: {} });
        }
      } catch (error) {
        failure ??= { error };
      } finally {
        // The same conditions the outcome checks below weigh, so a record is written only for a grade that will
        // surface as malformed: a confirmed cleanup, no stdout refusal, a budget not exceeded.
        const rejected = failure?.error;
        let withinBudget = true;
        try { budget?.assertWithinBudget(); } catch { withinBudget = false; }
        if (grading && nativeClean && !stdoutRefused && rejected instanceof InvalidEvalGradeResult && withinBudget) {
          logGradeRejection(log, rejected, provider ? protectedValues : vendorForms);
        }
        for (const value of protectedValues) log.removeSecret(value);
      }
    }
    if ((code || confirmNativeCleanup) && !nativeClean) throw new CrossCheckConfinementError("cleanup_unconfirmed", failure ? priorCrossCheckFailure(failure.error) : undefined);
    if (nativeClean) confirmNativeCleanup?.();
    budget?.assertWithinBudget();
    // The one place a refusal is weighed, after the cleanup (a bad line in the result's own chunk fails a check
    // whose result was already read). The guard forwards nothing after a refusal, so a failure the worker classified
    // from an earlier frame (a confinement, malformed or unavailable error, a branded execution error) keeps its class;
    // the refusal replaces success and an untyped failure, such as the stream error the SDK raises for the refused line.
    if (stdoutRefused && !(failure && workerClassified(failure.error))) throw crossCheckExecutionError("provider_stdout_refused");
    if (failure) throw failure.error;
    if (completedText === undefined) throw new Error("cross-check ended without a result");
    return completedText;
  }
}

/** The UZI_EXECUTOR=stub checker model call: no network, one init frame matching the checker
 *  surface, then canned stage-specific output (mirrors stubJudgeQueryFn for the other lanes).
 *  Only the worker's trusted system brief selects the stage; prompt DATA has no authority. */
export const stubClaudeCrossCheckQueryFn: SdkQueryFn = (async function* ({ options }: Parameters<SdkQueryFn>[0]) {
  const systemPrompt = options.systemPrompt;
  const code = typeof systemPrompt === "object" && !Array.isArray(systemPrompt) &&
    systemPrompt.type === "preset" && typeof systemPrompt.append === "string" &&
    // The locked brief is the prefix; the owner-guidance block, when frozen, follows it.
    systemPrompt.append.startsWith(codeCrossCheckBrief("Read, Grep and Glob"));
  const init = { type: "system", subtype: "init", model: "stub", session_id: "stub", tools: [...CHECKER_SURFACE.tools],
    mcp_servers: [], plugins: [], agents: [], skills: [] };
  if (checkIsolatedInit(init, CHECKER_SURFACE) !== undefined) throw new Error("stub init frame drifted from the checker surface");
  yield init;
  yield { type: "result", subtype: "success", is_error: false, num_turns: 1,
    result: code ? '{"findings":[]}' : JSON.stringify({ verdict: "approve", summary: "[stub cross-check] no model call in e2e", items: [] }) };
} as unknown as SdkQueryFn);
