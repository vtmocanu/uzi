// Debounced, latest-wins fetch of the schedule-settings preview (issue #3260).

import { useEffect, useLayoutEffect, useMemo, useRef, useState } from "react";
import { api } from "./api";
import type { ScheduleSettingsPreview, ScheduleSettingsPreviewRequest, StartPreviewProvider } from "./apiTypes";
import { schedulePreviewKey, schedulePreviewView, type SchedulePreviewView } from "./schedulePreview";

export interface SchedulePreviewResult {
  status: "idle" | "loading" | "ready" | "error";
  preview: ScheduleSettingsPreview | null;
  view: SchedulePreviewView | null;
  /** Present when every requested context returned a roster. */
  providerCandidates?: StartPreviewProvider[];
}

interface Published {
  key: string;
  preview: ScheduleSettingsPreview | null;
  providerCandidates?: StartPreviewProvider[];
}

const IDLE: SchedulePreviewResult = { status: "idle", preview: null, view: null };
const LOADING: SchedulePreviewResult = { status: "loading", preview: null, view: null };
const ERROR: SchedulePreviewResult = { status: "error", preview: null, view: null };

// useSchedulePreview: a null request is idle. A key change (request or refreshKey) shows
// loading at once, and a result is exposed only while its key is the current key. The request is
// sent after debounceMs through setTimeout (also when 0, so a burst of renders in one tick
// coalesces); the timer and any in-flight response are dropped on cleanup, so only the latest
// key publishes.
export function useSchedulePreview(
  request: ScheduleSettingsPreviewRequest | null,
  opts: { debounceMs?: number; refreshKey?: string; otherRepoIds?: string[] } = {},
): SchedulePreviewResult {
  const debounceMs = opts.debounceMs ?? 0;
  const otherRepoIds = opts.otherRepoIds ?? [];
  const key = request ? JSON.stringify([schedulePreviewKey(request), opts.refreshKey, otherRepoIds, debounceMs]) : null;
  const inputRef = useRef({ request, otherRepoIds });
  const currentKey = useRef<string | null>(key);
  const [previousKey, setPreviousKey] = useState(key);
  const [published, setPublished] = useState<Published | null>(null);
  if (previousKey !== key) {
    setPreviousKey(key);
    setPublished(null);
  }

  useEffect(() => {
    inputRef.current = { request, otherRepoIds };
  });

  useLayoutEffect(() => {
    currentKey.current = key;
  }, [key]);

  // The inputRef effect runs first, so these requests match this key.
  useEffect(() => {
    const { request: req, otherRepoIds: repoIds } = inputRef.current;
    if (key === null || !req) return;
    let live = true;
    const fetchPreview = async (body: ScheduleSettingsPreviewRequest) => {
      try {
        return await api.previewScheduleSettings(body);
      } catch {
        return null;
      }
    };
    const timer = setTimeout(() => {
      void Promise.all([
        fetchPreview(req),
        ...repoIds.map((repo_id) => fetchPreview({ ...req, repo_id })),
      ]).then(([preview, ...others]) => {
        if (!live || currentKey.current !== key) return;
        const rosters = others.map((result) => result?.provider_candidates);
        const providerCandidates = rosters.every((roster) => roster !== undefined)
          ? preview?.provider_candidates?.filter((candidate) =>
            rosters.every((roster) => roster?.some(({ id }) => id === candidate.id)))
          : undefined;
        setPublished({ key, preview, providerCandidates });
      });
    }, debounceMs);
    return () => {
      live = false;
      clearTimeout(timer);
    };
  }, [key, debounceMs]);

  const visible = published && key !== null && published.key === key ? published : null;
  const view = useMemo(() => (visible?.preview ? schedulePreviewView(visible.preview) : null), [visible]);
  if (key === null) return IDLE;
  if (!visible) return LOADING;
  if (!visible.preview) return ERROR;
  return { status: "ready", preview: visible.preview, view, providerCandidates: visible.providerCandidates };
}
