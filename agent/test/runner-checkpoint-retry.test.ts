import { it } from "node:test";
import assert from "node:assert/strict";
import { Readable } from "node:stream";
import { GitCache, ScratchPublicationError, type CheckpointPublicationContext } from "../src/git.js";
import { WorkerClient } from "../src/client.js";
import { RunRunner } from "../src/runner.js";
import { nullLogger } from "./helpers.js";

const TIP = "a".repeat(40);
const publicationContext: CheckpointPublicationContext = {
  sourceSha: TIP, candidateSha: TIP, excludeSha: TIP, packExcludeShas: [TIP],
  restrictionFacts: { enrolled: false, blocked: false, roots: [], flaggedOIDs: [],
    fingerprint: "fixture-confirmed-absence" },
};
const ACK = { ok: true, body: { published: true } };
const FAIL = { ok: false, httpStatus: 500 };
/** The methods only a confirmed publication reaches (the `res.ok && published === true` branch). */
const CONFIRM_STEPS = ["noteCheckpointPublished", "reconcileConfirmedOwed", "triggerLiveSettle"] as const;

/** Hand-driven response body for the real-client path: pulls on demand and records the source cancel hook. */
interface RealAck { stream: ReadableStream<Uint8Array>; cancelled: () => boolean }
function ackStream(bytes: Uint8Array): RealAck {
  let sent = false, cancelled = false;
  const stream = new ReadableStream<Uint8Array>({
    pull(c) { if (!sent) { sent = true; c.enqueue(bytes); } else c.close(); },
    cancel() { cancelled = true; },
  }, { highWaterMark: 0 });
  return { stream, cancelled: () => cancelled };
}

