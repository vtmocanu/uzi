// @vitest-environment jsdom
//
// The pending-extend memory (issue #5142): which answers settle a request, and where the request
// is kept while one has not.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { ApiError } from "../../lib/apiError";
import { clearIntent, isDefiniteExtendAnswer, newExtendKey, parseExtendMinutes, readIntent, writeIntent } from "./extendIntent";

// The prototype of the page's own sessionStorage: in this environment the global Storage class need not be it.
const storageProto = () => Object.getPrototypeOf(window.sessionStorage) as Storage;

const refusal = (status: number, reason: string) => new ApiError(status, "text", { error: "text", reason });

beforeEach(() => {
  window.sessionStorage.clear();
});

afterEach(() => {
  vi.restoreAllMocks();
  vi.unstubAllGlobals();
  clearIntent("u1", "e1");
  clearIntent("u2", "e1");
  clearIntent("u1", "e2");
});

describe("isDefiniteExtendAnswer", () => {
  it.each([
    [409, "eval_idempotency_conflict"],
    [409, "eval_extend_disabled"],
    [409, "eval_state_conflict"],
    [409, "eval_extend_wall_exceeded"],
    [409, "eval_extend_deadline_passed"],
    [409, "eval_extend_worker_unsupported"],
    [409, "eval_extend_cap_disabled"],
    [409, "eval_extend_over_cap"],
    [409, "eval_extend_over_ceiling"],
    [409, "eval_extend_over_timer_limit"],
    [400, "invalid_eval_request"],
    [404, "eval_resource_not_found"],
  ])("settles a %i that carries %s", (status, reason) => {
    expect(isDefiniteExtendAnswer(refusal(status, reason))).toBe(true);
  });

  it("settles any 404, even one with no reason (nothing was recorded for an eval that is not there)", () => {
    expect(isDefiniteExtendAnswer(new ApiError(404, "not found"))).toBe(true);
  });

  it.each([
    ["the busy eval, the one ambiguous 409", refusal(409, "eval_extend_contended")],
    ["a sign-out", new ApiError(401, "request failed (401)")],
    ["a CSRF refusal", new ApiError(403, "csrf token mismatch", { error: "csrf token mismatch" })],
    ["a read-only credential", new ApiError(403, "read-only credential", { error: "read-only credential" })],
    ["a 500", new ApiError(500, "request failed (500)")],
    ["a 502 with a reason the server never gives an extend", refusal(502, "eval_extend_over_cap")],
    ["a 429", new ApiError(429, "slow down", { error: "slow down" })],
    ["an unrecognized 409 reason", refusal(409, "some_new_reason")],
    ["a 409 with no reason", new ApiError(409, "conflict", { error: "conflict" })],
    ["a lost connection", new TypeError("Failed to fetch")],
    ["an abort", new DOMException("aborted", "AbortError")],
    ["a non-error", undefined],
  ])("leaves %s open: the request may have been recorded", (_name, err) => {
    expect(isDefiniteExtendAnswer(err)).toBe(false);
  });
});

describe("parseExtendMinutes", () => {
  it.each([
    ["1", 1],
    [" 90 ", 90],
    ["35791394", 35791394],
  ])("accepts %j as %i minutes", (raw, minutes) => {
    expect(parseExtendMinutes(raw)).toBe(minutes);
  });

  it.each(["", " ", "0", "00", "-5", "1.5", "1e3", "90m", "two", "35791395", "123456789"])("refuses %j", (raw) => {
    expect(parseExtendMinutes(raw)).toBeNull();
  });
});

describe("newExtendKey", () => {
  it("is a different, accepted key each time", () => {
    const a = newExtendKey();
    const b = newExtendKey();
    expect(a).not.toBe(b);
    for (const key of [a, b]) expect(new TextEncoder().encode(key).length).toBeGreaterThanOrEqual(1);
  });

  it("still makes one where crypto.randomUUID does not exist (an insecure context)", () => {
    vi.stubGlobal("crypto", { getRandomValues: crypto.getRandomValues.bind(crypto) });
    const key = newExtendKey();
    expect(key).toMatch(/^[0-9a-f]{32}$/);
    expect(newExtendKey()).not.toBe(key);
  });
});

describe("the pending request's storage", () => {
  it("keeps {key, seconds} in sessionStorage under the user and the eval", () => {
    writeIntent("u1", "e1", { key: "k-1", seconds: 7200 });
    expect(window.sessionStorage.getItem("uzi.evalExtendPending.u1.e1")).toBe('{"key":"k-1","seconds":7200}');
    expect(readIntent("u1", "e1")).toEqual({ key: "k-1", seconds: 7200 });
    // Another user, or another eval, sees nothing.
    expect(readIntent("u2", "e1")).toBeNull();
    expect(readIntent("u1", "e2")).toBeNull();
  });

  it("clears it from storage", () => {
    writeIntent("u1", "e1", { key: "k-1", seconds: 60 });
    clearIntent("u1", "e1");
    expect(window.sessionStorage.getItem("uzi.evalExtendPending.u1.e1")).toBeNull();
    expect(readIntent("u1", "e1")).toBeNull();
  });

  it.each([
    ["not JSON", "{"],
    ["not an object", "7"],
    ["no key", '{"seconds":60}'],
    ["an empty key", '{"key":"","seconds":60}'],
    ["a non-numeric duration", '{"key":"k","seconds":"60"}'],
    ["a fractional duration", '{"key":"k","seconds":60.5}'],
  ])("reads a stored value that is %s as nothing", (_name, raw) => {
    window.sessionStorage.setItem("uzi.evalExtendPending.u1.e1", raw);
    expect(readIntent("u1", "e1")).toBeNull();
  });

  it("holds the request in memory when storage rejects the write, and a later good write supersedes it", () => {
    const set = vi.spyOn(storageProto(), "setItem").mockImplementation(() => {
      throw new DOMException("quota", "QuotaExceededError");
    });
    writeIntent("u1", "e1", { key: "k-mem", seconds: 3600 });
    expect(window.sessionStorage.getItem("uzi.evalExtendPending.u1.e1")).toBeNull();
    expect(readIntent("u1", "e1")).toEqual({ key: "k-mem", seconds: 3600 });
    expect(readIntent("u2", "e1")).toBeNull();

    set.mockRestore();
    writeIntent("u1", "e1", { key: "k-disk", seconds: 120 });
    expect(readIntent("u1", "e1")).toEqual({ key: "k-disk", seconds: 120 });
    expect(window.sessionStorage.getItem("uzi.evalExtendPending.u1.e1")).toContain("k-disk");
  });

  it("clears the in-memory copy too", () => {
    vi.spyOn(storageProto(), "setItem").mockImplementation(() => {
      throw new DOMException("quota", "QuotaExceededError");
    });
    writeIntent("u1", "e1", { key: "k-mem", seconds: 3600 });
    clearIntent("u1", "e1");
    expect(readIntent("u1", "e1")).toBeNull();
  });

  it("reads nothing, rather than throwing, where storage cannot be read or removed", () => {
    writeIntent("u1", "e1", { key: "k-1", seconds: 60 });
    vi.spyOn(storageProto(), "getItem").mockImplementation(() => {
      throw new DOMException("denied", "SecurityError");
    });
    vi.spyOn(storageProto(), "removeItem").mockImplementation(() => {
      throw new DOMException("denied", "SecurityError");
    });
    expect(readIntent("u1", "e1")).toBeNull();
    expect(() => clearIntent("u1", "e1")).not.toThrow();
  });
});
