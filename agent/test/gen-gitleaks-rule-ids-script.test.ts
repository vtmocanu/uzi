import { afterEach, beforeEach, describe, it } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { GITLEAKS_DEFAULT_RULE_IDS, GITLEAKS_MODULE_SUM, GITLEAKS_RULE_IDS_VERSION } from "../src/gitleaks-rule-ids.js";

// issue #4918: scripts/gen-gitleaks-rule-ids.sh falls back to the baked gitleaks binary only when the module
// download is UNAVAILABLE, including a checksum database Go could not reach (subject to the limit below). A verification failure is terminal:
// a hash mismatch or a missing checksum-database entry, or a failure of Go's verification step whose text names no
// recognised transport shape (so an unrecognised one fails closed). The classification is a text match; the
// script's header records the limit that server-supplied detail inside Go's errors can steer it, and that the fall
// back output is pinned regardless. Hermetic: the real script is copied into a scratch tree, `go` is a stand-in on
// PATH, and the "baked binary" is a file holding the vendored ids in the config shape the script reads. Nothing
// touches the network, the module cache or the real agent/src.

const here = path.dirname(fileURLToPath(import.meta.url));
const realScript = path.resolve(here, "../../scripts/gen-gitleaks-rule-ids.sh");
const vendored = path.resolve(here, "../src/gitleaks-rule-ids.ts");
const MODULE = "github.com/zricethezav/gitleaks/v8";
const V = `${MODULE}@${GITLEAKS_RULE_IDS_VERSION}`;
/** Go's wrapping of a checksum-database lookup error (modfetch fetch.go `verifying %s: %v`). */
const SUMDB = `${V}: verifying module: ${V}: Get "https://sum.golang.org/lookup/x"`;

/** Unavailability: each falls back. One row per transport shape the script accepts, so each shape is pinned. */
const FALLBACKS: Record<string, string> = {
  "proxy unreachable": `${V}: Get "https://proxy.golang.org/x": dial tcp: lookup proxy.golang.org: no such host`,
  // No transport shape and no verification step: falls back only because it never names `verifying `.
  "module proxy disabled": `${V}: module lookup disabled by GOPROXY=off`,
  "checksum database unreachable": `${SUMDB}: dial tcp: lookup sum.golang.org: no such host`,
  "checksum database read timeout": `${SUMDB}: read tcp 10.0.0.1:40000->10.0.0.2:443: i/o timeout`,
  "checksum database TLS handshake timeout": `${SUMDB}: net/http: TLS handshake timeout`,
  "checksum database server error": `${V}: verifying module: ${V}: reading https://sum.golang.org/lookup/x: 502 Bad Gateway`,
};

/** Verification failures: each is terminal. */
const TERMINALS: Record<string, string> = {
  "go.sum mismatch": `${V}: verifying module: checksum mismatch\\n\\tdownloaded: h1:AAAA\\n\\tgo.sum:     h1:BBBB\\n\\nSECURITY ERROR\\nThis download does NOT match an earlier download recorded in go.sum.`,
  "checksum database mismatch": `${V}: verifying module: checksum mismatch\\n\\tdownloaded: h1:AAAA\\n\\tsum.golang.org: h1:BBBB\\n\\nSECURITY ERROR\\nThis download does NOT match the one reported by the checksum server.`,
  // Go's verification step failed for a reason that is not a transport-level unavailability.
  "checksum database lookup refused": `${V}: verifying module: ${V}: reading https://sum.golang.org/lookup/x: 410 Gone`,
  "forged checksum database record": `${V}: verifying module: ${V}: cannot authenticate record data in server response`,
  "unsigned checksum database tree": `${V}: verifying module: ${V}: reading tree note: note has no verifiable signatures\\nnote:\\ngo.sum database tree\\n42\\nAAAA=`,
  // Go reports this only for a 47-byte value that does not start with `h1:`.
  "local ziphash mismatch": `verifying ${V}: unexpected ziphash: "h2:${"A".repeat(43)}="`,
  // A transport failure the script does not recognise as unavailability: fails closed.
  "unrecognised checksum database failure": `${V}: verifying module: ${V}: Get "https://sum.golang.org/lookup/x": read tcp 10.0.0.1:40000->10.0.0.2:443: read: connection reset by peer`,
  // A mismatch marker is terminal even beside a transport-shaped detail: one row per marker, so each is pinned.
  "checksum mismatch beside a transport error": `verifying ${V}: checksum mismatch (after dial tcp: lookup proxy.golang.org: no such host)`,
  "SECURITY ERROR beside a transport error": `${V}: SECURITY ERROR (after dial tcp: lookup proxy.golang.org: no such host)`,
  "checksum missing from sumdb beside a transport error": `${V}: verifying module: checksum missing from sumdb response (after dial tcp: lookup sum.golang.org: no such host)`,
};
/** A generic failure line with no verification marker, for the rows that put the marker on one channel only. */
const GENERIC = "exit status 1";

let tmp: string;
let repo: string;

function install(failure: string, stderrFailure = failure, ids: readonly string[] = [...GITLEAKS_DEFAULT_RULE_IDS]): void {
  const bin = path.join(tmp, "bin");
  fs.mkdirSync(bin, { recursive: true });
  // The stand-in `go`: `mod download -json` fails with the chosen text in the stdout JSON `Error` and `stderrFailure`
  // on stderr (by default the same text on both; real Go uses the JSON for a download failure and stderr for a fatal
  // verification failure, which the single-channel rows model); `version -m <file>` reports the pinned module.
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
  // The "baked binary": the config lines the script reads, one [[rules]] table per id (by default the vendored ids).
  fs.writeFileSync(path.join(tmp, "gitleaks"),
    ['title = "gitleaks config"', ...ids.flatMap((id) => ["[[rules]]", `id = "${id}"`])].join("\n") + "\n");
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
  for (const [name, failure] of Object.entries(FALLBACKS)) {
    it(`an unavailable download falls back to the identity-checked binary, and reproduces the vendored file byte for byte: ${name}`, () => {
      install(failure);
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
  for (const [name, failure] of Object.entries(TERMINALS)) {
    it(`a verification failure is terminal, never a fall back: ${name}`, terminal(failure));
  }
  // Each channel is read on its own: the marker only in the stdout JSON, then only on stderr.
  it("a verification failure is terminal when only the stdout JSON names it",
    terminal(TERMINALS["checksum mismatch beside a transport error"]!, GENERIC));
  it("a verification failure is terminal when only stderr names it",
    terminal(GENERIC, TERMINALS["checksum mismatch beside a transport error"]!));

  it("a fall back binary with the pinned identity but a different list is refused by the digest, and nothing is written", () => {
    // Same count and grammar, one id renamed: only the list digest can refuse it.
    const ids = [...GITLEAKS_DEFAULT_RULE_IDS];
    ids[0] = "zz-renamed-rule";
    install(FALLBACKS["proxy unreachable"]!, FALLBACKS["proxy unreachable"]!, ids);
    const run = generate();
    assert.notEqual(run.status, 0, "exits non-zero");
    assert.match(run.stderr, /trying the baked binary/);
    assert.match(run.stderr, /rule id list digest mismatch/);
    assert.equal(run.generated, undefined, "nothing was written");
  });
});
