import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { GITLEAKS_DEFAULT_RULE_IDS, GITLEAKS_MODULE_SUM, GITLEAKS_RULE_IDS_VERSION } from "../src/gitleaks-rule-ids.js";

// issue #4918: scripts/gen-gitleaks-rule-ids.sh falls back to the baked gitleaks binary only when the module
// download is UNAVAILABLE (including an unreachable checksum database). A failure in which Go found a hash that
// disagrees with a recorded one (`checksum mismatch`, `SECURITY ERROR`, `checksum missing from sumdb`) is terminal. Hermetic: the real script is copied into a scratch tree, `go` is a stand-in on PATH, and
// the "baked binary" is a file holding the vendored ids in the config shape the script reads. Nothing touches the
// network, the module cache or the real agent/src.

const here = path.dirname(fileURLToPath(import.meta.url));
const realScript = path.resolve(here, "../../scripts/gen-gitleaks-rule-ids.sh");
const vendored = path.resolve(here, "../src/gitleaks-rule-ids.ts");
const MODULE = "github.com/zricethezav/gitleaks/v8";

/** The failure each stand-in `go mod download` reports, as Go prints it: JSON `Error` on stdout, the same text on stderr. */
const FAILURES: Record<string, string> = {
  unavailable: `${MODULE}@${GITLEAKS_RULE_IDS_VERSION}: Get "https://proxy.golang.org/x": dial tcp: lookup proxy.golang.org: no such host`,
  "checksum database unreachable": `${MODULE}@${GITLEAKS_RULE_IDS_VERSION}: verifying module: ${MODULE}@${GITLEAKS_RULE_IDS_VERSION}: Get "https://sum.golang.org/lookup/x": dial tcp: lookup sum.golang.org: no such host`,
  "checksum database lookup refused": `${MODULE}@${GITLEAKS_RULE_IDS_VERSION}: verifying module: reading https://sum.golang.org/lookup/x: 410 Gone`,
  "go.sum mismatch": `${MODULE}@${GITLEAKS_RULE_IDS_VERSION}: verifying module: checksum mismatch\\n\\tdownloaded: h1:AAAA\\n\\tgo.sum:     h1:BBBB\\n\\nSECURITY ERROR\\nThis download does NOT match an earlier download recorded in go.sum.`,
  "checksum database mismatch": `${MODULE}@${GITLEAKS_RULE_IDS_VERSION}: verifying module: checksum mismatch\\n\\tdownloaded: h1:AAAA\\n\\tsum.golang.org: h1:BBBB\\n\\nSECURITY ERROR\\nThis download does NOT match the one reported by the checksum server.`,
  // One row per terminal alternative on its own, so each alternative of the script's pattern is pinned.
  "checksum mismatch alone": `verifying ${MODULE}@${GITLEAKS_RULE_IDS_VERSION}: checksum mismatch`,
  "SECURITY ERROR alone": `${MODULE}@${GITLEAKS_RULE_IDS_VERSION}: SECURITY ERROR\\nThis download does NOT match the one reported by the checksum server.`,
  "checksum missing from sumdb alone": `${MODULE}@${GITLEAKS_RULE_IDS_VERSION}: verifying module: checksum missing from sumdb response`,
};
/** A generic failure line with no verification marker, for the rows that put the marker on one channel only. */
const GENERIC = "exit status 1";

let tmp: string;
let repo: string;

function install(failure: string, stderrFailure = failure): void {
  const bin = path.join(tmp, "bin");
  fs.mkdirSync(bin, { recursive: true });
  // The stand-in `go`: `mod download -json` fails with the chosen text (stdout JSON `Error`, and `stderrFailure` on
  // stderr); `version -m <file>` reports the pinned module.
  fs.writeFileSync(path.join(bin, "go"), [
    "#!/usr/bin/env bash",
    'case "$1 $2" in',
    '  "mod download")',
    `    printf '{\\n\\t"Path": "${MODULE}",\\n\\t"Error": "%s"\\n}\\n' '${failure.replaceAll("'", "")}'`,
    `    printf 'go: %s\\n' '${stderrFailure.replaceAll("\\n", " ").replaceAll("\\t", " ").replaceAll("'", "")}' >&2`,
    "    exit 1 ;;",
    '  "version -m")',
    "    printf '%s: go1.25.0\\n\\tpath\\tcmd\\n\\tmod\\t%s\\t%s\\t%s\\n' \"$3\" \"$FAKE_MODULE\" \"$FAKE_VERSION\" \"$FAKE_SUM\"",
    "    exit 0 ;;",
    "esac",
    "exit 99",
    "",
  ].join("\n"), { mode: 0o755 });
  // The "baked binary": the config lines the script reads, one [[rules]] table per vendored id.
  fs.writeFileSync(path.join(tmp, "gitleaks"),
    ['title = "gitleaks config"', ...[...GITLEAKS_DEFAULT_RULE_IDS].flatMap((id) => ["[[rules]]", `id = "${id}"`])].join("\n") + "\n");
}

