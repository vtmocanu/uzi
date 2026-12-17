import { beforeEach, describe, expect, it, vi } from "vitest";
import type { EvalCreateRequest, EvalView, ProviderDTO } from "../lib/apiTypes";
import { ApiError } from "../lib/apiError";
import { mockApi } from "./mockApi";
import { evalMockControls as ctl } from "./mockApi/evals";
import { providersApi } from "./mockApi/providers";
import { state, subscribe } from "./store";
import { mockRuns } from "./data";
import { mockEvalSeeds } from "./data/evals";
import { recoveryExportCommand } from "../lib/recovery";
import type { WsEvent } from "../lib/apiTypes";

// Behaviour of the in-memory eval server (PRD #4814) through its public surface, the same methods
// the pages call. Every refusal is asserted by its reason code, the contract the pages key on.

const IMAGE_A = `sha256:${"a".repeat(64)}`;
const IMAGE_UNLISTED = `sha256:${"c".repeat(64)}`;
const ALL_CONSENT = { confirm_grading: true, confirm_cross_grading: true, confirm_pairwise_grading: true };

let key = 0;
function createBody(over: Partial<EvalCreateRequest> = {}): EvalCreateRequest {
  key += 1;
  return {
    repo_id: "repo-uzi",
    issue_iid: 100 + key,
    idempotency_key: `key-${key}`,
    candidates: [
      { label: "a", harness: "claude", model: "claude-opus-4-7", trials: 2 },
      { label: "b", harness: "codex", model: "gpt-5.5", trials: 2 },
    ],
    lead_reviewer: { harness: "claude", model: "claude-opus-4-7" },
    ...over,
  };
}

async function refusal(promise: Promise<unknown>): Promise<ApiError> {
  const err = await promise.then(
    () => null,
    (e: unknown) => e,
  );
  expect(err).toBeInstanceOf(ApiError);
  return err as ApiError;
}

async function expectReason(promise: Promise<unknown>, status: number, reason: string): Promise<ApiError> {
  const err = await refusal(promise);
  expect({ status: err.status, reason: (err.body as { reason?: string } | null)?.reason }).toEqual({ status, reason });
  return err;
}

const manifest = (image = IMAGE_A, extra: Record<string, unknown> = {}) =>
  new File(
    [
      JSON.stringify({
        version: 1,
        image_digest: image,
        assertion: "pkg.Test",
        build_argv: ["make"],
        test_argv: ["pytest", "--junitxml={UZI_JUNIT_PATH}"],
        files: [],
        ...extra,
      }),
    ],
    "holdout.json",
    { type: "application/json" },
  );

async function draft(over: Partial<EvalCreateRequest> = {}): Promise<EvalView> {
  return mockApi.createEval(createBody(over));
}

const confirmAt = (v: EvalView, over = {}) => mockApi.confirmEval(v.id, { revision: v.revision, ...ALL_CONSENT, ...over });

beforeEach(() => {
  ctl.reset("fixtures");
});

describe("seeded fixtures", () => {
  it("seeds one active eval plus every terminal status, and hides the foreign eval from the list", async () => {
    const page = await mockApi.listEvals();
    expect(page.evals.map((e) => e.status).sort()).toEqual(["cancelled", "completed", "completed", "completed", "failed", "running"]);
    expect(page.evals.map((e) => e.id)).not.toContain("eval-foreign");
    expect(page.evals.map((e) => e.id)).toContain("eval-running");
    expect(page.evals.every((e) => ["repo-uzi", "repo-atlas"].includes(e.repo_id) && e.issue_iid > 0)).toBe(true);
    expect(page.next_cursor).toBeUndefined();
  });

  it("seeds trial rows the way the server leaves them", async () => {
    const completed = await mockApi.getEval("eval-completed");
    // The worker pairs eval_trial_failed with a failed trial only.
    for (const t of completed.trials ?? []) {
      if (t.failure_reason === "eval_trial_failed") expect(t.status).toBe("failed");
    }
    // A cancel leaves a trial that never started not_started, with reason cancelled and no run.
    const cancelled = await mockApi.getEval("eval-cancelled");
    expect(cancelled.trials?.find((t) => t.candidate === "b" && t.ordinal === 1)).toMatchObject({
      status: "not_started",
      failure_reason: "cancelled",
    });
    expect(cancelled.trials?.find((t) => t.candidate === "b" && t.ordinal === 1)?.run_id).toBeUndefined();
  });

  it("leaves room under the two-active cap, so the mock build can create a draft", async () => {
    const created = await draft();
    expect(created.status).toBe("draft");
  });

  it("answers a foreign id exactly like an unknown id on every owner route", async () => {
    const calls: [string, (id: string) => Promise<unknown>][] = [
      ["get", (id) => mockApi.getEval(id)],
      ["compare", (id) => mockApi.compareEvals({ ids: [id] })],
      ["confirm", (id) => mockApi.confirmEval(id, { revision: 2, ...ALL_CONSENT })],
      ["cancel", (id) => mockApi.cancelEval(id)],
      ["delete", (id) => mockApi.deleteEval(id)],
      ["holdout get", (id) => mockApi.getEvalHoldout(id)],
      ["holdout put", (id) => mockApi.putEvalHoldout(id, manifest())],
      ["holdout verify", (id) => mockApi.verifyEvalHoldout(id)],
    ];
    ctl.setHoldoutsEnabled(true);
    for (const [name, call] of calls) {
      const foreign = await refusal(call("eval-foreign"));
      const unknown = await refusal(call("00000000-0000-4000-8000-00000000dead"));
      expect([name, foreign.status, foreign.message, foreign.body]).toEqual([name, 404, unknown.message, unknown.body]);
      expect(foreign.body).toEqual({ error: "eval resource not found", reason: "eval_resource_not_found" });
    }
  });

  it("counts only the caller's running and grading evals for the nav badge", async () => {
    // One owned running eval is seeded, and a foreign running eval (eval-foreign) must not count.
    expect(mockEvalSeeds.some((s) => !s.owned && s.status === "running")).toBe(true);
    expect(await mockApi.evalsInProgressCount()).toEqual({ count: 1 });
    ctl.reset("empty");
    expect(await mockApi.evalsInProgressCount()).toEqual({ count: 0 });
  });

  it("answers 401 to the in-progress count without a session", async () => {
    const session = state.session;
    state.session = null;
    try {
      await expect(mockApi.evalsInProgressCount()).rejects.toMatchObject({ status: 401 });
    } finally {
      state.session = session;
    }
  });

  it("requires a session", async () => {
    const session = state.session;
    state.session = null;
    try {
      await expect(mockApi.listEvals()).rejects.toMatchObject({ status: 401 });
      await expect(mockApi.compareEvals({ ids: ["eval-completed"] })).rejects.toMatchObject({ status: 401 });
      await expect(mockApi.putEvalWeights({ quality: 100, cost: 0, active_time: 0 })).rejects.toMatchObject({ status: 401 });
    } finally {
      state.session = session;
    }
  });

  it("honours an aborted signal on reads", async () => {
    const ctrl = new AbortController();
    ctrl.abort();
    await expect(mockApi.listEvals(undefined, ctrl.signal)).rejects.toMatchObject({ name: "AbortError" });
    await expect(mockApi.getEval("eval-running", ctrl.signal)).rejects.toMatchObject({ name: "AbortError" });
    await expect(mockApi.compareEvals({ ids: ["eval-completed"] }, ctrl.signal)).rejects.toMatchObject({ name: "AbortError" });
    const mid = new AbortController();
    const pending = mockApi.getEval("eval-running", mid.signal);
    mid.abort();
    await expect(pending).rejects.toMatchObject({ name: "AbortError" });
  });
});

describe("list", () => {
  it("pages 50 at a time, newest first, with an opaque cursor", async () => {
    ctl.reset("empty");
    ctl.seedCompleted(120);
    const seen: string[] = [];
    let cursor: string | undefined;
    const sizes: number[] = [];
    do {
      const page = await mockApi.listEvals(cursor);
      sizes.push(page.evals.length);
      seen.push(...page.evals.map((e) => e.id));
      const stamps = page.evals.map((e) => e.created_at);
      expect([...stamps].sort().reverse()).toEqual(stamps);
      cursor = page.next_cursor;
    } while (cursor);
    expect(sizes).toEqual([50, 50, 20]);
    expect(new Set(seen).size).toBe(120);
  });

  it("refuses a malformed cursor", async () => {
    await expectReason(mockApi.listEvals("not a cursor!"), 400, "invalid_eval_request");
  });
});

describe("comparison", () => {
  it("offers a usable demo on three different issues and remembers owner weights across selectors", async () => {
    const { evals } = await mockApi.listEvals();
    const completed = evals.filter((e) => e.status === "completed");
    expect(new Set(completed.map((e) => e.issue_iid)).size).toBe(3);
    const one = await mockApi.compareEvals({ ids: [completed[0].id] });
    expect(one).toMatchObject({
      eval_ids: [completed[0].id],
      quality: { n: 1, interval: null },
      cost_usd: { n: 0, mean: null, interval: null },
      composite: { weight_source: "default", scores: [0.6875, 0.875] },
    });
    expect(one.candidates[0]).toMatchObject({ pass_rate: 0.5, pass_interval: { lower: 0.09453, upper: 0.90547 }, n: 2, ungraded: 0 });
    const discovered = await mockApi.compareEvals({ fingerprint: one.fingerprint });
    expect(discovered.eval_ids).toEqual(expect.arrayContaining(completed.map((e) => e.id)));
    expect(discovered).toMatchObject({
      pass_rate_difference_status: "not assessed",
      quality: { n: 3, mean: 0.5, interval: { lower: 0.25, upper: 0.75 } },
    });
    await expectReason(mockApi.putEvalWeights({ quality: 0, cost: 0, active_time: 0 }), 400, "invalid_eval_request");
    await expectReason(mockApi.putEvalWeights({ quality: 1.001, cost: 0, active_time: 0 }), 400, "invalid_eval_request");
    await mockApi.putEvalWeights({ quality: 75.01, cost: 20, active_time: 0 });
    const saved = await mockApi.compareEvals({ fingerprint: one.fingerprint });
    expect(saved.composite).toMatchObject({
      weight_source: "saved",
      weights: { quality: 75.01, cost: 20, active_time: 0 },
      effective_weights: { quality: 1, cost: 0, active_time: 0 },
      dropped_terms: ["cost"],
      scores: [0.875, 0.75],
    });
  });

  it("keeps saved weights separate for each mock owner", async () => {
    const owner = state.session!;
    const selector = { ids: ["eval-completed"] };
    await mockApi.putEvalWeights({ quality: 60, cost: 0, active_time: 40 });
    try {
      state.session = { ...owner, id: "another-demo-owner" };
      const other = await mockApi.compareEvals(selector);
      expect(other.composite.weight_source).toBe("default");
    } finally {
      state.session = owner;
    }
    const original = await mockApi.compareEvals(selector);
    expect(original.composite.weights).toEqual({ quality: 60, cost: 0, active_time: 40 });
  });

  it("refuses a 51st explicit ID and a fingerprint that spans 51 owner rows", async () => {
    ctl.reset("empty");
    ctl.seedCompleted(51);
    const first = await mockApi.listEvals();
    const last = await mockApi.listEvals(first.next_cursor);
    expect([first.evals.length, last.evals.length]).toEqual([50, 1]);
    const ids = [...first.evals, ...last.evals].map((e) => e.id);
    await expect(mockApi.compareEvals({ ids })).rejects.toMatchObject({ status: 400, message: "provide up to 50 eval IDs or one SHA-256 fingerprint" });
    const subset = await mockApi.compareEvals({ ids: ids.slice(1) });
    expect(subset.eval_ids).toHaveLength(50);
    await expect(mockApi.compareEvals({ fingerprint: subset.fingerprint })).rejects.toMatchObject({
      status: 400,
      message: expect.stringContaining("fingerprint matches more than 50 evals, use explicit eval IDs"),
    });
  });
});

