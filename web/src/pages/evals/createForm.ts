// The /evals/new form's pure half (PRD #4814 M2): the form state, the request it builds, the
// client-side shape checks and the idempotency key rule. The server stays the authority for every
// rule that needs data (open issue, base, capability, provider and credential ownership); these
// checks only catch a request that could not be well formed.

import type { EvalCandidate, EvalCreateRequest, EvalReviewer, Harness } from "../../lib/apiTypes";
import { checkerModelWarning } from "../../lib/crossCheckSettings";
import { CODEX_CURATED_MODELS } from "../../lib/codexModels";

export type PublishChoice = "default" | "local" | "draft-pr";

export interface CandidateDraft {
  harness: Harness;
  model: string;
  /** "" = the runtime default. */
  effort: string;
  /** An organization-funded provider id, or "" for none. */
  providerId: string;
  trials: number;
}

export interface ReviewerDraft {
  harness: Harness;
  model: string;
  effort: string;
  provider: string;
}

export interface CrossDraft {
  enabled: boolean;
  model: string;
  effort: string;
  provider: string;
}

export interface CreateForm {
  repoId: string;
  issue: string;
  a: CandidateDraft;
  b: CandidateDraft;
  lead: ReviewerDraft;
  cross: CrossDraft;
  spend: string;
  baseSha: string;
  publish: PublishChoice;
  /** Admit each round's A and B trials together instead of one trial at a time. */
  paired: boolean;
  /** Per-trial time limit in whole minutes; blank or 120 means the server default. */
  trialWallMinutes: string;
}

const DEFAULT_TRIAL_WALL_MINUTES = 120;
const MIN_TRIAL_WALL_MINUTES = 30;

const CLAUDE_MODELS: readonly string[] = ["opus", "sonnet", "haiku", "fable"];

export const HARNESS_NAME: Record<Harness, string> = { claude: "Claude", codex: "Codex" };

export function modelSuggestions(harness: Harness): readonly string[] {
  return harness === "claude" ? CLAUDE_MODELS : CODEX_CURATED_MODELS;
}

export function oppositeHarness(harness: Harness): Harness {
  return harness === "claude" ? "codex" : "claude";
}

export function emptyForm(): CreateForm {
  return {
    repoId: "",
    issue: "",
    a: { harness: "claude", model: "", effort: "", providerId: "", trials: 1 },
    b: { harness: "codex", model: "", effort: "", providerId: "", trials: 1 },
    lead: { harness: "claude", model: "", effort: "", provider: "" },
    cross: { enabled: false, model: "", effort: "", provider: "" },
    spend: "",
    baseSha: "",
    publish: "default",
    paired: false,
    trialWallMinutes: String(DEFAULT_TRIAL_WALL_MINUTES),
  };
}

const FULL_SHA = /^[0-9a-f]{40}([0-9a-f]{24})?$/i;

/**
 * An eval-specific model warning: the cross-check family guard and syntax checks with eval wording,
 * plus `inherit`, which an eval refuses (a candidate or reviewer needs an explicit model). Advisory
 * only; the server decides.
 */
export function evalModelWarning(model: string, harness: Harness, role: "candidate" | "reviewer"): string {
  const value = model.trim();
  if (value === "") return "";
  if (value.toLowerCase() === "inherit") {
    return role === "reviewer"
      ? "An eval reviewer needs an explicit model; inherit is not accepted."
      : "An eval candidate needs an explicit model; inherit is not accepted.";
  }
  const warning = checkerModelWarning(value, harness);
  if (warning === "Choose a model from the checker's model family.") {
    return `${value} is a ${HARNESS_NAME[oppositeHarness(harness)]} model. Choose a ${HARNESS_NAME[harness]} model for this ${role}, or change the harness.`;
  }
  return warning;
}

export type FieldErrors = Partial<Record<"repo" | "issue" | "aModel" | "bModel" | "leadModel" | "crossModel" | "spend" | "baseSha" | "trialWall", string>>;

/** Whole minutes of a valid trial time limit field, or null when it is non-blank and invalid. */
function parseTrialWallMinutes(raw: string): number | null {
  const v = raw.trim();
  if (!/^\d{1,7}$/.test(v)) return null;
  const n = Number(v);
  return n >= MIN_TRIAL_WALL_MINUTES && Number.isSafeInteger(n * 60) ? n : null;
}

/**
 * A trial time limit in seconds as exact hours, minutes and seconds ("1 hour 30 minutes"), with
 * zero parts omitted and no rounding.
 */
export function formatTrialWall(totalSeconds: number): string {
  const h = Math.floor(totalSeconds / 3600);
  const m = Math.floor((totalSeconds % 3600) / 60);
  const s = totalSeconds % 60;
  const part = (n: number, unit: string) => (n === 0 ? [] : [`${n} ${unit}${n === 1 ? "" : "s"}`]);
  const parts = [...part(h, "hour"), ...part(m, "minute"), ...part(s, "second")];
  return parts.length > 0 ? parts.join(" ") : "0 seconds";
}

