import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { randomUUID } from "node:crypto";
import os from "node:os";
import { promises as fs } from "node:fs";
import { existsSync } from "node:fs";
import path from "node:path";

import type { Options as SdkOptions } from "@anthropic-ai/claude-agent-sdk";

import { runReadOnlyModelPass, isLiveModelPassHome, safeReportFailed, type ReadOnlyModelPassOpts } from "../src/model-pass.js";
import { classifyLimitFailure, LimitReachedError, type RateLimitObservation } from "../src/limit.js";
import { mapSdkMessage } from "../src/sdk-messages.js";
import type { SdkQueryFn } from "../src/sdk-executor.js";
import type { WorkerClient } from "../src/client.js";
import type { ClaimProviderBinding, StateRequest } from "../src/protocol.js";
import { nullLogger, recordingLogger } from "./helpers.js";
import { portableTeardownTestDeps } from "./teardown-fixtures.js";

// A queryFn that records the `options` object the helper built, then yields a scripted
// stream. The recorded options are what the isolation-shape pin below asserts against.
function capturingQueryFn(frames: unknown[]): { queryFn: SdkQueryFn; seen: { options?: SdkOptions } } {
  const seen: { options?: SdkOptions } = {};
  const queryFn = ((params: { options: SdkOptions }) => {
    seen.options = params.options;
    return (async function* () {
      for (const f of frames) yield f;
    })();
  }) as unknown as SdkQueryFn;
  return { queryFn, seen };
}

// A minimal, hermetic set of base opts under os.tmpdir() with a tiny timeout. The helper
// mkdtemps under homeRoot and cleans it up in its finally, so no fixture teardown needed.
function baseOpts(overrides: Partial<ReadOnlyModelPassOpts> = {}): ReadOnlyModelPassOpts {
  return {
    token: "tok",
    systemPrompt: "sys",
    prompt: "hello",
    homeRoot: os.tmpdir(),
    homePrefix: "uzi-modelpass-test-",
    label: "review",
    timeoutMs: 5000,
    queryFn: capturingQueryFn([]).queryFn,
    denyReason: "the reviewer is read-only and runs no tools",
    log: nullLogger(),
    teardownTestDeps: portableTeardownTestDeps,
    ...overrides,
  };
}

const assistantText = (text: string) => ({
  type: "assistant",
  message: { role: "assistant", content: [{ type: "text", text }] },
});
const successResult = () => ({ type: "result", subtype: "success", is_error: false });
const errorResult = () => ({ type: "result", subtype: "error_during_execution", is_error: true });
const rejectedRateLimit = (resetsAtMs: number) => ({
  type: "rate_limit_event",
  rate_limit_info: { status: "rejected", resetsAt: resetsAtMs, rateLimitType: "five_hour" },
  uuid: "u",
  session_id: "s",
});

// PRD #1247 M2 fix round: safeReportFailed threads the run-lane claim generation onto the
// failed advice report so a credential_switch_v1 capability worker's judge/review failure is
// fenced (not 409'd) by the server's per-query generation fence. It must stamp BOTH failed
// body shapes — the LimitReachedError shape and the default failure_reason shape — and leave
// the field undefined (dropped on the wire) when no generation is supplied.
describe("safeReportFailed — claim_generation stamping (PRD #1247 M2)", () => {
  function recordingClient() {
    const bodies: StateRequest[] = [];
    const client = {
      reportState: async (_id: string, body: StateRequest) => {
        bodies.push(body);
        return {} as never;
      },
    } as unknown as Pick<WorkerClient, "reportState">;
    return { client, bodies };
  }

  it("stamps claim_generation on the default failure_reason body shape when supplied", async () => {
    const { client, bodies } = recordingClient();
    await safeReportFailed(client, nullLogger(), "review", "r1", "boom", undefined, 7);
    assert.equal(bodies.length, 1);
    assert.equal(bodies[0]?.status, "failed");
    assert.equal(bodies[0]?.failure_reason, "boom");
    assert.equal(bodies[0]?.claim_generation, 7, "the generation is stamped on the failure_reason shape");
  });

  it("stamps claim_generation on the LimitReachedError body shape when supplied", async () => {
    const { client, bodies } = recordingClient();
    const cause = new LimitReachedError({ rateLimitType: "five_hour", resetsAtMs: 123 });
    await safeReportFailed(client, nullLogger(), "judge", "j1", "ignored on the limit path", cause, 5);
    assert.equal(bodies.length, 1);
    assert.equal(bodies[0]?.status, "failed");
    assert.equal(bodies[0]?.rate_limit_type, "five_hour");
    assert.equal(bodies[0]?.limit_resets_at, 123);
    assert.equal(bodies[0]?.claim_generation, 5, "the generation is stamped on the limit shape");
    // The limit shape composes the sentence server-side from the structured facts, so it must
    // NOT smuggle a failure_reason — the generation stamp does not disturb that (PRD #35 D8).
    assert.ok(!("failure_reason" in (bodies[0] as object)), "the limit shape omits failure_reason");
  });

  it("leaves claim_generation undefined (dropped on the wire) when none is supplied", async () => {
    const { client, bodies } = recordingClient();
    await safeReportFailed(client, nullLogger(), "review", "r2", "boom");
    assert.equal(bodies.length, 1);
    assert.equal(
      bodies[0]?.claim_generation,
      undefined,
      "no generation supplied ⇒ the field is undefined and JSON.stringify drops it",
    );
  });
});