describe("create", () => {
  beforeEach(() => ctl.reset("empty"));

  it("inserts every trial row as not_started with no run, at revision 1", async () => {
    const view = await draft();
    expect(view).toMatchObject({ status: "draft", revision: 1, repo_id: "repo-uzi" });
    expect(view.trials?.map((t) => `${t.candidate}${t.ordinal}`)).toEqual(["a1", "b1", "a2", "b2"]);
    expect(view.trials?.every((t) => t.status === "not_started" && t.run_id === undefined)).toBe(true);
    expect(view.admission_summary).toMatchObject({
      max_trials: 4,
      trial_wall_seconds: 7200,
      has_repo_env: false,
      grading: { endpoint: "https://api.anthropic.com", max_runs: 4, max_pairwise_runs: 4, rubric_version: 1 },
    });
    expect(view.admission_summary.issue_digest).toMatch(/^[0-9a-f]{64}$/);
    expect(view.admission_summary.base_sha).toMatch(/^[0-9a-f]{40}$/);
    expect(view.admission_summary.grading?.cross_endpoint).toBeUndefined();
    // The draft is readable and listed.
    expect(await mockApi.getEval(view.id)).toEqual(view);
    expect((await mockApi.listEvals()).evals.map((e) => e.id)).toEqual([view.id]);
  });

  it("stores an explicit trial wall in the summary and refuses one outside 1800 to 21600", async () => {
    const view = await draft({ trial_wall_seconds: 18000 });
    expect(view.admission_summary.trial_wall_seconds).toBe(18000);
    const low = await expectReason(draft({ trial_wall_seconds: 1799 }), 400, "invalid_eval_request");
    expect(low.message).toBe("invalid_eval_request: trial_wall_seconds must be from 1800 to 21600 seconds");
    await expectReason(draft({ trial_wall_seconds: 21601 }), 400, "invalid_eval_request");
    expect((await draft({ trial_wall_seconds: 1800 })).admission_summary.trial_wall_seconds).toBe(1800);
  });

  it("treats a null trial wall like an omitted one and an explicit 7200 as a different request", async () => {
    const omitted = createBody();
    const first = await mockApi.createEval(omitted);
    const replay = await mockApi.createEval({ ...omitted, trial_wall_seconds: null as unknown as undefined });
    expect(replay.id).toBe(first.id);
    await expectReason(mockApi.createEval({ ...omitted, trial_wall_seconds: 7200 }), 409, "eval_idempotency_conflict");
    const other = createBody({ trial_wall_seconds: 3600 });
    await mockApi.createEval(other);
    await expectReason(mockApi.createEval({ ...other, trial_wall_seconds: 3601 }), 409, "eval_idempotency_conflict");
    // The server checks bounds only after the replay: an out-of-range wall under a used key is a conflict.
    await expectReason(mockApi.createEval({ ...other, trial_wall_seconds: 99999 }), 409, "eval_idempotency_conflict");
  });

  it("refuses a non-integer or out-of-int64 trial wall at decode, even under an existing key", async () => {
    const existing = createBody();
    await mockApi.createEval(existing);
    for (const bad of [1800.5, 1e20, "1800"]) {
      const err = await refusal(mockApi.createEval({ ...existing, trial_wall_seconds: bad as unknown as number }));
      expect({ status: err.status, body: err.body }).toEqual({ status: 400, body: { error: "invalid eval request body" } });
    }
  });

  it("discloses both grading endpoints and doubles the runs with a cross reviewer", async () => {
    const view = await draft({ cross_reviewer: { harness: "", model: "gpt-5.5" } });
    expect(view.admission_summary.grading).toMatchObject({
      endpoint: "https://api.anthropic.com",
      cross_endpoint: "https://api.openai.com",
      cross_reviewer: { harness: "codex", model: "gpt-5.5" },
      max_runs: 8,
      max_pairwise_runs: 8,
    });
  });

  it("reports an unknown estimate as null for an organization-funded provider", async () => {
    const view = await draft({
      candidates: [
        { label: "a", harness: "claude", model: "claude-opus-4-7", trials: 1, provider_id: "prov-1" },
        { label: "b", harness: "codex", model: "gpt-5.5", trials: 1 },
      ],
    });
    expect(view.admission_summary.estimated_spend_usd).toBeNull();
    expect((await draft()).admission_summary.estimated_spend_usd).toEqual(expect.any(Number));
  });

  it("refuses a candidate provider from the opposite harness and creates no draft", async () => {
    const spy = vi.spyOn(providersApi, "listProviders").mockResolvedValue({
      enabled: true,
      allowed_base_urls: [],
      providers: [
        { id: "prov-claude", name: "Team Anthropic", engine: "claude", retired: false },
        { id: "prov-codex", name: "Team OpenAI", engine: "codex", retired: false },
      ] as ProviderDTO[],
    });
    try {
      const err = await expectReason(
        mockApi.createEval(
          createBody({
            candidates: [
              { label: "a", harness: "claude", model: "claude-opus-4-7", trials: 1, provider_id: "prov-codex" },
              { label: "b", harness: "codex", model: "gpt-5.5", trials: 1 },
            ],
          }),
        ),
        400,
        "invalid_eval_request",
      );
      expect(err.message).toBe("invalid_eval_request: provider and candidate harness differ");
      expect((await mockApi.listEvals()).evals).toEqual([]);
    } finally {
      spy.mockRestore();
    }
  });

  it.each([
    ["a missing lead reviewer", { lead_reviewer: undefined }],
    ["one candidate", { candidates: [{ label: "a", harness: "claude", model: "m", trials: 2 }] }],
    ["a trial count of 0", { candidates: [{ label: "a", harness: "claude", model: "m", trials: 0 }, { label: "b", harness: "codex", model: "m", trials: 1 }] }],
    ["a trial count of 4", { candidates: [{ label: "a", harness: "claude", model: "m", trials: 4 }, { label: "b", harness: "codex", model: "m", trials: 1 }] }],
    ["duplicate labels", { candidates: [{ label: "a", harness: "claude", model: "m", trials: 1 }, { label: "a", harness: "codex", model: "m", trials: 1 }] }],
    ["an unknown label", { candidates: [{ label: "c", harness: "claude", model: "m", trials: 1 }, { label: "b", harness: "codex", model: "m", trials: 1 }] }],
    ["an inherit reviewer model", { lead_reviewer: { harness: "claude", model: "inherit" } }],
    ["a cross reviewer on the lead's harness", { cross_reviewer: { harness: "claude", model: "m" } }],
    ["a bad publish value", { publish: "remote" as never }],
    ["a short base sha", { base_sha: "abc123" }],
    ["a blank idempotency key", { idempotency_key: "  " }],
    ["a negative spend threshold", { spend_threshold_usd: -1 }],
  ])("refuses %s as invalid_eval_request", async (_name, over) => {
    await expectReason(mockApi.createEval(createBody(over as Partial<EvalCreateRequest>)), 400, "invalid_eval_request");
  });

  it("answers an unknown repo 404 and a closed issue 409", async () => {
    await expectReason(mockApi.createEval(createBody({ repo_id: "repo-nope" })), 404, "eval_resource_not_found");
    ctl.setIssueClosed("repo-uzi", 777);
    await expectReason(mockApi.createEval(createBody({ issue_iid: 777 })), 409, "issue_not_open");
  });

  it("replays the same key and body to the same eval, even once it is no longer a draft", async () => {
    const body = createBody();
    const first = await mockApi.createEval(body);
    expect((await mockApi.createEval({ ...body })).id).toBe(first.id);
    await confirmAt(first);
    const replay = await mockApi.createEval({ ...body });
    expect(replay.id).toBe(first.id);
    expect(replay.status).toBe("running");
    expect(await mockApi.listEvals().then((p) => p.evals.length)).toBe(1);
  });

  it("refuses the same key with a different body", async () => {
    const body = createBody();
    await mockApi.createEval(body);
    await expectReason(mockApi.createEval({ ...body, issue_iid: body.issue_iid + 1 }), 409, "eval_idempotency_conflict");
    await expectReason(
      mockApi.createEval({ ...body, candidates: [{ ...body.candidates[0], trials: 3 }, body.candidates[1]] }),
      409,
      "eval_idempotency_conflict",
    );
  });

  it("refuses a third non-terminal eval until one finishes", async () => {
    const one = await draft();
    await draft();
    const err = await expectReason(mockApi.createEval(createBody()), 400, "invalid_eval_request");
    expect(err.message).toBe("invalid_eval_request: owner already has two non-terminal evals");
    await mockApi.cancelEval(one.id);
    await expect(draft()).resolves.toMatchObject({ status: "draft" });
  });
});

