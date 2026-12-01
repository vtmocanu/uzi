// @vitest-environment jsdom
import { afterEach, beforeEach, describe, it, expect, vi } from "vitest";
import { act, cleanup, renderHook } from "@testing-library/react";
import {
  isDemoShowModules,
  setDemoShowModules,
  subscribeDemoShowModules,
  useDemoShowModules,
} from "./demoShowModules";

// Same Map-backed Storage stub as demoMode.test.ts (this jsdom build has no localStorage).
function makeStorage(): Storage {
  const m = new Map<string, string>();
  return {
    getItem: (k: string) => (m.has(k) ? m.get(k)! : null),
    setItem: (k: string, v: string) => void m.set(k, String(v)),
    removeItem: (k: string) => void m.delete(k),
    clear: () => m.clear(),
    key: (i: number) => [...m.keys()][i] ?? null,
    get length() {
      return m.size;
    },
  } as Storage;
}

beforeEach(() => {
  Object.defineProperty(window, "localStorage", { configurable: true, value: makeStorage() });
});

afterEach(() => {
  cleanup();
  setDemoShowModules(false);
  vi.restoreAllMocks();
});

describe("isDemoShowModules / setDemoShowModules", () => {
  it("defaults to off when nothing is stored", () => {
    expect(isDemoShowModules()).toBe(false);
  });

  it("reads off when the store throws on read", () => {
    vi.spyOn(window.localStorage, "getItem").mockImplementation(() => {
      throw new Error("access denied");
    });
    expect(isDemoShowModules()).toBe(false);
  });

  it("round-trips on/off through localStorage", () => {
    setDemoShowModules(true);
    expect(isDemoShowModules()).toBe(true);
    expect(window.localStorage.getItem("uzi_demo_show_modules")).toBe("1");
    setDemoShowModules(false);
    expect(isDemoShowModules()).toBe(false);
  });

  it("swallows a throwing setItem and leaves both the store and the hook off", () => {
    vi.spyOn(window.localStorage, "setItem").mockImplementation(() => {
      throw new Error("quota exceeded");
    });
    const { result } = renderHook(() => useDemoShowModules());
    expect(result.current).toBe(false);
    expect(() => act(() => setDemoShowModules(true))).not.toThrow();
    expect(isDemoShowModules()).toBe(false);
    expect(result.current).toBe(false);
  });
});

describe("subscribeDemoShowModules", () => {
  it("notifies an in-tab subscriber on set, and stops after unsubscribe", () => {
    const cb = vi.fn();
    const unsubscribe = subscribeDemoShowModules(cb);
    setDemoShowModules(true);
    expect(cb).toHaveBeenCalledTimes(1);
    unsubscribe();
    setDemoShowModules(false);
    expect(cb).toHaveBeenCalledTimes(1);
  });
});

describe("useDemoShowModules", () => {
  it("re-renders live through the setter", () => {
    const { result } = renderHook(() => useDemoShowModules());
    expect(result.current).toBe(false);
    act(() => setDemoShowModules(true));
    expect(result.current).toBe(true);
    act(() => setDemoShowModules(false));
    expect(result.current).toBe(false);
  });

  it("follows a cross-tab write signalled by a storage event for its key only", () => {
    const { result } = renderHook(() => useDemoShowModules());
    expect(result.current).toBe(false);
    window.localStorage.setItem("uzi_demo_show_modules", "1");
    // An unrelated key does not notify, so the hook keeps its cached value.
    act(() => {
      window.dispatchEvent(new StorageEvent("storage", { key: "other" }));
    });
    expect(result.current).toBe(false);
    act(() => {
      window.dispatchEvent(new StorageEvent("storage", { key: "uzi_demo_show_modules" }));
    });
    expect(result.current).toBe(true);
    expect(isDemoShowModules()).toBe(true);
  });
});
