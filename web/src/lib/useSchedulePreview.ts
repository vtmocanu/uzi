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
const PREVIEW_BATCH_SIZE = 3;

// useSchedulePreview: a null request is idle. A key change (request or refreshKey) shows
// loading at once, and a result is exposed only while its key is the current key. The request is
// sent after debounceMs through setTimeout (also when 0, so a burst of renders in one tick
// coalesces). Cleanup clears the timer and aborts in-flight requests so only the latest key publishes.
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
    const controller = new AbortController();
    const isCurrent = () => !controller.signal.aborted && currentKey.current === key;
    const fetchPreview = async (body: ScheduleSettingsPreviewRequest) => {
      try {
        return await api.previewScheduleSettings(body, controller.signal);
      } catch {
        return null;
      }
    };
    const loadPreviews = async () => {
      if (!isCurrent()) return;
      const fetchRepos = (ids: string[]) => ids.map((repo_id) => fetchPreview({ ...req, repo_id }));
      const [preview, ...others] = await Promise.all([
        fetchPreview(req),
        ...fetchRepos(repoIds.slice(0, PREVIEW_BATCH_SIZE - 1)),
      ]);
      let providerCandidates = preview?.provider_candidates;
      const intersect = (results: (ScheduleSettingsPreview | null)[]) => {
        for (const result of results) {
          if (!result?.provider_candidates) {
            providerCandidates = undefined;
            return;
          }
          const eligible = new Set(result.provider_candidates.map(({ id }) => id));
          providerCandidates = providerCandidates?.filter(({ id }) => eligible.has(id));
        }
      };
      intersect(others);
      // Keep only the intersection as each batch finishes. No further requests can
      // recover a missing result or add an option to an empty intersection.
      for (let start = PREVIEW_BATCH_SIZE - 1;
        start < repoIds.length && isCurrent() && providerCandidates?.length;
        start += PREVIEW_BATCH_SIZE) {
        intersect(await Promise.all(fetchRepos(repoIds.slice(start, start + PREVIEW_BATCH_SIZE))));
      }
      if (isCurrent()) setPublished({ key, preview, providerCandidates });
    };
    const timer = setTimeout(() => { void loadPreviews(); }, debounceMs);
    return () => {
      clearTimeout(timer);
      controller.abort();
    };
  }, [key, debounceMs]);

  const visible = published && key !== null && published.key === key ? published : null;
  const view = useMemo(() => (visible?.preview ? schedulePreviewView(visible.preview) : null), [visible]);
  if (key === null) return IDLE;
  if (!visible) return LOADING;
  if (!visible.preview) return ERROR;
  return { status: "ready", preview: visible.preview, view, providerCandidates: visible.providerCandidates };
}