describe("publication resolution", () => {
  beforeEach(() => ctl.reset("empty"));

  it("lets the repository policy decide when publish is omitted", async () => {
    const open = await draft({ repo_id: "repo-uzi" });
    expect(open.admission_summary.publication).toMatchObject({
      mode: "draft_pr",
      repository: "vtmocanu/uzi",
      max_drafts: 4,
      target_ref: "refs/heads/main",
      implicit_base: true,
      policy_revision: 0,
    });
    expect(open.admission_summary.publication?.reason).toBeUndefined();
    const optedOut = await draft({ repo_id: "repo-atlas" });
    expect(optedOut.admission_summary.publication).toMatchObject({
      mode: "local",
      reason: "repository_opted_out",
      policy_revision: 2,
      max_drafts: 0,
    });
  });

  it("honours an explicit local request, and an explicit draft-pr over an opted-out repo", async () => {
    const local = await draft({ repo_id: "repo-uzi", publish: "local" });
    expect(local.admission_summary.publication).toMatchObject({ mode: "local", reason: "local_requested" });
    const forced = await draft({ repo_id: "repo-atlas", publish: "draft-pr", base_sha: "b".repeat(40) });
    expect(forced.admission_summary.publication).toMatchObject({
      mode: "draft_pr",
      base_sha: "b".repeat(40),
      implicit_base: false,
      expected_check_pairs: [{ app_id: 15368, name: "build" }],
    });
    expect(forced.admission_summary.base_sha).toBe("b".repeat(40));
  });
});

describe("confirm", () => {
  beforeEach(() => ctl.reset("empty"));

  it("refuses a stale revision first: nothing is admitted and the draft stays a draft", async () => {
    const view = await draft();
    // Everything else is also wrong: no consent, a closed issue and a pending teardown.
    ctl.setIssueClosed(view.repo_id, view.issue_iid);
    ctl.setTeardownPending(view.id);
    const err = await expectReason(
      mockApi.confirmEval(view.id, { revision: view.revision + 1, confirm_grading: false, confirm_cross_grading: false }),
      409,
      "eval_revision_conflict",
    );
    expect(err.body).toEqual({ error: "eval revision no longer matches", reason: "eval_revision_conflict" });
    const after = await mockApi.getEval(view.id);
    expect(after.status).toBe("draft");
    expect(after.revision).toBe(view.revision);
    expect(after.trials?.every((t) => t.run_id === undefined && t.status === "not_started")).toBe(true);
  });

  it("refuses a non-positive revision before it looks the eval up", async () => {
    for (const id of ["eval-foreign", "00000000-0000-4000-8000-00000000dead", "eval-running"]) {
      await expectReason(mockApi.confirmEval(id, { revision: 0, ...ALL_CONSENT }), 400, "invalid_eval_request");
    }
  });

  it("checks teardown, then the issue, before consent", async () => {
    const view = await draft();
    ctl.setTeardownPending(view.id);
    ctl.setIssueClosed(view.repo_id, view.issue_iid);
    const noConsent = { revision: view.revision, confirm_grading: false, confirm_cross_grading: false };
    await expectReason(mockApi.confirmEval(view.id, noConsent), 409, "holdout_teardown_pending");
    ctl.setTeardownPending(view.id, false);
    await expectReason(mockApi.confirmEval(view.id, noConsent), 409, "issue_not_open");
    ctl.setIssueClosed(view.repo_id, view.issue_iid, false);
    await expectReason(mockApi.confirmEval(view.id, noConsent), 400, "invalid_eval_request");
  });

  it("requires each grading consent the draft discloses", async () => {
    const view = await draft({ cross_reviewer: { harness: "codex", model: "gpt-5.5" } });
    const at = (consent: object) => mockApi.confirmEval(view.id, { revision: view.revision, ...consent } as never);
    const missing = await expectReason(
      at({ confirm_grading: false, confirm_cross_grading: true, confirm_pairwise_grading: true }),
      400,
      "invalid_eval_request",
    );
    expect(missing.message).toContain("confirm_grading is required");
    expect((await refusal(at({ confirm_grading: true, confirm_cross_grading: false, confirm_pairwise_grading: true }))).message).toContain(
      "confirm_cross_grading is required",
    );
    expect((await refusal(at({ confirm_grading: true, confirm_cross_grading: true, confirm_pairwise_grading: false }))).message).toContain(
      "confirm_pairwise_grading is required",
    );
    expect((await mockApi.getEval(view.id)).status).toBe("draft");
    await expect(at({ confirm_grading: true, confirm_cross_grading: true, confirm_pairwise_grading: true })).resolves.toMatchObject({
      status: "running",
    });
  });

  it("starts the eval and admits exactly one trial: the first by ordinal then label", async () => {
    const view = await draft();
    const running = await confirmAt(view);
    expect(running.status).toBe("running");
    expect(running.revision).toBe(view.revision);
    const started = running.trials?.filter((t) => t.run_id !== undefined) ?? [];
    expect(started.map((t) => `${t.candidate}${t.ordinal}`)).toEqual(["a1"]);
    expect(started[0].status).toBe("running");
    expect(running.trials?.filter((t) => t.status === "not_started")).toHaveLength(3);
  });

  it("returns an already-confirmed eval unchanged", async () => {
    const view = await draft();
    const running = await confirmAt(view);
    expect(await confirmAt(running)).toEqual(running);
  });

  it("answers 409 with the refreshed draft when the draft-PR target moved, at the new target's head", async () => {
    const view = await draft();
    ctl.changeDraftPrTarget(view.id, { targetRef: "refs/heads/release", headSha: "d".repeat(40) });
    const err = await refusal(confirmAt(view));
    expect(err.status).toBe(409);
    const body = err.body as EvalView & { error: string; reason?: string };
    expect(body.error).toMatch(/publication admission changed/);
    expect(body.reason).toBeUndefined();
    expect(body).toMatchObject({ id: view.id, status: "draft", revision: view.revision + 1 });
    expect(body.admission_summary.base_sha).toBe("d".repeat(40));
    expect(body.admission_summary.publication?.base_sha).toBe("d".repeat(40));
    expect(body.trials?.every((t) => t.run_id === undefined)).toBe(true);
    expect((await mockApi.getEval(view.id)).revision).toBe(view.revision + 1);
    // The old revision is now stale; the refreshed one confirms.
    await expectReason(confirmAt(view), 409, "eval_revision_conflict");
    await expect(confirmAt(body)).resolves.toMatchObject({ status: "running" });
  });

  it("does not refresh or move the base when the same target's head advances", async () => {
    const view = await draft();
    ctl.changeDraftPrTarget(view.id, { headSha: "d".repeat(40) });
    const running = await confirmAt(view);
    expect(running).toMatchObject({ status: "running", revision: view.revision });
    expect(running.admission_summary.base_sha).toBe(view.admission_summary.base_sha);
    expect(running.admission_summary.publication?.base_sha).toBe(view.admission_summary.base_sha);
  });

  it("moves the base when the repository path changes, and not for an explicit base", async () => {
    const implicit = await draft();
    ctl.changeDraftPrTarget(implicit.id, { repository: "vtmocanu/uzi-renamed", headSha: "d".repeat(40) });
    const body = (await refusal(confirmAt(implicit))).body as EvalView;
    expect(body.admission_summary.publication?.repository).toBe("vtmocanu/uzi-renamed");
    expect(body.admission_summary.base_sha).toBe("d".repeat(40));

    const pinned = await draft({ base_sha: "9".repeat(40) });
    ctl.changeDraftPrTarget(pinned.id, { targetRef: "refs/heads/release", headSha: "d".repeat(40) });
    const refreshed = (await refusal(confirmAt(pinned))).body as EvalView;
    expect(refreshed.admission_summary.publication?.target_ref).toBe("refs/heads/release");
    expect(refreshed.admission_summary.base_sha).toBe("9".repeat(40));
  });

  it("confirms with a zero spend threshold but admits no trial: every trial records spend_threshold", async () => {
    const view = await draft({ spend_threshold_usd: 0 });
    const confirmed = await confirmAt(view);
    expect(confirmed.status).toBe("grading");
    expect(confirmed.trials?.every((t) => t.run_id === undefined && t.failure_reason === "spend_threshold")).toBe(true);
    // A positive threshold no finalized cost has reached yet admits the first trial as usual.
    const funded = await confirmAt(await draft({ spend_threshold_usd: 5 }));
    expect(funded.trials?.filter((t) => t.run_id !== undefined)).toHaveLength(1);
  });

  it("refreshes for a moved target ref without touching the base", async () => {
    const view = await draft();
    ctl.changeDraftPrTarget(view.id, { targetRef: "refs/heads/release" });
    const err = await refusal(confirmAt(view));
    const body = err.body as EvalView;
    expect(body.revision).toBe(view.revision + 1);
    expect(body.admission_summary.publication?.target_ref).toBe("refs/heads/release");
    expect(body.admission_summary.base_sha).toBe(view.admission_summary.base_sha);
  });

  it("refreshes when the repository's publication policy changed after the draft", async () => {
    const view = await draft({ repo_id: "repo-uzi" });
    const policy = await mockApi.getEvalPublicationPolicy("repo-uzi");
    await mockApi.putEvalPublicationPolicy("repo-uzi", { revision: policy.revision, draft_pr_enabled: false });
    const err = await refusal(confirmAt(view));
    const body = err.body as EvalView;
    expect(err.status).toBe(409);
    expect(body.admission_summary.publication).toMatchObject({ mode: "local", reason: "repository_opted_out", policy_revision: 1 });
  });
});

