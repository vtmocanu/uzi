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
      const requests = [req, ...repoIds.map((repo_id) => ({ ...req, repo_id }))];
      const results: (ScheduleSettingsPreview | null)[] = [];
      // Check each repo once. A failed request makes the roster unknown but still lets
      // the other requests finish. A superseded draft stops before dispatching more work.
      for (let start = 0; start < requests.length && isCurrent(); start += PREVIEW_BATCH_SIZE) {
        const batch = requests.slice(start, start + PREVIEW_BATCH_SIZE);
        results.push(...await Promise.all(batch.map(fetchPreview)));
      }
      if (!isCurrent()) return;

      const [preview = null, ...others] = results;
      const rosters = others.map((result) => result?.provider_candidates);
      const providerCandidates = rosters.every((roster) => roster !== undefined)
        ? preview?.provider_candidates?.filter((candidate) =>
          rosters.every((roster) => roster?.some(({ id }) => id === candidate.id)))
        : undefined;
      setPublished({ key, preview, providerCandidates });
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
