import { afterEach, describe, expect, it, vi } from "vitest";
import { api } from "./api";
import { ApiError } from "./apiError";

// The real client's eval routes (PRD #4814): the abort signal reaches fetch, the holdout upload is a
// raw JSON body with the CSRF echo, and the admin digest rides the path unescaped.

afterEach(() => vi.unstubAllGlobals());

type Call = [string, RequestInit];
function stubFetch(respond: (url: string, init: RequestInit) => Response = () => new Response("{}")) {
  const fetch = vi.fn(async (url: string, init?: RequestInit) => respond(url, init ?? {}));
  vi.stubGlobal("fetch", fetch);
  return fetch;
}
const callsOf = (fetch: ReturnType<typeof stubFetch>) => fetch.mock.calls as unknown as Call[];

const DIGEST = `sha256:${"ab".repeat(32)}`;

describe("abort signal", () => {
  it("reaches fetch on the eval reads and is absent when the caller passes none", async () => {
    vi.stubGlobal("document", { cookie: "", hidden: false });
    const fetch = stubFetch();
    const ctl = new AbortController();
    await api.listEvals(undefined, ctl.signal);
    await api.getEval("e 1", ctl.signal);
    await api.getEvalHoldout("e1", "att-1", ctl.signal);
    await api.getEval("e1");
    const calls = callsOf(fetch);
    expect(calls[0][1].signal).toBe(ctl.signal);
    expect(calls[1][1].signal).toBe(ctl.signal);
    expect(calls[2][1].signal).toBe(ctl.signal);
    expect(calls[3][1].signal).toBeUndefined();
    expect(calls.map(([url]) => url)).toEqual(["/api/evals", "/api/evals/e%201", "/api/evals/e1/holdout?attempt=att-1", "/api/evals/e1"]);
  });

  it("rejects with the abort error when the signal fires mid-request", async () => {
    vi.stubGlobal("document", { cookie: "", hidden: false });
    vi.stubGlobal(
      "fetch",
      vi.fn((_url: string, init?: RequestInit) => new Promise((_resolve, reject) => {
        init?.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
      })),
    );
    const ctl = new AbortController();
    const pending = api.getEval("e1", ctl.signal);
    ctl.abort();
    await expect(pending).rejects.toMatchObject({ name: "AbortError" });
  });

  it("encodes the list cursor", async () => {
    vi.stubGlobal("document", { cookie: "", hidden: false });
    const fetch = stubFetch();
    await api.listEvals("a+b/c==");
    expect(callsOf(fetch)[0][0]).toBe("/api/evals?cursor=a%2Bb%2Fc%3D%3D");
  });
});

describe("comparison transport", () => {
  it("sends one encoded selector per abortable GET and keeps explicit IDs ordered", async () => {
    vi.stubGlobal("document", { cookie: "", hidden: false });
    const fetch = stubFetch();
    const { signal } = new AbortController();
    const fingerprint = "ab".repeat(32);
    await api.compareEvals({ ids: ["second/id", "first+id"] }, signal);
    await api.compareEvals({ fingerprint }, signal);
    const calls = callsOf(fetch);
    expect(calls.map(([url]) => url)).toEqual([
      "/api/evals/compare?ids=second%2Fid%2Cfirst%2Bid",
      `/api/evals/compare?fingerprint=${fingerprint}`,
    ]);
    for (const [, init] of calls) expect(init).toMatchObject({ method: "GET", signal, credentials: "same-origin" });
  });

  it("PUTs numeric owner-wide weights with CSRF and accepts the empty 204", async () => {
    vi.stubGlobal("document", { cookie: "uzi_csrf=tok", hidden: false });
    const fetch = stubFetch(() => new Response(null, { status: 204 }));
    const weights = { quality: 23.45, cost: 0, active_time: 100 };
    await api.putEvalWeights(weights);
    const [[url, init]] = callsOf(fetch);
    expect(url).toBe("/api/evals/weights");
    expect(init).toMatchObject({
      method: "PUT",
      body: JSON.stringify(weights),
      headers: { "Content-Type": "application/json", "X-CSRF-Token": "tok" },
      credentials: "same-origin",
    });
  });
});