describe("serial trial admission", () => {
  beforeEach(() => ctl.reset("empty"));

  it("stops new admissions when finalized usage exactly reaches the spend threshold", async () => {
    const view = await draft({ spend_threshold_usd: 2 });
    await confirmAt(view);
    ctl.finishTrialRun(view.id, "a", 1);
    ctl.tick(view.id);
    expect((await mockApi.getEval(view.id)).status).toBe("running");
    ctl.finalizeUsage(view.id, "a", 1, { costUsd: 2 });
    ctl.tick(view.id);
    const stopped = await mockApi.getEval(view.id);
    expect(stopped.status).toBe("grading");
    expect(stopped.trials?.filter((trial) => trial.run_id)).toHaveLength(1);
    expect(stopped.trials?.filter((trial) => !trial.run_id)).toHaveLength(3);
    expect(stopped.trials?.filter((trial) => !trial.run_id).map((trial) => trial.failure_reason))
      .toEqual(["spend_threshold", "spend_threshold", "spend_threshold"]);
  });

  it("admits the next trial only once the previous run finished and its usage settled", async () => {
    const view = await draft();
    await confirmAt(view);
    const admitted = async () =>
      ((await mockApi.getEval(view.id)).trials ?? []).filter((t) => t.run_id !== undefined).map((t) => `${t.candidate}${t.ordinal}`);

    ctl.tick(view.id);
    expect(await admitted()).toEqual(["a1"]);

    ctl.finishTrialRun(view.id, "a", 1);
    ctl.tick(view.id);
    expect(await admitted()).toEqual(["a1"]); // run is terminal but its usage is not final

    ctl.finalizeUsage(view.id, "a", 1);
    ctl.tick(view.id);
    expect(await admitted()).toEqual(["a1", "b1"]);

    // The failed trial's run is terminal too; its usage still gates the next admission.
    ctl.finishTrialRun(view.id, "b", 1, "failed");
    ctl.tick(view.id);
    expect(await admitted()).toEqual(["a1", "b1"]);
    ctl.finalizeUsage(view.id, "b", 1, { costUsd: 0.5 });
    for (const [label, ordinal] of [["a", 2], ["b", 2]] as const) {
      ctl.tick(view.id);
      ctl.finishTrialRun(view.id, label, ordinal);
      ctl.finalizeUsage(view.id, label, ordinal);
    }
    expect(await admitted()).toEqual(["a1", "b1", "a2", "b2"]);
    expect((await mockApi.getEval(view.id)).status).toBe("running");
    ctl.tick(view.id);
    const done = await mockApi.getEval(view.id);
    expect(done.status).toBe("completed");
    expect(done.finished_at).toBeTruthy();
    const b1 = done.trials?.find((t) => t.candidate === "b" && t.ordinal === 1);
    expect(b1).toMatchObject({ status: "failed", failure_reason: "eval_trial_failed", cost_usd: 0.5 });
  });

  it("does nothing for an eval that is not running", async () => {
    const view = await draft();
    ctl.tick(view.id);
    expect((await mockApi.getEval(view.id)).trials?.some((t) => t.run_id !== undefined)).toBe(false);
  });
});

describe("cancel and delete", () => {
  beforeEach(() => ctl.reset("fixtures"));

  it("cancels a draft and a running eval, and returns a terminal one's view unchanged", async () => {
    const created = await draft();
    for (const id of [created.id, "eval-running"]) {
      const view = await mockApi.cancelEval(id);
      expect(view.status).toBe("cancelled");
      expect(view.finished_at).toBeTruthy();
    }
    // control.go treats completed, failed and cancelled as success: 200 with the current view.
    for (const id of ["eval-completed", "eval-cancelled", "eval-failed"]) {
      const before = await mockApi.getEval(id);
      await expect(mockApi.cancelEval(id)).resolves.toEqual(before);
      expect(await mockApi.getEval(id)).toEqual(before);
    }
    const running = await mockApi.getEval("eval-running");
    expect(running.trials?.find((t) => t.run_id)?.status).toBe("cancelled");
    expect(running.trials?.filter((t) => t.status === "not_started").every((t) => t.failure_reason === "cancelled")).toBe(true);
  });

  it("answers an injected cancel conflict once with 409 eval_state_conflict, after the owner lookup", async () => {
    ctl.failNextCancelWithConflict();
    await expectReason(mockApi.cancelEval("eval-foreign"), 404, "eval_resource_not_found");
    await expectReason(mockApi.cancelEval("eval-running"), 409, "eval_state_conflict");
    expect((await mockApi.getEval("eval-running")).status).toBe("running");
    await expect(mockApi.cancelEval("eval-running")).resolves.toMatchObject({ status: "cancelled" });
  });

  it("deletes a draft or a terminal eval and refuses an active one", async () => {
    await expectReason(mockApi.deleteEval("eval-running"), 409, "eval_state_conflict");
    const created = await draft();
    for (const id of [created.id, "eval-completed", "eval-cancelled", "eval-failed"]) {
      await expect(mockApi.deleteEval(id)).resolves.toBeUndefined();
      await expectReason(mockApi.getEval(id), 404, "eval_resource_not_found");
    }
  });

  it("refuses deletion while holdout teardown is pending, then allows it", async () => {
    const { id } = await draft();
    ctl.setTeardownPending(id);
    await expectReason(mockApi.deleteEval(id), 409, "holdout_teardown_pending");
    expect((await mockApi.getEval(id)).status).toBe("draft");
    ctl.setTeardownPending(id, false);
    await expect(mockApi.deleteEval(id)).resolves.toBeUndefined();
  });
});

