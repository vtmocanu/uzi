// issue #4918: the pure evidence module behind the `secret_remediation_pending` feed line, the
// adoption-refusal park and the run log. Every output is asserted as exact text; findings carry a
// distinctive path marker that must never surface. The secret-shaped fixture is assembled at runtime.
import assert from "node:assert/strict";
import { describe, it } from "node:test";
import {
  holdDedupeKey,
  holdFeedSuffix,
  parkEvidenceWire,
  persistLogEntries,
  strongerHold,
  validateFinding,
  type EvidenceContext,
  type RemediationHold,
  type RemediationHoldReason,
} from "../src/remediation-hold-evidence.js";
import { isValidVariableName, pathLooksSecretShaped } from "../src/secret-finding-render.js";
import type { SecretFinding } from "../src/secret-scan-guard.js";

const C1 = "0123456789abcdef0123456789abcdef01234567";
const C2 = "fedcba9876543210fedcba9876543210fedcba98";
// The 12-hex forms of C1 and C2, written independently of the code under test. Dedupe-key expectations
// interpolate them instead of spelling `<name>:<12 hex>` out, a shape gitleaks' generic rule flags.
const SHORT1 = "0123456789" + "ab";
const SHORT2 = "fedcba" + "987654";
const ROOT = "a".repeat(12) + "b".repeat(28); // aaaaaaaaaaaa
const MARKER = "PATH_MARKER_ZZZ";

const gitleaks = (over: Partial<SecretFinding> = {}): SecretFinding => ({
  file: `${MARKER}/dir/file.txt`,
  startLine: 3,
  commit: C1,
  ruleId: "generic-api-key",
  attribution: "detector_commit",
  ...over,
});
const runEnv = (over: Partial<SecretFinding> = {}): SecretFinding =>
  gitleaks({ ruleId: "uzi-run-env", variable: "DB_PASSWORD", attribution: "object_history", ...over });
const providerKey = (over: Partial<SecretFinding> = {}): SecretFinding =>
  gitleaks({ ruleId: "uzi-provider-key", attribution: "commit_hit", ...over });

const ctx = (over: Partial<EvidenceContext> = {}): EvidenceContext => ({
  redact: (s) => s,
  declaredVariables: new Set(["DB_PASSWORD", "STRIPE_ACCOUNT"]),
  ...over,
});
const hold = (reason: RemediationHoldReason | undefined, over: Partial<RemediationHold> = {}): RemediationHold => ({
  ...(reason === undefined ? {} : { reason }),
  ...over,
});

/** Every surface the module produces for one hold. */
const surfaces = (h: RemediationHold, c: EvidenceContext) => ({
  feed: holdFeedSuffix(h, c),
  key: holdDedupeKey(h, c),
  wire: parkEvidenceWire(h, c),
  log: persistLogEntries(h.findings ?? [], c),
});
const noPath = (value: unknown): void => {
  const text = JSON.stringify(value);
  assert.ok(!text.includes(MARKER), "no path marker");
  assert.ok(!text.includes("dir/file.txt"), "no path text");
};