export function validateForm(form: CreateForm): FieldErrors {
  const errors: FieldErrors = {};
  if (!form.repoId) errors.repo = "Choose a repository.";
  const issue = form.issue.trim();
  if (!/^\d+$/.test(issue) || Number(issue) <= 0 || !Number.isSafeInteger(Number(issue))) {
    errors.issue = "Enter the number of an open issue.";
  }
  if (!form.a.model.trim()) errors.aModel = "Enter a model for candidate A.";
  if (!form.b.model.trim()) errors.bModel = "Enter a model for candidate B.";
  if (!form.lead.model.trim()) errors.leadModel = "Enter a model for the lead reviewer.";
  if (form.cross.enabled && !form.cross.model.trim()) errors.crossModel = "Enter a model for the cross reviewer, or remove it.";
  const spend = form.spend.trim();
  if (spend !== "" && !(Number.isFinite(Number(spend)) && Number(spend) >= 0)) {
    errors.spend = "Enter an amount of zero or more, or leave it empty.";
  }
  // Keys in field order: submit focuses the first invalid field.
  if (form.trialWallMinutes.trim() !== "" && parseTrialWallMinutes(form.trialWallMinutes) === null) {
    errors.trialWall = "Enter a whole number of minutes, at least 30, or leave it empty for the 2-hour default.";
  }
  const base = form.baseSha.trim();
  if (base !== "" && !FULL_SHA.test(base)) {
    errors.baseSha = "Enter a full commit SHA (40 or 64 hexadecimal characters), or leave it empty for the default branch head.";
  }
  return errors;
}

function candidate(label: "a" | "b", c: CandidateDraft): EvalCandidate {
  return {
    label,
    harness: c.harness,
    model: c.model.trim(),
    ...(c.effort ? { effort: c.effort } : {}),
    ...(c.providerId ? { provider_id: c.providerId } : {}),
    trials: c.trials,
  };
}

function reviewer(harness: Harness | undefined, r: { model: string; effort: string; provider: string }): EvalReviewer {
  // The cross reviewer carries no harness: the server derives the opposite of the lead's.
  return {
    ...(harness ? { harness } : {}),
    model: r.model.trim(),
    ...(r.effort ? { effort: r.effort } : {}),
    ...(r.provider ? { provider: r.provider } : {}),
  } as EvalReviewer;
}

/** The request body without its idempotency key. Only ids travel: no credential is ever part of it. */
export function buildCreateBody(form: CreateForm): Omit<EvalCreateRequest, "idempotency_key"> {
  const spend = form.spend.trim();
  const base = form.baseSha.trim().toLowerCase();
  const wallMinutes = parseTrialWallMinutes(form.trialWallMinutes);
  return {
    // "Repository default" omits publish, so the repository's publication policy decides.
    ...(form.publish === "default" ? {} : { publish: form.publish }),
    repo_id: form.repoId,
    issue_iid: Number(form.issue.trim()),
    ...(base ? { base_sha: base } : {}),
    ...(spend !== "" ? { spend_threshold_usd: Number(spend) } : {}),
    candidates: [candidate("a", form.a), candidate("b", form.b)],
    lead_reviewer: reviewer(form.lead.harness, form.lead),
    ...(form.cross.enabled ? { cross_reviewer: reviewer(undefined, form.cross) } : {}),
    // Sequential omits the field entirely: an older server rejects an unknown `paired` key.
    ...(form.paired ? { paired: true } : {}),
    // Blank or the 120-minute default omits the field: an older server rejects an unknown
    // `trial_wall_seconds` key, and the server applies the same default when it is absent.
    ...(wallMinutes !== null && wallMinutes !== DEFAULT_TRIAL_WALL_MINUTES ? { trial_wall_seconds: wallMinutes * 60 } : {}),
  };
}

/** Key-order-independent JSON: two bodies with the same content have the same fingerprint. */
export function fingerprint(value: unknown): string {
  return JSON.stringify(value, (_key, v: unknown) =>
    v && typeof v === "object" && !Array.isArray(v)
      ? Object.fromEntries(Object.entries(v as Record<string, unknown>).sort(([x], [y]) => (x < y ? -1 : x > y ? 1 : 0)))
      : v,
  );
}

/**
 * The key for a submit: a retry of the same request (after a network error or a 5xx) reuses the
 * key it was first sent with, so the server answers the draft it already created rather than a
 * second one. Retain each submitted body's key for the life of the form, even after edits.
 */
export function keyForSubmit(keys: Map<string, string>, print: string, mint: () => string): string {
  const previous = keys.get(print);
  if (previous !== undefined) return previous;
  const key = mint();
  keys.set(print, key);
  return key;
}