describe("holdout", () => {
  beforeEach(() => ctl.reset("empty"));

  it("refuses upload, verify and confirm of an attached holdout while holdouts are disabled", async () => {
    const view = await draft();
    await expectReason(mockApi.putEvalHoldout(view.id, manifest()), 503, "holdouts_disabled");
    await expectReason(mockApi.verifyEvalHoldout(view.id), 503, "holdouts_disabled");
    await expectReason(mockApi.getEvalHoldout(view.id), 404, "eval_resource_not_found");
    // An unattached draft confirms normally while holdouts are disabled.
    await expect(confirmAt(view)).resolves.toMatchObject({ status: "running" });
  });

  it("blocks a draft that already has a holdout when holdouts are then disabled", async () => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    const put = await mockApi.putEvalHoldout(view.id, manifest());
    ctl.setHoldoutsEnabled(false);
    // Existing evidence stays readable.
    await expect(mockApi.getEvalHoldout(view.id)).resolves.toMatchObject({ verification: "unverified", version: 1 });
    await expectReason(confirmAt({ ...view, revision: put.revision }), 409, "holdouts_disabled");
  });

  it("attaches a bundle: new version, revision bump, unverified metadata, never the bundle", async () => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    const put = await mockApi.putEvalHoldout(view.id, manifest(IMAGE_A, { assertion: "pkg.Test" }));
    expect(put).toMatchObject({
      version: 1,
      revision: view.revision + 1,
      image_digest: IMAGE_A,
      base_sha: view.admission_summary.base_sha,
      verification: "unverified",
    });
    expect(put.bundle_digest).toMatch(/^[0-9a-f]{64}$/);
    expect(put.attempt_id).toBeUndefined();
    expect(JSON.stringify(put)).not.toContain("pkg.Test");
    const got = await mockApi.getEvalHoldout(view.id);
    expect(JSON.stringify(got)).not.toContain("pkg.Test");
    expect(Object.keys(put).sort()).toEqual(["base_sha", "bundle_digest", "image_digest", "revision", "verification", "version"]);
    expect(got).toEqual(put);
    expect((await mockApi.getEval(view.id)).revision).toBe(put.revision);

    const replaced = await mockApi.putEvalHoldout(view.id, manifest(IMAGE_A, { assertion: "pkg.Other" }));
    expect(replaced).toMatchObject({ version: 2, revision: put.revision + 1 });
    expect(replaced.bundle_digest).not.toBe(put.bundle_digest);
  });

  it("refuses a bad manifest, an oversize file and an image that is not approved", async () => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    await expectReason(mockApi.putEvalHoldout(view.id, new File(["{nope"], "h.json")), 400, "holdout_invalid_json");
    await expectReason(mockApi.putEvalHoldout(view.id, manifest("sha256:short")), 400, "holdout_invalid_image_digest");
    await expectReason(
      mockApi.putEvalHoldout(view.id, new File([new Uint8Array(2 * 1024 * 1024 + 1)], "big.json")),
      413,
      "holdout_too_large",
    );
    await expectReason(mockApi.putEvalHoldout(view.id, manifest(IMAGE_UNLISTED)), 409, "holdout_image_not_allowed");
    expect((await mockApi.getEval(view.id)).revision).toBe(view.revision);
  });

  it("allows holdout writes only on a draft", async () => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    await confirmAt(view);
    await expectReason(mockApi.putEvalHoldout(view.id, manifest()), 409, "eval_state_conflict");
    await expectReason(mockApi.verifyEvalHoldout(view.id), 409, "eval_state_conflict");
    ctl.setTeardownPending(view.id);
  });

  it("refuses verification when hosting is off, before the holdout is looked up", async () => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    await mockApi.putEvalHoldout(view.id, manifest());
    ctl.setHostingEnabled(false);
    await expectReason(mockApi.verifyEvalHoldout(view.id), 503, "holdout_verifier_unavailable");
    ctl.setHostingEnabled(true);
    await expect(mockApi.verifyEvalHoldout(view.id)).resolves.toMatchObject({ verification: "pending" });
  });

  it("starts a pending attempt without a revision bump, reuses it, and follows it by id", async () => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    const put = await mockApi.putEvalHoldout(view.id, manifest());
    const verify = await mockApi.verifyEvalHoldout(view.id);
    expect(verify).toMatchObject({ verification: "pending", revision: put.revision, version: 1 });
    expect(verify.attempt_id).toMatch(/^[0-9a-f-]{36}$/);
    expect((await mockApi.getEval(view.id)).revision).toBe(put.revision);
    expect(await mockApi.verifyEvalHoldout(view.id)).toEqual(verify);

    expect(await mockApi.getEvalHoldout(view.id)).toMatchObject({ attempt_id: verify.attempt_id, verification: "pending" });
    expect(await mockApi.getEvalHoldout(view.id, verify.attempt_id)).toEqual(await mockApi.getEvalHoldout(view.id));

    ctl.completeVerification(view.id, "red", "x");
    expect(await mockApi.getEvalHoldout(view.id, verify.attempt_id)).toMatchObject({
      verification: "red",
      reason: "x",
      elapsed_ms: 12000,
      revision: put.revision,
    });
  });

  it("answers ?attempt= 404 for an unknown, malformed, pruned or superseded attempt", async () => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    await mockApi.putEvalHoldout(view.id, manifest());
    const verify = await mockApi.verifyEvalHoldout(view.id);
    const attempt = verify.attempt_id as string;

    await expectReason(mockApi.getEvalHoldout(view.id, "00000000-0000-4000-8000-000000000bad"), 404, "eval_resource_not_found");
    const malformed = await refusal(mockApi.getEvalHoldout(view.id, "not-a-uuid"));
    expect(malformed.status).toBe(400);

    // SYNTHETIC: the attempt row vanishes with no revision change; the plain read falls back to unverified.
    const revision = (await mockApi.getEval(view.id)).revision;
    ctl.pruneAttemptSynthetic(view.id, attempt);
    await expectReason(mockApi.getEvalHoldout(view.id, attempt), 404, "eval_resource_not_found");
    expect((await mockApi.getEval(view.id)).revision).toBe(revision);
    expect(await mockApi.getEvalHoldout(view.id)).toMatchObject({ verification: "unverified", version: 1 });

    // A real supersession: a new bundle version makes the old version's attempts unreachable.
    const second = await mockApi.verifyEvalHoldout(view.id);
    await mockApi.putEvalHoldout(view.id, manifest(IMAGE_A, { assertion: "pkg.Second" }));
    await expectReason(mockApi.getEvalHoldout(view.id, second.attempt_id), 404, "eval_resource_not_found");
  });

  it("caps verification attempts per bundle version at three", async () => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    await mockApi.putEvalHoldout(view.id, manifest());
    for (let i = 0; i < 3; i++) {
      await mockApi.verifyEvalHoldout(view.id);
      ctl.completeVerification(view.id, "green");
    }
    await expectReason(mockApi.verifyEvalHoldout(view.id), 409, "holdout_verification_attempts_exhausted");
    // A replacement bundle starts a fresh count.
    await mockApi.putEvalHoldout(view.id, manifest(IMAGE_A, { assertion: "pkg.Second" }));
    await expect(mockApi.verifyEvalHoldout(view.id)).resolves.toMatchObject({ verification: "pending" });
  });

  it("confirms only after a red receipt: pending and green do not authorize a start", async () => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    const put = await mockApi.putEvalHoldout(view.id, manifest());
    const at = { ...view, revision: put.revision };
    await expectReason(confirmAt(at), 409, "holdout_verification_required");

    await mockApi.verifyEvalHoldout(view.id);
    const err = await expectReason(confirmAt(at), 409, "holdout_verification_required");
    expect(err.message).toMatch(/verify that the attached holdout fails/);
    // The failed confirm and the verify request changed nothing.
    expect((await mockApi.getEval(view.id)).revision).toBe(put.revision);

    ctl.completeVerification(view.id, "green");
    await expectReason(confirmAt(at), 409, "holdout_verification_required");
    await mockApi.verifyEvalHoldout(view.id);
    ctl.completeVerification(view.id, "ungradable", "timeout");
    await expectReason(confirmAt(at), 409, "holdout_verification_required");

    await mockApi.verifyEvalHoldout(view.id);
    ctl.completeVerification(view.id, "red");
    const running = await confirmAt(at);
    expect(running.status).toBe("running");
    expect(running.trials?.filter((t) => t.run_id !== undefined)).toHaveLength(1);
  });

  it("counts only the latest attempt: an earlier red does not admit while a newer attempt is open", async () => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    const put = await mockApi.putEvalHoldout(view.id, manifest());
    const at = { ...view, revision: put.revision };
    await mockApi.verifyEvalHoldout(view.id);
    ctl.completeVerification(view.id, "red");
    // Another client verifies again: the newer attempt is pending on the same bundle version.
    const newer = await mockApi.verifyEvalHoldout(view.id);
    expect(newer.verification).toBe("pending");
    await expectReason(confirmAt(at), 409, "holdout_verification_required");
    const after = await mockApi.getEval(view.id);
    expect(after.status).toBe("draft");
    expect(after.trials?.every((t) => t.run_id === undefined)).toBe(true);
    // A newer attempt that finishes green does not fall back to the earlier red either.
    ctl.completeVerification(view.id, "green");
    await expectReason(confirmAt(at), 409, "holdout_verification_required");
  });

  it("voids a red receipt when holdouts are toggled, and when the image is removed or re-added", async () => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    const put = await mockApi.putEvalHoldout(view.id, manifest());
    const at = { ...view, revision: put.revision };
    const verifyRed = async () => {
      await mockApi.verifyEvalHoldout(view.id);
      ctl.completeVerification(view.id, "red");
    };

    await verifyRed();
    ctl.setHoldoutsEnabled(false);
    await expectReason(confirmAt(at), 409, "holdouts_disabled");
    ctl.setHoldoutsEnabled(true);
    await expectReason(confirmAt(at), 409, "holdout_verification_required");

    await verifyRed();
    await mockApi.adminDeleteHoldoutImage(IMAGE_A);
    await expectReason(confirmAt(at), 409, "holdout_image_not_allowed");
    await mockApi.adminPutHoldoutImage(IMAGE_A);
    await expectReason(confirmAt(at), 409, "holdout_verification_required");

    await verifyRed();
    await expect(confirmAt(at)).resolves.toMatchObject({ status: "running" });
  });

  it("voids the receipt and drops the bundle when the draft-PR base moves", async () => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    const put = await mockApi.putEvalHoldout(view.id, manifest());
    await mockApi.verifyEvalHoldout(view.id);
    ctl.completeVerification(view.id, "red");

    ctl.changeDraftPrTarget(view.id, { targetRef: "refs/heads/release", headSha: "e".repeat(40) });
    const refreshed = (await refusal(confirmAt({ ...view, revision: put.revision }))).body as EvalView;
    expect(refreshed.revision).toBe(put.revision + 1);

    await expectReason(confirmAt(refreshed), 409, "holdout_reupload_required");
    await expectReason(mockApi.verifyEvalHoldout(view.id), 409, "holdout_reupload_required");
    // Uploading again binds the new base and bumps the revision once more.
    const again = await mockApi.putEvalHoldout(view.id, manifest(IMAGE_A, { assertion: "pkg.Second" }));
    expect(again).toMatchObject({ base_sha: "e".repeat(40), revision: refreshed.revision + 1 });
    await mockApi.verifyEvalHoldout(view.id);
    ctl.completeVerification(view.id, "red");
    await expect(mockApi.confirmEval(view.id, { revision: again.revision, ...ALL_CONSENT })).resolves.toMatchObject({ status: "running" });
  });

  it("moves the revision when another client uploads, so a confirm at the old revision conflicts", async () => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    ctl.putHoldoutFromAnotherClient(view.id);
    expect((await mockApi.getEval(view.id)).revision).toBe(view.revision + 1);
    await expectReason(confirmAt(view), 409, "eval_revision_conflict");
    expect(await mockApi.getEvalHoldout(view.id)).toMatchObject({ version: 1, revision: view.revision + 1 });
  });

  it("refuses upload, verify and confirm while teardown is pending", async () => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    ctl.setTeardownPending(view.id);
    await expectReason(mockApi.putEvalHoldout(view.id, manifest()), 409, "holdout_teardown_pending");
    await expectReason(mockApi.verifyEvalHoldout(view.id), 409, "holdout_teardown_pending");
    await expectReason(confirmAt(view), 409, "holdout_teardown_pending");
  });
});

describe("publication policy", () => {
  beforeEach(() => ctl.reset("fixtures"));

  it("reads a default for a repo with no policy and 404s an unknown repo", async () => {
    expect(await mockApi.getEvalPublicationPolicy("repo-uzi")).toEqual({
      repo_id: "repo-uzi",
      revision: 0,
      draft_pr_enabled: true,
      expected_checks: [],
    });
    expect(await mockApi.getEvalPublicationPolicy("repo-atlas")).toMatchObject({ revision: 2, draft_pr_enabled: false });
    await expectReason(mockApi.getEvalPublicationPolicy("repo-nope"), 404, "eval_resource_not_found");
  });

  it("requires the matching revision, bumps it, and keeps, replaces or clears the checks", async () => {
    const first = await mockApi.putEvalPublicationPolicy("repo-uzi", {
      revision: 0,
      draft_pr_enabled: false,
      expected_checks: [{ app_id: 9, name: "z" }, { app_id: 2, name: "build" }],
    });
    expect(first).toEqual({
      repo_id: "repo-uzi",
      revision: 1,
      draft_pr_enabled: false,
      expected_checks: [{ app_id: 2, name: "build" }, { app_id: 9, name: "z" }],
    });
    await expectReason(
      mockApi.putEvalPublicationPolicy("repo-uzi", { revision: 0, draft_pr_enabled: true }),
      409,
      "eval_publication_policy_conflict",
    );
    // Omitted checks are kept.
    const kept = await mockApi.putEvalPublicationPolicy("repo-uzi", { revision: 1, draft_pr_enabled: true });
    expect(kept).toMatchObject({ revision: 2, draft_pr_enabled: true, expected_checks: first.expected_checks });
    // An empty list clears them.
    const cleared = await mockApi.putEvalPublicationPolicy("repo-uzi", { revision: 2, draft_pr_enabled: true, expected_checks: [] });
    expect(cleared).toMatchObject({ revision: 3, expected_checks: [] });
    expect(await mockApi.getEvalPublicationPolicy("repo-uzi")).toEqual(cleared);
  });

  it("refuses more than 16 checks, duplicates and malformed checks", async () => {
    const many = Array.from({ length: 17 }, (_, i) => ({ app_id: i + 1, name: "c" }));
    await expectReason(mockApi.putEvalPublicationPolicy("repo-uzi", { revision: 0, draft_pr_enabled: true, expected_checks: many }), 400, "invalid_eval_request");
    await expectReason(
      mockApi.putEvalPublicationPolicy("repo-uzi", { revision: 0, draft_pr_enabled: true, expected_checks: [{ app_id: 1, name: "x" }, { app_id: 1, name: "x" }] }),
      400,
      "invalid_eval_request",
    );
    await expectReason(
      mockApi.putEvalPublicationPolicy("repo-uzi", { revision: 0, draft_pr_enabled: true, expected_checks: [{ app_id: 0, name: "x" }] }),
      400,
      "invalid_eval_request",
    );
    await expectReason(
      mockApi.putEvalPublicationPolicy("repo-uzi", { revision: 0, draft_pr_enabled: true, expected_checks: [{ app_id: 1, name: "  " }] }),
      400,
      "invalid_eval_request",
    );
    // Exactly 16 is allowed.
    await expect(
      mockApi.putEvalPublicationPolicy("repo-uzi", { revision: 0, draft_pr_enabled: true, expected_checks: many.slice(0, 16) }),
    ).resolves.toMatchObject({ revision: 1 });
  });

  it("requires the revision and the enabled flag", async () => {
    await expectReason(mockApi.putEvalPublicationPolicy("repo-uzi", {} as never), 400, "invalid_eval_request");
  });
});