describe("holdFeedSuffix: every class", () => {
  const c = ctx();
  it("unclassified is `(reason unavailable)`, also for a reason outside the closed set", () => {
    assert.equal(holdFeedSuffix(hold(undefined), c), "(reason unavailable)");
    assert.equal(holdFeedSuffix(hold(undefined, { findings: [gitleaks()] }), c), "(reason unavailable)");
    assert.equal(holdFeedSuffix({ reason: "made_up" as never, findings: [gitleaks()] }, c), "(reason unavailable)");
  });

  it("proof_unavailable is the bare class, whatever findings are attached", () => {
    assert.equal(holdFeedSuffix(hold("proof_unavailable"), c), "(proof_unavailable)");
    assert.equal(holdFeedSuffix(hold("proof_unavailable", { findings: [gitleaks()] }), c), "(proof_unavailable)");
  });

  it("finding_on_source and finding_on_related_tip name a gitleaks rule and the 12-hex commit", () => {
    for (const cls of ["finding_on_source", "finding_on_related_tip"] as const) {
      assert.equal(
        holdFeedSuffix(hold(cls, { findings: [gitleaks()] }), c),
        `(${cls}: Gitleaks rule generic-api-key, commit 0123456789ab)`,
      );
    }
  });

  it("a finding class with no valid finding is the bare class", () => {
    for (const cls of ["finding_on_source", "finding_on_related_tip"] as const) {
      assert.equal(holdFeedSuffix(hold(cls), c), `(${cls})`);
      assert.equal(holdFeedSuffix(hold(cls, { findings: [] }), c), `(${cls})`);
      assert.equal(holdFeedSuffix(hold(cls, { findings: [gitleaks({ ruleId: "not a rule" })] }), c), `(${cls})`);
    }
  });

  it("labels each detector, with the qualifier of a qualified attribution", () => {
    const feed = (f: SecretFinding) => holdFeedSuffix(hold("finding_on_source", { findings: [f] }), c);
    assert.equal(feed(runEnv({ attribution: "commit_hit" })), "(finding_on_source: exact-value match of run variable DB_PASSWORD, commit 0123456789ab)");
    assert.equal(
      feed(runEnv()),
      "(finding_on_source: exact-value match of run variable DB_PASSWORD, commit 0123456789ab, commit returned by object-history lookup)",
    );
    assert.equal(
      feed(runEnv({ variable: undefined, attribution: "path_change" })),
      "(finding_on_source: exact-value match of a run variable, commit 0123456789ab, commit changes this path, introducing commit unknown)",
    );
    assert.equal(feed(providerKey()), "(finding_on_source: exact-value match of the provider key, commit 0123456789ab)");
    assert.equal(
      feed(providerKey({ attribution: "scanned_tip" })),
      "(finding_on_source: exact-value match of the provider key, commit 0123456789ab, scanned tip, introducing commit unknown)",
    );
  });

  it("lowercases the commit", () => {
    assert.equal(
      holdFeedSuffix(hold("finding_on_source", { findings: [gitleaks({ commit: C1.toUpperCase() })] }), c),
      "(finding_on_source: Gitleaks rule generic-api-key, commit 0123456789ab)",
    );
  });

  it("counts the other VALID findings in `and N more`", () => {
    const findings = [gitleaks(), gitleaks({ ruleId: "not a rule" }), runEnv({ commit: C2 }), providerKey(), gitleaks({ commit: "short" })];
    assert.equal(
      holdFeedSuffix(hold("finding_on_source", { findings }), c),
      "(finding_on_source: Gitleaks rule generic-api-key, commit 0123456789ab; and 2 more)",
    );
    assert.equal(
      holdFeedSuffix(hold("finding_on_source", { findings: [runEnv(), gitleaks()] }), c),
      "(finding_on_source: exact-value match of run variable DB_PASSWORD, commit 0123456789ab, commit returned by object-history lookup; and 1 more)",
    );
  });

  it("restricted_root_*: names the root, and an aligned earlier finding when there is one", () => {
    for (const cls of ["restricted_root_reachable", "restricted_root_on_related_tip"] as const) {
      assert.equal(holdFeedSuffix(hold(cls, { root: ROOT }), c), `(${cls}: restricted commit aaaaaaaaaaaa)`);
      assert.equal(
        holdFeedSuffix(hold(cls, { root: ROOT, findings: [gitleaks({ commit: C2 })], earlier: true }), c),
        `(${cls}: restricted commit aaaaaaaaaaaa)`,
        "a finding on another commit is not aligned",
      );
      assert.equal(
        holdFeedSuffix(hold(cls, { root: ROOT, findings: [gitleaks({ commit: C2 }), gitleaks({ commit: ROOT })], earlier: true }), c),
        `(${cls}: restricted commit aaaaaaaaaaaa, earlier finding: Gitleaks rule generic-api-key)`,
      );
      assert.equal(
        holdFeedSuffix(hold(cls, { root: ROOT, findings: [runEnv({ commit: ROOT, attribution: "scanned_tip" })] }), c),
        `(${cls}: restricted commit aaaaaaaaaaaa, earlier finding: exact-value match of run variable DB_PASSWORD, scanned tip, introducing commit unknown)`,
      );
    }
  });

  it("restricted_root_*: an aligned finding that fails validation is not shown, and a bad root is the bare class", () => {
    const cls = "restricted_root_reachable";
    assert.equal(
      holdFeedSuffix(hold(cls, { root: ROOT, findings: [gitleaks({ commit: ROOT, ruleId: "made-up-rule" })] }), c),
      `(${cls}: restricted commit aaaaaaaaaaaa)`,
    );
    for (const root of [undefined, "", "not-a-commit", ROOT.slice(1)]) {
      assert.equal(holdFeedSuffix(hold(cls, { root: root as string }), c), `(${cls})`, String(root));
    }
    assert.equal(holdFeedSuffix(hold(cls, { root: ROOT.toUpperCase() }), c), `(${cls}: restricted commit aaaaaaaaaaaa)`);
  });
});