describe("eval writes", () => {
  it("send JSON with the CSRF echo and reach the documented routes", async () => {
    vi.stubGlobal("document", { cookie: "uzi_csrf=tok", hidden: false });
    const fetch = stubFetch();
    await api.confirmEval("e1", { revision: 3, confirm_grading: true, confirm_cross_grading: false });
    await api.cancelEval("e1");
    await api.deleteEval("e1");
    await api.verifyEvalHoldout("e1");
    await api.putEvalPublicationPolicy("r1", { revision: 0, draft_pr_enabled: false });
    const calls = callsOf(fetch);
    expect(calls.map(([url, init]) => `${init.method} ${url}`)).toEqual([
      "POST /api/evals/e1/confirm",
      "POST /api/evals/e1/cancel",
      "DELETE /api/evals/e1",
      "POST /api/evals/e1/holdout/verify",
      "PUT /api/evals/publication/r1",
    ]);
    expect(JSON.parse(calls[0][1].body as string)).toEqual({ revision: 3, confirm_grading: true, confirm_cross_grading: false });
    for (const [, init] of calls) expect((init.headers as Record<string, string>)["X-CSRF-Token"]).toBe("tok");
  });

  it("surfaces a refused confirm as an ApiError carrying the whole payload", async () => {
    vi.stubGlobal("document", { cookie: "", hidden: false });
    stubFetch(() => new Response(JSON.stringify({ id: "e1", revision: 4, status: "draft", error: "publication admission changed" }), { status: 409 }));
    const err = await api.confirmEval("e1", { revision: 3, confirm_grading: true, confirm_cross_grading: true }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).status).toBe(409);
    expect((err as ApiError).message).toBe("publication admission changed");
    expect((err as ApiError).body).toMatchObject({ id: "e1", revision: 4, status: "draft" });
  });
});

describe("extendEval", () => {
  it("posts the seconds and the idempotency key to the eval's extend route with the CSRF echo", async () => {
    vi.stubGlobal("document", { cookie: "uzi_csrf=tok", hidden: false });
    const fetch = stubFetch(() => new Response(JSON.stringify({ id: "e 1", wall_extensions: [] }), { status: 200 }));
    await expect(api.extendEval("e 1", { seconds: 3600, idempotency_key: "k-1" })).resolves.toMatchObject({ id: "e 1" });
    const [url, init] = callsOf(fetch)[0];
    expect(`${init.method} ${url}`).toBe("POST /api/evals/e%201/extend");
    expect(JSON.parse(init.body as string)).toEqual({ seconds: 3600, idempotency_key: "k-1" });
    expect((init.headers as Record<string, string>)["X-CSRF-Token"]).toBe("tok");
  });

  it("surfaces a refusal with its reason, limit and room, so the page can word it", async () => {
    vi.stubGlobal("document", { cookie: "", hidden: false });
    stubFetch(() => new Response(
      JSON.stringify({ error: "over the cap", reason: "eval_extend_over_cap", limit_seconds: 14400, room_seconds: 14400 }),
      { status: 409 },
    ));
    const err = await api.extendEval("e1", { seconds: 99999, idempotency_key: "k" }).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).status).toBe(409);
    expect((err as ApiError).body).toMatchObject({ reason: "eval_extend_over_cap", limit_seconds: 14400, room_seconds: 14400 });
  });
});