describe("admin holdout images", () => {
  beforeEach(() => ctl.reset("fixtures"));

  it("lists, adds and removes approved digests, idempotently", async () => {
    const before = (await mockApi.adminListHoldoutImages()).digests;
    expect(before.length).toBeGreaterThan(0);
    expect([...before].sort()).toEqual(before);
    expect(before).toContain(IMAGE_A);

    await mockApi.adminPutHoldoutImage(IMAGE_UNLISTED);
    await mockApi.adminPutHoldoutImage(IMAGE_UNLISTED);
    expect((await mockApi.adminListHoldoutImages()).digests).toEqual([...before, IMAGE_UNLISTED].sort());

    await mockApi.adminDeleteHoldoutImage(IMAGE_UNLISTED);
    await mockApi.adminDeleteHoldoutImage(IMAGE_UNLISTED);
    expect((await mockApi.adminListHoldoutImages()).digests).toEqual(before);
  });

  it("makes an owner's upload of a newly approved image succeed", async () => {
    ctl.reset("empty");
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    await expectReason(mockApi.putEvalHoldout(view.id, manifest(IMAGE_UNLISTED)), 409, "holdout_image_not_allowed");
    await mockApi.adminPutHoldoutImage(IMAGE_UNLISTED);
    await expect(mockApi.putEvalHoldout(view.id, manifest(IMAGE_UNLISTED))).resolves.toMatchObject({ image_digest: IMAGE_UNLISTED });
  });

  it("refuses a malformed digest", async () => {
    await expectReason(mockApi.adminPutHoldoutImage("sha256:short"), 400, "invalid_eval_request");
    await expectReason(mockApi.adminDeleteHoldoutImage("nope"), 400, "invalid_eval_request");
  });

  it("is admin-only", async () => {
    const session = state.session;
    try {
      state.session = { ...session!, is_admin: false };
      await expect(mockApi.adminListHoldoutImages()).rejects.toMatchObject({ status: 403 });
      await expect(mockApi.adminPutHoldoutImage(IMAGE_UNLISTED)).rejects.toMatchObject({ status: 403 });
      await expect(mockApi.adminDeleteHoldoutImage(IMAGE_A)).rejects.toMatchObject({ status: 403 });
      state.session = null;
      await expect(mockApi.adminListHoldoutImages()).rejects.toMatchObject({ status: 401 });
    } finally {
      state.session = session;
    }
  });
});

describe("eval trial runs in the mock runs store", () => {
  const seedOf = (id: string) => mockEvalSeeds.find((s) => s.id === id)!;
  const runIdOf = async (evalId: string, candidate: string, ordinal: number) => {
    const t = ((await mockApi.getEval(evalId)).trials ?? []).find((x) => x.candidate === candidate && x.ordinal === ordinal);
    expect(t?.run_id).toBeDefined();
    return t!.run_id as string;
  };

  it("resolves a seeded owned trial's run with the eval's frozen issue text and candidate settings", async () => {
    const view = await mockApi.getEval("eval-running");
    const id = view.trials?.find((t) => t.run_id !== undefined)?.run_id;
    expect(id).toBeDefined();
    const { run } = await mockApi.getRun(id!);
    expect(run).toMatchObject({
      kind: "eval_trial",
      repo_id: "repo-uzi",
      status: "running",
      issue_iid: null,
      issue_web_url: null,
      issue_title: seedOf("eval-running").issue_title,
      issue_description: seedOf("eval-running").issue_body,
      harness: "claude",
      model: "claude-opus-4-7",
      effort: "high",
      model_source: null,
      report_only: true,
      auto_approve: true,
      wait_on_limit: true,
    });
    expect(seedOf("eval-running").issue_title).not.toBe("");
    await expect(mockApi.getRunMessages(id!)).resolves.toBeDefined();
    expect(view.issue_iid).toBe(4810);
  });

  it("registers an admitted Codex trial and walks its run through the lifecycle", async () => {
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      const T0 = new Date("2031-03-04T05:06:07.000Z");
      const T1 = new Date("2031-03-04T05:16:07.000Z");
      const T2 = new Date("2031-03-04T05:26:07.000Z");
      vi.setSystemTime(T0);
      const view = await draft({
        candidates: [
          { label: "a", harness: "claude", model: "claude-opus-4-7", trials: 2 },
          { label: "b", harness: "codex", model: "gpt-5.5", effort: "xhigh", trials: 2 },
        ],
      });
      await confirmAt(view);
      const aId = await runIdOf(view.id, "a", 1);
      const a = (await mockApi.getRun(aId)).run;
      expect(a).toMatchObject({ kind: "eval_trial", status: "running", effort: "high" });
      expect(a.created_at).toBe(T0.toISOString());
      expect(a.status_since).toBe(T0.toISOString());

      const frames: WsEvent[] = [];
      const off = subscribe(aId, (f) => frames.push(f));
      vi.setSystemTime(T1);
      ctl.finishTrialRun(view.id, "a", 1);
      off();
      const done = (await mockApi.getRun(aId)).run;
      expect(done.status).toBe("completed");
      expect(done.status_since).toBe(T1.toISOString());
      expect(done.finished_at).toBe(T1.toISOString());
      expect(done.created_at).toBe(T0.toISOString());
      expect(frames.filter((f) => f.type === "state")).toHaveLength(1);

      ctl.finalizeUsage(view.id, "a", 1);
      vi.setSystemTime(T2);
      ctl.tick(view.id);
      const bId = await runIdOf(view.id, "b", 1);
      const b = (await mockApi.getRun(bId)).run;
      expect(b).toMatchObject({
        kind: "eval_trial",
        issue_iid: null,
        issue_web_url: null,
        harness: "codex",
        model: "gpt-5.5",
        effort: "xhigh",
        report_only: true,
        auto_approve: true,
        wait_on_limit: true,
        status: "running",
        status_since: T2.toISOString(),
      });
      // The draft has no board card for its issue, so create froze the fallback title.
      expect(state.boards.get(view.repo_id)?.cards.some((c) => c.iid === view.issue_iid)).toBe(false);
      const frozen = { issue_title: `Issue #${view.issue_iid}`, issue_description: "The issue description frozen when this eval was created." };
      expect(a).toMatchObject(frozen);
      expect(b).toMatchObject(frozen);
    } finally {
      vi.useRealTimers();
    }
  });

  it("cancelling the eval cancels its trial run and notifies subscribers", async () => {
    const id = await runIdOf("eval-running", "a", 1);
    const frames: WsEvent[] = [];
    const off = subscribe(id, (f) => frames.push(f));
    await mockApi.cancelEval("eval-running");
    off();
    expect((await mockApi.getRun(id)).run.status).toBe("cancelled");
    expect(frames.some((f) => f.type === "state")).toBe(true);
  });

  it("gives a failed trial run a recovery export command, seeded or driven", async () => {
    const seeded = (await mockApi.getRun(await runIdOf("eval-completed", "b", 1))).run;
    expect(seeded.status).toBe("failed");
    const cap = (await mockApi.getRunArchives(seeded.id)).archives[0];
    expect(recoveryExportCommand(seeded.id, cap.id)).not.toBeNull();

    ctl.finishTrialRun("eval-running", "a", 1, "failed");
    const driven = (await mockApi.getRun(await runIdOf("eval-running", "a", 1))).run;
    expect(driven.status).toBe("failed");
    const cap2 = (await mockApi.getRunArchives(driven.id)).archives[0];
    expect(recoveryExportCommand(driven.id, cap2.id)).not.toBeNull();
  });

  it("registers the run of a seeded clone", async () => {
    ctl.reset("empty");
    ctl.seedCompleted(2);
    const page = await mockApi.listEvals();
    const clone = await mockApi.getEval(page.evals[0].id);
    const ids = (clone.trials ?? []).map((t) => t.run_id).filter((x): x is string => x !== undefined);
    expect(ids.length).toBeGreaterThan(0);
    for (const id of ids) await expect(mockApi.getRun(id)).resolves.toBeDefined();
  });

  it("drops registered runs when the fixtures reset", async () => {
    const view = await draft();
    await confirmAt(view);
    const id = await runIdOf(view.id, "a", 1);
    await expect(mockApi.getRun(id)).resolves.toBeDefined();
    ctl.reset("empty");
    await expect(mockApi.getRun(id)).rejects.toMatchObject({ status: 404 });
  });

  it("keeps the foreign eval's run unregistered", async () => {
    await expect(mockApi.getRun("run-eval-foreign-a1")).rejects.toMatchObject({ status: 404 });
  });

  it("keeps capture ids of ordinary runs stable across a reset and a discard", async () => {
    state.runs.set("run-ord-cap", { ...mockRuns[0], id: "run-ord-cap", kind: "issue", status: "failed" });
    try {
      const first = (await mockApi.getRunArchives("run-ord-cap")).archives[0].id;
      ctl.reset("empty");
      const second = (await mockApi.getRunArchives("run-ord-cap")).archives[0].id;
      expect(second).toBe(first);
      await mockApi.discardRunArchive("run-ord-cap", first);
      ctl.reset("fixtures");
      expect((await mockApi.getRunArchives("run-ord-cap")).archives).toHaveLength(0);
    } finally {
      state.runs.delete("run-ord-cap");
    }
  });

  it("refuses owner inputs on a trial run; stopping goes through the eval", async () => {
    const id = await runIdOf("eval-running", "a", 1);
    const err = await expectReason(mockApi.submitRunInput(id, "cancel"), 409, "eval_input_not_allowed");
    expect(err.message).toContain("cancel the eval");
    expect((await mockApi.getRun(id)).run.status).toBe("running");
    expect((await mockApi.getEval("eval-running")).trials?.find((t) => t.run_id === id)?.status).toBe("running");
    await mockApi.cancelEval("eval-running");
    expect((await mockApi.getRun(id)).run.status).toBe("cancelled");
    expect((await mockApi.getEval("eval-running")).trials?.find((t) => t.run_id === id)?.status).toBe("cancelled");
  });

  it("answers a cancel of a finished trial run 'already finished' and writes nothing", async () => {
    const id = await runIdOf("eval-completed", "a", 1);
    const before = (await mockApi.getRun(id)).run.status;
    const messages = (await mockApi.getRunMessages(id)).messages.length;
    const err = await refusal(mockApi.submitRunInput(id, "cancel"));
    expect(err.status).toBe(409);
    expect(err.message).toBe("run has already finished");
    expect((await mockApi.getRun(id)).run.status).toBe(before);
    expect((await mockApi.getRunMessages(id)).messages.length).toBe(messages);
    await expectReason(mockApi.submitRunInput(id, "follow_up", "x"), 409, "eval_input_not_allowed");
  });

  it("gives each trial run its own archive identity across discards and resets", async () => {
    const seededId = await runIdOf("eval-completed", "b", 1);
    const seededCap = (await mockApi.getRunArchives(seededId)).archives[0].id;
    await mockApi.discardRunArchive(seededId, seededCap);

    const view = await draft();
    await confirmAt(view);
    ctl.finishTrialRun(view.id, "a", 1, "failed");
    const genId = await runIdOf(view.id, "a", 1);
    const gen = (await mockApi.getRunArchives(genId)).archives;
    expect(gen).toHaveLength(1);
    expect(gen[0].id).not.toBe(seededCap);

    await mockApi.discardRunArchive(genId, gen[0].id);
    ctl.reset("fixtures");
    const next = await draft();
    await confirmAt(next);
    ctl.finishTrialRun(next.id, "a", 1, "failed");
    const nextId = await runIdOf(next.id, "a", 1);
    expect(nextId).not.toBe(genId);
    expect((await mockApi.getRunArchives(nextId)).archives).toHaveLength(1);
  });
});

