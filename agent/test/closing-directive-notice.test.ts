import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { closingNoticeLine } from "../src/closing-directive-notice.js";

// issue #5042 — the text of the owner-facing closing-directive notice.
const sha = (n: number): string => n.toString(16).padStart(40, "a");

describe("closingNoticeLine", () => {
  it("names the commits by full SHA and carries no commit text and no claim about uploading", () => {
    const text = closingNoticeLine([sha(1), sha(2)]);
    assert.ok(text.includes(sha(1)) && text.includes(sha(2)));
    assert.match(text, /2 commit\(s\)/);
    assert.match(text, /closing keyword for the source issue/);
    assert.match(text, /publication-time guard refuses a non-closing delivery whose outgoing history contains a closing directive$/);
    assert.doesNotMatch(text, /reword|upload|publish/i);
    assert.doesNotMatch(text, /and \d+ more/);
  });

  it("lists ten SHAs and counts the rest", () => {
    const shas = Array.from({ length: 11 }, (_, i) => sha(i + 1));
    const text = closingNoticeLine(shas);
    for (const s of shas.slice(0, 10)) assert.ok(text.includes(s));
    assert.ok(!text.includes(shas[10]!));
    assert.match(text, /11 commit\(s\)/);
    assert.match(text, /and 1 more; the publication-time guard/);
  });

  it("throws on an empty list and on anything that is not a 40-hex SHA", () => {
    assert.throws(() => closingNoticeLine([]));
    for (const bad of ["", "abc123", sha(1).toUpperCase(), `${sha(1)}0`, "Fix the thing; Closes #1"]) {
      assert.throws(() => closingNoticeLine([sha(1), bad]), bad);
    }
  });
});