function start(opts: {
  responses?: unknown[]; abort?: "backoff" | "ownership" | "guard";
  refusal?: "ownership" | "scratch" | "remediation"; exit?: number; throws?: boolean; packThrows?: boolean;
  /** Omit for the production 250 ms then 1000 ms backoff; the default skips real waiting. */
  backoffMs?: readonly [number, number] | "production";
  /** Opt in: keep the real WorkerClient.publishCheckpoint and stub only globalThis.fetch with this ack body. */
  realClient?: { body: Uint8Array };
  /** Opt in: `exited` stays pending until the returned `resolveExit` is called. */
  deferredExit?: boolean;
  /** Opt in: a short per-logical-publish allowance, read by the runner from the client. */
  allowanceMs?: number;
  /** Opt in: the fake publish hangs after draining the pack until the signal it was handed aborts. */
  hangUntilAbort?: boolean;
  /** Opt in: the fake publish throws this after draining the pack. */
  throwError?: unknown;
  /** Opt in: the attempted-tip ledger already holds this tip when the publish starts. */
  attemptedTip?: string;
  /** Opt in: these feed-dedupe keys were already reported before the publish starts. */
  reportedOutcomes?: readonly string[];
} = {}) {
  const abort = new AbortController();
  const git = new GitCache("/unused", nullLogger());
  // Transport fixtures declare confirmed absence; real runner admission still checks the binding.
  git.readRemediationRestrictionFacts = async (bare, branch, exactRunId) => {
    assert.deepEqual([bare, branch, exactRunId], ["bare", "branch", "retry"]);
    return publicationContext.restrictionFacts!;
  };
  const client = new WorkerClient("http://unused", "test", "test", nullLogger(),
    opts.allowanceMs === undefined ? {} : { checkpointPublishTimeoutMs: opts.allowanceMs });
  const backoff = opts.backoffMs ?? (opts.abort === "backoff" ? [60_000, 60_000] as const : [0, 0] as const);
  const hooks = backoff === "production" ? undefined : { retryBackoffMs: backoff };
  const runner = new RunRunner(client, git, () => ({ executor: { run: async () => ({ branch: "branch" }) } }), nullLogger(), 1,
    undefined, { checkpointTestHooks: hooks });
  const seam = runner as unknown as {
    requireTrackingOwned: () => Promise<string>;
    checkpointRemediationHold: () => Promise<boolean>;
    publishCheckpointOutcome: (flight: unknown, bare: string, branch: string, overlay: undefined, signal: AbortSignal) => Promise<unknown>;
  };
  // The steps only a CONFIRMED publication runs, counted by calling through to the real ones.
  const confirmCalls: string[] = [];
  const confirmSeam = runner as unknown as Record<(typeof CONFIRM_STEPS)[number], (...args: unknown[]) => unknown>;
  for (const step of CONFIRM_STEPS) {
    const original = confirmSeam[step];
    confirmSeam[step] = (...args: unknown[]) => { confirmCalls.push(step); return original.apply(runner, args); };
  }
  let ownership = 0, guards = 0, requests = 0, producers = 0, cancels = 0;
  const streams: Readable[] = [];
  const attemptSignals: Array<AbortSignal | undefined> = [];
  let resolveExit: (code: number) => void = () => undefined;
  const exited = opts.deferredExit
    ? new Promise<number>(resolve => { resolveExit = resolve; })
    : Promise.resolve(opts.exit ?? 0);
  let ack: RealAck | undefined;
  const bytes: string[] = [];
  const events: string[] = [];
  seam.requireTrackingOwned = async () => {
    if (++ownership === 2) {
      if (opts.abort === "ownership") abort.abort();
      if (opts.refusal === "ownership") throw new Error("ownership refused");
    }
    return TIP;
  };
  seam.checkpointRemediationHold = async () => {
    if (++guards === 3 && opts.abort === "guard") abort.abort();
    return guards === 3 && opts.refusal === "remediation";
  };
  const publicationGuards: unknown[] = [];
  git.checkpointPack = async (_bare, _branch, _overlay, _pinned, _step, _source, guard) => {
    const replay = async () => {
      if (opts.packThrows) throw new Error("local pack failure");
      if (producers && opts.refusal === "scratch") throw new ScratchPublicationError("refused");
      publicationGuards.push(guard);
      await guard?.(TIP, publicationContext);
      producers++;
      events.push("open");
      return { pack: Readable.from(["exact-pack"]), exited,
        cancel: () => { cancels++; events.push("settled"); } };
    };
    return { tipOid: TIP, ...await replay(), replay };
  };
  const realFetch = globalThis.fetch;
  if (opts.realClient) {
    const real = opts.realClient;
    globalThis.fetch = (async (_input: unknown, init?: RequestInit) => {
      requests++;
      const pack = init?.body as Readable;
      streams.push(pack);
      let body = "";
      for await (const chunk of pack) body += chunk;
      bytes.push(body);
      ack = ackStream(real.body);
      return new Response(ack.stream, { status: 200 });
    }) as typeof fetch;
  } else client.publishCheckpoint = async (_run, tip, pack, signal) => {
    assert.equal(tip, TIP);
    // The runner hands every attempt ONE derived allowance signal (never the caller's own), which
    // follows the caller's abort.
    attemptSignals.push(signal);
    requests++;
    streams.push(pack);
    let body = "";
    for await (const chunk of pack) body += chunk;
    bytes.push(body);
    if (opts.throws) throw new Error("transport failed");
    if (opts.throwError !== undefined) throw opts.throwError;
    if (opts.hangUntilAbort) {
      await new Promise<void>((_resolve, reject) => {
        if (signal?.aborted) return reject(signal.reason);
        signal?.addEventListener("abort", () => reject(signal.reason), { once: true });
      });
    }
    if (opts.abort === "backoff") setTimeout(() => abort.abort(), 10);
    return (opts.responses?.[requests - 1] ?? FAIL) as Awaited<ReturnType<typeof client.publishCheckpoint>>;
  };
  const feed: unknown[] = [];
  const retryLogs: Array<{ attempt: unknown; backoff_ms: unknown }> = [];
  const runLog = { ...nullLogger(), warn: (msg: string, fields?: Record<string, unknown>) => {
    if (msg === "checkpoint publish retry") retryLogs.push({ attempt: fields?.attempt, backoff_ms: fields?.backoff_ms });
  } };
  const flight = { cancel: abort, steering: { lifecycleSignal: () => abort.signal }, runId: "retry", runKind: "issue", barePath: "bare", branch: "branch", lastCheckpointRefTip: "OLD",
    lastAttemptedCheckpointRefTip: opts.attemptedTip as string | undefined,
    providerKeyForms: [], reportedPublishOutcomes: new Set<string>(opts.reportedOutcomes ?? []), runLog,
    batcher: { emit: (value: unknown) => feed.push(value) } };
  let settled = false;
  const done = seam.publishCheckpointOutcome(flight, "bare", "branch", undefined, abort.signal)
    .finally(() => {
      settled = true; globalThis.fetch = realFetch;
      assert.ok(publicationGuards.every(guard => typeof guard === "function"), "runner must supply every retry publication guard");
    });
  return { done, flight, feed, streams, bytes, attemptSignals, events, retryLogs, resolveExit,
    get settled() { return settled; }, get ackCancelled() { return ack?.cancelled() ?? false; },
    get requests() { return requests; }, get producers() { return producers; }, get cancels() { return cancels; },
    get confirmCalls() { return [...confirmCalls]; } };
}