describe("putEvalHoldout", () => {
  it("sends the raw file as application/json with CSRF, and passive when hidden", async () => {
    vi.stubGlobal("document", { cookie: "uzi_csrf=tok", hidden: true });
    const fetch = stubFetch(() => new Response(JSON.stringify({ version: 1, revision: 2 }), { status: 200 }));
    const file = new File(['{"image_digest":"x"}'], "holdout.txt", { type: "text/plain" });
    await expect(api.putEvalHoldout("e/1", file)).resolves.toEqual({ version: 1, revision: 2 });
    const [url, init] = callsOf(fetch)[0];
    expect(url).toBe("/api/evals/e%2F1/holdout");
    expect(init.method).toBe("PUT");
    expect(init.body).toBe(file);
    expect(init.credentials).toBe("same-origin");
    expect(init.headers).toEqual({
      "Content-Type": "application/json",
      "X-CSRF-Token": "tok",
      "X-Uzi-Passive": "1",
    });
  });

  it("refuses a file over 2 MiB before any fetch, with the server's reason code", async () => {
    vi.stubGlobal("document", { cookie: "", hidden: false });
    const fetch = stubFetch();
    const big = new File([new Uint8Array(2 * 1024 * 1024 + 1)], "big.json");
    const err = await api.putEvalHoldout("e1", big).catch((e: unknown) => e);
    expect(err).toBeInstanceOf(ApiError);
    expect((err as ApiError).status).toBe(413);
    expect((err as ApiError).body).toMatchObject({ reason: "holdout_too_large" });
    expect(fetch).not.toHaveBeenCalled();
  });

  it("accepts a file of exactly 2 MiB", async () => {
    vi.stubGlobal("document", { cookie: "", hidden: false });
    const fetch = stubFetch(() => new Response("{}"));
    await api.putEvalHoldout("e1", new File([new Uint8Array(2 * 1024 * 1024)], "max.json"));
    expect(fetch).toHaveBeenCalledTimes(1);
  });

  it("turns a refusal into an ApiError with the parsed payload and signs out on a 401", async () => {
    vi.stubGlobal("document", { cookie: "", hidden: false });
    stubFetch(() => new Response(JSON.stringify({ error: "holdout verification is unavailable", reason: "holdouts_disabled" }), { status: 503 }));
    const err = await api.putEvalHoldout("e1", new File(["{}"], "h.json")).catch((e: unknown) => e);
    expect((err as ApiError).status).toBe(503);
    expect((err as ApiError).body).toEqual({ error: "holdout verification is unavailable", reason: "holdouts_disabled" });

    stubFetch(() => new Response("", { status: 401 }));
    const unauthorized = await api.putEvalHoldout("e1", new File(["{}"], "h.json")).catch((e: unknown) => e);
    expect((unauthorized as ApiError).status).toBe(401);
    expect((unauthorized as ApiError).message).toBe("request failed (401)");
  });
});

describe("admin holdout images", () => {
  it("puts the digest in the path raw, never percent-encoded", async () => {
    vi.stubGlobal("document", { cookie: "uzi_csrf=tok", hidden: false });
    const fetch = stubFetch(() => new Response(null, { status: 204 }));
    await api.adminPutHoldoutImage(DIGEST);
    await api.adminDeleteHoldoutImage(DIGEST);
    await api.adminListHoldoutImages();
    const calls = callsOf(fetch);
    expect(calls[0][0]).toBe(`/api/admin/holdout-images/${DIGEST}`);
    expect(calls[0][0]).toContain("sha256:");
    expect(calls[0][0]).not.toContain("%3A");
    expect(calls[0][1].method).toBe("PUT");
    expect(calls[1][0]).toBe(`/api/admin/holdout-images/${DIGEST}`);
    expect(calls[1][1].method).toBe("DELETE");
    expect(calls[2][0]).toBe("/api/admin/holdout-images");
  });

  it.each([
    "sha256:ABCD" + "0".repeat(60),
    "sha256:" + "a".repeat(63),
    "sha256:" + "a".repeat(65),
    "sha512:" + "a".repeat(64),
    `${DIGEST}/../x`,
    `${DIGEST}?x=1`,
    "",
  ])("rejects %j as an invalid digest without fetching", async (digest) => {
    vi.stubGlobal("document", { cookie: "", hidden: false });
    const fetch = stubFetch();
    for (const call of [api.adminPutHoldoutImage, api.adminDeleteHoldoutImage]) {
      const err = await call(digest).catch((e: unknown) => e);
      expect(err).toBeInstanceOf(ApiError);
      expect((err as ApiError).status).toBe(400);
      expect((err as ApiError).body).toMatchObject({ reason: "invalid_digest" });
    }
    expect(fetch).not.toHaveBeenCalled();
  });
});

