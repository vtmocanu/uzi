// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { cleanup, render, screen } from "@testing-library/react";
import { MemoryRouter, Route, Routes } from "react-router-dom";
import { RunView } from "./RunView";
import { useRunStream } from "../lib/useRunStream";
import type { Run } from "../lib/api";
import { mockRuns } from "../mocks/data/runs";
import { stripDisplayCell } from "../lib/safeText";

// Issue #4918 M4: the "What was flagged" block of WorkerDecisionPanel. Same harness as
// RunView.adoptionDetail.test.tsx; every expected string below is the literal copy, never
// recomputed from the component.

vi.mock("../lib/useRunStream", () => ({ useRunStream: vi.fn() }));
vi.mock("../lib/api", async (original) => {
  const actual = await original<typeof import("../lib/api")>();
  return { ...actual, api: { ...actual.api,
    getRunReview: vi.fn().mockResolvedValue({ review: null, pending_judge: null }),
    listRepos: vi.fn().mockResolvedValue({ repos: [] }),
    listWorkers: vi.fn().mockResolvedValue({ workers: [] }),
    getMySettings: vi.fn().mockResolvedValue({ settings: {} }),
    getRunArchives: vi.fn().mockResolvedValue({
      supported: true, legacy: false, has_open_hold: false,
      counts: { preparing: 0, uploading: 0, available: 0, needs_action: 0, expired: 0, discarded: 0 },
      archives: [],
    }),
    resumeRun: vi.fn().mockResolvedValue({}),
  } };
});
const refreshRun = vi.fn().mockResolvedValue(undefined);
const submit = vi.fn().mockResolvedValue(undefined);

function parked(detail: unknown, extra: Record<string, unknown> = {}): Run {
  return { ...mockRuns[0], id: "held", status: "recovery_wait",
    recovery_wait_cause: "retained_recovery_adoption_failed", recovery_retry_not_before: null,
    recovery_wait_detail: detail, requeue_count: 0, outcome_pending: undefined, ...extra } as unknown as Run;
}
function view(run: Run) {
  vi.mocked(useRunStream).mockReturnValue({ run, messages: [], connected: true, error: "",
    submit, refreshRun, inputs: [], refreshInputs: vi.fn(), canSteer: true,
    confirmedOwner: true } as unknown as ReturnType<typeof useRunStream>);
  return <MemoryRouter initialEntries={["/runs/held"]}><Routes>
    <Route path="/runs/:id" element={<RunView />} />
  </Routes></MemoryRouter>;
}
const flagged = () => screen.queryByRole("region", { name: "What was flagged" });
// The paragraphs of the block, in order: the reason sentence, then at most one finding line.
function lines(): string[] {
  const region = screen.getByRole("region", { name: "What was flagged" });
  return Array.from(region.querySelectorAll("p"), (p) => p.textContent ?? "");
}
const resumeBtn = () => screen.getByRole("button", { name: /^Resume$/ }) as HTMLButtonElement;
// Ids from useId differ between two renders of the same tree; the markup is otherwise comparable.
const markup = (c: HTMLElement) => c.innerHTML.replace(/_r_[0-9a-z]+_|«r[0-9a-z]+»|:r[0-9a-z]+:/g, "ID");

const COMMIT = "0123456789ab";
const ACTIVE_SENTENCE = "A secret-scan finding on the retained source.";
const REACHABLE_SENTENCE = "A restricted commit is reachable from the retained source.";
const RELATED_SENTENCE = "A restricted commit is reachable from a related tip the guard must prove.";
const PROOF_SENTENCE = "The remediation proof was unavailable (missing, untrusted, unknown or stale).";
const REASON_FALLBACK = "Reason not shown: not recorded for this hold, or visible to the run owner only.";
const NOT_RECORDED = "Finding not recorded (detector and commit unavailable).";
const UNRECOGNISED = "Finding record in an unrecognised format.";

const gitleaks = { detector: "gitleaks_rule", rule_id: "aws-access-token" };
const providerKey = { detector: "exact_value", rule_id: "uzi-provider-key" };
const runEnv = { detector: "exact_value", rule_id: "uzi-run-env" };

beforeEach(() => {
  vi.clearAllMocks();
  submit.mockReset().mockResolvedValue(undefined);
});
afterEach(() => cleanup());