describe("holdout manifest checks", () => {
  const put = (id: string, over: Record<string, unknown>) => mockApi.putEvalHoldout(id, manifest(IMAGE_A, over));

  it.each([
    ["a missing assertion", { assertion: undefined }, "holdout_invalid_assertion"],
    ["version 2", { version: 2 }, "holdout_unsupported_version"],
    ["an empty test_argv", { test_argv: [] }, "holdout_invalid_argv"],
    ["a test_argv without the report-path placeholder", { test_argv: ["pytest"] }, "holdout_invalid_argv"],
  ] as const)("refuses %s like the server's manifest validation", async (_name, over, reason) => {
    ctl.setHoldoutsEnabled(true);
    const view = await draft();
    await expectReason(put(view.id, over), 400, reason);
  });
});

describe("confirming a cancelled draft", () => {
  it("answers a revision conflict, while a confirmed eval replays its view", async () => {
    const view = await draft();
    await mockApi.cancelEval(view.id);
    await expectReason(confirmAt(view), 409, "eval_revision_conflict");
  });
});

describe("owner eval report and patch", () => {
  it("seeds four trials with both reviewers, held cleanup, and downloadable patch bytes", async () => {
    const report = await mockApi.getEvalReport("eval-completed");
    expect(report.trials).toHaveLength(4);
    expect(new Set(report.grades?.map((grade) => grade.reviewer))).toEqual(new Set(["lead", "cross"]));
    expect(report.trials?.[2]).toMatchObject({
      disagree: true, holdout: { verdict: "ungradable" }, joined_verdict: "ungraded", cost_status: "unreported",
    });
    const trial = report.trials![0];
    expect(trial.limit_wait_count).toBe(1);
    const patch = await mockApi.getEvalPatch(report.id, trial.id);
    expect(patch).toBeInstanceOf(Blob);
    expect(patch.size).toBe(trial.patch_size);
    expect(await patch.text()).toContain("diff --git a/retry.txt b/retry.txt");
    await expect(mockApi.getEvalPatch(report.id, report.trials![1].id)).rejects.toMatchObject({ status: 404 });
    await expect(mockApi.getEvalPatch("eval-foreign", trial.id)).rejects.toMatchObject({ status: 404 });
    await expect(mockApi.getEvalReport("eval-foreign")).rejects.toMatchObject({ status: 404 });

    const publicationId = report.publications![1].rename_cleanup!.publication_id;
    await expect(mockApi.verifyEvalPublicationCleanup(publicationId)).resolves.toEqual({ publication_id: publicationId, stage: "released" });
    const refreshed = await mockApi.getEvalReport(report.id);
    await expect(mockApi.verifyEvalPublicationCleanup(publicationId)).resolves.toEqual({ publication_id: publicationId, stage: "released" });
    expect(refreshed.publications![1]).toMatchObject({ stage: "released", reason: "cleanup_verified" });
    expect(refreshed.publications![1].rename_cleanup).toBeUndefined();
  });

  it("retains patch size after the patch expires and honors aborted owner reads", async () => {
    const report = await mockApi.getEvalReport("eval-completed");
    const trial = report.trials![0];
    vi.useFakeTimers({ toFake: ["Date"] });
    try {
      vi.setSystemTime(new Date(Date.now() + 31 * 24 * 60 * 60 * 1000));
      await expect(mockApi.getEvalPatch(report.id, trial.id)).rejects.toMatchObject({ status: 404 });
      expect((await mockApi.getEvalReport(report.id)).trials![0].patch_size).toBe(trial.patch_size);
      const controller = new AbortController();
      controller.abort();
      await expect(mockApi.getEvalReport(report.id, controller.signal)).rejects.toMatchObject({ name: "AbortError" });
      await expect(mockApi.getEvalPatch(report.id, trial.id, controller.signal)).rejects.toMatchObject({ name: "AbortError" });
    } finally {
      vi.useRealTimers();
    }
  });
});

