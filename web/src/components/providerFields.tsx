// Shared provider form pieces: the model-map rows, base-URL and auth-style pickers and their
// client-side validation. Used by Settings → Custom providers (Providers.tsx) and by
// Admin → Shared providers (pages/AdminSharedProviders.tsx), so a user-owned and an
// admin-shared definition are described and validated with the same words.
//
// Every string here (URLs, model names) is untrusted and rendered as React text only.

import type { ProviderAuthStyle, ProviderDTO, ProviderModelEntry, ProviderModelMap, ProviderModelRole, ProviderProbe } from "../lib/api";
import { sanitizeLabel } from "../lib/sanitizeLabel";
import { EFFORT_LEVELS } from "./EffortSelect";
import { Field, Input, Select } from "./ui";

type Engine = ProviderDTO["engine"];

const ROLES: { role: ProviderModelRole; label: string; required: boolean }[] = [
  { role: "haiku", label: "Haiku", required: true },
  { role: "sonnet", label: "Sonnet", required: false },
  { role: "opus", label: "Opus", required: false },
  { role: "fable", label: "Fable", required: false },
];

const CODEX_ROLES: typeof ROLES = [
  { role: "default", label: "Default", required: true },
  ...(["gpt-6-astra", "gpt-5.6-sol", "gpt-6-sol", "gpt-6.1-sol", "gpt-6.2-sol", "gpt-6.2-astra", "gpt-6.3-astra", "gpt-6-luna"] as const).map(role => ({ role, label: role, required: false })),
];
export const rolesFor = (engine: Engine) => engine === "codex" ? CODEX_ROLES : ROLES;

export const AUTH_LABELS: Record<ProviderAuthStyle, string> = {
  bearer: "Authorization: Bearer",
  x_api_key: "x-api-key",
};

// The words for a stored or fresh Test result, shared by both provider pages and the effort card.
export const AUTH_RESULT_TEXT: Record<ProviderProbe["auth_result"], string> = {
  ok: "Authentication worked",
  rejected: "Authentication rejected by the gateway",
  inconclusive: "Authentication check inconclusive",
};
export const TOOL_RESULT_TEXT: Record<NonNullable<ProviderProbe["tool_result"]>, string> = {
  passed: "Tool use passed",
  not_supported: "Tool use not supported by the gateway",
  inconclusive: "Tool use check inconclusive",
  not_run: "Tool use check not run",
};

// A model-map entry's effort of "off" sends no reasoning effort for that model (issue #5115).
const EFFORT_OFF = "off";

const MODEL_RE = /^[A-Za-z0-9._:/@-]{1,256}$/;
const CTX_MIN = 8192;
const CTX_MAX = 10_000_000;

const NO_CONTEXT_WARNING =
  "No context window set. The smallest window configured on any model applies to all of them, and uzi assumes 200k tokens if none is configured; set the gateway model's real window.";

const CATALOG_CONTEXT_WARNING =
  "The Claude CLI may apply its own window to model names it recognizes as Anthropic models (for example claude-sonnet-4-5), ignoring both a configured window and uzi's 200k default (measured at Claude Code 2.1.325).";

// "" is Not set (the key is omitted from the saved map); otherwise one of EFFORT_LEVELS or "off".
interface ModelRow {
  model: string;
  ctx: string;
  effort: string;
}
export type ModelRows = Record<ProviderModelRole, ModelRow>;

export const emptyRows = (): ModelRows => Object.fromEntries([...ROLES, ...CODEX_ROLES].map(({ role }) => [role, { model: "", ctx: "", effort: "" }])) as ModelRows;

export function rowsFromMap(map: ProviderModelMap): ModelRows {
  const rows = emptyRows();
  for (const { role } of [...ROLES, ...CODEX_ROLES]) {
    const e = map[role];
    if (e) rows[role] = { model: e.model, ctx: e.context_window ? String(e.context_window) : "", effort: e.effort ?? "" };
  }
  return rows;
}

// buildModelMap validates the rows the way the server does (the server stays
// authoritative) and returns either the map or the first problem found.
export function buildModelMap(rows: ModelRows, engine: Engine): { map: ProviderModelMap } | { error: string } {
  const out: Partial<Record<ProviderModelRole, ProviderModelEntry>> = {};
  for (const { role, label, required } of rolesFor(engine)) {
    const model = rows[role].model.trim();
    const ctx = rows[role].ctx.trim();
    const effort = rows[role].effort;
    if (model === "") {
      if (required) return { error: `${label} model is required.` };
      if (ctx !== "") return { error: `${label} has a context window but no model.` };
      if (effort !== "") return { error: `${label} has an effort but no model.` };
      continue;
    }
    if (effort !== "" && effort !== EFFORT_OFF && !(EFFORT_LEVELS as readonly string[]).includes(effort)) {
      return { error: `${label} effort must be one of ${EFFORT_LEVELS.join(", ")} or ${EFFORT_OFF}.` };
    }
    if (!MODEL_RE.test(model)) {
      return { error: `${label} model must be 1-256 characters from letters, digits and . _ : / @ -` };
    }
    const entry: ProviderModelEntry = { model };
    if (ctx !== "") {
      const n = Number(ctx);
      if (!/^\d+$/.test(ctx) || n < CTX_MIN || n > CTX_MAX) {
        return { error: `${label} context window must be a whole number from ${CTX_MIN} to ${CTX_MAX}.` };
      }
      entry.context_window = n;
    }
    if (effort !== "") entry.effort = effort as ProviderModelEntry["effort"];
    out[role] = entry;
  }
  // The same gateway model (case-insensitively) cannot be both off and not off: the server refuses it.
  const seen = new Map<string, string>();
  for (const { role, label } of rolesFor(engine)) {
    const entry = out[role];
    if (!entry) continue;
    const key = entry.model.toLowerCase();
    const first = seen.get(key);
    if (first === undefined) {
      seen.set(key, role);
    } else if ((out[first as ProviderModelRole]!.effort === EFFORT_OFF) !== (entry.effort === EFFORT_OFF)) {
      const firstLabel = rolesFor(engine).find((r) => r.role === first)!.label;
      return { error: `${firstLabel} and ${label} use the same gateway model, so both or neither must set effort ${EFFORT_OFF}.` };
    }
  }
  return { map: out as ProviderModelMap };
}

