// Shared projection and positive-control helpers for the two provider effort wire captures
// (agent/test/provider-effort-wire.integration.test.ts for the pinned Claude CLI,
// e2e/codex-m4/provider-effort-wire.test.ts for the pinned Codex app-server). Both captures drive
// the REAL harness against a loopback gateway, project what it sent to an allowlist, and assert
// the projection equals the committed fixture fixtures/provider-effort-wire/wire.json. Neither
// capture ever rewrites that fixture; the README beside it documents the projection rules this
// file implements.
//
// The fixture stores a PROJECTION only: never a raw header or body. The credential header and
// content-type are checked by the positive control but never stored.
import assert from "node:assert/strict";
import fs from "node:fs";
import type http from "node:http";
import { fileURLToPath } from "node:url";

export const LEVELS = ["low", "medium", "high", "xhigh", "max"] as const;
export type Level = (typeof LEVELS)[number];
export type WireProtocol = "anthropic_messages" | "openai_responses";

export interface LevelProjection {
  effort_fields: Record<string, string>;
  companion_body: Record<string, unknown>;
  companion_headers: Record<string, string[]>;
  budget: { field: string; value: number } | null;
}

export interface WireFixture {
  schema: 1;
  captured_with: { claude_agent_sdk: string; claude_cli: string; codex: string };
  protocols: Record<WireProtocol, { levels: Record<Level, LevelProjection> }>;
}

/** One request a capture gateway recorded. */
export interface CapturedRequest {
  url: string;
  headers: http.IncomingHttpHeaders;
  body: string;
}

/** A captured request the fixture cannot represent, which fails the capture instead of being papered
 *  over: no effort field was sent (`sends_no_effort`), the effort field is not a string
 *  (`non_string_effort`), or the request carries a budget member the projection does not record
 *  (`unprojected_budget_member`, which would raise the probe's minimum output budget). The first two
 *  are contingencies the plan names; the third is this harness's own guard on that budget rule. */
class WireContingency extends Error {
  constructor(readonly kind: "sends_no_effort" | "non_string_effort" | "unprojected_budget_member", message: string) {
    super(`${kind}: ${message}`);
    this.name = "WireContingency";
  }
}

const BUDGET_FIELD: Record<WireProtocol, string> = {
  anthropic_messages: "max_tokens",
  openai_responses: "max_output_tokens",
};
const BETA_HEADER = "anthropic-beta";
const EFFORT_BETA_PREFIX = "effort-";

function isRecord(v: unknown): v is Record<string, unknown> {
  return typeof v === "object" && v !== null && !Array.isArray(v);
}

function parseBody(req: CapturedRequest): Record<string, unknown> {
  const parsed: unknown = JSON.parse(req.body);
  assert.ok(isRecord(parsed), "the request body is a JSON object");
  return parsed;
}

/** Dotted path -> value of every property whose key contains "effort", walking nested objects only.
 *  Arrays are not entered: messages, tools and input carry prompt and tool content, not request parameters. */
function effortProperties(node: Record<string, unknown>, prefix: string, out: Array<[string, unknown]>): void {
  for (const [key, value] of Object.entries(node)) {
    const dotted = prefix === "" ? key : `${prefix}.${key}`;
    if (key.toLowerCase().includes("effort")) out.push([dotted, value]);
    else if (isRecord(value)) effortProperties(value, dotted, out);
  }
}

/** The `thinking` members the Claude projection knows: `type` is recorded; `display` is a display
 *  preference the CLI itself drops on retry. Any other member (notably `budget_tokens`) raises the
 *  probe's minimum output budget under the plan's Decision 11, so it must fail the capture. */
const KNOWN_THINKING_MEMBERS: ReadonlySet<string> = new Set(["type", "display"]);

function unprojectedBudget(what: string): WireContingency {
  return new WireContingency("unprojected_budget_member",
    `${what} is not a member the projection records; the fixture and the probe's budget rule (Decision 11) need revisiting`);
}

/** The protocol-specific, non-effort members of the effort-bearing request object. */
function companionBody(protocol: WireProtocol, body: Record<string, unknown>): Record<string, unknown> {
  if (protocol === "anthropic_messages") {
    // `thinking.type` is recorded and `display` ignored; `context_management` is not effort-related.
    // Any other thinking member fails rather than being dropped from the projection.
    const thinking = body.thinking;
    if (thinking === undefined) return {};
    if (!isRecord(thinking) || typeof thinking.type !== "string") {
      throw unprojectedBudget("thinking without a string type");
    }
    for (const member of Object.keys(thinking)) {
      if (!KNOWN_THINKING_MEMBERS.has(member)) throw unprojectedBudget(`thinking.${member}`);
    }
    return { thinking: { type: thinking.type } };
  }
  // Codex: every `reasoning` member other than effort is recorded, so a new member (a budget
  // included) differs from the fixture instead of being dropped.
  const reasoning = body.reasoning;
  if (!isRecord(reasoning)) return {};
  const { effort: _effort, ...rest } = reasoning;
  return Object.keys(rest).length === 0 ? {} : { reasoning: rest };
}