async function exercise(opts: Parameters<typeof start>[0] = {}) {
  const h = start(opts);
  const outcome = await h.done;
  return Object.assign(h, { outcome });
}

async function until(cond: () => boolean): Promise<void> {
  for (let i = 0; i < 200 && !cond(); i++) await new Promise(r => setImmediate(r));
  assert.ok(cond(), "condition was not reached");
}

it("500 then ACK uses fresh exact streams, settles the old producer, and recovers an empty ledger", async () => {
  const r = await exercise({ responses: [FAIL, ACK] });
  assert.deepEqual(r.outcome, { published: true });
  assert.equal(r.requests, 2);
  assert.notEqual(r.streams[0], r.streams[1]);
  assert.deepEqual(r.bytes, ["exact-pack", "exact-pack"]);
  assert.deepEqual(r.events, ["open", "settled", "open", "settled"]);
  assert.equal(r.flight.lastCheckpointRefTip, TIP);
  assert.equal(r.flight.lastAttemptedCheckpointRefTip, undefined);
  assert.match(JSON.stringify(r.feed), /publishing recovered/);
  assert.doesNotMatch(JSON.stringify(r.feed), /publish failed/);
});

it("persistent 500 is exactly three requests and one exhausted diagnostic", async () => {
  const r = await exercise();
  assert.equal(r.requests, 3);
  assert.equal(r.cancels, 3);
  assert.deepEqual(r.outcome, { published: false, reason: "rejected", httpStatus: 500 });
  assert.equal(r.feed.length, 1);
  assert.equal(r.flight.lastCheckpointRefTip, "OLD");
  assert.equal(r.flight.lastAttemptedCheckpointRefTip, TIP);
});

it("three 5xx attempts share one allowance that expiry during the second backoff ends", async () => {
  // 1200 ms allowance, backoffs 800/800 ms, each margin 400 ms: attempt 2 is sent at ~800 (400 before
  // the expiry), and the expiry at 1200 lands inside the second backoff, 400 before attempt 3 would
  // be sent at ~1600 (an allowance renewed at attempt 2 would last until ~2000). Retries must not
  // renew it: one signal serves both attempts and attempt 3 is never sent.
  const r = await exercise({ allowanceMs: 1_200, backoffMs: [800, 800] });
  assert.equal(r.requests, 2);
  assert.equal(r.attemptSignals.length, 2);
  assert.equal(r.attemptSignals[0], r.attemptSignals[1], "one allowance signal serves every attempt");
  assert.deepEqual(r.outcome, { published: false, reason: "error" });
  assert.equal(r.producers, 2, "no third producer is created after the allowance expired");
  assert.match(JSON.stringify(r.feed), /phase=publish_request, cause=timeout/);
});

it("an unexpired allowance leaves the three-attempt behaviour unchanged", async () => {
  const r = await exercise({ allowanceMs: 60_000 });
  assert.equal(r.requests, 3);
  assert.equal(r.attemptSignals[0], r.attemptSignals[2]);
});

it("production backoff is 250 ms then 1000 ms when no test hook is set", async () => {
  const started = Date.now();
  const r = await exercise({ backoffMs: "production" });
  assert.equal(r.requests, 3);
  assert.deepEqual(r.retryLogs, [{ attempt: 1, backoff_ms: 250 }, { attempt: 2, backoff_ms: 1000 }]);
  assert.ok(Date.now() - started >= 1200, "the production delays were actually waited");
});
it("the test hook replaces the backoff the retry log reports", async () => {
  const r = await exercise({ backoffMs: [3, 5] });
  assert.deepEqual(r.retryLogs, [{ attempt: 1, backoff_ms: 3 }, { attempt: 2, backoff_ms: 5 }]);
});

it("the allowance itself aborts an in-flight attempt when the caller never aborts", async () => {
  // The caller's signal in this harness never fires, so only the runner's own allowance signal can
  // end the hung attempt. Passing the caller signal through instead would leave it hanging.
  const started = Date.now();
  const h = start({ allowanceMs: 150, hangUntilAbort: true });
  let timer: NodeJS.Timeout | undefined;
  const limit = new Promise<"hung">(resolve => { timer = setTimeout(() => resolve("hung"), 5_000); });
  const result = await Promise.race([h.done, limit]);
  clearTimeout(timer);
  if (result === "hung") h.flight.cancel.abort(); // release the hung fake before failing
  assert.notEqual(result, "hung", "the in-flight attempt was not aborted by the allowance");
  assert.ok(Date.now() - started < 4_000, "ended near the 150 ms allowance");
  assert.equal(h.attemptSignals.length, 1);
  assert.equal(h.attemptSignals[0]?.aborted, true);
  assert.equal(h.requests, 1);
  assert.deepEqual(result, { published: false, reason: "error" });
  assert.equal(h.flight.lastCheckpointRefTip, "OLD");
  // The fake rejects with the allowance's own reason (fetch's shape: a TimeoutError DOMException
  // with no recognized code); the expiry of the owned allowance makes it a timeout, not unknown.
  assert.match(JSON.stringify(h.feed), /phase=publish_request, cause=timeout/);
});

