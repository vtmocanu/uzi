import { afterEach, describe, expect, it, vi } from "vitest";
import {
  api,
  ApiError,
  egressProfileProblems,
  gateRevisionMismatchCurrent,
  isOutcomePendingConfirmation,
  isPlanExpiredRefusal,
  MOCK_MODE,
  setUnauthorizedHandler,
} from "./api";

// These exercise the real request() layer, so the suite must be running unmocked
// (mockApi never touches fetch and never 401s). Guard the assumption explicitly.
function fakeResponse(status: number, body: unknown): Response {
  return {
    ok: status >= 200 && status < 300,
    status,
    text: async () => JSON.stringify(body),
  } as unknown as Response;
}

afterEach(() => {
  setUnauthorizedHandler(null);
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("cross-check history HTTP contract", () => {
  it("requests independent availability and repeated attempt cursor parameters", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(200, { available: true, groups: [] }));
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("document", { cookie: "" });
    await api.crossCheckHistoryAvailability();
    expect(fetchMock.mock.calls[0][0]).toBe("/api/cross-checks/availability");
    await api.listCrossCheckHistory({ lifecycle: "past", stage: "code", outcome: "passed", attempt_cursor: ["first+cursor", "second/cursor"] });
    const url = new URL(fetchMock.mock.calls[1][0], "https://example.test");
    expect(url.pathname).toBe("/api/cross-checks");
    expect(url.searchParams.getAll("attempt_cursor")).toEqual(["first+cursor", "second/cursor"]);
    expect(url.searchParams.get("cursor")).toBeNull();
    expect(url.searchParams.get("lifecycle")).toBe("past");
    expect(url.searchParams.get("outcome")).toBe("passed");
  });
});

it("sends a workspace_id only when the issue tracker connect request names one", async () => {
  const post = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(201, {}));
  vi.stubGlobal("fetch", post);
  vi.stubGlobal("document", { cookie: "" });
  const base = "https://tracker.example.test";
  await api.createIssueTrackerConnection("asana", base, "test", "w-34");
  await api.createIssueTrackerConnection("asana", base, "test");
  const bodies = post.mock.calls.map(([, init]) => JSON.parse(String(init?.body)));
  expect(bodies).toEqual([
    { kind: "asana", base_url: base, token: "test", workspace_id: "w-34" },
    { kind: "asana", base_url: base, token: "test" },
  ]);
});

