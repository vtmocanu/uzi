// The exact record sequence a clean driver would write, built from the probe module's own matrix and expectedSequence so
// the fixtures and the supervisor test cannot drift from them.
import { expectedSequence, serializeRecord } from "../../claude-checker-init.probe.js";
import type { Counts, Control, ProbeRecord, RunMode, Versions } from "../../claude-checker-init.probe.js";

/** The counts a believable run reports: the production surface loads no plugin, a control loads exactly the removed builtin. */
export function countsFor(control: Control): Counts {
  return { tools: 3, agents: 0, skills: 0, plugins: control === "production" ? 0 : 1, mcpServers: 0 };
}

export function fullSequence(mode: RunMode, versions: Versions): ProbeRecord[] {
  return expectedSequence(mode, versions).map((slot): ProbeRecord => {
    if (slot.probe === "leg" || slot.probe === "arm") return { ...slot, counts: countsFor(slot.control) };
    // Every other slot already is a complete record; only the counts of a leg or arm are missing.
    return slot as ProbeRecord;
  });
}

export function fullLines(mode: RunMode, versions: Versions): string[] {
  return fullSequence(mode, versions).map(serializeRecord);
}
