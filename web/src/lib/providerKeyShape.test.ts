// PRD #4322 D38: the fixed copy for a provider key that up-to-date workers refuse for cross-checks.
// Every text is pinned whole, so a copy edit is a deliberate test edit; anything but the two
// server constants maps to null, so no raw value can reach the page.
import { describe, expect, it } from "vitest";
import { keyShapeWarningText } from "./providerKeyShape";

describe("keyShapeWarningText", () => {
  it.each([
    [
      "user",
      "structural_character",
      "Up-to-date workers refuse cross-checks on gw with this key: it contains a quote, backslash, comma, colon, bracket or brace. Runs, the judge, jobs and chat still use it. To use cross-check on this provider, replace the key with one without those characters.",
    ],
    [
      "user",
      "number_only",
      "Up-to-date workers refuse cross-checks on gw with this key: it is made only of number characters (digits, ., e, E, + or -). Runs, the judge, jobs and chat still use it. To use cross-check on this provider, replace the key with one that also has other characters.",
    ],
    [
      "organization",
      "structural_character",
      "Up-to-date workers refuse cross-checks on gw with this organization key: it contains a quote, backslash, comma, colon, bracket or brace. Runs, the judge, jobs and chat still use it. To use it for cross-check, replace the organization key on this page.",
    ],
    [
      "organization",
      "number_only",
      "Up-to-date workers refuse cross-checks on gw with this organization key: it is made only of number characters (digits, ., e, E, + or -). Runs, the judge, jobs and chat still use it. To use it for cross-check, replace the organization key on this page.",
    ],
  ] as const)("%s scope, %s: the fixed text", (scope, value, text) => {
    expect(keyShapeWarningText(value, { name: "gw", scope })).toBe(text);
  });

  it.each([undefined, null, "", "x-unknown", "STRUCTURAL_CHARACTER", 1, {}, ["number_only"]])(
    "renders nothing for %j",
    (value) => {
      expect(keyShapeWarningText(value, { name: "gw", scope: "user" })).toBeNull();
      expect(keyShapeWarningText(value, { name: "gw", scope: "organization" })).toBeNull();
    },
  );

  // PRD #5028 M2: a Codex organization key reaches Codex runs and the judge, never jobs or chat.
  it.each([
    [
      "structural_character",
      "Up-to-date workers refuse cross-checks on gw with this organization key: it contains a quote, backslash, comma, colon, bracket or brace. Codex runs and the judge still use it. To use it for cross-check, replace the organization key on this page.",
    ],
    [
      "number_only",
      "Up-to-date workers refuse cross-checks on gw with this organization key: it is made only of number characters (digits, ., e, E, + or -). Codex runs and the judge still use it. To use it for cross-check, replace the organization key on this page.",
    ],
  ] as const)("Codex organization scope, %s: the fixed text", (value, text) => {
    expect(keyShapeWarningText(value, { name: "gw", scope: "organization", engine: "codex" })).toBe(text);
  });

  it.each(["structural_character", "number_only"] as const)(
    "gives a Claude organization key the same %s text whether or not the engine is named",
    (value) => {
      const named = keyShapeWarningText(value, { name: "gw", scope: "organization", engine: "claude" });
      expect(named).toBe(keyShapeWarningText(value, { name: "gw", scope: "organization" }));
      expect(named).toMatch(/Runs, the judge, jobs and chat still use it\./);
      expect(named).not.toMatch(/Codex/);
    },
  );

  it.each([undefined, null, "", "x-unknown", "STRUCTURAL_CHARACTER", 1, {}, ["number_only"]])(
    "renders nothing for a Codex organization key and %j",
    (value) => {
      expect(keyShapeWarningText(value, { name: "gw", scope: "organization", engine: "codex" })).toBeNull();
    },
  );
});