describe("vault lifecycle HTTP request contract", () => {
  it.each(["login password", "chosen OIDC passphrase"])(
    "enables protection with the password field, cookies and CSRF: %s",
    async (password) => {
      expect(MOCK_MODE).toBe(false);
      const response = {
        mode: "protected",
        rotation_advice: "Credentials previously stored without the vault may already exist in backups. Rotate them to be safe.",
      };
      const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(200, response));
      vi.stubGlobal("fetch", fetchMock);
      vi.stubGlobal("document", { cookie: "uzi_csrf=csrf-value" });
      const result = await api.vaultEnable(password);
      const mode: "protected" = result.mode;
      const advice: string = result.rotation_advice;
      expect({ mode, rotation_advice: advice }).toEqual(response);
      expect(fetchMock.mock.calls).toEqual([["/api/vault/enable", {
        method: "POST", credentials: "same-origin",
        headers: { "Content-Type": "application/json", "X-CSRF-Token": "csrf-value" },
        body: JSON.stringify({ password }),
      }]]);
    },
  );

  it("disables protection without a target or body, with cookies and CSRF", async () => {
    expect(MOCK_MODE).toBe(false);
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(200, { mode: "unprotected" }));
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("document", { cookie: "uzi_csrf=csrf-value" });
    const result = await api.vaultDisable();
    const mode: "unprotected" = result.mode;
    expect({ mode }).toEqual({ mode: "unprotected" });
    expect(fetchMock.mock.calls).toEqual([["/api/vault/disable", {
      method: "POST", credentials: "same-origin",
      headers: { "X-CSRF-Token": "csrf-value" }, body: undefined,
    }]]);
  });

  it.each([
    { mode: "protected", policy: "required", unlocked: false, exists: false },
    { mode: "unprotected", policy: "optional", unlocked: false, exists: false },
    { mode: "protected", policy: "optional", unlocked: true, exists: true },
  ])("returns all status fields independently: %j", async (status) => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(200, status));
    vi.stubGlobal("fetch", fetchMock);
    expect(await api.vaultStatus()).toEqual(status);
    expect(fetchMock.mock.calls).toEqual([["/api/vault/status", {
      method: "GET", credentials: "same-origin", headers: {}, body: undefined,
    }]]);
  });

  it.each([
    [403, "instance policy requires credential protection"],
    [409, "vault is locked; unlock before disabling protection"],
  ] as const)("propagates disable refusal %s", async (status, error) => {
    vi.stubGlobal("document", { cookie: "uzi_csrf=csrf-value" });
    vi.stubGlobal("fetch", vi.fn(async () => fakeResponse(status, { error })));
    await expect(api.vaultDisable()).rejects.toMatchObject({ status, message: error });
  });

  it("propagates the protected-wrapper enable conflict", async () => {
    vi.stubGlobal("document", { cookie: "uzi_csrf=csrf-value" });
    vi.stubGlobal("fetch", vi.fn(async () => fakeResponse(409, { error: "a vault already exists" })));
    await expect(api.vaultEnable("login password")).rejects.toMatchObject({
      status: 409, message: "a vault already exists",
    });
  });

  it("preserves the legacy passphrase field and the 204 unlock/lock responses", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(204, null));
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("document", { cookie: "uzi_csrf=csrf-value" });
    expect(await api.vaultCreatePassphrase("chosen passphrase")).toBeNull();
    expect(await api.vaultUnlock("login password")).toBeNull();
    expect(await api.vaultLock()).toBeNull();
    const post = {
      method: "POST", credentials: "same-origin",
      headers: { "Content-Type": "application/json", "X-CSRF-Token": "csrf-value" },
    };
    expect(fetchMock.mock.calls).toEqual([
      ["/api/vault/passphrase", { ...post, body: JSON.stringify({ passphrase: "chosen passphrase" }) }],
      ["/api/vault/unlock", { ...post, body: JSON.stringify({ password: "login password" }) }],
      ["/api/vault/lock", {
        method: "POST", credentials: "same-origin",
        headers: { "X-CSRF-Token": "csrf-value" }, body: undefined,
      }],
    ]);
  });
});

describe("repo ignored inference request contract", () => {
  it("patches only the ignored set with session cookies and CSRF", async () => {
    expect(MOCK_MODE).toBe(false);
    const response = { repo: { id: "repo-1", ignored_inferred_capabilities: ["jvm"] }, warning: "Explicitly required capabilities remain required: jvm" };
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(200, response));
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("document", { cookie: "uzi_csrf=csrf-value" });
    expect(await api.setRepoIgnoredInferredCapabilities("repo-1", ["jvm"])).toEqual(response);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock.mock.calls[0]).toEqual(["/api/repos/repo-1", {
      method: "PATCH", credentials: "same-origin",
      headers: { "Content-Type": "application/json", "X-CSRF-Token": "csrf-value" },
      body: JSON.stringify({ ignored_inferred_capabilities: ["jvm"] }),
    }]);
  });
});