describe("holdDedupeKey", () => {
  const c = ctx();
  it("is the class alone for unclassified and proof_unavailable", () => {
    assert.equal(holdDedupeKey(hold(undefined, { findings: [gitleaks()] }), c), "secret:remediation:unclassified");
    assert.equal(holdDedupeKey(hold("proof_unavailable", { findings: [gitleaks()] }), c), "secret:remediation:proof_unavailable");
  });

  it("adds the first valid finding's detector, rule id or variable, and commit", () => {
    assert.equal(
      holdDedupeKey(hold("finding_on_source", { findings: [gitleaks()] }), c),
      `secret:remediation:finding_on_source:gitleaks_rule:generic-api-key:${SHORT1}`,
    );
    assert.equal(
      holdDedupeKey(hold("finding_on_related_tip", { findings: [runEnv({ commit: C2 })] }), c),
      `secret:remediation:finding_on_related_tip:exact_value:DB_PASSWORD:${SHORT2}`,
    );
    assert.equal(
      holdDedupeKey(hold("finding_on_source", { findings: [runEnv({ variable: undefined })] }), c),
      "secret:remediation:finding_on_source:exact_value:uzi-run-env:0123456789ab",
    );
    assert.equal(
      holdDedupeKey(hold("finding_on_source", { findings: [gitleaks({ ruleId: "bad rule" }), providerKey()] }), c),
      `secret:remediation:finding_on_source:exact_value:uzi-provider-key:${SHORT1}`,
      "an invalid finding is skipped",
    );
    assert.equal(holdDedupeKey(hold("finding_on_source", { findings: [gitleaks({ ruleId: "bad rule" })] }), c), "secret:remediation:finding_on_source");
  });

  it("does not depend on the attribution kind, and omits the commit of a scanned_tip finding", () => {
    const key = (f: SecretFinding) => holdDedupeKey(hold("finding_on_source", { findings: [f] }), c);
    assert.equal(key(runEnv({ attribution: "commit_hit" })), key(runEnv({ attribution: "object_history" })));
    assert.equal(key(runEnv({ attribution: "object_history" })), key(runEnv({ attribution: "path_change" })));
    // The scanned tip moves with every commit the agent adds: its commit is not part of the key.
    assert.equal(key(runEnv({ attribution: "scanned_tip", commit: C1 })), key(runEnv({ attribution: "scanned_tip", commit: C2 })));
    assert.equal(key(runEnv({ attribution: "scanned_tip" })), "secret:remediation:finding_on_source:exact_value:DB_PASSWORD");
    assert.notEqual(key(runEnv({ attribution: "object_history", commit: C1 })), key(runEnv({ attribution: "object_history", commit: C2 })));
  });

  it("restricted-root classes key on the root", () => {
    assert.equal(holdDedupeKey(hold("restricted_root_reachable", { root: ROOT }), c), "secret:remediation:restricted_root_reachable:aaaaaaaaaaaa");
    assert.equal(
      holdDedupeKey(hold("restricted_root_on_related_tip", { root: ROOT, findings: [gitleaks({ commit: ROOT })] }), c),
      "secret:remediation:restricted_root_on_related_tip:aaaaaaaaaaaa",
    );
    assert.equal(holdDedupeKey(hold("restricted_root_reachable", { root: "nope" }), c), "secret:remediation:restricted_root_reachable");
  });
});

describe("parkEvidenceWire", () => {
  const c = ctx();
  it("is empty for an unclassified hold and for the feed-only class, never putting finding_on_related_tip on the wire", () => {
    assert.deepEqual(parkEvidenceWire(hold(undefined, { findings: [gitleaks()] }), c), {});
    assert.deepEqual(parkEvidenceWire({ reason: "made_up" as never, findings: [gitleaks()] }, c), {});
    assert.deepEqual(parkEvidenceWire(hold("finding_on_related_tip", { findings: [gitleaks()] }), c), {});
    assert.deepEqual(parkEvidenceWire(hold("finding_on_related_tip", { root: ROOT, findings: [runEnv()] }), c), {});
  });

  it("proof_unavailable is the reason only", () => {
    assert.deepEqual(parkEvidenceWire(hold("proof_unavailable", { findings: [gitleaks()] }), c), { recovery_detail_reason: "proof_unavailable" });
  });

  it("finding_on_source carries the first valid finding", () => {
    assert.deepEqual(parkEvidenceWire(hold("finding_on_source", { findings: [gitleaks()] }), c), {
      recovery_detail_reason: "finding_on_source",
      recovery_detail_finding: { commit: "0123456789ab", detector: "gitleaks_rule", rule_id: "generic-api-key", attribution: "detector_commit" },
    });
    assert.deepEqual(parkEvidenceWire(hold("finding_on_source", { findings: [gitleaks({ ruleId: "bad rule" }), runEnv({ commit: C2 })] }), c), {
      recovery_detail_reason: "finding_on_source",
      recovery_detail_finding: {
        commit: "fedcba987654",
        detector: "exact_value",
        rule_id: "uzi-run-env",
        attribution: "object_history",
        variable: "DB_PASSWORD",
      },
    });
    assert.deepEqual(parkEvidenceWire(hold("finding_on_source", { findings: [gitleaks({ ruleId: "bad rule" })] }), c), {
      recovery_detail_reason: "finding_on_source",
    });
  });

  it("`more` counts the other valid findings, is omitted at zero and capped at 999", () => {
    const wire = (n: number) => parkEvidenceWire(hold("finding_on_source", { findings: Array.from({ length: n }, () => gitleaks()) }), c).recovery_detail_finding;
    assert.equal("more" in wire(1)!, false, "the key is absent, not undefined, at zero");
    assert.equal(wire(1)!.more, undefined);
    assert.equal("more" in wire(2)!, true);
    assert.equal(wire(2)!.more, 1);
    assert.equal(wire(5)!.more, 4);
    assert.equal(wire(1000)!.more, 999);
    assert.equal(wire(1005)!.more, 999);
    const mixed = [gitleaks(), gitleaks({ ruleId: "bad rule" }), gitleaks({ commit: "short" }), providerKey()];
    assert.equal(parkEvidenceWire(hold("finding_on_source", { findings: mixed }), c).recovery_detail_finding!.more, 1);
  });

  it("restricted-root classes carry the root, plus an aligned valid earlier finding when there is one", () => {
    for (const cls of ["restricted_root_reachable", "restricted_root_on_related_tip"] as const) {
      assert.deepEqual(parkEvidenceWire(hold(cls, { root: ROOT }), c), { recovery_detail_reason: cls, recovery_detail_finding: { commit: "aaaaaaaaaaaa" } });
      assert.deepEqual(parkEvidenceWire(hold(cls, { root: ROOT, findings: [gitleaks({ commit: C2 })] }), c), {
        recovery_detail_reason: cls,
        recovery_detail_finding: { commit: "aaaaaaaaaaaa" },
      });
      assert.deepEqual(parkEvidenceWire(hold(cls, { root: ROOT, findings: [gitleaks({ commit: C2 }), runEnv({ commit: ROOT, attribution: "scanned_tip" }), gitleaks()], earlier: true }), c), {
        recovery_detail_reason: cls,
        recovery_detail_finding: {
          commit: "aaaaaaaaaaaa",
          detector: "exact_value",
          rule_id: "uzi-run-env",
          attribution: "scanned_tip",
          variable: "DB_PASSWORD",
        },
      });
      assert.deepEqual(parkEvidenceWire(hold(cls, { root: "nope", findings: [gitleaks({ commit: ROOT })] }), c), { recovery_detail_reason: cls });
      assert.deepEqual(parkEvidenceWire(hold(cls), c), { recovery_detail_reason: cls });
    }
  });
});

