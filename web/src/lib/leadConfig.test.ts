// PRD #3244 section 8: iterate the shared contract fixture in full (every display case and the
// label table), the same file the Go runpresentation test reads.
import { describe, expect, it } from "vitest";
import contract from "../../../fixtures/lead-config/contract.json";
import type { Run } from "./apiTypes";
import { evidenceLabel, leadConfigView, leadConfigViewInput, sourceLabel, type LeadConfigViewInput } from "./leadConfig";

describe("lead-config labels (fixtures/lead-config/contract.json)", () => {
  const labels = contract.labels;
  const harnesses: [string, string][] = [
    ["claude", "Claude"],
    ["codex", "Codex"],
  ];

  it("model labels match for every source and harness", () => {
    const visited: string[] = [];
    for (const [src, tmpl] of Object.entries(labels.model)) {
      for (const [h, name] of harnesses) {
        expect(sourceLabel("model", src, h), `${src}/${h}`).toBe(tmpl.replace("{H}", name));
      }
      visited.push(src);
    }
    expect(visited.sort()).toEqual([...contract.vocabulary.model_sources].sort());
  });

  it("Claude with no model sent reads the SDK default label", () => {
    expect(sourceLabel("model", "builtin", "claude", { sdkDefault: true })).toBe(labels.model_sdk_default);
  });

  it("effort labels match for every source and harness", () => {
    const visited: string[] = [];
    for (const [src, tmpl] of Object.entries(labels.effort)) {
      for (const [h, name] of harnesses) {
        expect(sourceLabel("effort", src, h), `${src}/${h}`).toBe(tmpl.replace("{H}", name));
      }
      visited.push(src);
    }
    expect(visited.sort()).toEqual(["schedule_pin", ...contract.vocabulary.effort_sources].sort());
  });

  it("evidence labels match, and a missing observation is 'not reported yet'", () => {
    const visited: string[] = [];
    for (const [ev, label] of Object.entries(labels.evidence)) {
      expect(evidenceLabel(ev), ev).toBe(label);
      visited.push(ev);
    }
    const vocab = new Set([...contract.vocabulary.model_evidence, ...contract.vocabulary.effort_evidence]);
    expect(visited.sort()).toEqual([...vocab].sort());
    expect(evidenceLabel(null)).toBe(labels.not_observed);
  });

  it("renders the fixed strings the display rules use", () => {
    const view = leadConfigView(otherLevelInput());
    expect(view.lines).toContain(`effort: ${labels.observed_effort_other} (${labels.evidence.codex_runtime_default})`);
    expect(labels.effort_modes.runtime_default).toBe("runtime default");
    expect(labels.effort_not_sent).toBe("not sent");
  });
});

function otherLevelInput(): LeadConfigViewInput {
  return {
    status: "running",
    harness: "codex",
    preClaim: { modelSource: "schedule_pin" },
    leadConfig: {
      applicable: true,
      claim_generation: 1,
      current: true,
      phases: [
        {
          phase: "implement",
          phase_entry: 1,
          seq: 1,
          harness: "codex",
          requested_model: "gpt-6-astra",
          requested_model_source: "user_default",
          requested_model_fixed_at: "claim",
          requested_effort: null,
          requested_effort_mode: "runtime_default",
          requested_effort_source: "builtin",
          requested_effort_fixed_at: "claim",
          observed_model: null,
          observed_model_evidence: null,
          observed_effort: "other",
          observed_effort_evidence: "codex_runtime_default",
          truncated: false,
          reported_at: "2026-10-29T10:00:00Z",
        },
      ],
    },
  };
}

describe("leadConfigView display_cases (fixtures/lead-config/contract.json)", () => {
  it("iterates every display case, each id visited", () => {
    const visited: string[] = [];
    for (const c of contract.display_cases) {
      const got = leadConfigView(c.input as unknown as LeadConfigViewInput);
      // The fixture pins chip and lines; preClaim is the web-only flag, asserted below.
      expect({ chip: got.chip, lines: got.lines }, c.id).toEqual(c.expect);
      // A run paused before its first report (DC-P6) shows the pre-claim chip, so it is muted too.
      const input = c.input as unknown as LeadConfigViewInput;
      const preClaimChip = (input.status === "queued" && c.expect.chip !== "")
        || (input.status === "paused" && input.holdReason === "run_override_unavailable");
      expect(got.preClaim, c.id).toBe(preClaimChip);
      visited.push(c.id);
    }
    expect(visited).toEqual(contract.display_cases.map((c) => c.id));
    expect(new Set(visited).size).toBe(visited.length);
    // PRD #3250 DC-P1 to DC-P8 stay in the contract.
    for (const n of [1, 2, 3, 4, 5, 6, 7, 8]) {
      expect(visited.some((id) => id.startsWith(`dcp${n}-`)), `dcp${n}`).toBe(true);
    }
  });
});