it.each([
  ["a gitleaks rule on a commit hit", { ...gitleaks, attribution: "commit_hit" }, "Gitleaks rule aws-access-token · commit 0123456789ab · Path withheld."],
  ["a gitleaks rule on a detector commit", { ...gitleaks, attribution: "detector_commit" }, "Gitleaks rule aws-access-token · commit 0123456789ab · Path withheld."],
  ["an object-history commit", { ...gitleaks, attribution: "object_history" }, "Gitleaks rule aws-access-token · commit 0123456789ab · commit returned by object-history lookup · Path withheld."],
  ["a scanned tip", { ...gitleaks, attribution: "scanned_tip" }, "Gitleaks rule aws-access-token · commit 0123456789ab · scanned tip, introducing commit unknown · Path withheld."],
  ["a path change", { ...gitleaks, attribution: "path_change" }, "Gitleaks rule aws-access-token · commit 0123456789ab · commit changes this path, introducing commit unknown · Path withheld."],
  ["the provider key", { ...providerKey, attribution: "commit_hit" }, "exact-value match of the provider key · commit 0123456789ab · Path withheld."],
  ["a named run variable", { ...runEnv, variable: "DEPLOY_TOKEN", attribution: "scanned_tip" }, "exact-value match of run variable DEPLOY_TOKEN · commit 0123456789ab · scanned tip, introducing commit unknown · Path withheld."],
  ["an unnamed run variable", { ...runEnv, attribution: "commit_hit" }, "exact-value match of a run variable · commit 0123456789ab · Path withheld."],
  ["a null run variable", { ...runEnv, variable: null, attribution: "commit_hit" }, "exact-value match of a run variable · commit 0123456789ab · Path withheld."],
  ["a variable on the provider key rule", { ...providerKey, variable: "IGNORED_NAME", attribution: "commit_hit" }, "exact-value match of the provider key · commit 0123456789ab · Path withheld."],
])("finding_on_source with %s renders its line", (_name, finding, line) => {
  render(view(parked("secret_remediation_active", {
    recovery_wait_reason: "finding_on_source", recovery_wait_finding: { commit: COMMIT, ...finding },
  })));
  expect(lines()).toEqual([ACTIVE_SENTENCE, line]);
  expect(screen.getByRole("heading", { name: "What was flagged" })).toBeTruthy();
});

it("shows the commit as code and counts further findings", () => {
  render(view(parked("secret_remediation_active", {
    recovery_wait_reason: "finding_on_source",
    recovery_wait_finding: { commit: COMMIT, ...gitleaks, attribution: "commit_hit", more: 3 },
  })));
  expect(lines()[1]).toBe("Gitleaks rule aws-access-token · commit 0123456789ab · Path withheld. · and 3 more");
  const code = screen.getByRole("region", { name: "What was flagged" }).querySelector("code");
  expect(code?.textContent).toBe(COMMIT);
});

it.each([
  ["zero", 0], ["negative", -2], ["fractional", 1.5], ["over the DTO bound", 1000], ["a string", "3"], ["null", null],
])("a `more` that is %s is not rendered", (_name, more) => {
  render(view(parked("secret_remediation_active", {
    recovery_wait_reason: "finding_on_source",
    recovery_wait_finding: { commit: COMMIT, ...gitleaks, attribution: "commit_hit", more },
  })));
  expect(lines()).toEqual([ACTIVE_SENTENCE, "Gitleaks rule aws-access-token · commit 0123456789ab · Path withheld."]);
});

it.each([
  ["restricted_root_reachable", REACHABLE_SENTENCE],
  ["restricted_root_on_related_tip", RELATED_SENTENCE],
])("%s names the restricted commit, with the earlier finding when there is one", (reason, sentence) => {
  const { unmount } = render(view(parked("secret_remediation_active", {
    recovery_wait_reason: reason,
    recovery_wait_finding: { commit: COMMIT, ...gitleaks, attribution: "object_history" },
  })));
  expect(lines()).toEqual([sentence, "restricted commit 0123456789ab · earlier finding: Gitleaks rule aws-access-token · commit returned by object-history lookup · Path withheld."]);
  unmount();

  render(view(parked("secret_remediation_active", {
    recovery_wait_reason: reason, recovery_wait_finding: { commit: COMMIT },
  })));
  expect(lines()).toEqual([sentence, "restricted commit 0123456789ab · detector unavailable · Path withheld."]);
});

