import type { RunMessage } from "./api";

/** Accounting evidence is retained in the stream but carries no visible activity. */
export function isAccountingStatus(message: RunMessage): boolean {
  const payload = message.payload;
  return message.kind === "status" && payload !== null && typeof payload === "object"
    && "event" in payload && payload.event === "codex_response_usage";
}

/** A Codex cross-check usage checkpoint is an accounting-only status frame that has no
 *  transcript presentation. Kept apart from isAccountingStatus, which keys response ids. */
export function isUsageCheckpoint(message: RunMessage): boolean {
  const payload = message.payload;
  return message.kind === "status" && payload !== null && typeof payload === "object"
    && "event" in payload && payload.event === "codex_usage_checkpoint";
}

/** The model-written "Now" line (PRD #2603) lives on the run progress card; as a transcript
 *  event it would only render as an unrenderable-kind row. */
export function isProgressNote(message: RunMessage): boolean {
  return message.kind === "progress_note";
}

/** A SummaryRunner pass's usage (issue #2686) is an accounting-only frame: the usage panel
 *  folds it from the message list, and it has no transcript presentation. */
export function isSummaryUsage(message: RunMessage): boolean {
  return message.kind === "summary_usage";
}