describe("runReadOnlyModelPass — isolation-shape characterization pin", () => {
  it("builds the exact read-only isolation options and returns the accumulated text", async () => {
    const { queryFn, seen } = capturingQueryFn([assistantText("hi "), assistantText("there"), successResult()]);
    const text = await runReadOnlyModelPass(baseOpts({ queryFn }));

    const options = seen.options!;
    // The load-bearing isolation shape. `settingSources: []` is the single point of
    // truth; the deny-all hook makes the pass tool-less even under bypassPermissions.
    assert.deepEqual(options.settingSources, [], "settingSources must be the empty array literal");
    assert.equal(options.permissionMode, "bypassPermissions");
    assert.equal(options.allowDangerouslySkipPermissions, true);
    assert.equal(options.includePartialMessages, false);
    assert.deepEqual((options.settings as { enabledPlugins: Record<string, boolean> }).enabledPlugins, {
      "agents-md@builtin": false,
      "cc-plugin-plugin-authoring@builtin": false,
      "cc-plugin-verbs@builtin": false,
      "cc-plugin-flag-gate@builtin": false,
      "cc-plugin-flag@builtin": false,
      "cc-plugin-privacy@builtin": false,
    });

    const hook = options.hooks?.PreToolUse?.[0]?.hooks?.[0];
    assert.equal(typeof hook, "function", "a PreToolUse hook function is installed");
    const out = await hook!({} as never, undefined, {} as never);
    assert.equal(
      (out as { hookSpecificOutput?: { permissionDecision?: string } }).hookSpecificOutput?.permissionDecision,
      "deny",
      "the installed hook denies every tool call",
    );

    assert.equal(text, "hi there", "the helper returns the accumulated assistant text");
  });

  it("sets options.model only when a non-empty model is passed", async () => {
    const withModel = capturingQueryFn([successResult()]);
    await runReadOnlyModelPass(baseOpts({ queryFn: withModel.queryFn, model: "claude-haiku" }));
    assert.equal(withModel.seen.options!.model, "claude-haiku");

    const noModel = capturingQueryFn([successResult()]);
    await runReadOnlyModelPass(baseOpts({ queryFn: noModel.queryFn, model: "" }));
    assert.ok(!("model" in noModel.seen.options!), "an empty model is not set on the options");
  });

  it("sets options.effort only when an effort is passed", async () => {
    const withEffort = capturingQueryFn([successResult()]);
    await runReadOnlyModelPass(baseOpts({ queryFn: withEffort.queryFn, effort: "xhigh" }));
    assert.equal(withEffort.seen.options!.effort, "xhigh");

    const noEffort = capturingQueryFn([successResult()]);
    await runReadOnlyModelPass(baseOpts({ queryFn: noEffort.queryFn }));
    assert.ok(!("effort" in noEffort.seen.options!), "no effort is set on the options when none is passed");
  });
});