it("a restricted root never shows an 'and N more' tail", () => {
  render(view(parked("secret_remediation_active", {
    recovery_wait_reason: "restricted_root_reachable",
    recovery_wait_finding: { commit: COMMIT, ...providerKey, attribution: "commit_hit", more: 4 },
  })));
  expect(lines()).toEqual([REACHABLE_SENTENCE, "restricted commit 0123456789ab · earlier finding: exact-value match of the provider key · Path withheld."]);
});

it("proof_unavailable states only the reason, even when a finding is sent", () => {
  render(view(parked("remediation_proof_unknown", {
    recovery_wait_reason: "proof_unavailable",
    recovery_wait_finding: { commit: COMMIT, ...gitleaks, attribution: "commit_hit" },
  })));
  expect(lines()).toEqual([PROOF_SENTENCE]);
  expect(screen.getByRole("region", { name: "What was flagged" }).textContent).not.toContain(COMMIT);
});

it("remediation_proof_unknown keeps its retry copy and an enabled Resume beside the block", () => {
  render(view(parked("remediation_proof_unknown", { recovery_wait_reason: "proof_unavailable" })));
  expect(screen.getByText(/remediation proof could not be verified, so a retry may help/)).toBeTruthy();
  expect(lines()).toEqual([PROOF_SENTENCE]);
  expect(resumeBtn().disabled).toBe(false);
});

it.each(["secret_remediation_active", "remediation_proof_unknown"])("%s with no reason shows the fallback sentence alone", (detail) => {
  render(view(parked(detail)));
  expect(lines()).toEqual([REASON_FALLBACK]);
});

it("an unknown reason is treated as absent and never printed", () => {
  const { container } = render(view(parked("secret_remediation_active", {
    recovery_wait_reason: "brand_new_reason_from_newer_server",
    recovery_wait_finding: { commit: COMMIT, ...gitleaks, attribution: "commit_hit" },
  })));
  expect(lines()).toEqual([REASON_FALLBACK]);
  expect(container.textContent).not.toContain("brand_new_reason_from_newer_server");
  expect(container.textContent).not.toContain(COMMIT);
});

it.each(["finding_on_source", "restricted_root_reachable", "restricted_root_on_related_tip"])("%s without a finding says it was not recorded", (reason) => {
  render(view(parked("secret_remediation_active", { recovery_wait_reason: reason })));
  expect(lines()[1]).toBe(NOT_RECORDED);
  expect(lines()).toHaveLength(2);
});

it.each([
  ["an unknown detector", "finding_on_source", { commit: COMMIT, detector: "brand_new_detector", rule_id: "aws-access-token", attribution: "commit_hit" }],
  ["an unknown attribution", "finding_on_source", { commit: COMMIT, ...gitleaks, attribution: "brand_new_attribution" }],
  ["a detector without its rule and attribution", "finding_on_source", { commit: COMMIT, detector: "gitleaks_rule" }],
  ["a rule without its detector", "finding_on_source", { commit: COMMIT, rule_id: "aws-access-token", attribution: "commit_hit" }],
  ["an attribution alone", "restricted_root_reachable", { commit: COMMIT, attribution: "commit_hit" }],
  ["an exact-value rule that is not known", "finding_on_source", { commit: COMMIT, detector: "exact_value", rule_id: "uzi-brand-new", attribution: "commit_hit" }],
  ["a gitleaks rule that renders empty", "finding_on_source", { commit: COMMIT, detector: "gitleaks_rule", rule_id: "‮\n", attribution: "commit_hit" }],
  ["a commit alone for a finding_on_source", "finding_on_source", { commit: COMMIT }],
  ["an empty commit", "finding_on_source", { commit: "", ...gitleaks, attribution: "commit_hit" }],
  ["a commit that renders empty", "restricted_root_reachable", { commit: "\u001b[31m​", ...gitleaks, attribution: "commit_hit" }],
  ["a missing commit", "restricted_root_on_related_tip", { ...gitleaks, attribution: "commit_hit" }],
  ["a finding that is not an object", "finding_on_source", "0123456789ab"],
  ["a finding that is an array", "finding_on_source", [{ commit: COMMIT }]],
])("%s is an unrecognised record and none of its raw values is printed", (_name, reason, finding) => {
  const { container } = render(view(parked("secret_remediation_active", {
    recovery_wait_reason: reason, recovery_wait_finding: finding,
  })));
  expect(lines()[1]).toBe(UNRECOGNISED);
  expect(lines()).toHaveLength(2);
  for (const raw of ["brand_new_detector", "brand_new_attribution", "uzi-brand-new", "aws-access-token", COMMIT]) {
    expect(screen.getByRole("region", { name: "What was flagged" }).textContent).not.toContain(raw);
  }
  expect(container.textContent).toContain(UNRECOGNISED);
});