describe("manual worker cordon request contract", () => {
  it.each([undefined, "", " raw\n\u202ereason 🚀 "])("posts the raw optional reason %j with cookies and CSRF", async (reason) => {
    expect(MOCK_MODE).toBe(false);
    const response = { worker: { id: "w1", manual_cordon_reason: reason } };
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(200, response));
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("document", { cookie: "uzi_csrf=csrf-value" });
    expect(await api.cordonWorker("w1", reason)).toEqual(response);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    expect(fetchMock.mock.calls[0]).toEqual(["/api/workers/w1/cordon", {
      method: "POST", credentials: "same-origin",
      headers: { "Content-Type": "application/json", "X-CSRF-Token": "csrf-value" },
      body: JSON.stringify(reason === undefined ? {} : { reason }),
    }]);
  });

  it("deletes without a body and propagates the server conflict", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) =>
      fakeResponse(409, { error: "manual cordon is only supported for persistent workers" }));
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("document", { cookie: "uzi_csrf=csrf-value" });
    await expect(api.uncordonWorker("w2")).rejects.toMatchObject({
      status: 409, message: "manual cordon is only supported for persistent workers",
    });
    expect(fetchMock.mock.calls[0]).toEqual(["/api/workers/w2/cordon", {
      method: "DELETE", credentials: "same-origin",
      headers: { "X-CSRF-Token": "csrf-value" }, body: undefined,
    }]);
  });
});

describe("cross-check preference request bodies", () => {
  it.each([true, false])("sends only code=%s through the production setter", async (code) => {
    expect(MOCK_MODE).toBe(false);
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(200, { user: {} }));
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("document", { cookie: "" });
    await api.setCodeCrossCheckEnabled(code);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/me/cross-check");
    expect(init?.method).toBe("PUT");
    expect(JSON.parse(init?.body as string)).toEqual({ code });
  });
  it.each([true, false])("sends only plan=%s through the existing setter", async (plan) => {
    expect(MOCK_MODE).toBe(false);
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(200, { user: {} }));
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("document", { cookie: "" });
    await api.setPlanCrossCheckEnabled(plan);
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/me/cross-check");
    expect(init?.method).toBe("PUT");
    expect(JSON.parse(init?.body as string)).toEqual({ plan });
  });
});

describe("repo code cross-check inputs request", () => {
  it.each([
    [{ code_cross_check_guidance: "Check migrations.", cross_check_repo_instructions_enabled: true }],
    [{ code_cross_check_guidance: null }],
    [{ cross_check_repo_instructions_enabled: false }],
  ])("sends exactly %j in one PATCH to the repo", async (inputs) => {
    expect(MOCK_MODE).toBe(false);
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(200, { repo: { id: "r1" } }));
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("document", { cookie: "" });
    const out = await api.setRepoCodeCrossCheckInputs("r1", inputs);
    expect(out.repo.id).toBe("r1");
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/repos/r1");
    expect(init?.method).toBe("PATCH");
    expect(JSON.parse(init?.body as string)).toEqual(inputs);
  });
});

describe("testSecret request", () => {
  it("posts to the selected credential without a provider body and returns the flat verdict", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(200, { status: "inconclusive", reason: "vault_locked" }));
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("document", { cookie: "" });

    await expect(api.testSecret("openai_api_key", "sec-2")).resolves.toEqual({ status: "inconclusive", reason: "vault_locked" });
    expect(fetchMock).toHaveBeenCalledTimes(1);
    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe("/api/me/secrets/openai_api_key/sec-2/test");
    expect(init?.method).toBe("POST");
    expect(init?.body).toBeUndefined();
  });
});