/** A top-level body member that names a token budget other than the protocol's recorded field. */
function strayBudgetKey(protocol: WireProtocol, body: Record<string, unknown>): string | undefined {
  return Object.keys(body).find((k) => k !== BUDGET_FIELD[protocol] && /budget|tokens/i.test(k));
}

/**
 * Project one captured request onto the fixture shape. Throws a {@link WireContingency} for a
 * request with no effort field, a non-string effort value, or a budget-bearing member the
 * projection does not record, and a plain assertion error for a header other than anthropic-beta
 * whose name carries effort or reasoning semantics.
 */
export function projectRequest(protocol: WireProtocol, req: CapturedRequest): LevelProjection {
  const body = parseBody(req);
  const found: Array<[string, unknown]> = [];
  effortProperties(body, "", found);
  if (found.length === 0) throw new WireContingency("sends_no_effort", "the matching request carries no effort field");
  const effort_fields: Record<string, string> = {};
  for (const [dotted, value] of found) {
    if (typeof value !== "string") {
      throw new WireContingency("non_string_effort", `${dotted} is a ${value === null ? "null" : typeof value}, not a string`);
    }
    effort_fields[dotted] = value;
  }

  const companion_headers: Record<string, string[]> = {};
  for (const [name, raw] of Object.entries(req.headers)) {
    const lower = name.toLowerCase();
    if (lower === BETA_HEADER) {
      const joined = Array.isArray(raw) ? raw.join(",") : (raw ?? "");
      companion_headers[BETA_HEADER] = joined.split(",").map((t) => t.trim()).filter((t) => t.startsWith(EFFORT_BETA_PREFIX));
    } else {
      assert.ok(!lower.includes("effort") && !lower.includes("reasoning"), `an unprojected header carries effort semantics: ${lower}`);
    }
  }

  const stray = strayBudgetKey(protocol, body);
  if (stray !== undefined) throw unprojectedBudget(stray);
  const budgetField = BUDGET_FIELD[protocol];
  const budgetValue = body[budgetField];
  if (budgetValue !== undefined) {
    assert.ok(typeof budgetValue === "number" && Number.isFinite(budgetValue), `${budgetField} is a finite number`);
  }
  return {
    effort_fields,
    companion_body: companionBody(protocol, body),
    companion_headers,
    budget: typeof budgetValue === "number" ? { field: budgetField, value: budgetValue } : null,
  };
}

/** Every top-level body key the request carried, for the capture's diagnostics. */
export function bodyKeys(req: CapturedRequest): string[] {
  return Object.keys(parseBody(req));
}

export interface ControlSpec {
  /** The gateway path the harness must hit, without the query string. */
  pathname: string;
  authStyle: "bearer" | "x_api_key";
  key: string;
  /** The probe's mapped model id. */
  model: string;
  /** A unique per-level marker the request's prompt text must contain. */
  marker: string;
  /** The body member holding the prompt: `messages` (Anthropic) or `input` (Responses). */
  promptField: "messages" | "input";
}

function criteria(req: CapturedRequest, spec: ControlSpec): Record<string, boolean> {
  const auth = req.headers.authorization;
  const xKey = req.headers["x-api-key"];
  let body: Record<string, unknown> | undefined;
  try {
    const parsed: unknown = JSON.parse(req.body);
    if (isRecord(parsed)) body = parsed;
  } catch {
    body = undefined;
  }
  const contentType = req.headers["content-type"];
  return {
    path: req.url.split("?")[0] === spec.pathname,
    credential: spec.authStyle === "bearer"
      ? auth === `Bearer ${spec.key}` && xKey === undefined
      : xKey === spec.key && auth === undefined,
    contentType: typeof contentType === "string" && /^application\/json\b/i.test(contentType),
    model: body?.model === spec.model,
    marker: body !== undefined && JSON.stringify(body[spec.promptField] ?? null).includes(spec.marker),
  };
}

/**
 * The positive control: the FIRST request that hits the expected path with the synthetic key in the
 * expected credential header, a JSON content-type, the probe's mapped model and the per-level marker.
 * No such request (a timeout, a provisioning failure, a missing request) throws; it never yields an entry.
 */
export function findControlRequest(requests: readonly CapturedRequest[], spec: ControlSpec): CapturedRequest {
  const tally: Record<string, number> = { path: 0, credential: 0, contentType: 0, model: 0, marker: 0 };
  for (const req of requests) {
    const c = criteria(req, spec);
    for (const [name, ok] of Object.entries(c)) if (ok) tally[name] = (tally[name] ?? 0) + 1;
    if (Object.values(c).every(Boolean)) return req;
  }
  throw new Error(`no request met the positive control (${requests.length} recorded; requests meeting each criterion: ${JSON.stringify(tally)})`);
}