it("a TimeoutError shape the owned allowance did not cause stays unknown", async () => {
  const h = start({ allowanceMs: 60_000, throwError: new DOMException("The operation was aborted due to timeout", "TimeoutError") });
  assert.deepEqual(await h.done, { published: false, reason: "error" });
  assert.match(JSON.stringify(h.feed), /phase=publish_request, cause=unknown/);
});

for (const response of [{ ok: false, httpStatus: 400 }, { ok: false, httpStatus: 200 },
  { ok: false, httpStatus: "500" }, { ok: true, body: { published: false, skipped: "not_descendant" } }]) {
  it("permanent or nonnumeric response never retries: " + JSON.stringify(response), async () => {
    assert.equal((await exercise({ responses: [response] })).requests, 1);
  });
}
for (const abort of ["backoff", "ownership", "guard"] as const) {
  it("abort during " + abort + " creates no next producer or upload", async () => {
    const started = Date.now();
    const r = await exercise({ abort });
    // The 60 s backoff is only ended early if the attempt signal follows the caller's abort.
    assert.ok(Date.now() - started < 30_000, "caller abort ended the retry promptly");
    assert.equal(r.attemptSignals.length, 1);
    assert.equal(r.attemptSignals[0]?.aborted, true, "the attempt signal follows the caller's abort");
    assert.equal(r.requests, 1);
    assert.equal(r.producers, 1);
    assert.equal(r.cancels, 1);
    assert.deepEqual(r.outcome, { published: false, reason: "aborted" });
    assert.equal(r.flight.lastCheckpointRefTip, "OLD");
  });
}
for (const refusal of ["ownership", "scratch", "remediation"] as const) {
  it(refusal + " refusal prevents replay upload", async () => {
    const r = await exercise({ refusal });
    assert.equal(r.requests, 1);
    assert.equal(r.producers, 1);
  });
}
for (const response of [FAIL, ACK]) {
  it("known failed producer cannot retry or confirm: " + JSON.stringify(response), async () => {
    const r = await exercise({ exit: 47, responses: [response] });
    assert.equal(r.requests, 1);
    assert.deepEqual(r.outcome, { published: false, reason: "error" });
    assert.equal(r.flight.lastCheckpointRefTip, "OLD");
    assert.equal(r.flight.lastAttemptedCheckpointRefTip, TIP);
  });
}
it("local pack throw never uploads or retries", async () => {
  const r = await exercise({ packThrows: true });
  assert.equal(r.requests, 0);
  assert.equal(r.producers, 0);
  assert.equal(r.flight.lastAttemptedCheckpointRefTip, undefined);
});
it("transport throw is ambiguous and never retried", async () => {
  const r = await exercise({ throws: true });
  assert.equal(r.requests, 1);
  assert.equal(r.flight.lastAttemptedCheckpointRefTip, TIP);
});

// issue #4910: when its one checkpoint-publish slot (later also its scratch budget) is taken, the api
// drains the upload and answers HTTP 200 {"published":false,"ref":"","skipped":"busy"}: a 2xx
// best-effort skip, never a 429/503. The worker must treat it as a definitive "not published".
const BUSY = { ok: true, body: { published: false, ref: "", skipped: "busy" } };
const outcomeOf = (outcome: unknown) => outcome as { published?: boolean; reason?: string };

it("busy skip names `busy` on the feed as exactly `checkpoint publish skipped: busy`", async () => {
  const r = await exercise({ responses: [BUSY] });
  assert.deepEqual(r.feed, [{ kind: "status", agent: "worker", payload: { text: "checkpoint publish skipped: busy" } }]);
  assert.deepEqual(r.outcome, { published: false, reason: "skipped", skipLabel: "busy" });
});

it("busy skip with no prior attempt is one request, is not published and records no tip", async () => {
  const r = await exercise({ responses: [BUSY] });
  assert.equal(r.requests, 1, "a 2xx skip is never retried");
  assert.equal(outcomeOf(r.outcome).published, false);
  assert.equal(outcomeOf(r.outcome).reason, "skipped");
  assert.equal(r.flight.lastCheckpointRefTip, "OLD");
  assert.equal(r.flight.lastAttemptedCheckpointRefTip, undefined);
});