describe("request() global 401 handling", () => {
  it("sends the Evals nav poll passively and keeps its 401 away from the unauthorized handler", async () => {
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(401, { error: "session expired" }));
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("document", { cookie: "", hidden: false });

    await expect(api.evalsInProgressCount()).rejects.toMatchObject({ status: 401 });
    expect(fetchMock.mock.calls[0][0]).toBe("/api/me/evals/in-progress-count");
    const init = fetchMock.mock.calls[0][1] as RequestInit;
    expect((init.headers as Record<string, string>)["X-Uzi-Passive"]).toBe("1");
    expect(onUnauthorized).not.toHaveBeenCalled();
  });

  it("runs against the real API client (not mock mode)", () => {
    expect(MOCK_MODE).toBe(false);
  });

  it("invokes the unauthorized handler and still throws ApiError(401) on a 401", async () => {
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);
    vi.stubGlobal("fetch", vi.fn(async () => fakeResponse(401, { error: "session expired" })));

    await expect(api.listRepos()).rejects.toMatchObject({ status: 401 });
    await expect(api.listRepos().catch((e) => e)).resolves.toBeInstanceOf(ApiError);
    // Once per failed call (two calls above); the point is it fires at all.
    expect(onUnauthorized).toHaveBeenCalled();
  });

  it("does not invoke the handler for a non-401 error", async () => {
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);
    vi.stubGlobal("fetch", vi.fn(async () => fakeResponse(500, { error: "boom" })));

    await expect(api.listRepos()).rejects.toMatchObject({ status: 500 });
    expect(onUnauthorized).not.toHaveBeenCalled();
  });

  it("does not invoke the handler on a successful response", async () => {
    const onUnauthorized = vi.fn();
    setUnauthorizedHandler(onUnauthorized);
    vi.stubGlobal("fetch", vi.fn(async () => fakeResponse(200, { repos: [] })));

    await expect(api.listRepos()).resolves.toEqual({ repos: [] });
    expect(onUnauthorized).not.toHaveBeenCalled();
  });
});

// PRD #235 M2: getJudgeBacklog appends the selected labels as a comma-joined ?category=,
// enforced server-side before the row cap (the same shape as ?bucket=/?run=). The DTO does
// NOT echo it back (Decision 9); this only pins the REQUEST the client builds.
describe("getJudgeBacklog builds the ?category= query string (PRD #235)", () => {
  const emptyBacklog = { bucket: "todo", run: "", groups: [], truncated: false, triage: {} };

  it("joins the selected categories into a single comma-separated ?category= param", async () => {
    const fetchMock = vi.fn(async (_url: string) => fakeResponse(200, emptyBacklog));
    vi.stubGlobal("fetch", fetchMock);

    await api.getJudgeBacklog("todo", undefined, ["install_worker_tool", "improve_uzi"]);

    const url = fetchMock.mock.calls[0][0];
    expect(url).toContain("/api/me/judge/recommendations");
    const qs = new URLSearchParams(url.split("?")[1] ?? "");
    expect(qs.get("category")).toBe("install_worker_tool,improve_uzi");
    expect(qs.get("bucket")).toBe("todo");
  });

  it("omits ?category= when no labels are selected (empty means all)", async () => {
    const fetchMock = vi.fn(async (_url: string) => fakeResponse(200, emptyBacklog));
    vi.stubGlobal("fetch", fetchMock);

    await api.getJudgeBacklog("todo", undefined, []);

    const url = fetchMock.mock.calls[0][0];
    expect(url).not.toContain("category");
  });
});

// Issue #331: a passive listRuns (the hidden-tab favicon poll) tags its request with
// X-Uzi-Passive: 1 so the server authenticates it but skips the rolling refresh; a
// normal board/dashboard listRuns must NOT carry the header.
describe("listRuns passive-poll header (#331)", () => {
  const emptyRuns = { runs: [] };

  it("sends X-Uzi-Passive: 1 when called with { passive: true }", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) =>
      fakeResponse(200, emptyRuns),
    );
    vi.stubGlobal("fetch", fetchMock);

    await api.listRuns({ passive: true });

    const init = fetchMock.mock.calls[0][1] as RequestInit;
    const headers = init.headers as Record<string, string>;
    expect(headers["X-Uzi-Passive"]).toBe("1");
  });

  it("does not send X-Uzi-Passive on a normal listRuns", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) =>
      fakeResponse(200, emptyRuns),
    );
    vi.stubGlobal("fetch", fetchMock);

    await api.listRuns();

    const init = fetchMock.mock.calls[0][1] as RequestInit;
    const headers = init.headers as Record<string, string>;
    expect(headers["X-Uzi-Passive"]).toBeUndefined();
  });
});