// Issue #5142: the owner's extension of a running eval's trial time limit, against the server's
// refusal order (api/internal/evalsvc/extend.go) and its view fields (wall_view.go).
describe("extending a running eval's trial time limit", () => {
  const RUNNING = "eval-running"; // A1 runs on a 3600 s limit with 1200 s used.
  let n = 0;
  const extendBody = (seconds: number, key = `extend-key-${++n}`) => ({ seconds, idempotency_key: key });
  const a1 = async (id = RUNNING) => (await mockApi.getEval(id)).trials!.find((t) => t.candidate === "a" && t.ordinal === 1)!;
  const ledger = async () => (await mockApi.getEval(RUNNING)).wall_extensions;
  const refusalBody = async (promise: Promise<unknown>) => {
    const err = await refusal(promise);
    return { status: err.status, ...(err.body as Record<string, unknown>) };
  };

  it("serves the ledger, the effective limit, the threshold and a running trial's time limit on every view", async () => {
    const view = await mockApi.getEval(RUNNING);
    expect(view.wall_extensions).toEqual([]);
    expect(view.effective_trial_wall_seconds).toBe(view.admission_summary.trial_wall_seconds);
    expect(view.near_limit_percent).toBe(85);
    expect(await a1()).toMatchObject({
      time_limit: { wall_seconds: 3600, used_percent: 33, near_limit: false },
    });
    // No delivery state until an extension targets the trial.
    expect((await a1()).time_limit).not.toHaveProperty("extension_delivery");
    const limit = (await a1()).time_limit!;
    expect(Date.parse(limit.deadline_at) - Date.parse(limit.started_at)).toBe(3600 * 1000);
    // Only a running trial has one, and no other view or report differs.
    const others = (view.trials ?? []).filter((t) => t.status !== "running");
    expect(others.length).toBeGreaterThan(0);
    for (const t of others) expect(t).not.toHaveProperty("time_limit");
    const completed = await mockApi.getEval("eval-completed");
    expect(completed).toMatchObject({ wall_extensions: [], effective_trial_wall_seconds: 3600, near_limit_percent: 85 });
    expect((await mockApi.getEvalReport("eval-completed")).wall_extensions).toEqual([]);
  });

  it("records an extension in the ledger, moves the running trial's limit and leaves it pending until the worker answers", async () => {
    const view = await mockApi.extendEval(RUNNING, extendBody(3600));
    expect(view.wall_extensions).toHaveLength(1);
    expect(view.wall_extensions![0]).toMatchObject({ seconds: 3600, wall_seconds_after: 7200, delivery: "pending" });
    expect(view.effective_trial_wall_seconds).toBe(7200);
    // The frozen base never moves.
    expect(view.admission_summary.trial_wall_seconds).toBe(3600);
    // 1200 s of 7200 is a whole 16 percent.
    expect(view.trials!.find((t) => t.candidate === "a")!.time_limit).toMatchObject({
      wall_seconds: 7200,
      used_percent: 16,
      near_limit: false,
      extension_delivery: "pending",
    });
    // A later extension adds to the first, in order.
    const second = await mockApi.extendEval(RUNNING, extendBody(1800));
    expect(second.wall_extensions!.map((x) => [x.seconds, x.wall_seconds_after])).toEqual([[3600, 7200], [1800, 9000]]);
    expect(second.effective_trial_wall_seconds).toBe(9000);
  });

  it("settles every pending delivery as applied or failed", async () => {
    await mockApi.extendEval(RUNNING, extendBody(3600));
    ctl.settleExtensionDeliveries(RUNNING, "applied");
    let view = await mockApi.getEval(RUNNING);
    expect(view.wall_extensions![0].delivery).toBe("applied");
    expect(view.trials![0].time_limit!.extension_delivery).toBe("applied");
    // A newer extension is pending again, and the trial reports the newest one.
    await mockApi.extendEval(RUNNING, extendBody(3600));
    view = await mockApi.getEval(RUNNING);
    expect(view.wall_extensions!.map((x) => x.delivery)).toEqual(["applied", "pending"]);
    expect(view.trials![0].time_limit!.extension_delivery).toBe("pending");
    ctl.settleExtensionDeliveries(RUNNING, "failed");
    view = await mockApi.getEval(RUNNING);
    expect(view.wall_extensions!.map((x) => x.delivery)).toEqual(["applied", "failed"]);
    expect(view.trials![0].time_limit!.extension_delivery).toBe("failed");
  });

  it("fails an extension no worker can acknowledge any longer, and stamps a later trial with the extended limit", async () => {
    await mockApi.extendEval(RUNNING, extendBody(3600));
    ctl.finishTrialRun(RUNNING, "a", 1);
    ctl.finalizeUsage(RUNNING, "a", 1);
    ctl.tick(RUNNING);
    const view = await mockApi.getEval(RUNNING);
    // A1 finished before it answered: a pending delivery nothing can acknowledge is failed.
    expect(view.wall_extensions![0].delivery).toBe("failed");
    const b1 = view.trials!.find((t) => t.candidate === "b" && t.ordinal === 1)!;
    expect(b1.status).toBe("running");
    // B1 started after the extension, so it carries the limit with no delivery of its own.
    expect(b1.time_limit).toMatchObject({ wall_seconds: 7200, used_percent: 0, near_limit: false });
    expect(b1.time_limit).not.toHaveProperty("extension_delivery");
  });

  it("flags a trial near its limit at the threshold, never at threshold 0, and drops it back once extended", async () => {
    ctl.setTrialWallElapsed(RUNNING, "a", 1, 3060); // 85 percent of 3600
    let view = await mockApi.getEval(RUNNING);
    expect(view.trials![0].time_limit).toMatchObject({ used_percent: 85, near_limit: true });
    ctl.setNearLimitPercent(0);
    view = await mockApi.getEval(RUNNING);
    expect(view.near_limit_percent).toBe(0);
    expect(view.trials![0].time_limit).toMatchObject({ used_percent: 85, near_limit: false });
    ctl.setNearLimitPercent(85);
    view = await mockApi.extendEval(RUNNING, extendBody(3600));
    expect(view.trials![0].time_limit).toMatchObject({ used_percent: 42, near_limit: false });
  });

  it("replays a recorded request by its key and writes nothing again", async () => {
    const body = extendBody(3600, "replay-key");
    const first = await mockApi.extendEval(RUNNING, body);
    const again = await mockApi.extendEval(RUNNING, body);
    expect(again.wall_extensions).toHaveLength(1);
    expect(again.wall_extensions![0].id).toBe(first.wall_extensions![0].id);
    expect(again.effective_trial_wall_seconds).toBe(7200);
  });

  it("refuses a recorded key with other seconds, and the replay wins over every later refusal", async () => {
    await mockApi.extendEval(RUNNING, extendBody(3600, "k"));
    await expectReason(mockApi.extendEval(RUNNING, extendBody(7200, "k")), 409, "eval_idempotency_conflict");
    // Disabled, past the cap, a cancelled eval: the same key and seconds still answers 200.
    ctl.setWallExtendEnabled(false);
    ctl.setExtendCapSeconds(0);
    await mockApi.cancelEval(RUNNING);
    const replay = await mockApi.extendEval(RUNNING, extendBody(3600, "k"));
    expect(replay.status).toBe("cancelled");
    expect(replay.wall_extensions).toHaveLength(1);
    // A different key is refused by the first applicable refusal: disabled.
    await expectReason(mockApi.extendEval(RUNNING, extendBody(3600, "other")), 409, "eval_extend_disabled");
  });

  it("checks the body before it looks the eval up, so a bad body is a 400 even for a foreign eval", async () => {
    const bad = [
      { seconds: 59, idempotency_key: "k" },
      { seconds: 2_147_483_648, idempotency_key: "k" },
      { seconds: 90.5, idempotency_key: "k" },
      { seconds: "3600" as unknown as number, idempotency_key: "k" },
      { seconds: 3600, idempotency_key: "" },
      { seconds: 3600, idempotency_key: "k".repeat(257) },
      { seconds: 3600, idempotency_key: "a\0b" },
      { seconds: 3600, idempotency_key: "\u00e9".repeat(129) }, // 258 bytes in 129 characters
    ];
    for (const body of bad) {
      await expectReason(mockApi.extendEval(RUNNING, body), 400, "invalid_eval_request");
      await expectReason(mockApi.extendEval("eval-foreign", body), 400, "invalid_eval_request");
    }
    expect(await ledger()).toEqual([]);
    // 60 seconds and a 256-byte key are the edges that pass.
    await mockApi.extendEval(RUNNING, { seconds: 60, idempotency_key: "k".repeat(256) });
    expect((await ledger())![0].seconds).toBe(60);
  });

  it("answers an unknown or foreign eval 404 like every owner route", async () => {
    await expectReason(mockApi.extendEval("eval-foreign", extendBody(3600)), 404, "eval_resource_not_found");
    await expectReason(mockApi.extendEval("nope", extendBody(3600)), 404, "eval_resource_not_found");
  });

  it("refuses with the flag first, then a state that is not running", async () => {
    ctl.setWallExtendEnabled(false);
    // Disabled outranks the state: a completed eval answers disabled too.
    await expectReason(mockApi.extendEval("eval-completed", extendBody(3600)), 409, "eval_extend_disabled");
    await expectReason(mockApi.extendEval(RUNNING, extendBody(3600)), 409, "eval_extend_disabled");
    ctl.setWallExtendEnabled(true);
    await expectReason(mockApi.extendEval("eval-completed", extendBody(3600)), 409, "eval_state_conflict");
    const draftView = await draft();
    await expectReason(mockApi.extendEval(draftView.id, extendBody(3600)), 409, "eval_state_conflict");
    await mockApi.cancelEval(RUNNING);
    await expectReason(mockApi.extendEval(RUNNING, extendBody(3600)), 409, "eval_state_conflict");
  });

  it("refuses a limit that already failed or passed, naming the limit and no room", async () => {
    ctl.setTrialWallElapsed(RUNNING, "a", 1, 3600);
    expect(await refusalBody(mockApi.extendEval(RUNNING, extendBody(3600)))).toMatchObject({
      status: 409,
      reason: "eval_extend_deadline_passed",
      limit_seconds: 3600,
      room_seconds: 0,
    });
    // A trial that failed at its wall is refused before one that is merely past it.
    ctl.failTrialAtWall(RUNNING, "a", 1);
    expect(await refusalBody(mockApi.extendEval(RUNNING, extendBody(3600)))).toMatchObject({
      reason: "eval_extend_wall_exceeded",
      limit_seconds: 3600,
      room_seconds: 0,
    });
    expect(await ledger()).toEqual([]);
  });

  it("refuses a worker that cannot acknowledge before it looks at the cap", async () => {
    ctl.setExtendWorkersSupported(false);
    ctl.setExtendCapSeconds(0);
    expect(await refusalBody(mockApi.extendEval(RUNNING, extendBody(3600)))).toMatchObject({ reason: "eval_extend_worker_unsupported" });
    // Nothing runs on a finished-trial eval, so there is no worker to ask.
    ctl.finishTrialRun(RUNNING, "a", 1);
    expect(await refusalBody(mockApi.extendEval(RUNNING, extendBody(3600)))).toMatchObject({ reason: "eval_extend_cap_disabled" });
  });

  it("refuses a cap of 0 and a request over the cap, each with the limit and the room", async () => {
    ctl.setExtendCapSeconds(0);
    expect(await refusalBody(mockApi.extendEval(RUNNING, extendBody(3600)))).toMatchObject({
      reason: "eval_extend_cap_disabled",
      limit_seconds: 0,
      room_seconds: 0,
    });
    ctl.setExtendCapSeconds(7200);
    expect(await refusalBody(mockApi.extendEval(RUNNING, extendBody(7260)))).toMatchObject({
      reason: "eval_extend_over_cap",
      limit_seconds: 7200,
      room_seconds: 7200,
    });
    // The cap is per request: exactly the cap passes.
    await mockApi.extendEval(RUNNING, extendBody(7200));
    expect((await ledger())!).toHaveLength(1);
  });

  it("refuses past the instance ceiling and past the longest a worker can time, naming the room left", async () => {
    ctl.setWallCeilingSeconds(7200);
    expect(await refusalBody(mockApi.extendEval(RUNNING, extendBody(7200)))).toMatchObject({
      reason: "eval_extend_over_ceiling",
      limit_seconds: 7200,
      room_seconds: 3600,
    });
    // The cap is checked before the ceiling.
    ctl.setExtendCapSeconds(60);
    expect(await refusalBody(mockApi.extendEval(RUNNING, extendBody(120)))).toMatchObject({ reason: "eval_extend_over_cap" });
    ctl.setExtendCapSeconds(3_000_000);
    ctl.setWallCeilingSeconds(3_000_000);
    expect(await refusalBody(mockApi.extendEval(RUNNING, extendBody(2_100_000)))).toMatchObject({
      reason: "eval_extend_over_timer_limit",
      limit_seconds: 2_073_600,
      room_seconds: 2_070_000,
    });
    expect(await ledger()).toEqual([]);
  });

  it("models a lost answer: a recorded request whose reply never arrives replays, never extends twice", async () => {
    ctl.queueExtendFaults("network_after_record");
    const body = extendBody(3600, "lost-reply");
    await expect(mockApi.extendEval(RUNNING, body)).rejects.toBeInstanceOf(TypeError);
    expect(await ledger()).toHaveLength(1);
    const replay = await mockApi.extendEval(RUNNING, body);
    expect(replay.wall_extensions).toHaveLength(1);
    expect(replay.effective_trial_wall_seconds).toBe(7200);
  });

  it("injects one fault per call, in order, and a request that never arrived records nothing", async () => {
    ctl.queueExtendFaults("network", "contended", "unauthorized", "server_error");
    const body = extendBody(3600, "faults");
    await expect(mockApi.extendEval(RUNNING, body)).rejects.toBeInstanceOf(TypeError);
    await expectReason(mockApi.extendEval(RUNNING, body), 409, "eval_extend_contended");
    await expect(mockApi.extendEval(RUNNING, body)).rejects.toMatchObject({ status: 401 });
    await expect(mockApi.extendEval(RUNNING, body)).rejects.toMatchObject({ status: 500 });
    expect(await ledger()).toEqual([]);
    expect((await mockApi.extendEval(RUNNING, body)).wall_extensions).toHaveLength(1);
  });

  it("restores the defaults on reset", async () => {
    ctl.setWallExtendEnabled(false);
    ctl.setExtendCapSeconds(0);
    ctl.setNearLimitPercent(0);
    ctl.queueExtendFaults("network");
    await mockApi.extendEval(RUNNING, extendBody(3600)).catch(() => undefined);
    ctl.reset("fixtures");
    const view = await mockApi.extendEval(RUNNING, extendBody(3600));
    expect(view.wall_extensions).toHaveLength(1);
    expect(view.near_limit_percent).toBe(85);
  });
});