it("a 503 then busy keeps the attempted tip the 503 recorded and never confirms", async () => {
  const r = await exercise({ responses: [{ ok: false, httpStatus: 503 }, BUSY] });
  assert.equal(r.requests, 2, "the 5xx is retried once, the 2xx busy ends the loop");
  assert.deepEqual(r.bytes, ["exact-pack", "exact-pack"]);
  assert.equal(outcomeOf(r.outcome).published, false);
  assert.equal(outcomeOf(r.outcome).reason, "skipped");
  assert.equal(r.flight.lastCheckpointRefTip, "OLD");
  // The 503 is ambiguous (the broker may have taken the push before the answer was lost); busy
  // says nothing about that earlier request, so it does not clear the attempted tip.
  assert.equal(r.flight.lastAttemptedCheckpointRefTip, TIP);
  assert.deepEqual(r.confirmCalls, []);
  const feed = JSON.stringify(r.feed);
  assert.doesNotMatch(feed, /publish failed/);
  assert.doesNotMatch(feed, /recovered/);
});

it("busy leaves a pre-set attempted tip unchanged", async () => {
  const prior = "b".repeat(40);
  const r = await exercise({ responses: [BUSY], attemptedTip: prior });
  assert.equal(r.requests, 1);
  assert.equal(outcomeOf(r.outcome).reason, "skipped");
  assert.equal(r.flight.lastAttemptedCheckpointRefTip, prior, "neither cleared nor replaced by this publish's tip");
  assert.equal(r.flight.lastCheckpointRefTip, "OLD");
});

it("no confirm call follows busy, even when a failure line is already on the feed", async () => {
  // A confirmed publish after a surfaced failure would reconcile, settle and announce the recovery
  // while clearing the dedupe set; a busy skip must do none of that.
  const r = await exercise({ responses: [BUSY], reportedOutcomes: ["http:500"] });
  assert.deepEqual(r.confirmCalls, []);
  assert.equal(r.flight.lastCheckpointRefTip, "OLD");
  assert.ok(r.flight.reportedPublishOutcomes.has("http:500"), "the earlier failure stays deduped");
  assert.doesNotMatch(JSON.stringify(r.feed), /recovered/);
});

const ACK_CAP = 64 * 1024;
const enc = new TextEncoder();
const ackBytes = (n: number, extra = "") => {
  const head = `{"published":true${extra}}`;
  return enc.encode(head + " ".repeat(n - enc.encode(head).length));
};

it("over-cap ack with the real client stays unsettled until the producer exits, then is an ambiguous error", async () => {
  const marker = "ACK-BODY-MARKER";
  const h = start({ realClient: { body: ackBytes(ACK_CAP + 1, `,"m":"${marker}"`) }, deferredExit: true });
  await until(() => h.ackCancelled);
  await new Promise(r => setImmediate(r));
  assert.equal(h.settled, false);
  h.resolveExit(0);
  const outcome = await h.done;
  assert.deepEqual(outcome, { published: false, reason: "error" });
  assert.equal(h.flight.lastCheckpointRefTip, "OLD");
  assert.equal(h.flight.lastAttemptedCheckpointRefTip, TIP);
  assert.equal(h.requests, 1);
  const feed = JSON.stringify(h.feed);
  assert.doesNotMatch(feed, new RegExp(marker));
  assert.match(feed, /checkpoint publish failed: error/);
});

it("normal ack with the real client confirms only after the producer exits 0", async () => {
  const h = start({ realClient: { body: ackBytes(100) }, deferredExit: true });
  await until(() => h.requests === 1);
  await new Promise(r => setTimeout(r, 20));
  assert.equal(h.settled, false);
  assert.equal(h.flight.lastCheckpointRefTip, "OLD");
  h.resolveExit(0);
  assert.deepEqual(await h.done, { published: true });
  assert.equal(h.flight.lastCheckpointRefTip, TIP);
});

it("normal ack with the real client but a failing producer is not confirmed", async () => {
  const h = start({ realClient: { body: ackBytes(100) }, deferredExit: true });
  await until(() => h.requests === 1);
  h.resolveExit(1);
  assert.deepEqual(await h.done, { published: false, reason: "error" });
  assert.equal(h.flight.lastCheckpointRefTip, "OLD");
  assert.equal(h.flight.lastAttemptedCheckpointRefTip, TIP);
});