describe("runReadOnlyModelPass — onResult contract (differential pin)", () => {
  // A rejected rate-limit event followed by a terminal ERROR result. A future reset is
  // required for classifyLimitFailure to classify the `rejected` observation.
  const streamFrames = () => [rejectedRateLimit(Date.now() + 5 * 60 * 60 * 1000), errorResult()];

  it("WITHOUT onResult throws a generic labeled Error (the review/summary path)", async () => {
    const { queryFn } = capturingQueryFn(streamFrames());
    await assert.rejects(
      runReadOnlyModelPass(baseOpts({ queryFn, label: "review" })),
      (err: unknown) => {
        assert.ok(err instanceof Error);
        assert.ok(!(err instanceof LimitReachedError), "the default path does NOT gain LimitReachedError behavior");
        assert.equal((err as Error).message, "review model call returned an error result");
        return true;
      },
    );
  });

  it("WITH the judge's onResult closure throws LimitReachedError on a usage-limit death", async () => {
    const { queryFn } = capturingQueryFn(streamFrames());
    // The judge's exact onResult body (see judge-runner.ts runModel).
    const onResult: ReadOnlyModelPassOpts["onResult"] = (msg, { isError, latest }) => {
      if (isError) {
        const limit = classifyLimitFailure(msg, latest as RateLimitObservation | undefined, Date.now());
        if (limit) throw new LimitReachedError(limit);
        throw new Error("judge model call returned an error result");
      }
      // success path: capture the terminal frame (unused in this error-path test).
      void mapSdkMessage(msg)[0];
    };
    await assert.rejects(
      runReadOnlyModelPass(baseOpts({ queryFn, label: "judge", onResult })),
      (err: unknown) => {
        assert.ok(err instanceof LimitReachedError, "the judge closure escalates a usage-limit death");
        return true;
      },
    );
  });
});

describe("runReadOnlyModelPass — HOME lifecycle", () => {
  it("removes the ephemeral HOME dir after the pass", async () => {
    // The pass mkdtemps under homeRoot with the given prefix, so after it returns no dir
    // with that (unique) prefix should remain — the finally cleanup ran.
    const { queryFn } = capturingQueryFn([successResult()]);
    await runReadOnlyModelPass(baseOpts({ queryFn, homePrefix: "uzi-modelpass-cleanup-" }));
    const after = await fs.readdir(os.tmpdir());
    const stranded = after.find((d) => d.startsWith("uzi-modelpass-cleanup-"));
    assert.equal(stranded, undefined, "the ephemeral HOME dir is cleaned up");
  });
});

// ── issue #933: HOME cleanup must not race the aborted SDK CLI on the timeout path ──
//
// runReadOnlyModelPass races the query against a wall-clock timeout that calls
// `abort.abort()`; the SDK terminates the CLI asynchronously, so cleanup must wait for the
// query to settle (bounded by a grace) before removing the ephemeral HOME — otherwise it
// can rm $HOME while the aborted CLI is still exiting and may still touch it. These
// fixtures drive an aborting/gated query and read the ephemeral HOME from
// `options.env.HOME` (buildSdkEnv pins HOME = homeDir). Assertions are timing-free (no
// Date.now()/sleep comparisons); node's --test-timeout is the only backstop for a hang.

interface FixtureOptions {
  env?: Record<string, string | undefined>;
  abortController?: AbortController;
}

/** Resolve once the query's abort signal has fired (or is already aborted). */
function whenAborted(signal: AbortSignal | undefined): Promise<void> {
  return new Promise<void>((resolve) => {
    if (!signal || signal.aborted) {
      resolve();
      return;
    }
    signal.addEventListener("abort", () => resolve(), { once: true });
  });
}