// Issue #5115: a provider model whose effort is off shows as a configured fact, apart from the
// observed evidence. The exact strings are pinned by the dcoff display_cases the Go twin reads too.
describe("leadConfigView provider effort off (issue #5115)", () => {
  const OFF = "configured: effort off for this provider model";
  const caseInput = (id: string) => {
    const c = contract.display_cases.find((d) => d.id === id);
    expect(c, id).toBeDefined();
    return structuredClone(c!.input) as unknown as LeadConfigViewInput;
  };
  const row = (input: LeadConfigViewInput) => input.leadConfig!.phases[0];

  it("pins the four dcoff cases in the shared contract", () => {
    const ids = contract.display_cases.map((d) => d.id).filter((id) => id.startsWith("dcoff"));
    expect(ids).toHaveLength(4);
  });

  it("states the configured fact before any observation, never as none sent", () => {
    for (const d of contract.display_cases.filter((c) => c.id.startsWith("dcoff"))) {
      const view = leadConfigView(d.input as unknown as LeadConfigViewInput);
      expect(view.chip, d.id).toContain(OFF);
      const at = view.lines.findIndex((l) => l.startsWith(OFF));
      const runtime = view.lines.findIndex((l) => l.startsWith("runtime: "));
      expect(at, d.id).toBeGreaterThan(-1);
      expect(at, d.id).toBeLessThan(runtime);
      expect([view.chip, ...view.lines].join("\n"), d.id).not.toMatch(/none sent/);
    }
  });

  it("appends an observed level to the chip, and never when none was observed", () => {
    const contradicts = leadConfigView(caseInput("dcoff4-provider-effort-off-observed-level-contradicts"));
    expect(contradicts.chip.endsWith("; observed high")).toBe(true);
    const unobserved = leadConfigView(caseInput("dcoff1-provider-effort-off-pre-dispatch"));
    expect(unobserved.chip).not.toContain("observed");
    // An "other" observation is no concrete level.
    const input = caseInput("dcoff4-provider-effort-off-observed-level-contradicts");
    row(input).observed_effort = "other";
    expect(leadConfigView(input).chip).not.toContain("observed");
  });

  it("leaves the observed effort line to its own evidence wording", () => {
    const view = leadConfigView(caseInput("dcoff3-provider-effort-off-claude-effort-not-sent"));
    expect(view.lines).toContain("effort: not sent");
  });

  it("reads the same row without the marker exactly as before", () => {
    const input = caseInput("dcoff4-provider-effort-off-observed-level-contradicts");
    delete row(input).provider_effort_off;
    const view = leadConfigView(input);
    expect(view.chip).toBe("lead: opus \u00b7 high");
    expect(view.lines.some((l) => l.includes("configured:"))).toBe(false);
  });

  it("does not take a false marker for the off fact", () => {
    const input = caseInput("dcoff1-provider-effort-off-pre-dispatch");
    row(input).provider_effort_off = false;
    expect(leadConfigView(input).chip).toBe("lead: opus \u00b7 high");
  });
});

describe("leadConfigView model sanitising", () => {
  it("strips format characters from model strings", () => {
    const base = otherLevelInput();
    const row = { ...base.leadConfig!.phases[0], requested_model: `cl${String.fromCodePoint(0x202e)}aude` };
    const v = leadConfigView({ ...base, leadConfig: { ...base.leadConfig!, phases: [row] } });
    expect(v.chip).toContain("claude");
    expect(v.chip + v.lines.join("")).not.toMatch(/[\p{Cf}]/u);
  });
});

describe("leadConfigViewInput", () => {
  it("maps run.model to the schedule-pin pre-claim model and passes lead_config through", () => {
    const run = { status: "queued", harness: "codex", model: "gpt-6-astra", lead_config: undefined } as unknown as Run;
    expect(leadConfigViewInput(run)).toEqual({
      status: "queued",
      harness: "codex",
      holdReason: null,
      preClaim: { model: "gpt-6-astra", modelSource: "schedule_pin", effort: null, effortSource: null },
      leadConfig: undefined,
    });
  });

  it("carries the run-start model and effort with their sources", () => {
    const run = {
      status: "queued", harness: "claude", model: "opus", model_source: "run_override",
      effort: "xhigh", effort_source: "run_override",
    } as unknown as Run;
    expect(leadConfigViewInput(run).preClaim).toEqual({
      model: "opus", modelSource: "run_override", effort: "xhigh", effortSource: "run_override",
    });
  });

  it("shows an effort only when its source is run_override", () => {
    const run = { status: "queued", harness: "claude", model: null, effort: "high", effort_source: null } as unknown as Run;
    expect(leadConfigViewInput(run).preClaim).toMatchObject({ effort: null, effortSource: null });
  });

  it("carries hold_reason", () => {
    const run = { status: "paused", harness: "claude", hold_reason: "run_override_unavailable" } as unknown as Run;
    expect(leadConfigViewInput(run).holdReason).toBe("run_override_unavailable");
  });

  it("reads a model with a NULL source as schedule_pin (DC-P8)", () => {
    const run = { status: "queued", harness: "claude", model: "opus", model_source: null, effort: null } as unknown as Run;
    expect(leadConfigViewInput(run).preClaim.modelSource).toBe("schedule_pin");
  });
});