/** Every request that meets the positive control, in capture order. The "all matching" variant of
 *  {@link findControlRequest}: a retry, a compaction or a side request is a request too, and a capture
 *  that proves a claim about the wire must be able to look at each of them. Returns an empty list when
 *  none matches (the caller decides whether that is a failure). */
export function findControlRequests(requests: readonly CapturedRequest[], spec: ControlSpec): CapturedRequest[] {
  return requests.filter((req) => Object.values(criteria(req, spec)).every(Boolean));
}

/** What a request carries that names an effort: every body member whose key contains "effort" (dotted
 *  path to its JSON value; the same walk as the projection, so arrays are not entered), every
 *  `anthropic-beta` token that starts with `effort-`, and the name of every other header that carries
 *  effort or reasoning semantics. All three empty means the request sends no effort at all. */
export interface EffortEvidence {
  fields: Record<string, unknown>;
  betas: string[];
  headers: string[];
}

export function effortEvidence(req: CapturedRequest): EffortEvidence {
  const found: Array<[string, unknown]> = [];
  effortProperties(parseBody(req), "", found);
  const betas: string[] = [];
  const headers: string[] = [];
  for (const [name, raw] of Object.entries(req.headers)) {
    const lower = name.toLowerCase();
    if (lower === BETA_HEADER) {
      const joined = Array.isArray(raw) ? raw.join(",") : (raw ?? "");
      betas.push(...joined.split(",").map((t) => t.trim()).filter((t) => t.startsWith(EFFORT_BETA_PREFIX)));
    } else if (lower.includes("effort") || lower.includes("reasoning")) {
      headers.push(lower);
    }
  }
  return { fields: Object.fromEntries(found), betas, headers };
}

/** Whether a request sends no effort of any kind (see {@link EffortEvidence}). */
export function sendsNoEffort(req: CapturedRequest): boolean {
  const e = effortEvidence(req);
  return Object.keys(e.fields).length === 0 && e.betas.length === 0 && e.headers.length === 0;
}

// eslint-disable-next-line no-control-regex -- Strip control bytes from harness output before it reaches a failure message.
const CONTROL_CHARS = /[\u0000-\u001f\u007f-\u009f\u061c\u200e\u200f\u2028-\u202e\u2066-\u2069]/g;
const DIAGNOSTIC_TAIL_CHARS = 500;
const REDACTED = "[redacted]";

function redactAll(text: string, redact: readonly string[]): string {
  let out = text;
  for (const value of redact) if (value !== "") out = out.split(value).join(REDACTED);
  return out;
}

/**
 * A bounded, sanitised diagnostic of what the harness said while a capture drove it: the caught
 * error's message (first 500 characters) and the last 500 characters of its stderr. Control
 * characters become spaces. Every string in `redact` (the key, the per-level marker, temp paths)
 * is replaced before truncation, so none reaches a failure message.
 */
export function harnessDiagnostic(input: { error?: unknown; stderr: string; redact: readonly string[] }): string {
  const clean = (t: string): string => redactAll(t, input.redact).replace(CONTROL_CHARS, " ");
  const message = input.error === undefined ? "" : input.error instanceof Error ? input.error.message : String(input.error);
  return `error: ${clean(message).slice(0, DIAGNOSTIC_TAIL_CHARS)}; stderr tail: ${clean(input.stderr).slice(-DIAGNOSTIC_TAIL_CHARS)}`;
}

/** Whether a harness diagnostic names an effort refusal (case-insensitive `effort`). */
export function diagnosticNamesEffort(diagnostic: string): boolean {
  return /effort/i.test(diagnostic);
}

/**
 * The failure for a level whose positive control found no request. A diagnostic that names effort
 * means the harness refused the level before sending (the plan's Decision 9 contingency); any other
 * diagnostic is a plain missing request. Either way the capture fails and no fixture entry exists.
 */
export function noControlFailure(level: string, diagnostic: string, cause: Error): Error {
  if (diagnosticNamesEffort(diagnostic)) {
    return new Error(`harness refused effort level ${level} before sending (decision 9 contingency); ${cause.message}; harness diagnostic: ${diagnostic}`);
  }
  return new Error(`${cause.message}; harness diagnostic: ${diagnostic}`);
}

/** Read the committed fixture; a missing or malformed one is a failure, never a skip. */
export function readWireFixture(): WireFixture {
  const file = fileURLToPath(new URL("../../fixtures/provider-effort-wire/wire.json", import.meta.url));
  const fixture = JSON.parse(fs.readFileSync(file, "utf8")) as WireFixture;
  assert.equal(fixture.schema, 1, "the wire fixture schema is 1");
  for (const protocol of ["anthropic_messages", "openai_responses"] as const) {
    assert.deepEqual(Object.keys(fixture.protocols[protocol]?.levels ?? {}), [...LEVELS], `${protocol} has exactly the five levels`);
  }
  return fixture;
}