// PRD #1349 M5/M6 (D7/D9): the exact custody-hold discard REQUIRES the ?confirm=discard query
// value — the server fail-fasts a missing or different value with a 400 BEFORE any SQL, so the
// client must always carry it. This pins the REQUEST the client builds so a future edit that
// drops the query (or renames the value) reddens a web test rather than silently 400ing.
describe("discardHold carries ?confirm=discard (PRD #1349)", () => {
  it("issues a DELETE to the run's recovery-hold path with confirm=discard", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) =>
      fakeResponse(200, { discarded: true }),
    );
    vi.stubGlobal("fetch", fetchMock);
    // request() reads the CSRF cookie for non-GET methods; this file runs in the node env
    // (no jsdom document), so provide a minimal cookie source. cleaned up by afterEach's
    // vi.unstubAllGlobals().
    vi.stubGlobal("document", { cookie: "" });

    await api.discardHold("run-1", "hold-1");

    const url = fetchMock.mock.calls[0][0] as string;
    const init = fetchMock.mock.calls[0][1] as RequestInit;
    expect(init.method).toBe("DELETE");
    expect(url).toContain("/api/runs/run-1/recovery-holds/hold-1");
    const qs = new URLSearchParams(url.split("?")[1] ?? "");
    expect(qs.get("confirm")).toBe("discard");
  });
});

// PRD #1371 (AC #4): getRecoveryHolds bounds the read to ?state=open so the listing carries
// only still-open holds (released/discarded are excluded). The server validates state as
// absent|open; the web always sends open. This pins the REQUEST the client builds so a future
// edit that drops the query reddens a web test rather than silently widening the read.
describe("getRecoveryHolds bounds the read to ?state=open (PRD #1371)", () => {
  it("issues a GET to the recovery holds path with state=open", async () => {
    const emptyHolds = {
      aggregate: { open_holds: 0, admission_counted_holds: 0, custody_hold_limit: 8, decision_needed: 0, blocked_runs: 0 },
      holds: [],
    };
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) =>
      fakeResponse(200, emptyHolds),
    );
    vi.stubGlobal("fetch", fetchMock);

    await api.getRecoveryHolds();

    const url = fetchMock.mock.calls[0][0] as string;
    expect(url).toContain("/api/recovery/holds");
    const qs = new URLSearchParams(url.split("?")[1] ?? "");
    expect(qs.get("state")).toBe("open");
  });
});

// PRD #1391 Run B M3d (D13): the cancel-confirmation gate. The server refuses a cancel of a
// run whose worker holds a finished-but-unlanded outcome with a typed 409 carrying
// reason:"outcome_pending_confirmation_required", and the web routes ONLY that specific 409
// into a discard-confirmation modal (never a generic 409). isOutcomePendingConfirmation is
// the discriminator; these pin that it keys on the reason field, not a bare status.
describe("isOutcomePendingConfirmation (PRD #1391 M3d)", () => {
  it("is true for a 409 whose body reason is outcome_pending_confirmation_required", () => {
    const err = new ApiError(409, "cancel refused: pending outcome", {
      error: "cancel refused: pending outcome",
      reason: "outcome_pending_confirmation_required",
    });
    expect(isOutcomePendingConfirmation(err)).toBe(true);
  });

  it("is false for a 409 with a different reason", () => {
    const err = new ApiError(409, "conflict", { reason: "issue_has_open_mr" });
    expect(isOutcomePendingConfirmation(err)).toBe(false);
  });

  it("is false for the right reason on the wrong status", () => {
    const err = new ApiError(400, "bad", {
      reason: "outcome_pending_confirmation_required",
    });
    expect(isOutcomePendingConfirmation(err)).toBe(false);
  });

  it("is false for a non-ApiError value", () => {
    expect(isOutcomePendingConfirmation(new Error("boom"))).toBe(false);
    expect(isOutcomePendingConfirmation(null)).toBe(false);
  });
});

