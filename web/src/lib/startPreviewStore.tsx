// Shared, scoped cache for the run-start preview (issue #3261). A provider holds one
// GET /me/effective-settings and one start-preview POST per distinct choice for each
// SCOPE, a scope being one (user, refresh generation). A surface bumps `generation` when it
// refreshes its start prerequisites; `null` means it has not applied its first prerequisites,
// so nothing is fetched. No timers.
//
// Ordering rule: a response is published only while (a) the effect that requested it is still
// live (its passive cleanup has not run) AND (b) its scope and key match the latest commit.
// The layout effect records the commit before React runs passive cleanups. Every scope
// object is created without mutating state during render, so React StrictMode's double
// render and double effect run are harmless. The per-scope promise
// maps keep that to one request each. After A -> B -> A the first A scope is a different
// object and stays dead. A user change or logout drops every published value.

import { createContext, useContext, useEffect, useLayoutEffect, useMemo, useRef, useState, type ReactNode } from "react";
import { api } from "./api";
import type { EffectiveSettings, StartPreview, StartPreviewRequest } from "./apiTypes";
import { useOptionalAuth } from "../auth/AuthContext";
import { startPreviewKey, startPreviewView, type StartPreviewViewModel } from "./startPreview";

interface Scope {
  userId: string | null;
  generation: number | null;
  get: Promise<EffectiveSettings> | null;
  posts: Map<string, Promise<StartPreview>>;
}

interface StoreValue {
  scope: Scope;
}

const StoreContext = createContext<StoreValue | null>(null);

export function StartPreviewProvider({ generation, children }: { generation: number | null; children: ReactNode }) {
  const userId = useOptionalAuth()?.user?.id ?? null;
  const value = useMemo<StoreValue>(
    () => ({ scope: { userId, generation, get: null, posts: new Map() } }),
    [userId, generation],
  );
  return <StoreContext.Provider value={value}>{children}</StoreContext.Provider>;
}

function scopeGet(scope: Scope): Promise<EffectiveSettings> {
  // Inside a promise chain so a synchronous throw (a missing method) becomes a rejection.
  scope.get ??= Promise.resolve().then(() => api.getEffectiveSettings());
  return scope.get;
}

function scopePost(scope: Scope, key: string, request: StartPreviewRequest): Promise<StartPreview> {
  let p = scope.posts.get(key);
  if (!p) {
    p = Promise.resolve().then(() => api.previewStartSettings(request));
    scope.posts.set(key, p);
  }
  return p;
}

interface Published {
  scope: Scope;
  key: string;
  preview: StartPreview | null;
  effective: EffectiveSettings | null;
}

export interface StartPreviewResult {
  status: "idle" | "loading" | "ready" | "error";
  view: StartPreviewViewModel | null;
  preview: StartPreview | null;
  effective: EffectiveSettings | null;
}

// useStartPreview returns null outside a provider (the surface renders nothing). A null
// request means "do not fetch" (status idle).
export function useStartPreview(request: StartPreviewRequest | null, requireFresh = false): StartPreviewResult | null {
  const store = useContext(StoreContext);
  const key = request ? startPreviewKey(request) : null;
  const requestRef = useRef(request);
  const [published, setPublished] = useState<Published | null>(null);
  const scope = store?.scope ?? null;
  const userId = scope?.userId ?? null;

  useEffect(() => {
    requestRef.current = request;
  });

  // A different user (or logout) never sees the previous user's value.
  useEffect(() => {
    setPublished((p) => (p && p.scope.userId !== userId ? null : p));
  }, [userId]);

  // The scope the latest COMMIT carries. Layout effects run synchronously during commit, before
  // any passive cleanup, so this moves the moment a new scope commits; the passive cleanup below
  // can run a task later, and a response settling in that gap must not publish.
  const current = useRef({ scope, key });
  useLayoutEffect(() => {
    current.current = { scope, key };
  }, [scope, key]);

  useEffect(() => {
    const req = requestRef.current;
    if (!scope || !req || key === null || scope.userId === null || scope.generation === null) return;
    let live = true;
    void Promise.allSettled([scopeGet(scope), scopePost(scope, key, req)]).then(([g, p]) => {
      if (!live || current.current.scope !== scope || current.current.key !== key) return;
      const preview = p.status === "fulfilled" ? p.value ?? null : null;
      setPublished({
        scope,
        key,
        preview,
        effective: g.status === "fulfilled" ? g.value : null,
      });
    });
    return () => {
      live = false;
    };
  }, [scope, key]);

  const contextual = request?.repo_id != null;
  // Context-free displays can keep their last prediction while refreshing. Issue
  // start controls must only see a confirmation from the current generation.
  const visible = published && published.scope.userId === userId && published.key === key &&
    (!(contextual || requireFresh) || published.scope === scope) ? published : null;
  const view = useMemo(
    () => (visible?.preview ? startPreviewView(visible.preview, visible.effective) : null),
    [visible],
  );
  if (!store) return null;
  if (key === null || (contextual && userId === null)) return { status: "idle", view: null, preview: null, effective: null };
  if (!visible) return { status: "loading", view: null, preview: null, effective: null };
  if (!visible.preview) return { status: "error", view: null, preview: null, effective: visible.effective };
  return { status: "ready", view, preview: visible.preview, effective: visible.effective };
}