function generate(): { status: number | null; stderr: string; generated: string | undefined } {
  const run = spawnSync("bash", [path.join(repo, "scripts/gen-gitleaks-rule-ids.sh")], {
    cwd: tmp,
    encoding: "utf8",
    timeout: 60_000,
    env: {
      ...process.env,
      PATH: `${path.join(tmp, "bin")}${path.delimiter}${process.env.PATH ?? ""}`,
      TMPDIR: path.join(tmp, "scratch"),
      GITLEAKS_RULE_IDS_FALLBACK_BIN: path.join(tmp, "gitleaks"),
      FAKE_MODULE: MODULE,
      FAKE_VERSION: GITLEAKS_RULE_IDS_VERSION,
      FAKE_SUM: GITLEAKS_MODULE_SUM,
    },
  });
  const dest = path.join(repo, "agent/src/gitleaks-rule-ids.ts");
  return { status: run.status, stderr: run.stderr, generated: fs.existsSync(dest) ? fs.readFileSync(dest, "utf8") : undefined };
}

beforeEach(() => {
  tmp = fs.mkdtempSync(path.join(os.tmpdir(), "gen-rule-ids-"));
  repo = path.join(tmp, "repo");
  fs.mkdirSync(path.join(repo, "scripts"), { recursive: true });
  fs.mkdirSync(path.join(repo, "agent/src"), { recursive: true });
  fs.mkdirSync(path.join(tmp, "scratch"));
  fs.copyFileSync(realScript, path.join(repo, "scripts/gen-gitleaks-rule-ids.sh"));
});
afterEach(() => fs.rmSync(tmp, { recursive: true, force: true }));

describe("gen-gitleaks-rule-ids.sh: when the baked binary stands in for the module", () => {
  for (const name of ["unavailable", "checksum database unreachable", "checksum database lookup refused"]) {
    it(`an unavailable download falls back to the identity-checked binary, and reproduces the vendored file byte for byte: ${name}`, () => {
      install(FAILURES[name]!);
      const run = generate();
      assert.equal(run.status, 0, run.stderr);
      assert.match(run.stderr, /module download failed .*trying the baked binary/);
      assert.doesNotMatch(run.stderr, /blocked: go reported a module verification failure/);
      assert.equal(run.generated, fs.readFileSync(vendored, "utf8"));
    });
  }

  const terminal = (failure: string, stderrFailure = failure) => () => {
    install(failure, stderrFailure);
    const run = generate();
    assert.notEqual(run.status, 0, "exits non-zero");
    assert.match(run.stderr, /blocked: go reported a module verification failure/);
    assert.doesNotMatch(run.stderr, /trying the baked binary/);
    assert.equal(run.generated, undefined, "nothing was written");
  };
  for (const name of ["go.sum mismatch", "checksum database mismatch", "checksum mismatch alone", "SECURITY ERROR alone",
    "checksum missing from sumdb alone"]) {
    it(`a verification failure is terminal, never a fall back: ${name}`, terminal(FAILURES[name]!));
  }
  // Each channel is read on its own: the marker only in the stdout JSON, then only on stderr.
  it("a verification failure is terminal when only the stdout JSON names it",
    terminal(FAILURES["checksum mismatch alone"]!, GENERIC));
  it("a verification failure is terminal when only stderr names it",
    terminal(GENERIC, FAILURES["checksum mismatch alone"]!));
});