// PRD #1391 Run B M3d (D13): the confirmed retry must carry discard_pending_outcome:true so
// the server takes the atomic no-live-poller cancel branch; an ordinary cancel omits it so a
// completed outcome is never silently discarded. This pins the REQUEST body the client builds.
describe("submitRunInput threads discard_pending_outcome (PRD #1391 M3d)", () => {
  const stubDoc = () => vi.stubGlobal("document", { cookie: "" });

  it("adds discard_pending_outcome:true when the flag is set", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) =>
      fakeResponse(200, { server_side: true }),
    );
    vi.stubGlobal("fetch", fetchMock);
    stubDoc();

    // submitRunInput(id, kind, body, selection, overrideCapabilities, discardPendingOutcome)
    await api.submitRunInput("run-1", "cancel", "", undefined, undefined, true);

    const init = fetchMock.mock.calls[0][1] as RequestInit;
    const body = JSON.parse(init.body as string) as Record<string, unknown>;
    expect(body.kind).toBe("cancel");
    expect(body.discard_pending_outcome).toBe(true);
  });

  it("omits discard_pending_outcome on an ordinary cancel", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) =>
      fakeResponse(200, { server_side: true }),
    );
    vi.stubGlobal("fetch", fetchMock);
    stubDoc();

    await api.submitRunInput("run-1", "cancel");

    const init = fetchMock.mock.calls[0][1] as RequestInit;
    const body = JSON.parse(init.body as string) as Record<string, unknown>;
    expect(body).not.toHaveProperty("discard_pending_outcome");
  });
});

// PRD #1795 D5: a plan-gate verdict carries the revision the owner is looking at, and only
// when there is one; a run without a revision keeps today's body byte for byte.
describe("submitRunInput threads expected_gate_revision (PRD #1795 M4)", () => {
  const stubDoc = () => vi.stubGlobal("document", { cookie: "" });

  it("adds expected_gate_revision when a revision is given", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) =>
      fakeResponse(200, { server_side: false }),
    );
    vi.stubGlobal("fetch", fetchMock);
    stubDoc();

    await api.submitRunInput("run-1", "approve_plan", "", undefined, undefined, undefined, 3);

    const init = fetchMock.mock.calls[0][1] as RequestInit;
    const body = JSON.parse(init.body as string) as Record<string, unknown>;
    expect(body.kind).toBe("approve_plan");
    expect(body.expected_gate_revision).toBe(3);
  });

  it("omits expected_gate_revision when no revision is given", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) =>
      fakeResponse(200, { server_side: false }),
    );
    vi.stubGlobal("fetch", fetchMock);
    stubDoc();

    await api.submitRunInput("run-1", "approve_plan");

    const init = fetchMock.mock.calls[0][1] as RequestInit;
    const body = JSON.parse(init.body as string) as Record<string, unknown>;
    // Paired with the positive case above, so this cannot pass vacuously.
    expect(body.kind).toBe("approve_plan");
    expect(body).not.toHaveProperty("expected_gate_revision");
  });
});

describe("gateRevisionMismatchCurrent (PRD #1795 M4)", () => {
  it("returns the current revision from the typed 409", () => {
    const err = new ApiError(409, "the plan changed", {
      error: "the plan changed",
      reason: "gate_revision_mismatch",
      current_gate_revision: 4,
    });
    expect(gateRevisionMismatchCurrent(err)).toBe(4);
  });

  it("is null for another 409 reason, another status, or a non-ApiError", () => {
    expect(
      gateRevisionMismatchCurrent(new ApiError(409, "x", { reason: "outcome_pending_confirmation_required" })),
    ).toBeNull();
    expect(
      gateRevisionMismatchCurrent(new ApiError(400, "x", { reason: "gate_revision_mismatch", current_gate_revision: 2 })),
    ).toBeNull();
    expect(gateRevisionMismatchCurrent(new Error("boom"))).toBeNull();
  });
});