describe("runReadOnlyModelPass — HOME cleanup vs the aborted CLI (issue #933)", () => {
  it("keeps its HOME registered until awaited pinned cleanup settles after the query", async () => {
    const events: string[] = [];
    let home = "";
    let release!: () => void;
    const gate = new Promise<void>((resolve) => { release = resolve; });
    let entered!: () => void;
    const cleanupEntered = new Promise<void>((resolve) => { entered = resolve; });
    const queryFn: SdkQueryFn = (() => (async function* () {
      try {
        yield assistantText("hello");
        yield successResult();
      } finally { events.push("query settled"); }
    })()) as unknown as SdkQueryFn;
    const pass = runReadOnlyModelPass(baseOpts({
      queryFn,
      teardownTestDeps: {
        removeTreePinned: async (parent, name) => {
          home = parent + "/" + name;
          assert.deepEqual(events, ["query settled"]);
          assert.equal(isLiveModelPassHome(home), true);
          entered();
          await gate;
          assert.equal(isLiveModelPassHome(home), true);
          events.push("cleanup settled");
          throw new Error("refuse");
        },
      },
    }));
    let settled = false;
    void pass.then(() => { settled = true; });
    try {
      await cleanupEntered;
      assert.equal(isLiveModelPassHome(home), true);
      assert.equal(settled, false);
    } finally { release(); }
    assert.equal(await pass, "hello");
    assert.equal(isLiveModelPassHome(home), false);
    assert.deepEqual(events, ["query settled", "cleanup settled"]);
    await fs.rm(home, { recursive: true, force: true });
  });

  it("timeout path: aborts the query, rejects, and removes HOME only after the query settles", async () => {
    let capturedHome: string | undefined;
    let homeExistedAtSettle: boolean | undefined;

    // Never yields a terminal result, so the wall-clock timeout wins the race. On abort
    // (the exiting CLI) it records whether HOME still exists, then ends the iteration so
    // the consume() promise settles.
    const queryFn: SdkQueryFn = (params) => {
      const fixtureOpts = (params as { options: FixtureOptions }).options;
      capturedHome = fixtureOpts.env?.HOME;
      const signal = fixtureOpts.abortController?.signal;
      // A hung/aborting query is the fixture: it never yields a terminal result (mirrors
      // judge-runner.test's hung fixture), so the wall-clock timeout fires.
      // eslint-disable-next-line require-yield
      return (async function* () {
        await whenAborted(signal);
        homeExistedAtSettle = capturedHome ? existsSync(capturedHome) : undefined;
      })() as never;
    };

    await assert.rejects(
      runReadOnlyModelPass(baseOpts({ queryFn, timeoutMs: 5, graceMs: 1000 })),
      /review model call exceeded 5ms/,
    );
    assert.equal(homeExistedAtSettle, true, "HOME must still exist when the aborted query settles");
    assert.ok(capturedHome, "the query must have received an ephemeral HOME");
    assert.equal(existsSync(capturedHome!), false, "HOME must be removed after the query settles");
  });

  it("timeout path: the pass does not settle (HOME is not cleaned) until the query settles", async () => {
    let openGate!: () => void;
    const gate = new Promise<void>((resolve) => {
      openGate = resolve;
    });
    let sawAbort!: () => void;
    const abortSeen = new Promise<void>((resolve) => {
      sawAbort = resolve;
    });

    // After abort the query does NOT settle on its own — it blocks on a test-controlled
    // gate, modelling the aborted CLI still exiting. With the fix, cleanup (and thus the
    // returned promise) is deferred until the query settles; without it, the finally
    // removes HOME and the promise rejects at the timeout, gate still closed.
    const queryFn: SdkQueryFn = (params) => {
      const signal = (params as { options: FixtureOptions }).options.abortController?.signal;
      // eslint-disable-next-line require-yield
      return (async function* () {
        await whenAborted(signal);
        sawAbort();
        await gate;
      })() as never;
    };

    // graceMs is an hour: the grace must not be what unblocks cleanup here — only the
    // query settling (via the gate) may.
    const pass = runReadOnlyModelPass(baseOpts({ queryFn, timeoutMs: 5, graceMs: 3_600_000 }));
    let settled = false;
    pass.then(
      () => {
        settled = true;
      },
      () => {
        settled = true;
      },
    );

    await abortSeen;
    // Drain the event loop so that if cleanup were NOT deferred, the finally would have
    // removed HOME and settled the promise by now (no wall-clock wait — just event-loop
    // yields). With the fix the query is still gated, so the pass stays pending here no
    // matter how many turns elapse.
    for (let i = 0; i < 20; i++) await new Promise((resolve) => setImmediate(resolve));
    assert.equal(settled, false, "the pass must not settle until the query settles");

    openGate();
    await assert.rejects(pass, /review model call exceeded 5ms/);
  });

  // Grace-expiry branch, the complement of the preceding "does not settle until the query
  // settles" case: here the query stays pending forever after abort, so the bounded grace
  // (not the query settling) is what unblocks cleanup — HOME is removed once the small
  // graceMs elapses, and the authoritative timeout error still propagates.
  it("timeout path: the grace expiry (not the query settling) unblocks HOME cleanup when the query never settles", async () => {
    let capturedHome: string | undefined;

    // Never settles after abort: models an aborted CLI that hangs. The finally's
    // awaitQuerySettled must fall back to the grace timer to proceed with cleanup.
    const queryFn: SdkQueryFn = (params) => {
      const fixtureOpts = (params as { options: FixtureOptions }).options;
      capturedHome = fixtureOpts.env?.HOME;
      const signal = fixtureOpts.abortController?.signal;
      // eslint-disable-next-line require-yield
      return (async function* () {
        await whenAborted(signal);
        await new Promise<void>(() => {});
      })() as never;
    };

    await assert.rejects(
      runReadOnlyModelPass(baseOpts({ queryFn, timeoutMs: 5, graceMs: 20 })),
      /review model call exceeded 5ms/,
    );
    assert.ok(capturedHome, "the query must have received an ephemeral HOME");
    assert.equal(
      existsSync(capturedHome!),
      false,
      "HOME must be removed after the grace expires even though the query never settled",
    );
  });

  it("timeout path: a query that rejects after abort is swallowed — the run still cleans HOME", async () => {
    let capturedHome: string | undefined;
    let homeExistedAtSettle: boolean | undefined;

    // On abort the query records, then rejects. The timeout error (not the query error)
    // must propagate, cleanup must still run, and the rejection must not surface as an
    // unhandled rejection (which node's test runner would fail on).
    const queryFn: SdkQueryFn = (params) => {
      const fixtureOpts = (params as { options: FixtureOptions }).options;
      capturedHome = fixtureOpts.env?.HOME;
      const signal = fixtureOpts.abortController?.signal;
      // eslint-disable-next-line require-yield
      return (async function* () {
        await whenAborted(signal);
        homeExistedAtSettle = capturedHome ? existsSync(capturedHome) : undefined;
        throw new Error("aborted query boom");
      })() as never;
    };

    await assert.rejects(
      runReadOnlyModelPass(baseOpts({ queryFn, timeoutMs: 5, graceMs: 1000 })),
      /review model call exceeded 5ms/,
    );
    assert.equal(homeExistedAtSettle, true, "HOME must still exist when the aborted query settles");
    assert.ok(capturedHome);
    assert.equal(existsSync(capturedHome!), false, "HOME must be removed after the query settles");
  });

  it("success path: does not wait for the grace once the query has settled", async () => {
    // Settles immediately with text. graceMs is set to an hour: if cleanup wrongly waited
    // on the grace instead of the settled query, the test would hang past --test-timeout.
    const { queryFn, seen } = capturingQueryFn([assistantText("hello"), successResult()]);
    const out = await runReadOnlyModelPass(baseOpts({ queryFn, timeoutMs: 60_000, graceMs: 3_600_000 }));
    assert.equal(out, "hello");
    const home = (seen.options as FixtureOptions | undefined)?.env?.HOME;
    assert.ok(home, "the query must have received an ephemeral HOME");
    assert.equal(existsSync(home!), false, "HOME must be cleaned without waiting for the grace");
  });
});