export function sameModelMap(a: ProviderModelMap, b: ProviderModelMap): boolean {
  return [...ROLES, ...CODEX_ROLES].every(({ role }) => {
    const x = a[role];
    const y = b[role];
    if (!x || !y) return !x && !y;
    return x.model === y.model && (x.context_window ?? null) === (y.context_window ?? null) && (x.effort ?? "") === (y.effort ?? "");
  });
}

export function validName(name: string): string | null {
  const n = name.trim();
  if (n.length < 1 || n.length > 64) return "Name must be 1-64 characters.";
  return null;
}

/** The mapped models of a definition, one line each: "Haiku: gw-small (32,768 tokens)". */
export function MappedModels({ engine, map, blankLabel }: { engine: Engine; map: ProviderModelMap; blankLabel: string }) {
  return (
    <ul>
      {rolesFor(engine).filter(({ role }) => map[role]).map(({ role, label }) => {
        const e = map[role]!;
        return (
          <li key={role}>
            {label}: <code>{sanitizeLabel(e.model)}</code>
            {e.context_window ? ` (${e.context_window.toLocaleString()} tokens)` : blankLabel}
            {e.effort === EFFORT_OFF
              ? ", effort off (no effort level is sent)"
              : e.effort && (EFFORT_LEVELS as readonly string[]).includes(e.effort)
                ? `, effort ${e.effort}`
                : ""}
          </li>
        );
      })}
    </ul>
  );
}

export function ModelMapFields({
  rows,
  onChange,
  idPrefix,
  engine,
}: {
  rows: ModelRows;
  onChange: (rows: ModelRows) => void;
  idPrefix: string;
  engine: Engine;
}) {
  const set = (role: ProviderModelRole, part: Partial<ModelRow>) =>
    onChange({ ...rows, [role]: { ...rows[role], ...part } });
  return (
    <fieldset className="space-y-3">
      <legend className="text-sm font-medium text-muted">Model map</legend>
      {rolesFor(engine).map(({ role, label, required }) => {
        const row = rows[role];
        return (
          <div key={role} className="space-y-1">
            <div className="grid gap-2 sm:grid-cols-[1fr_12rem_10rem]">
              <Input
                id={`${idPrefix}-${role}-model`}
                aria-label={`${label} model${required ? " (required)" : ""}`}
                placeholder={`${label} model${required ? " (required)" : " (optional)"}`}
                autoComplete="off"
                value={row.model}
                onChange={(e) => set(role, { model: e.target.value })}
              />
              <Input
                id={`${idPrefix}-${role}-ctx`}
                aria-label={`${label} context window`}
                placeholder="Context window"
                inputMode="numeric"
                autoComplete="off"
                value={row.ctx}
                onChange={(e) => set(role, { ctx: e.target.value })}
              />
              <Select
                id={`${idPrefix}-${role}-effort`}
                aria-label={`${label} effort`}
                value={row.effort}
                onChange={(e) => set(role, { effort: e.target.value })}
              >
                <option value="">Not set</option>
                {EFFORT_LEVELS.map((lvl) => (
                  <option key={lvl} value={lvl}>
                    {lvl}
                  </option>
                ))}
                <option value={EFFORT_OFF}>off (send no effort)</option>
              </Select>
            </div>
            {row.model.trim() !== "" && row.ctx.trim() === "" && (
              <p className="text-xs text-warn" data-testid={`ctx-warning-${role}`}>
                {label}: {engine === "codex" ? "No context window set. Codex uses its runtime fallback context window, which may differ from the gateway limit." : NO_CONTEXT_WARNING}
              </p>
            )}
            {engine === "claude" && row.model.toLowerCase().includes("claude") && (
              <p className="text-xs text-warn" data-testid={`ctx-unenforced-${role}`}>
                {label}: {CATALOG_CONTEXT_WARNING}
              </p>
            )}
          </div>
        );
      })}
    </fieldset>
  );
}

export function BaseUrlSelect({
  value,
  onChange,
  allowed,
  label = "Base URL",
}: {
  value: string;
  onChange: (v: string) => void;
  allowed: string[];
  label?: string;
}) {
  const options = value !== "" && !allowed.includes(value) ? [value, ...allowed] : allowed;
  return (
    <Field label={label}>
      <Select value={value} onChange={(e) => onChange(e.target.value)} aria-label={label}>
        <option value="">Select an allowed base URL…</option>
        {options.map((u) => (
          <option key={u} value={u}>
            {sanitizeLabel(u)}
            {allowed.includes(u) ? "" : " (no longer allowed)"}
          </option>
        ))}
      </Select>
    </Field>
  );
}

export function AuthStyleSelect({
  value,
  onChange,
  engine,
}: {
  engine: Engine;
  value: ProviderAuthStyle;
  onChange: (v: ProviderAuthStyle) => void;
}) {
  return (
    <Field label="Auth style">
      <Select
        aria-label="Auth style"
        value={value}
        onChange={(e) => onChange(e.target.value as ProviderAuthStyle)}
      >
        <option value="bearer">{AUTH_LABELS.bearer}</option>
        {engine === "claude" && <option value="x_api_key">{AUTH_LABELS.x_api_key}</option>}
      </Select>
    </Field>
  );
}
