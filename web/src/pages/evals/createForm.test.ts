import { describe, expect, it } from "vitest";
import {
  buildCreateBody,
  emptyForm,
  evalModelWarning,
  fingerprint,
  formatTrialWall,
  keyForSubmit,
  modelSuggestions,
  validateForm,
  type CreateForm,
} from "./createForm";
import { CODEX_CURATED_MODELS } from "../../lib/codexModels";

function filled(): CreateForm {
  const f = emptyForm();
  return {
    ...f,
    repoId: "repo-uzi",
    issue: "42",
    a: { ...f.a, model: "opus" },
    b: { ...f.b, model: "gpt-6-sol" },
    lead: { ...f.lead, model: "sonnet" },
  };
}

describe("create form", () => {
  it("omits publish for the repository default and sends local or draft-pr otherwise", () => {
    expect("publish" in buildCreateBody(filled())).toBe(false);
    expect(buildCreateBody({ ...filled(), publish: "local" }).publish).toBe("local");
    expect(buildCreateBody({ ...filled(), publish: "draft-pr" }).publish).toBe("draft-pr");
  });

  it("sends paired: true only when checked, and no paired key at all for a sequential eval", () => {
    expect(emptyForm().paired).toBe(false);
    const sequential = buildCreateBody(filled());
    expect("paired" in sequential).toBe(false);
    expect(JSON.stringify(sequential)).not.toMatch(/paired/);
    expect(buildCreateBody({ ...filled(), paired: true }).paired).toBe(true);
  });

  it("sends the trial time limit in seconds, trimmed, and omits blank and the 120 minute default", () => {
    expect(emptyForm().trialWallMinutes).toBe("120");
    for (const v of ["120", "", "  "]) {
      expect("trial_wall_seconds" in buildCreateBody({ ...filled(), trialWallMinutes: v })).toBe(false);
    }
    expect(buildCreateBody({ ...filled(), trialWallMinutes: " 300 " }).trial_wall_seconds).toBe(18000);
    expect(buildCreateBody({ ...filled(), trialWallMinutes: "30" }).trial_wall_seconds).toBe(1800);
  });

  it("rejects a malformed or too small trial time limit and accepts blank and a trimmed number", () => {
    for (const v of ["29", "0", "1e3", "1.5", "1e", "-60", "9".repeat(400)]) {
      expect(validateForm({ ...filled(), trialWallMinutes: v }).trialWall).toMatch(/whole number of minutes, at least 30/);
    }
    for (const v of ["", " 300 ", "30", "120"]) {
      expect(validateForm({ ...filled(), trialWallMinutes: v })).toEqual({});
    }
  });

  it("orders the trial time limit error before the base commit error, as on the page", () => {
    const errors = validateForm({ ...filled(), trialWallMinutes: "1e", baseSha: "nope" });
    expect(Object.keys(errors)).toEqual(["trialWall", "baseSha"]);
  });

  it("formats a trial wall exactly, without rounding", () => {
    expect(formatTrialWall(18000)).toBe("5 hours");
    expect(formatTrialWall(7200)).toBe("2 hours");
    expect(formatTrialWall(5400)).toBe("1 hour 30 minutes");
    expect(formatTrialWall(1801)).toBe("30 minutes 1 second");
    expect(formatTrialWall(3601)).toBe("1 hour 1 second");
  });

  it("sends only ids and options: provider ids, no cross harness, no empty optionals", () => {
    const f = filled();
    const body = buildCreateBody({
      ...f,
      a: { ...f.a, providerId: "prov-1", effort: "xhigh", trials: 2 },
      lead: { ...f.lead, provider: "prov-2" },
      cross: { enabled: true, model: " gpt-6-sol ", effort: "", provider: "" },
      baseSha: "ABCDEF0123456789ABCDEF0123456789ABCDEF01",
    });
    expect(body).toEqual({
      repo_id: "repo-uzi",
      issue_iid: 42,
      base_sha: "abcdef0123456789abcdef0123456789abcdef01",
      candidates: [
        { label: "a", harness: "claude", model: "opus", effort: "xhigh", provider_id: "prov-1", trials: 2 },
        { label: "b", harness: "codex", model: "gpt-6-sol", trials: 1 },
      ],
      lead_reviewer: { harness: "claude", model: "sonnet", provider: "prov-2" },
      cross_reviewer: { model: "gpt-6-sol" },
    });
  });

  it("checks shapes only: required fields, a whole issue number, a non-negative spend, a full base SHA", () => {
    expect(validateForm(filled())).toEqual({});
    const errs = validateForm({ ...emptyForm(), issue: "4.5", spend: "-1", baseSha: "abc123", cross: { enabled: true, model: "", effort: "", provider: "" } });
    expect(Object.keys(errs).sort()).toEqual(["aModel", "bModel", "baseSha", "crossModel", "issue", "leadModel", "repo", "spend"]);
    expect(validateForm({ ...filled(), baseSha: "a".repeat(64), spend: "0" })).toEqual({});
  });

  it("reuses the key for the same request and mints a new one for any change", () => {
    let n = 0;
    const mint = () => `key-${++n}`;
    const keys = new Map<string, string>();
    const original = fingerprint(buildCreateBody(filled()));
    const first = keyForSubmit(keys, original, mint);
    // Key order does not matter to the fingerprint.
    expect(fingerprint({ b: 1, a: { d: 2, c: 3 } })).toBe(fingerprint({ a: { c: 3, d: 2 }, b: 1 }));
    expect(keyForSubmit(keys, original, mint)).toBe(first);
    const changed = keyForSubmit(keys, fingerprint(buildCreateBody({ ...filled(), issue: "43" })), mint);
    expect(changed).toBe("key-2");
    expect(keyForSubmit(keys, original, mint)).toBe(first);
  });

  it("warns in eval words, never checker words, for a model of the other family and for inherit", () => {
    expect(evalModelWarning("opus", "claude", "candidate")).toBe("");
    const crossed = evalModelWarning(CODEX_CURATED_MODELS[0], "claude", "reviewer");
    expect(crossed).toMatch(/is a Codex model\. Choose a Claude model for this reviewer/);
    expect(crossed).not.toMatch(/checker/i);
    expect(evalModelWarning("inherit", "codex", "reviewer")).toBe("An eval reviewer needs an explicit model; inherit is not accepted.");
    expect(evalModelWarning("two words", "claude", "candidate")).toMatch(/single token/);
  });

  it("suggests each family's own models", () => {
    expect(modelSuggestions("claude")).toEqual(["opus", "sonnet", "haiku", "fable"]);
    expect(modelSuggestions("codex")).toEqual(CODEX_CURATED_MODELS);
  });
});
