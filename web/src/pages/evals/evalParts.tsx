// Small pieces the Evals list and detail pages share (PRD #4814). Everything here renders
// server values as React text nodes; nothing reaches dangerouslySetInnerHTML.

import { useCallback, useEffect, useState, type ReactNode } from "react";
import { api } from "../../lib/api";
import type { EvalStatus, EvalTrial, EvalView } from "../../lib/apiTypes";
import { maskRepoPath } from "../../lib/demoMask";
import { useDemoMode } from "../../lib/demoMode";
import { formatDuration } from "../../lib/evalDuration";
import { Badge, cx, type BadgeTone } from "../../components/ui";

const EVAL_STATUS: Record<EvalStatus, { label: string; tone: BadgeTone; live?: boolean }> = {
  draft: { label: "Draft", tone: "neutral" },
  running: { label: "Running", tone: "info", live: true },
  grading: { label: "Grading", tone: "plan", live: true },
  completed: { label: "Completed", tone: "ok" },
  cancelled: { label: "Cancelled", tone: "neutral" },
  failed: { label: "Failed", tone: "danger" },
};

const TRIAL_STATUS: Record<EvalTrial["status"], { label: string; tone: BadgeTone; live?: boolean }> = {
  not_started: { label: "Not started", tone: "neutral" },
  running: { label: "Running", tone: "info", live: true },
  completed: { label: "Completed", tone: "ok" },
  failed: { label: "Failed", tone: "danger" },
  infra_failure: { label: "Infrastructure failure", tone: "warning" },
  cancelled: { label: "Cancelled", tone: "neutral" },
};

// The status is the badge's TEXT; the tone and the dot only add to it. An unknown value from a
// newer server still reads as its own word rather than vanishing.
function StatusBadge({ entry, raw }: { entry?: { label: string; tone: BadgeTone; live?: boolean }; raw: string }) {
  return (
    <Badge tone={entry?.tone ?? "neutral"} dot={entry?.live} pulse={entry?.live}>
      {entry?.label ?? humanReason(raw)}
    </Badge>
  );
}

export function EvalStatusBadge({ status }: { status: EvalStatus }) {
  return <StatusBadge entry={EVAL_STATUS[status]} raw={status} />;
}

/**
 * A trial's status. A trial that never started but carries a reason (the server leaves unstarted
 * trials of a cancelled eval not_started with failure_reason "cancelled") says why, so it does not
 * read as waiting for its turn.
 */
export function TrialStatusBadge({ status, reason }: { status: EvalTrial["status"]; reason?: string }) {
  const entry = TRIAL_STATUS[status];
  if (status === "not_started" && reason && entry) {
    return <StatusBadge entry={{ ...entry, label: `${entry.label} (${humanReason(reason).toLowerCase()})` }} raw={status} />;
  }
  return <StatusBadge entry={entry} raw={status} />;
}

/** A reason code as a phrase: `configuration_invalidated` reads "Configuration invalidated". */
export function humanReason(code: string): string {
  const words = code.replace(/[_-]+/g, " ").trim();
  return words ? words.charAt(0).toUpperCase() + words.slice(1) : code;
}

/** The frozen view needs no more polling once the eval is terminal, or a draft nobody confirmed. */
export function isEvalSettled(view: EvalView): boolean {
  return view.status !== "running" && view.status !== "grading";
}

/** A trial wall limit, exact like the draft review's confirm line: a CLI or API limit such as 7199 s must not round. */
export function formatWall(seconds: number): string {
  if (!Number.isSafeInteger(seconds) || seconds <= 0) return "Not set";
  return formatDuration(seconds);
}

/** "A1": the candidate's letter and the trial's ordinal. */
export function trialLabel(trial: Pick<EvalTrial, "candidate" | "ordinal">): string {
  return `${trial.candidate.toUpperCase()}${trial.ordinal}`;
}

/**
 * The page's signature: each candidate's letter in a small square, filled for A and outlined for
 * B, so the two read apart by shape as well as by letter. The same mark heads the candidate card
 * and every trial row, which ties a trial back to its configuration at a glance.
 */
export function CandidateMark({ label, size = "sm" }: { label: string; size?: "sm" | "lg" }) {
  const filled = label.toLowerCase() === "a";
  return (
    <span
      aria-hidden="true"
      className={cx(
        "inline-flex shrink-0 items-center justify-center rounded-md font-semibold leading-none",
        size === "lg" ? "h-9 w-9 text-base" : "h-5 w-5 text-[11px]",
        filled ? "bg-brand text-on-brand" : "border-2 border-brand text-brand",
      )}
    >
      {label.toUpperCase()}
    </span>
  );
}

/** A server timestamp in the viewer's locale, with the machine value on the element. */
export function LocalTime({ iso }: { iso: string }) {
  const date = new Date(iso);
  if (Number.isNaN(date.getTime())) return <span>{iso}</span>;
  return <time dateTime={iso}>{date.toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" })}</time>;
}

/**
 * Resolves a frozen repo_id to the owner's repo path from the existing repo collection. Until the
 * list arrives, or for a repo the owner no longer has, the UUID itself is the label.
 */
export function useRepoLabels(): (repoId: string) => string {
  const demo = useDemoMode();
  const [paths, setPaths] = useState<ReadonlyMap<string, string>>(() => new Map());
  useEffect(() => {
    let live = true;
    api.listRepos().then(
      (res) => {
        if (live) setPaths(new Map(res.repos.map((r) => [r.id, r.path_with_namespace])));
      },
      () => {
        // The UUID fallback stays; a label is not worth an error banner.
      },
    );
    return () => {
      live = false;
    };
  }, []);
  return useCallback((repoId: string) => {
    const path = paths.get(repoId);
    return path ? maskRepoPath(path, demo) : repoId;
  }, [paths, demo]);
}

// The primary-button look on a router link (a "Create eval" destination is navigation, not an action).
export const LINK_BUTTON_CLASS =
  "inline-flex h-9 shrink-0 select-none items-center justify-center gap-1.5 rounded-lg bg-brand px-4 text-sm font-medium text-on-brand transition-colors hover:bg-brand-hover";

export function SectionHeading({ id, children }: { id: string; children: ReactNode }) {
  return (
    <h2 id={id} className="text-sm font-semibold text-fg">
      {children}
    </h2>
  );
}

// A label/value grid. dt and dd stay siblings so a screen reader pairs them.
export function Facts({ rows }: { rows: [string, ReactNode][] }) {
  return (
    <dl className="grid grid-cols-1 gap-x-6 gap-y-3 text-sm sm:grid-cols-[max-content_1fr]">
      {rows.map(([label, value]) => (
        <div key={label} className="contents">
          <dt className="text-muted">{label}</dt>
          <dd className="-mt-2.5 min-w-0 break-words text-fg sm:mt-0">{value}</dd>
        </div>
      ))}
    </dl>
  );
}

export function Mono({ children }: { children: ReactNode }) {
  return <code className="break-all font-mono text-[12.5px] text-fg">{children}</code>;
}
