// Issue #5155: the shared drivers of the planning-phase wall park suites (runner-wall-park.test.ts and
// clone-attempt-paths.test.ts). Each drives the REAL runner and the real Claude executor against the fake api; only the
// provider boundary is faked (plan-revision-provider-fixture.ts). No clock is mocked: a wall is requested the way the
// server requests it, as a `wall` pause input.
import assert from "node:assert/strict";
import type { ClaimResponse, StateRequest } from "../src/protocol.js";
import type { RunRunner } from "../src/runner.js";
import { api } from "./runner-harness.js";
import { gates, until } from "./gate-revision-harness.js";

/** The server's `wall` pause request, sent the first time the run's row stores a session: the planning turn is then
 *  provably in flight, so the request lands during it rather than before it. One request per call. */
export function sendWallOnceSessionStored(runId: string, inputId = 515_001): void {
  let sent = false;
  api.onState(runId, (body) => {
    if (sent || body.status !== "running" || !body.session_id) return;
    sent = true;
    api.setInputs(runId, [{ id: inputId, kind: "pause", body: "wall" }]);
  });
}

/** Execute a claim whose flight must end on its own (at a park), failing fast and by name when it holds instead: a
 *  planning phase that did not park would otherwise wait at the plan gate for the whole test timeout. */
export async function executeUntilItEnds(runner: RunRunner, claim: ClaimResponse, ms = 15_000): Promise<void> {
  const ended = await Promise.race([
    runner.execute(claim).then(() => "ended" as const),
    new Promise<"timeout">((resolve) => setTimeout(() => resolve("timeout"), ms).unref()),
  ]);
  runner.shutdown();
  assert.equal(ended, "ended", "the flight ended on its own at the park");
}

/** Execute a claim until its plan reaches the human gate (an `awaiting_approval` report), then shut the runner down and let
 *  the flight end non-terminal (no cancel: a cancel is itself reported as a `failed` run here). Fails by name when the flight
 *  ends first or the gate never appears. Returns the first gate report. */
export async function executeToGate(runner: RunRunner, claim: ClaimResponse, ms = 15_000): Promise<StateRequest> {
  const runId = claim.run_id;
  let ended = false;
  const flight = runner.execute(claim).finally(() => { ended = true; });
  flight.catch(() => undefined); // observed below; keeps a rejection while polling from surfacing as unhandled
  try {
    assert.ok(await until(() => ended || gates(runId).length > 0, ms), "the plan reached the gate before the timeout");
    assert.ok(!ended || gates(runId).length > 0, "the flight ended before its plan reached the gate");
    return gates(runId)[0]!;
  } finally {
    runner.shutdown();
    await flight.catch(() => undefined);
  }
}