describe("owner eval report", () => {
  it("uses the owner session and forwards the signal on report, cleanup and binary patch routes", async () => {
    vi.stubGlobal("document", { cookie: "uzi_csrf=tok", hidden: true });
    const bytes = new Uint8Array([0, 10, 255]);
    const fetch = stubFetch((url) => new Response(
      url.endsWith("/patch") ? bytes : '{"publication_id":"p/1","stage":"released"}',
    ));
    const { signal } = new AbortController();
    await api.getEvalReport("e/1", signal);
    await expect(api.verifyEvalPublicationCleanup("p/1", signal)).resolves.toEqual({ publication_id: "p/1", stage: "released" });
    const patch = await api.getEvalPatch("e/1", "t/1", signal);
    expect(patch).toBeInstanceOf(Blob);
    expect(new Uint8Array(await patch.arrayBuffer())).toEqual(bytes);
    const calls = callsOf(fetch);
    expect(calls.map(([url, init]) => `${init.method} ${url}`)).toEqual([
      "GET /api/evals/e%2F1/report",
      "POST /api/evals/publication/verify-cleanup/p%2F1",
      "GET /api/evals/e%2F1/trials/t%2F1/patch",
    ]);
    for (const [, init] of calls) {
      expect(init).toMatchObject({
        credentials: "same-origin", signal,
        headers: { "X-CSRF-Token": "tok", "X-Uzi-Passive": "1" },
      });
      expect(init.body).toBeUndefined();
    }
  });

  it("preserves distinct int64 app IDs in live-target CI evidence", async () => {
    const name = 'unit example "app_id":9007199254740993, evidence';
    stubFetch(() => new Response(
      '{"admission_summary":{"publication":{"expected_check_pairs":[{"app_id":9007199254740992,"name":"unit"}]}},"publications":[{"ci_on_live_target":{"checks":[' +
      `{"app_id":9007199254740992,"name":${JSON.stringify(name)}},{"app_id":9007199254740993,"name":"unit"},{"app_id":4,"name":"unit"}` +
      ']}}]}',
    ));
    const report = await api.getEvalReport("e1");
    expect(report.publications?.[0]?.ci_on_live_target?.checks.map((check) => check.app_id))
      .toEqual(["9007199254740992", "9007199254740993", 4]);
    expect(report.publications?.[0]?.ci_on_live_target?.checks[0].name).toBe(name);
    expect(report.admission_summary.publication?.expected_check_pairs?.[0].app_id).toBe(9007199254740992);
  });

  it("parses a patch refusal as an ApiError and aborts an in-flight download", async () => {
    vi.stubGlobal("document", { cookie: "", hidden: false });
    stubFetch(() => new Response('{"error":"eval not found"}', { status: 404 }));
    await expect(api.getEvalPatch("e1", "t1")).rejects.toMatchObject({
      status: 404, body: { error: "eval not found" },
    });

    vi.stubGlobal("fetch", vi.fn((_url: string, init?: RequestInit) => new Promise((_resolve, reject) => {
      init?.signal?.addEventListener("abort", () => reject(new DOMException("aborted", "AbortError")));
    })));
    const controller = new AbortController();
    const pending = api.getEvalPatch("e1", "t1", controller.signal);
    controller.abort();
    await expect(pending).rejects.toMatchObject({ name: "AbortError" });
  });
});