it.each([
  ["a null detail", null, undefined],
  ["no detail", undefined, undefined],
  ["source_end_declined", "source_end_declined", undefined],
  ["an unrecognised detail", "brand_new_value_from_newer_server", undefined],
  ["a different cause", "secret_remediation_active", "retained_continuation_unwitnessed"],
])("%s shows no evidence block and an unchanged panel even if the DTO carried evidence", (_name, detail, cause) => {
  const base = parked(detail, cause ? { recovery_wait_cause: cause } : {});
  const evidence = { recovery_wait_reason: "finding_on_source",
    recovery_wait_finding: { commit: COMMIT, ...gitleaks, attribution: "commit_hit" } };
  const first = render(view(base));
  const without = markup(first.container);
  expect(screen.getByText(/needs your decision/)).toBeTruthy();
  first.unmount();

  const second = render(view({ ...base, ...evidence } as Run));
  expect(flagged()).toBeNull();
  expect(screen.getByText(/needs your decision/)).toBeTruthy();
  expect(second.container.textContent).not.toContain(COMMIT);
  expect(second.container.textContent).not.toContain("aws-access-token");
  expect(markup(second.container)).toBe(without);
});

it("the block renders after the detail paragraph and leaves the Resume description alone", () => {
  render(view(parked("secret_remediation_active", { recovery_wait_reason: "finding_on_source" })));
  const resume = resumeBtn();
  expect(resume.disabled).toBe(true);
  const described = document.getElementById(resume.getAttribute("aria-describedby")!)!;
  expect(described.textContent).toMatch(/active secret-scan remediation/);
  const region = screen.getByRole("region", { name: "What was flagged" });
  expect(described.contains(region)).toBe(false);
  expect(described.textContent).not.toContain("What was flagged");
  expect(described.compareDocumentPosition(region) & Node.DOCUMENT_POSITION_FOLLOWING).toBeTruthy();
  expect((screen.getByRole("button", { name: /^Cancel$/ }) as HTMLButtonElement).disabled).toBe(false);
});

it("neutralises control characters, ANSI, bidi overrides and newlines in every untrusted value", () => {
  render(view(parked("secret_remediation_active", {
    recovery_wait_reason: "finding_on_source",
    recovery_wait_finding: {
      commit: "abc\u001b[31mdef\u202egh\n12",
      detector: "exact_value", rule_id: "uzi-run-env", attribution: "commit_hit",
      variable: "TO\u001b]0;evil\u0007KEN\u2066_A\r\nB",
    },
  })));
  expect(lines()).toEqual([ACTIVE_SENTENCE, UNRECOGNISED]);
  // Scoped to the block: other parts of the page legitimately carry newlines in a title attribute.
  const html = screen.getByRole("region", { name: "What was flagged" }).innerHTML;
  for (const hostile of ["\u001b", "\u0007", "\u202e", "\u2066", "\n", "\r"]) {
    expect(html).not.toContain(hostile);
  }
  expect(html).not.toContain("evil");
});

it("rejects a hostile rule id instead of cleaning it", () => {
  render(view(parked("secret_remediation_active", {
    recovery_wait_reason: "finding_on_source",
    recovery_wait_finding: { commit: COMMIT, detector: "gitleaks_rule", attribution: "commit_hit",
      rule_id: "\u001b[2Jrule\u202e-x\u200ey\u009b1;31mz" },
  })));
  expect(lines()).toEqual([ACTIVE_SENTENCE, UNRECOGNISED]);
  const html = screen.getByRole("region", { name: "What was flagged" }).innerHTML;
  expect(html).not.toContain("\u001b");
  expect(html).not.toContain("rule");
});

