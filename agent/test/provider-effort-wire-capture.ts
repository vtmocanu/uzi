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

/** The three outcomes the plan treats as a material change, not as something to paper over. */
class WireContingency extends Error {
  constructor(readonly kind: "sends_no_effort" | "non_string_effort", message: string) {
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

/** The protocol-specific, non-effort members of the effort-bearing request object. */
function companionBody(protocol: WireProtocol, body: Record<string, unknown>): Record<string, unknown> {
  if (protocol === "anthropic_messages") {
    // `thinking.type` only: `display` is a display preference the CLI itself drops on retry, and
    // `context_management` is not effort-related.
    const thinking = body.thinking;
    return isRecord(thinking) && typeof thinking.type === "string" ? { thinking: { type: thinking.type } } : {};
  }
  const reasoning = body.reasoning;
  if (!isRecord(reasoning)) return {};
  const { effort: _effort, ...rest } = reasoning;
  return Object.keys(rest).length === 0 ? {} : { reasoning: rest };
}

/**
 * Project one captured request onto the fixture shape. Throws a {@link WireContingency} for a
 * request with no effort field or with a non-string effort value, and a plain assertion error for
 * a header other than anthropic-beta whose name carries effort or reasoning semantics.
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