describe("isPlanExpiredRefusal (issue #5068)", () => {
  it("is true for the typed plan_expired 409", () => {
    const err = new ApiError(409, "expired", { error: "expired", reason: "plan_expired" });
    expect(isPlanExpiredRefusal(err)).toBe(true);
  });

  it("is false for the plain late-cancel 409, another reason, another status, or a non-ApiError", () => {
    expect(isPlanExpiredRefusal(new ApiError(409, "run has already finished"))).toBe(false);
    expect(isPlanExpiredRefusal(new ApiError(409, "x", { reason: "gate_revision_mismatch" }))).toBe(false);
    expect(isPlanExpiredRefusal(new ApiError(400, "x", { reason: "plan_expired" }))).toBe(false);
    expect(isPlanExpiredRefusal(new Error("boom"))).toBe(false);
  });
});

describe("egressProfileProblems (PRD #1906 M1w)", () => {
  const refused = (problems: unknown) =>
    new ApiError(422, "the egress profile is invalid: see problems", { reason: "invalid_egress_profile", problems });

  it("returns the well-formed problems of an invalid_egress_profile 422", () => {
    const p = { field: "hosts[0]", code: "scheme", message: "list a host name, not a URL" };
    expect(egressProfileProblems(refused([p, { field: 3 }, null]))).toEqual([p]);
  });

  it("is null when nothing usable is left, so the editor falls back to the generic error", () => {
    expect(egressProfileProblems(refused([]))).toBeNull();
    expect(egressProfileProblems(refused([{ field: "name" }, "x", null]))).toBeNull();
    expect(egressProfileProblems(refused("not a list"))).toBeNull();
  });

  it("is null for any other error", () => {
    expect(egressProfileProblems(new ApiError(422, "x", { reason: "other", problems: [] }))).toBeNull();
    expect(egressProfileProblems(new ApiError(409, "taken"))).toBeNull();
    expect(egressProfileProblems(new Error("boom"))).toBeNull();
  });
});

// PRD #1976 M2: a site-list name is free text, so the path segment must be percent-encoded.
describe("product site-list allowance URLs", () => {
  it.each([
    ["PUT", () => api.adminAllowProductEgressProfile("prod-a", "model cards/v2")],
    ["DELETE", () => api.adminDisallowProductEgressProfile("prod-a", "model cards/v2")],
  ] as const)("%s encodes the list name into one path segment", async (method, call) => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) =>
      fakeResponse(method === "PUT" ? 200 : 204, method === "PUT" ? { egress_profiles: [] } : null),
    );
    vi.stubGlobal("fetch", fetchMock);
    // A write reads the CSRF cookie; this file runs in node, so give it an empty jar.
    vi.stubGlobal("document", { cookie: "" });

    await call();

    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toContain("/admin/products/prod-a/egress-profiles/model%20cards%2Fv2");
    expect((init as RequestInit).method).toBe(method);
  });
});

// Issue #2661: ?view=summary is opt-in; the default calls must keep sending no view.
describe("listRuns / adminListRuns summary view (#2661)", () => {
  const emptyRuns = { runs: [] };
  const stub = () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) =>
      fakeResponse(200, emptyRuns),
    );
    vi.stubGlobal("fetch", fetchMock);
    return fetchMock;
  };

  it("listRuns() sends no query string and no view by default", async () => {
    const fetchMock = stub();
    await api.listRuns();
    expect(String(fetchMock.mock.calls[0][0])).toMatch(/\/runs$/);
  });

  it("view=summary composes with repo_id and issue_iid", async () => {
    const fetchMock = stub();
    await api.listRuns({ repoId: "r1", issueIid: 7, view: "summary" });
    const url = new URL(String(fetchMock.mock.calls[0][0]), "http://x");
    expect(url.pathname.endsWith("/runs")).toBe(true);
    expect(url.searchParams.get("repo_id")).toBe("r1");
    expect(url.searchParams.get("issue_iid")).toBe("7");
    expect(url.searchParams.get("view")).toBe("summary");
  });

  it("view=summary keeps the passive header", async () => {
    const fetchMock = stub();
    await api.listRuns({ passive: true, view: "summary" });
    expect(String(fetchMock.mock.calls[0][0])).toContain("view=summary");
    const init = fetchMock.mock.calls[0][1] as RequestInit;
    expect((init.headers as Record<string, string>)["X-Uzi-Passive"]).toBe("1");
  });

  it("adminListRuns() sends no query string; with view it hits /admin/runs?view=summary", async () => {
    const fetchMock = stub();
    await api.adminListRuns();
    await api.adminListRuns({ view: "summary" });
    expect(String(fetchMock.mock.calls[0][0])).toMatch(/\/admin\/runs$/);
    expect(String(fetchMock.mock.calls[1][0])).toMatch(/\/admin\/runs\?view=summary$/);
  });
});