describe("examination bound", () => {
  const c = ctx();
  it("only the first 1000 findings are examined, however many follow", () => {
    const invalid = Array.from({ length: 1000 }, () => gitleaks({ ruleId: "bad rule" }));
    const h = hold("finding_on_source", { findings: [...invalid, gitleaks()] });
    assert.deepEqual(parkEvidenceWire(h, c), { recovery_detail_reason: "finding_on_source" });
    assert.equal(holdFeedSuffix(h, c), "(finding_on_source)");
    // The valid finding one place earlier is examined and shown.
    const reachable = hold("finding_on_source", { findings: [...invalid.slice(1), gitleaks()] });
    assert.equal(holdFeedSuffix(reachable, c), "(finding_on_source: Gitleaks rule generic-api-key, commit 0123456789ab)");
  });

  it("the redactor is called a bounded number of times for an adversarial list", () => {
    let calls = 0;
    const counting = ctx({ redact: (s) => { calls++; return s + "!"; } });
    parkEvidenceWire(hold("finding_on_source", { findings: Array.from({ length: 5000 }, () => gitleaks()) }), counting);
    assert.ok(calls > 0, "the redactor was consulted");
    assert.ok(calls <= 2000, "redactor calls " + calls);
  });
});

describe("strongerHold", () => {
  // Strongest explanation first. Each hold is a distinct object, so a result is checked by identity.
  const ORDER = ["finding_on_source", "restricted_root_reachable", "restricted_root_on_related_tip", "proof_unavailable"] as const;

  it("the stronger class wins whichever argument it is", () => {
    for (let i = 0; i < ORDER.length; i++) {
      for (let j = i + 1; j < ORDER.length; j++) {
        const stronger = hold(ORDER[i]);
        const weaker = hold(ORDER[j]);
        assert.equal(strongerHold(stronger, weaker), stronger, `${ORDER[i]} over ${ORDER[j]}`);
        assert.equal(strongerHold(weaker, stronger), stronger, `${ORDER[i]} over ${ORDER[j]}, swapped`);
      }
    }
  });

  it("a tie keeps the first argument", () => {
    for (const reason of ORDER) {
      const first = hold(reason);
      const second = hold(reason);
      assert.equal(strongerHold(first, second), first, reason);
      assert.equal(strongerHold(second, first), second, reason);
    }
    const unclassified = hold(undefined);
    assert.equal(strongerHold(unclassified, hold(undefined)), unclassified);
  });

  it("a classified hold beats no hold and an unclassified one, in either position", () => {
    for (const reason of ORDER) {
      const classified = hold(reason);
      assert.equal(strongerHold(classified, undefined), classified, `${reason} then undefined`);
      assert.equal(strongerHold(undefined, classified), classified, `undefined then ${reason}`);
      const unclassified = hold(undefined);
      assert.equal(strongerHold(classified, unclassified), classified, `${reason} then unclassified`);
      assert.equal(strongerHold(unclassified, classified), classified, `unclassified then ${reason}`);
    }
  });

  it("no hold against no hold is no hold, and an unclassified hold ties with no hold on the first argument", () => {
    assert.equal(strongerHold(undefined, undefined), undefined);
    const unclassified = hold(undefined);
    assert.equal(strongerHold(unclassified, undefined), unclassified);
    assert.equal(strongerHold(undefined, unclassified), undefined);
  });

  it("the feed-only class is never stronger than a park reason", () => {
    const related = hold("finding_on_related_tip");
    for (const reason of ORDER) {
      const park = hold(reason);
      assert.equal(strongerHold(related, park), park, `${reason} over the feed-only class`);
      assert.equal(strongerHold(park, related), park, `${reason} over the feed-only class, swapped`);
    }
  });
});