it("renders markup in a value as inert text", () => {
  const { container } = render(view(parked("secret_remediation_active", {
    recovery_wait_reason: "restricted_root_reachable",
    recovery_wait_finding: { commit: "<script>alert(1)</script>", detector: "gitleaks_rule", attribution: "commit_hit",
      rule_id: "<img src=x onerror=alert(2)>" },
  })));
  expect(lines()).toEqual([REACHABLE_SENTENCE, UNRECOGNISED]);
  const region = screen.getByRole("region", { name: "What was flagged" });
  expect(region.textContent).not.toContain("alert");
  expect(region.querySelector("script")).toBeNull();
  expect(region.querySelector("img")).toBeNull();
  expect(container.querySelector("script")).toBeNull();
  expect(region.querySelectorAll("[onerror]")).toHaveLength(0);
});

// Issue #4977: the api grammars (mirrored from the CLI) are checked on the raw value, so a record the
// CLI would call unrecognised is unrecognised here too, and the raw value is never printed.
const AWS_KEY = "aws\u0000-key";
it.each([
  ["an uppercase-hex commit", { commit: "0123456789AB", ...gitleaks, attribution: "commit_hit" }, ["0123456789AB"]],
  ["a gitleaks rule id with a space", { commit: COMMIT, ...gitleaks, rule_id: "aws access", attribution: "commit_hit" }, ["aws access"]],
  ["a lowercase run variable", { commit: COMMIT, ...runEnv, variable: "token_ab", attribution: "commit_hit" }, ["token_ab"]],
  ["an empty run variable", { commit: COMMIT, ...runEnv, variable: "", attribution: "commit_hit" }, []],
  ["a rule id that only passes once stripped", { commit: COMMIT, ...gitleaks, rule_id: AWS_KEY, attribution: "commit_hit" }, [AWS_KEY, "aws-key"]],
])("finding_on_source with %s is unrecognised", (_name, finding, printed: string[]) => {
  render(view(parked("secret_remediation_active", {
    recovery_wait_reason: "finding_on_source", recovery_wait_finding: finding,
  })));
  expect(lines()).toEqual([ACTIVE_SENTENCE, UNRECOGNISED]);
  const text = screen.getByRole("region", { name: "What was flagged" }).textContent ?? "";
  for (const value of printed) expect(text).not.toContain(value);
});

it("the NUL rule id fails the grammar raw and would pass it once stripped", () => {
  expect(/^[A-Za-z0-9._-]{1,64}$/.test(AWS_KEY)).toBe(false);
  expect(/^[A-Za-z0-9._-]{1,64}$/.test(stripDisplayCell(AWS_KEY))).toBe(true);
});

it("a variable that is not a string is unrecognised on a run-env finding", () => {
  render(view(parked("secret_remediation_active", {
    recovery_wait_reason: "finding_on_source",
    recovery_wait_finding: { commit: COMMIT, ...runEnv, variable: 7, attribution: "commit_hit" },
  })));
  expect(lines()).toEqual([ACTIVE_SENTENCE, UNRECOGNISED]);
});

it("the provider key finding ignores a malformed variable", () => {
  render(view(parked("secret_remediation_active", {
    recovery_wait_reason: "finding_on_source",
    recovery_wait_finding: { commit: COMMIT, ...providerKey, variable: "lower case", attribution: "commit_hit" },
  })));
  expect(lines()).toEqual([ACTIVE_SENTENCE, "exact-value match of the provider key · commit 0123456789ab · Path withheld."]);
});

it("carries only the DTO strings and fixed copy: an extra path or secret field never reaches the DOM", () => {
  const { container } = render(view(parked("secret_remediation_active", {
    recovery_wait_reason: "finding_on_source",
    recovery_wait_finding: { commit: COMMIT, ...gitleaks, attribution: "commit_hit",
      path: "config/prod-secrets.env", file: "config/prod-secrets.env", secret: "s3cr3t-value-0042", match: "s3cr3t-value-0042" },
    recovery_wait_path: "config/prod-secrets.env",
  })));
  expect(lines()).toEqual([ACTIVE_SENTENCE, "Gitleaks rule aws-access-token · commit 0123456789ab · Path withheld."]);
  expect(container.textContent).not.toContain("prod-secrets");
  expect(container.textContent).not.toContain("s3cr3t-value-0042");
});