describe("milestone reset transport", () => {
  it.each([null, 3])("serializes explicit reset completion revision %s", async revision => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(200, { server_side: true }));
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("document", { cookie: "" });
    await api.submitRunInput("r1", "approve_plan", "", undefined, true, undefined, 4, {
      reconciliation: { mode: "reset", reason: "Scope changed", expected_completion_revision: revision },
      expected_reset_state_digest: "digest",
    });
    expect(JSON.parse(fetchMock.mock.calls[0][1]?.body as string)).toEqual({
      kind: "approve_plan", body: "", override_capabilities: true, expected_gate_revision: 4,
      expected_reset_state_digest: "digest",
      reconciliation: { mode: "reset", reason: "Scope changed", expected_completion_revision: revision },
    });
  });
  it("leaves ordinary request bodies unchanged and adds only explicit audit cursors", async () => {
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(200, {}));
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("document", { cookie: "" });
    await api.submitRunInput("r1", "approve_plan");
    expect(JSON.parse(fetchMock.mock.calls[0][1]?.body as string)).toEqual({ kind: "approve_plan", body: "" });
    await api.getRun("r1");
    await api.getRun("r1", 12);
    expect(fetchMock.mock.calls[1][0]).toBe("/api/runs/r1");
    expect(fetchMock.mock.calls[2][0]).toBe("/api/runs/r1?reconciliation_before_gate_revision=12");
  });
});


describe("harness overflow HTTP contract", () => {
  it.each([true, false])("PUTs explicit %s to its independent endpoint", async enabled => {
    const body = { harness_overflow_enabled: enabled };
    const fetchMock = vi.fn(async (_url: string, _init?: RequestInit) => fakeResponse(200, body));
    vi.stubGlobal("fetch", fetchMock);
    vi.stubGlobal("document", { cookie: "uzi_csrf=csrf-value" });
    expect(await api.setHarnessOverflow(enabled)).toEqual(body);
    expect(fetchMock.mock.calls).toEqual([["/api/me/harness-overflow", {
      method: "PUT", credentials: "same-origin",
      headers: { "Content-Type": "application/json", "X-CSRF-Token": "csrf-value" },
      body: JSON.stringify(body),
    }]]);
  });
});

describe("forge connection reads and the unauthorized handler (#4817)", () => {
  function stub401() {
    vi.stubGlobal("fetch", vi.fn(async () => fakeResponse(401, { error: "unauthorized" })));
    vi.stubGlobal("document", { cookie: "" });
  }

  it("a 401 from listConnectionsBackground rejects with ApiError and does not trip the handler", async () => {
    const handler = vi.fn();
    setUnauthorizedHandler(handler);
    stub401();
    await expect(api.listConnectionsBackground()).rejects.toBeInstanceOf(ApiError);
    expect(handler).not.toHaveBeenCalled();
  });

  it("control: a 401 from listConnections does trip the handler", async () => {
    const handler = vi.fn();
    setUnauthorizedHandler(handler);
    stub401();
    await expect(api.listConnections()).rejects.toBeInstanceOf(ApiError);
    expect(handler).toHaveBeenCalledTimes(1);
  });
});