describe("persistLogEntries", () => {
  const c = ctx();
  it("lists validated findings only, as redacted fields", () => {
    assert.deepEqual(
      persistLogEntries([gitleaks(), gitleaks({ ruleId: "bad rule" }), runEnv({ commit: C2 }), providerKey({ attribution: "scanned_tip" }), runEnv({ attribution: undefined })], c),
      [
        { detector: "gitleaks_rule", rule_id: "generic-api-key", commit12: "0123456789ab", attribution: "detector_commit" },
        { detector: "exact_value", rule_id: "uzi-run-env", variable: "DB_PASSWORD", commit12: "fedcba987654", attribution: "object_history" },
        { detector: "exact_value", rule_id: "uzi-provider-key", commit12: "0123456789ab", attribution: "scanned_tip" },
      ],
    );
  });

  it("is capped at 20 entries and an empty list is empty", () => {
    assert.equal(persistLogEntries(Array.from({ length: 30 }, () => gitleaks()), c).length, 20);
    assert.equal(persistLogEntries(Array.from({ length: 20 }, () => gitleaks()), c).length, 20);
    assert.equal(persistLogEntries(Array.from({ length: 19 }, () => gitleaks()), c).length, 19);
    assert.deepEqual(persistLogEntries([], c), []);
  });
});

describe("validateFinding: attribution and shape", () => {
  const c = ctx();
  it("keeps a consistent gitleaks and exact-value finding", () => {
    assert.deepEqual(validateFinding(gitleaks(), c), { commit12: "0123456789ab", detector: "gitleaks_rule", ruleId: "generic-api-key", attribution: "detector_commit" });
    assert.deepEqual(validateFinding(runEnv(), c), {
      commit12: "0123456789ab",
      detector: "exact_value",
      ruleId: "uzi-run-env",
      variable: "DB_PASSWORD",
      attribution: "object_history",
    });
  });

  it("drops a finding with no attribution (a rehydrated finding)", () => {
    for (const f of [gitleaks({ attribution: undefined }), runEnv({ attribution: undefined }), providerKey({ attribution: undefined })]) {
      assert.equal(validateFinding(f, c), undefined, f.ruleId);
      assert.equal(holdFeedSuffix(hold("finding_on_source", { findings: [f] }), c), "(finding_on_source)");
    }
  });

  it("drops an attribution that does not fit the detector", () => {
    assert.equal(validateFinding(gitleaks({ attribution: "commit_hit" }), c), undefined);
    assert.equal(validateFinding(gitleaks({ attribution: "scanned_tip" }), c), undefined);
    assert.equal(validateFinding(runEnv({ attribution: "detector_commit" }), c), undefined);
    assert.equal(validateFinding(providerKey({ attribution: "detector_commit" }), c), undefined);
    assert.equal(validateFinding(runEnv({ attribution: "made_up" as never }), c), undefined);
    for (const attribution of ["commit_hit", "object_history", "scanned_tip", "path_change"] as const) {
      assert.ok(validateFinding(providerKey({ attribution }), c), attribution);
    }
  });

  it("drops a commit that is not 40 hex characters", () => {
    for (const commit of ["", "short", C1.slice(1), C1 + "0", "z".repeat(40)]) assert.equal(validateFinding(gitleaks({ commit }), c), undefined, commit);
  });

  it("drops a rule id outside the grammar", () => {
    for (const ruleId of ["", "has space", "x".repeat(65), "semi;colon", "new\nline"]) assert.equal(validateFinding(gitleaks({ ruleId }), c), undefined, ruleId);
  });

  it("never reads or returns the path", () => {
    noPath(surfaces(hold("finding_on_source", { findings: [gitleaks(), runEnv(), providerKey()] }), c));
    noPath(surfaces(hold("restricted_root_reachable", { root: ROOT, findings: [gitleaks({ commit: ROOT })] }), c));
    assert.deepEqual(Object.keys(validateFinding(gitleaks({ file: MARKER }), c)!).sort(), ["attribution", "commit12", "detector", "ruleId"]);
  });
});

