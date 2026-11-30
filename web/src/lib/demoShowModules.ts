// Issue #4883 — "Show modules in demo mode" preference.
//
// Per-device preference, persisted in localStorage under `uzi_demo_show_modules`. While demo
// mode is on (see demoMode.ts) runtime module nav entries are hidden by default; turning
// this on shows them again. The store is a copy of demoMode.ts's external-store pattern
// (cached snapshot, in-tab subscribers, cross-tab `storage` listener, useSyncExternalStore)
// because the same shape applies: many components read one key and must re-render live.
// Every localStorage access is wrapped in try/catch and a failed/missing read means OFF.
import { useSyncExternalStore } from "react";

const KEY = "uzi_demo_show_modules";

// isDemoShowModules reads the persisted flag. A missing window or a throwing store is OFF;
// "1" is what setDemoShowModules writes and "true" is also accepted.
export function isDemoShowModules(): boolean {
  if (typeof window === "undefined") return false;
  try {
    const raw = window.localStorage.getItem(KEY);
    return raw === "1" || raw === "true";
  } catch {
    return false;
  }
}

// Cached snapshot for getSnapshot: refreshed on set, on a cross-tab `storage` event and when
// a subscriber attaches, so rendering does no localStorage I/O.
let cachedSnapshot = isDemoShowModules();

const subscribers = new Set<() => void>();
let storageListenerAttached = false;

function notifyLocal(): void {
  for (const cb of subscribers) cb();
}

// The `storage` event fires only in OTHER tabs; react to our key or key === null (clear()).
function onStorage(e: StorageEvent): void {
  if (e.key === KEY || e.key === null) {
    cachedSnapshot = isDemoShowModules();
    notifyLocal();
  }
}

// setDemoShowModules persists the flag (try/catch) and notifies in-tab subscribers directly,
// since the writing tab raises no `storage` event. The cache is recomputed from the store so
// a throwing setItem leaves the snapshot agreeing with what actually persisted.
export function setDemoShowModules(on: boolean): void {
  if (typeof window !== "undefined") {
    try {
      window.localStorage.setItem(KEY, on ? "1" : "0");
    } catch {
      // Private-mode / quota errors are ignored; the in-tab notify below still fires.
    }
  }
  cachedSnapshot = isDemoShowModules();
  notifyLocal();
}

// subscribeDemoShowModules registers a subscriber, re-syncs the cache (a pre-mount write that
// bypassed the setter), and attaches the one window `storage` listener while any subscriber
// exists.
export function subscribeDemoShowModules(cb: () => void): () => void {
  cachedSnapshot = isDemoShowModules();
  subscribers.add(cb);
  if (!storageListenerAttached && typeof window !== "undefined") {
    window.addEventListener("storage", onStorage);
    storageListenerAttached = true;
  }
  return () => {
    subscribers.delete(cb);
    if (subscribers.size === 0 && storageListenerAttached && typeof window !== "undefined") {
      window.removeEventListener("storage", onStorage);
      storageListenerAttached = false;
    }
  };
}

function getSnapshot(): boolean {
  return cachedSnapshot;
}

function getServerSnapshot(): boolean {
  return false;
}

export function useDemoShowModules(): boolean {
  return useSyncExternalStore(subscribeDemoShowModules, getSnapshot, getServerSnapshot);
}
