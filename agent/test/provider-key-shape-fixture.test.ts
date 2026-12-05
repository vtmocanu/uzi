import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { fileURLToPath } from "node:url";

import { providerKeyShapeRefusal } from "../src/provider-verdict-guard.js";

// The TS half of the provider key-shape contract (PRD #4322 D38). The Go half is
// api/internal/providers/keyshape_test.go, which runs CrossCheckKeyShape over the same cases. The shared
// fixture is fixtures/provider-key-shape/cases.json. Each side holds its own production rule
// (providerKeyShapeRefusal here) to that fixture, so a rule change must change both implementations
// and the fixture together. An unreadable or empty fixture is a failure, never a skip.

const REFUSALS = ["length", "character", "structural_character", "number_only"];
const STRUCTURAL = '"\\,:[]{}';

interface Case {
  name: string;
  input: string;
  want: string | undefined;
}

interface Sweep {
  prefix: string;
  structural: string;
  number: string;
}

function object(value: unknown, label: string, members: readonly string[]): Record<string, unknown> {
  assert.ok(typeof value === "object" && value !== null && !Array.isArray(value), `${label} is not an object`);
  const record = value as Record<string, unknown>;
  for (const member of Object.keys(record)) assert.ok(members.includes(member), `${label} has unknown member ${member}`);
  return record;
}

function text(record: Record<string, unknown>, member: string, label: string): string {
  const value = record[member];
  assert.ok(typeof value === "string", `${label}: ${member} is not a string`);
  return value;
}

function want(record: Record<string, unknown>, label: string): string | undefined {
  const value = record.refusal;
  assert.ok(value === null || (typeof value === "string" && REFUSALS.includes(value)), `${label}: refusal is not null or in the vocabulary`);
  return value ?? undefined;
}

function readFixture(): { cases: Case[]; sweep: Sweep | undefined } {
  const path = fileURLToPath(new URL("../../fixtures/provider-key-shape/cases.json", import.meta.url));
  const root = object(JSON.parse(readFileSync(path, "utf8")), "fixture", ["cases", "repeat_cases", "sweep"]);
  const cases: Case[] = [];
  assert.ok(Array.isArray(root.cases), "fixture cases is not an array");
  for (const raw of root.cases as unknown[]) {
    const record = object(raw, "case", ["name", "input", "refusal"]);
    const name = text(record, "name", "case");
    cases.push({ name, input: text(record, "input", name), want: want(record, name) });
  }
  assert.ok(Array.isArray(root.repeat_cases), "fixture repeat_cases is not an array");
  for (const raw of root.repeat_cases as unknown[]) {
    const record = object(raw, "repeat case", ["name", "unit", "count", "refusal"]);
    const name = text(record, "name", "repeat case");
    const unit = text(record, "unit", name);
    const count = record.count;
    assert.ok(unit !== "" && typeof count === "number" && Number.isInteger(count) && count >= 1, `repeat case ${name} needs a unit and a positive count`);
    cases.push({ name, input: unit.repeat(count), want: want(record, name) });
  }
  let sweep: Sweep | undefined;
  if (root.sweep !== undefined) {
    const record = object(root.sweep, "sweep", ["prefix", "structural", "number"]);
    sweep = { prefix: text(record, "prefix", "sweep"), structural: text(record, "structural", "sweep"), number: text(record, "number", "sweep") };
  }
  return { cases, sweep };
}

function hex(unit: number): string {
  return `0x${unit.toString(16).padStart(2, "0")}`;
}

describe("provider key shape contract (PRD #4322 D38)", () => {
  const { cases, sweep } = readFixture();

  it("has unique case names and covers every shape and every structural character", () => {
    assert.ok(cases.length > 0, "fixture has no cases");
    assert.equal(new Set(cases.map((c) => c.name)).size, cases.length, "case names must be unique");
    for (const shape of [undefined, ...REFUSALS]) {
      assert.ok(cases.some((c) => c.want === shape), `no fixture case expects ${String(shape)}`);
    }
    for (const character of STRUCTURAL) {
      assert.ok(
        cases.some((c) => c.want === "structural_character" && c.input.includes(character)),
        `no structural_character case holds ${hex(character.charCodeAt(0))}`,
      );
    }
  });

  for (const c of cases) {
    it(c.name, () => {
      assert.equal(providerKeyShapeRefusal(c.input), c.want, `case ${c.name}`);
    });
  }

  it("sweeps every printable ASCII unit after a plain prefix and repeated sixteen times", () => {
    assert.ok(sweep !== undefined, "fixture has no sweep block");
    const { prefix, structural: structuralUnits, number: numberUnits } = sweep;
    let suffixed = 0;
    let repeated = 0;
    for (let unit = 0x21; unit <= 0x7e; unit++) {
      const character = String.fromCharCode(unit);
      const structural: boolean = structuralUnits.includes(character);
      const number: boolean = numberUnits.includes(character);
      assert.equal(
        providerKeyShapeRefusal(prefix + character),
        structural ? "structural_character" : undefined,
        `sweep suffix ${hex(unit)}`,
      );
      suffixed++;
      assert.equal(
        providerKeyShapeRefusal(character.repeat(16)),
        structural ? "structural_character" : number ? "number_only" : undefined,
        `sweep repeat ${hex(unit)}`,
      );
      repeated++;
    }
    assert.equal(suffixed, 94, "sweep suffixed inputs");
    assert.equal(repeated, 94, "sweep repeated inputs");
  });
});