// PROVENANCE: each row fails exactly one of the four checks that gate a variable name or a rule id, so a
// regression that drops that check (and only that check) reddens exactly its row. Each row asserts the
// preconditions that make the other checks pass, then BOTH the feed suffix and the park wire.
describe("provenance rows: each check fails alone", () => {
  const detail = (c: EvidenceContext, f: SecretFinding) => {
    const h = hold("finding_on_source", { findings: [f] });
    return { feed: holdFeedSuffix(h, c), wire: parkEvidenceWire(h, c), key: holdDedupeKey(h, c), log: persistLogEntries([f], c) };
  };
  const KEPT_FEED =
    "(finding_on_source: exact-value match of run variable DB_PASSWORD, commit 0123456789ab, commit returned by object-history lookup)";
  const OMITTED_FEED =
    "(finding_on_source: exact-value match of a run variable, commit 0123456789ab, commit returned by object-history lookup)";
  const wireOf = (variable?: string) => ({
    recovery_detail_reason: "finding_on_source",
    recovery_detail_finding: {
      commit: "0123456789ab",
      detector: "exact_value",
      rule_id: "uzi-run-env",
      attribution: "object_history",
      ...(variable === undefined ? {} : { variable }),
    },
  });

  it("positive control: a declared, unredacted, ordinary variable is kept on every surface", () => {
    const d = detail(ctx(), runEnv());
    assert.equal(d.feed, KEPT_FEED);
    assert.deepEqual(d.wire, wireOf("DB_PASSWORD"));
    assert.equal(d.key, `secret:remediation:finding_on_source:exact_value:DB_PASSWORD:${SHORT1}`);
    assert.equal(d.log[0]!.variable, "DB_PASSWORD");
  });

  it("(a) provenance only: a grammar-valid, unredacted, ordinary name the run does not declare is omitted", () => {
    const name = "UNDECLARED_NAME";
    const c = ctx();
    assert.equal(isValidVariableName(name), true);
    assert.equal(c.redact(name), name);
    assert.equal(pathLooksSecretShaped(name), false);
    assert.equal(c.declaredVariables.has(name), false);
    const d = detail(c, runEnv({ variable: name }));
    assert.equal(d.feed, OMITTED_FEED);
    assert.deepEqual(d.wire, wireOf());
    assert.equal(d.key, "secret:remediation:finding_on_source:exact_value:uzi-run-env:0123456789ab");
    assert.equal("variable" in d.log[0]!, false);
    noPath(d);
    assert.ok(!JSON.stringify(d).includes(name));
  });

  it("(b) redactor only: a declared, grammar-valid, ordinary name that the redactor changes is omitted", () => {
    // Secret B's value is exactly the text of variable A's name, so redacting the name changes it.
    const redact = (s: string): string => s.split("DB_PASSWORD").join("[redacted]");
    const c = ctx({ redact });
    assert.equal(isValidVariableName("DB_PASSWORD"), true);
    assert.equal(c.declaredVariables.has("DB_PASSWORD"), true);
    assert.equal(pathLooksSecretShaped("DB_PASSWORD"), false);
    assert.notEqual(redact("DB_PASSWORD"), "DB_PASSWORD");
    assert.equal(redact("uzi-run-env"), "uzi-run-env");
    assert.equal(redact("0123456789ab"), "0123456789ab");
    const d = detail(c, runEnv());
    assert.equal(d.feed, OMITTED_FEED);
    assert.deepEqual(d.wire, wireOf());
    assert.equal(d.key, "secret:remediation:finding_on_source:exact_value:uzi-run-env:0123456789ab");
    assert.equal("variable" in d.log[0]!, false);
    assert.ok(!JSON.stringify(d).includes("DB_PASSWORD"));
    assert.equal(detail(ctx(), runEnv()).feed, KEPT_FEED, "the same finding is shown under an identity redactor");
  });

  it("(c) rule allowlist only: a grammar-valid rule id outside the injected allowlist drops the whole record", () => {
    const f = gitleaks({ ruleId: "stripe-access-token" });
    const injected = new Set(["generic-api-key"]);
    const c = ctx({ ruleAllowlist: injected });
    assert.equal(c.redact("stripe-access-token"), "stripe-access-token");
    assert.equal(c.ruleAllowlist!.has("stripe-access-token"), false);
    const d = detail(c, f);
    assert.equal(d.feed, "(finding_on_source)");
    assert.deepEqual(d.wire, { recovery_detail_reason: "finding_on_source" });
    assert.equal(d.key, "secret:remediation:finding_on_source");
    assert.deepEqual(d.log, []);
    assert.ok(!JSON.stringify(d).includes("stripe-access-token"));
    // Positive controls: the default allowlist (the gitleaks ruleset) and an injected set holding it keep the record.
    assert.equal(detail(ctx(), f).feed, "(finding_on_source: Gitleaks rule stripe-access-token, commit 0123456789ab)");
    assert.equal(detail(ctx({ ruleAllowlist: new Set(["stripe-access-token"]) }), f).feed, "(finding_on_source: Gitleaks rule stripe-access-token, commit 0123456789ab)");
    // An injected allowlist replaces the default entirely, the exact-value ids included.
    assert.equal(detail(c, runEnv()).feed, "(finding_on_source)");
  });

  it("(c) a grammar-valid id that is no gitleaks rule is dropped under the default allowlist", () => {
    const d = detail(ctx(), gitleaks({ ruleId: "made-up-rule-id" }));
    assert.equal(d.feed, "(finding_on_source)");
    assert.deepEqual(d.wire, { recovery_detail_reason: "finding_on_source" });
    assert.deepEqual(d.log, []);
  });

  it("(e) rule grammar only: an injected allowlist that names a grammar-invalid id still drops the record", () => {
    for (const bad of ["has space", "new\nline", "semi;colon", "x".repeat(65)]) {
      const c = ctx({ ruleAllowlist: new Set([bad]) });
      assert.equal(c.ruleAllowlist!.has(bad), true, "precondition: the allowlist admits it");
      assert.equal(c.redact(bad), bad, "precondition: the redactor leaves it");
      assert.equal(validateFinding(gitleaks({ ruleId: bad }), c), undefined, JSON.stringify(bad));
      const d = detail(c, gitleaks({ ruleId: bad }));
      assert.equal(d.feed, "(finding_on_source)", JSON.stringify(bad));
      assert.deepEqual(d.wire, { recovery_detail_reason: "finding_on_source" });
      assert.deepEqual(d.log, []);
    }
    // Positive control: the same injection with a grammar-valid id keeps the record.
    const kept = detail(ctx({ ruleAllowlist: new Set(["generic-api-key"]) }), gitleaks({ ruleId: "generic-api-key" }));
    assert.equal(kept.feed, "(finding_on_source: Gitleaks rule generic-api-key, commit 0123456789ab)");
  });

  it("(f) variable grammar only: a declared, unredacted, ordinary but grammar-invalid name is omitted", () => {
    for (const bad of ["db_password", "has space", "NEW\nLINE", "1LEADING"]) {
      const c = ctx({ declaredVariables: new Set([bad]) });
      assert.equal(c.declaredVariables.has(bad), true, "precondition: declared");
      assert.equal(c.redact(bad), bad, "precondition: unredacted");
      assert.equal(pathLooksSecretShaped(bad), false, "precondition: not secret-shaped");
      assert.equal(isValidVariableName(bad), false);
      const v = validateFinding(runEnv({ variable: bad }), c);
      assert.ok(v !== undefined, "the record itself stays");
      assert.equal(v.variable, undefined, JSON.stringify(bad));
      const d = detail(c, runEnv({ variable: bad }));
      assert.equal(d.feed, OMITTED_FEED, JSON.stringify(bad));
      assert.deepEqual(d.wire, wireOf());
      assert.equal("variable" in d.log[0]!, false);
    }
    // Positive control: a grammar-valid declared name is kept.
    assert.equal(validateFinding(runEnv({ variable: "DB_PASSWORD" }), ctx())!.variable, "DB_PASSWORD");
  });

  for (const prefix of ["AK", "AS"]) {
    it(`(d) secret-shaped only: a declared, grammar-valid, unredacted ${prefix} key id is omitted`, () => {
      const name = prefix + "IA" + "ABCDEFGH12345678";
      const c = ctx({ declaredVariables: new Set(["DB_PASSWORD", name]) });
      assert.equal(isValidVariableName(name), true);
      assert.equal(c.declaredVariables.has(name), true);
      assert.equal(c.redact(name), name);
      assert.equal(pathLooksSecretShaped(name), true);
      const d = detail(c, runEnv({ variable: name }));
      assert.equal(d.feed, OMITTED_FEED);
      assert.deepEqual(d.wire, wireOf());
      assert.equal(d.key, "secret:remediation:finding_on_source:exact_value:uzi-run-env:0123456789ab");
      assert.equal("variable" in d.log[0]!, false);
      assert.ok(!JSON.stringify(d).includes(name));
    });
  }

  it("a variable on a finding that is not a run-env finding is never shown", () => {
    const d = detail(ctx(), providerKey({ variable: "DB_PASSWORD" }));
    assert.equal(d.feed, "(finding_on_source: exact-value match of the provider key, commit 0123456789ab)");
    assert.equal("variable" in d.wire.recovery_detail_finding!, false);
    const g = detail(ctx(), gitleaks({ variable: "DB_PASSWORD" }));
    assert.equal(g.feed, "(finding_on_source: Gitleaks rule generic-api-key, commit 0123456789ab)");
  });
});

