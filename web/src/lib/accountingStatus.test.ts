import { describe, expect, it } from "vitest";
import type { RunMessage } from "./api";
import { isAccountingStatus, isUsageCheckpoint } from "./accountingStatus";

const msg = (kind: string, payload: unknown): RunMessage => ({ seq: 1, kind, payload } as unknown as RunMessage);

describe("isUsageCheckpoint", () => {
  it("is true for a codex_usage_checkpoint status", () => {
    expect(isUsageCheckpoint(msg("status", { event: "codex_usage_checkpoint", subtype: "cross_check", modelUsage: {} }))).toBe(true);
  });
  it("is false for other events, kinds and payload shapes", () => {
    expect(isUsageCheckpoint(msg("status", { event: "codex_response_usage" }))).toBe(false);
    expect(isUsageCheckpoint(msg("result", { event: "codex_usage_checkpoint" }))).toBe(false);
    expect(isUsageCheckpoint(msg("status", { event: "other" }))).toBe(false);
    expect(isUsageCheckpoint(msg("status", null))).toBe(false);
    expect(isUsageCheckpoint(msg("status", "codex_usage_checkpoint"))).toBe(false);
  });
  it("is not folded into isAccountingStatus", () => {
    expect(isAccountingStatus(msg("status", { event: "codex_usage_checkpoint" }))).toBe(false);
  });
});