// PRD #1429 M3: when opts.codex is set, runReadOnlyModelPass must route through the
// INJECTED Codex advice-harness factory (never `new ClaudeAdviceHarness(...)`, never
// `opts.queryFn`) and there is no ephemeral HOME for it to create or clean up.
describe("runReadOnlyModelPass — Codex advice routing (PRD #1429 M3)", () => {
  const codexBinding = { authMode: "api_key" as const, accessToken: "codex-tok", capability: "cap-1" };

  it("routes to the injected Codex advice-harness factory and returns its text, never calling queryFn", async () => {
    let queried = false;
    const queryFn: SdkQueryFn = (() => {
      queried = true;
      return (async function* () {})() as never;
    }) as unknown as SdkQueryFn;
    let built: { runId: string; binding: unknown; signal?: AbortSignal } | undefined;
    let ran: { request: { label: string; systemPrompt: string; prompt: string } } | undefined;
    const buildHarness = (async (params: { runId: string; binding: unknown; signal?: AbortSignal }) => {
      built = params;
      return {
        kind: "codex" as const,
        run: async (request: { label: string; systemPrompt: string; prompt: string }) => {
          ran = { request };
          return { text: "codex advice text", end: { kind: "terminal", terminal: { outcome: "success" } } };
        },
      };
    }) as never;

    const out = await runReadOnlyModelPass(
      baseOpts({
        queryFn,
        token: undefined,
        codex: { runId: "run-codex-1", binding: codexBinding as never, buildHarness },
      }),
    );

    assert.equal(out, "codex advice text");
    assert.equal(queried, false, "the Codex path must never call the Claude SDK queryFn");
    assert.equal(built?.runId, "run-codex-1");
    assert.deepEqual(built?.binding, codexBinding);
    assert.ok(built?.signal, "the harness factory must receive the pass's abort signal");
    assert.equal(ran?.request.label, "review");
    assert.equal(ran?.request.systemPrompt, "sys");
    assert.equal(ran?.request.prompt, "hello");
  });

  it("passes the refresh deny and the request's model, effort and timeout through to the factory and harness (PRD #2603)", async () => {
    let built: { refresh?: string } | undefined;
    let req: { model?: string; effort?: string; timeoutMs?: number } | undefined;
    const buildHarness = (async (params: { refresh?: string }) => {
      built = params;
      return {
        kind: "codex" as const,
        run: async (request: { model?: string; effort?: string; timeoutMs?: number }) => {
          req = request;
          return { text: "x", end: { kind: "terminal", terminal: { outcome: "success" } } };
        },
      };
    }) as never;
    await runReadOnlyModelPass(
      baseOpts({ token: undefined, model: "gpt-6-luna", effort: "low", timeoutMs: 30_000, codex: { runId: "r", binding: codexBinding as never, buildHarness, refresh: "deny" } }),
    );
    assert.equal(built?.refresh, "deny");
    assert.deepEqual(req && { model: req.model, effort: req.effort, timeoutMs: req.timeoutMs }, { model: "gpt-6-luna", effort: "low", timeoutMs: 30_000 });
    // Existing callers pass no refresh option: the key is absent.
    let plain: object | undefined;
    await runReadOnlyModelPass(
      baseOpts({ token: undefined, codex: { runId: "r", binding: codexBinding as never, buildHarness: (async (p: object) => {
        plain = p;
        return { kind: "codex" as const, run: async () => ({ text: "x", end: { kind: "terminal", terminal: { outcome: "success" } } }) };
      }) as never } }),
    );
    assert.equal(plain && "refresh" in plain, false);
  });

  it("creates no ephemeral HOME dir for the Codex path", async () => {
    const before = new Set(await fs.readdir(os.tmpdir()));
    const buildHarness = (async () => ({
      kind: "codex" as const,
      run: async () => ({ text: "x", end: { kind: "terminal", terminal: { outcome: "success" } } }),
    })) as never;
    await runReadOnlyModelPass(
      baseOpts({
        token: undefined,
        homePrefix: "uzi-modelpass-codex-nohome-",
        codex: { runId: "run-codex-2", binding: codexBinding as never, buildHarness },
      }),
    );
    const after = await fs.readdir(os.tmpdir());
    const created = after.filter((d) => !before.has(d) && d.startsWith("uzi-modelpass-codex-nohome-"));
    assert.deepEqual(created, [], "the Codex path must create no ephemeral HOME dir (the harness owns its own)");
  });

  it("propagates the harness's terminal-error policy throw as the generic labeled error", async () => {
    const buildHarness = (async () => ({
      kind: "codex" as const,
      run: async (
        _request: unknown,
        policy: { onTerminal: (t: unknown, ctx: { isError: boolean; latest: undefined }) => void },
      ) => {
        policy.onTerminal({}, { isError: true, latest: undefined });
        return { text: "unreachable", end: { kind: "terminal", terminal: { outcome: "failed" } } };
      },
    })) as never;
    await assert.rejects(
      runReadOnlyModelPass(
        baseOpts({ token: undefined, codex: { runId: "run-codex-3", binding: codexBinding as never, buildHarness } }),
      ),
      /review model call returned an error result/,
    );
  });

  it("wall-clock timeout still fires on the Codex path", async () => {
    const buildHarness = (async () => ({
      kind: "codex" as const,
      // Never settles — models a hung Codex advice call.
      run: () => new Promise(() => {}),
    })) as never;
    await assert.rejects(
      runReadOnlyModelPass(
        baseOpts({
          token: undefined,
          timeoutMs: 5,
          codex: { runId: "run-codex-4", binding: codexBinding as never, buildHarness },
        }),
      ),
      /review model call exceeded 5ms/,
    );
  });
});