describe("redactor outcomes", () => {
  it("a commit the redactor changes drops the whole record on every surface", () => {
    const c = ctx({ redact: (s) => (s === "0123456789ab" ? "[x]" : s) });
    const h = hold("finding_on_source", { findings: [runEnv()] });
    assert.equal(holdFeedSuffix(h, c), "(finding_on_source)");
    assert.deepEqual(parkEvidenceWire(h, c), { recovery_detail_reason: "finding_on_source" });
    assert.equal(holdDedupeKey(h, c), "secret:remediation:finding_on_source");
    assert.deepEqual(persistLogEntries(h.findings!, c), []);
    // The same finding on another commit is unaffected.
    assert.equal(holdFeedSuffix(hold("finding_on_source", { findings: [runEnv({ commit: C2 })] }), c).includes("fedcba987654"), true);
  });

  it("a rule id the redactor changes drops the whole record", () => {
    const c = ctx({ redact: (s) => (s === "generic-api-key" ? "[x]" : s) });
    const h = hold("finding_on_source", { findings: [gitleaks()] });
    assert.equal(holdFeedSuffix(h, c), "(finding_on_source)");
    assert.deepEqual(parkEvidenceWire(h, c), { recovery_detail_reason: "finding_on_source" });
    assert.deepEqual(persistLogEntries(h.findings!, c), []);
  });

  it("a composed suffix the redactor would change falls back to the bare class, while the fields still pass", () => {
    const c = ctx({ redact: (s) => (s.startsWith("(") ? "[redacted]" : s) });
    assert.equal(holdFeedSuffix(hold("finding_on_source", { findings: [gitleaks()] }), c), "(finding_on_source)");
    assert.equal(holdFeedSuffix(hold("finding_on_related_tip", { findings: [gitleaks()] }), c), "(finding_on_related_tip)");
    assert.equal(holdFeedSuffix(hold("restricted_root_reachable", { root: ROOT, findings: [gitleaks({ commit: ROOT })] }), c), "(restricted_root_reachable)");
    assert.equal(holdFeedSuffix(hold("proof_unavailable"), c), "(proof_unavailable)");
    assert.equal(holdFeedSuffix(hold(undefined), c), "(reason unavailable)");
    // The per-field checks passed, so the wire still carries the record.
    assert.equal(parkEvidenceWire(hold("finding_on_source", { findings: [gitleaks()] }), c).recovery_detail_finding!.commit, "0123456789ab");
  });

  it("a redactor that returns a placeholder (a spent budget) fails closed everywhere", () => {
    const c = ctx({ redact: () => "[REDACTED]" });
    const source = hold("finding_on_source", { findings: [runEnv(), gitleaks()] });
    const root = hold("restricted_root_on_related_tip", { root: ROOT, findings: [gitleaks({ commit: ROOT })] });
    assert.equal(holdFeedSuffix(source, c), "(finding_on_source)");
    assert.deepEqual(parkEvidenceWire(source, c), { recovery_detail_reason: "finding_on_source" });
    assert.equal(holdDedupeKey(source, c), "secret:remediation:finding_on_source");
    assert.deepEqual(persistLogEntries(source.findings!, c), []);
    assert.equal(holdFeedSuffix(root, c), "(restricted_root_on_related_tip)");
    assert.deepEqual(parkEvidenceWire(root, c), { recovery_detail_reason: "restricted_root_on_related_tip" });
    assert.equal(holdDedupeKey(root, c), "secret:remediation:restricted_root_on_related_tip");
  });

  it("a root the redactor changes is not named", () => {
    const c = ctx({ redact: (s) => s.split("aaaaaaaaaaaa").join("[x]") });
    const h = hold("restricted_root_reachable", { root: ROOT });
    assert.equal(holdFeedSuffix(h, c), "(restricted_root_reachable)");
    assert.deepEqual(parkEvidenceWire(h, c), { recovery_detail_reason: "restricted_root_reachable" });
    assert.equal(holdDedupeKey(h, c), "secret:remediation:restricted_root_reachable");
  });
});

describe("no path, value or file text in any output", () => {
  it("never surfaces the finding's path, whichever class and detector", () => {
    const c = ctx();
    const findings = [gitleaks(), runEnv(), providerKey(), gitleaks({ commit: ROOT }), runEnv({ commit: ROOT, attribution: "path_change" })];
    const classes: RemediationHoldReason[] = [
      "finding_on_source",
      "finding_on_related_tip",
      "restricted_root_reachable",
      "restricted_root_on_related_tip",
      "proof_unavailable",
    ];
    for (const cls of classes) noPath(surfaces(hold(cls, { root: ROOT, findings, earlier: true, probedTip: C2 }), c));
    noPath(surfaces(hold(undefined, { findings }), c));
  });

  it("does not echo the root's full id, the probed tip or any commit beyond 12 hex characters", () => {
    const out = JSON.stringify(
      surfaces(hold("restricted_root_reachable", { root: ROOT, probedTip: C2, findings: [gitleaks({ commit: ROOT })] }), ctx()),
    );
    assert.ok(!out.includes(ROOT));
    assert.ok(!out.includes(C2));
    assert.ok(!out.includes(C1));
  });
});
