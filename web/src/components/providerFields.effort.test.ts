import { describe, expect, it } from "vitest";
import { buildModelMap, rowsFromMap } from "./providerFields";

// Issue #5115: an effort chosen on an optional row with no model is refused like a stray context window,
// never silently dropped on save.
describe("buildModelMap effort on an empty optional row", () => {
  it("refuses an effort without a model", () => {
    const rows = rowsFromMap({ haiku: { model: "gw-small" } });
    rows.opus.effort = "high";
    expect(buildModelMap(rows, "claude")).toEqual({ error: "Opus has an effort but no model." });
  });

  it("keeps the effort once the row has a model", () => {
    const rows = rowsFromMap({ haiku: { model: "gw-small" } });
    rows.opus.model = "gw-big";
    rows.opus.effort = "high";
    expect(buildModelMap(rows, "claude")).toEqual({
      map: { haiku: { model: "gw-small" }, opus: { model: "gw-big", effort: "high" } },
    });
  });

  it("still skips an empty optional row that carries nothing", () => {
    const rows = rowsFromMap({ haiku: { model: "gw-small" } });
    expect(buildModelMap(rows, "claude")).toEqual({ map: { haiku: { model: "gw-small" } } });
  });
});