/** Every string in a value, member names included, so a key can be hunted in names and values alike. */
function collectStrings(value: unknown, out: string[] = []): string[] {
  if (typeof value === "string") out.push(value);
  else if (value && typeof value === "object") {
    for (const [name, child] of Object.entries(value)) {
      out.push(name);
      collectStrings(child, out);
    }
  }
  return out;
}

// Issue #4900: an organization-funded gateway key is a provider binding like any other, and the
// pass's own log lines must never carry it. This drives a log call the pass makes itself, rather
// than calling the scoped logger directly.
describe("runReadOnlyModelPass — the scoped logger reached by a real logging call (issue #4900)", () => {
  it("scrubs every key form out of the HOME cleanup warning the pass logs when its teardown refuses", async () => {
    // The suffix makes every wire encoding of the key differ from the raw one. The forms are spelled
    // out here, not derived from the redactor under test.
    const body = "org-gw-key-" + randomUUID();
    const key = body + '/<&"';
    const forms = [
      key,
      body + '/<&\\"',
      body + '\\/<&\\"',
      body + '/\\u003c\\u0026\\"',
      body + '/\\u003C\\u0026\\"',
      body + "%2F%3C%26%22",
      body + "%2f%3c%26%22",
    ];
    const provider: ClaimProviderBinding = {
      engine: "claude", provider_id: "org-gateway-fixture", revision: 2, base_url: "https://gateway.example.test",
      protocol: "anthropic_messages", auth_style: "x_api_key", credential: key,
      model_map: { haiku: { model: "gateway/haiku" }, sonnet: { model: "gateway/reviewer" }, opus: { model: "gateway/opus" } },
    };
    const { logger, lines } = recordingLogger();
    const homeRoot = await fs.mkdtemp(path.join(os.tmpdir(), "uzi-modelpass-scoped-log-"));
    try {
      const { queryFn } = capturingQueryFn([assistantText("fine"), successResult()]);
      const text = await runReadOnlyModelPass(baseOpts({
        queryFn, token: undefined, provider, model: "sonnet", homeRoot, log: logger,
        teardownTestDeps: {
          removeTreePinned: async () => { throw new Error("pinned removal refused for " + forms.join(" | ")); },
        },
      }));
      assert.equal(text, "fine");

      const cleanup = lines.filter((line) => String((line as { msg?: unknown }).msg).includes("HOME cleanup failed"));
      assert.equal(cleanup.length, 1, JSON.stringify(cleanup.map((line) => (line as { msg?: unknown }).msg)));
      const record = cleanup[0] as { level: string; msg: string; error: string };
      assert.equal(record.level, "warn");
      assert.equal(record.msg, "review HOME cleanup failed");
      assert.ok(record.error.startsWith("pinned removal refused for "), "the diagnostic text must survive the redaction");
      for (const [index, form] of forms.entries()) {
        const leaked = collectStrings(record).find((value) => value.includes(form));
        assert.equal(leaked, undefined, `key form ${index} reached the HOME cleanup record`);
      }
      assert.equal(collectStrings(lines).find((value) => value.includes(body)), undefined, "no part of the key may reach any log record");
    } finally {
      await fs.rm(homeRoot, { recursive: true, force: true });
    }
  });
});
