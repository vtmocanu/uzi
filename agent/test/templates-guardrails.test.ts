import { describe, it } from "node:test";
import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";

// Every worker template image (PRD #18 + #51) must keep the guardrail-relevant
// layers the base image establishes: the root-entry setpriv drop to the non-root
// `worker` uid (with the distinct cap-less `runner` uid present), and tini as PID 1
// so SIGTERM reaches the worker. A variant may ADD packages but must never drop
// these — this test turns the "keep in lockstep with base" Dockerfile comment into
// an enforced invariant, cheaply (text parse, no docker), before more variants land.

const templatesDir = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../templates");
const codexVersion = fs.readFileSync(new URL("../codex/codex-package.lock", import.meta.url), "utf8")
  .match(/^CODEX_VERSION=(\d+\.\d+\.\d+)$/m)?.[1];
assert.ok(codexVersion, "the Codex lock must declare its version");
const codexVersionPattern = new RegExp(`codex-cli ${codexVersion.replaceAll(".", "\\.")}\\b`);

type ShellQuote = "'" | '"';

interface ShellWord {
  value: string;
  quoted: boolean;
  unquoted: boolean;
}

interface ShellScan {
  commands: ShellWord[][];
  unsupportedOperator: boolean;
  executableSubstitutionHasAddgroup: boolean;
}

const unsupportedGroupShellWords = new Set([
  "if", "then", "elif", "else", "fi", "for", "while", "until", "do", "done",
  "case", "in", "esac", "select", "function", "{", "}", "!", "[[", "]]",
]);

function closingCommandSubstitution(text: string, openIndex: number): number | undefined {
  let depth = 1;
  let quote: ShellQuote | undefined;
  let escaped = false;
  for (let index = openIndex + 1; index < text.length; index += 1) {
    const char = text[index]!;
    if (escaped) {
      escaped = false;
      continue;
    }
    if (char === "\\" && quote !== "'") {
      escaped = true;
      continue;
    }
    if (quote !== undefined) {
      if (char === quote) quote = undefined;
      continue;
    }
    if (char === "'" || char === '"') quote = char;
    else if (char === "(") depth += 1;
    else if (char === ")" && --depth === 0) return index;
  }
  return undefined;
}

function closingBacktick(text: string, openIndex: number): number | undefined {
  let escaped = false;
  for (let index = openIndex + 1; index < text.length; index += 1) {
    const char = text[index]!;
    if (escaped) {
      escaped = false;
      continue;
    }
    if (char === "\\") escaped = true;
    else if (char === "`") return index;
  }
  return undefined;
}

function scanHasPotentialAddgroup(scan: ShellScan): boolean {
  return scan.executableSubstitutionHasAddgroup || scan.commands.some((command) =>
    command.some((word, index) => word.value === "addgroup" && (index === 0 || word.unquoted)),
  );
}

function scanShellCommands(run: string): ShellScan {
  const commands: ShellWord[][] = [];
  let words: ShellWord[] = [];
  let value = "";
  let wordStarted = false;
  let quoted = false;
  let unquoted = false;
  let quote: ShellQuote | undefined;
  let escaped = false;
  let unsupportedOperator = false;
  let executableSubstitutionHasAddgroup = false;

  const finishWord = (): void => {
    if (wordStarted) words.push({ value, quoted, unquoted });
    value = "";
    wordStarted = false;
    quoted = false;
    unquoted = false;
  };
  const finishCommand = (): void => {
    finishWord();
    if (words.length > 0) commands.push(words);
    words = [];
  };

  for (let index = 0; index < run.length; index += 1) {
    const char = run[index]!;
    if (escaped) {
      value += char;
      wordStarted = true;
      quoted = true;
      escaped = false;
      continue;
    }
    if (char === "\\" && quote !== "'") {
      escaped = true;
      continue;
    }
    if (quote !== undefined) {
      if (char === quote) quote = undefined;
      else {
        value += char;
        wordStarted = true;
        if (quote === '"' && char === "$" && run[index + 1] === "(") {
          const close = closingCommandSubstitution(run, index + 1);
          const body = run.slice(index + 2, close);
          unsupportedOperator = true;
          if (scanHasPotentialAddgroup(scanShellCommands(body))) {
            executableSubstitutionHasAddgroup = true;
          }
          if (close !== undefined) {
            value += run.slice(index + 1, close + 1);
            index = close;
          }
        } else if (quote === '"' && char === "`") {
          const close = closingBacktick(run, index);
          const body = run.slice(index + 1, close);
          unsupportedOperator = true;
          if (scanHasPotentialAddgroup(scanShellCommands(body))) {
            executableSubstitutionHasAddgroup = true;
          }
          if (close !== undefined) {
            value += run.slice(index + 1, close + 1);
            index = close;
          }
        }
      }
      continue;
    }
    if (char === "'" || char === '"') {
      quote = char;
      wordStarted = true;
      quoted = true;
      continue;
    }
    if (char === "#" && !wordStarted) break;
    const next = run[index + 1];
    if (char === ";" || (char === "&" && next === "&") || (char === "|" && next === "|")) {
      finishCommand();
      if (char !== ";") index += 1;
      continue;
    }
    if (char === "|" || char === "&" || char === "(" || char === ")" || char === "<" || char === ">" || char === "`") {
      unsupportedOperator = true;
      finishCommand();
      continue;
    }
    if (/\s/.test(char)) {
      finishWord();
      continue;
    }
    value += char;
    wordStarted = true;
    unquoted = true;
  }
  if (quote !== undefined || escaped) unsupportedOperator = true;
  finishCommand();
  return { commands, unsupportedOperator, executableSubstitutionHasAddgroup };
}

// The first RUN's labelled assertions, in order, and the unlabelled base-revision root-ownership
// predicate (byte-copied) the behaviour check compares against.
const FAIL_DEF = 'fail() { echo "worker image assertion failed: $*" >&2; exit 1; };';
// Each labelled group, pinned exactly: the assertion body is byte-identical to the unlabelled
// base-revision chain except the root-ownership one, which captures the record so it can print it.
const ASSERTION_GROUPS: ReadonlyArray<readonly [label: string, group: string]> = [
  ["setpriv lacks --reuid", '{ /bin/setpriv --help 2>&1 | grep -q -- --reuid || fail "setpriv lacks --reuid"; }'],
  ["stat/timeout helpers missing", '{ test -x /bin/stat && test -x /usr/bin/timeout || fail "stat/timeout helpers missing"; }'],
  ["builder root ownership", "{ root_stat=$(/usr/bin/timeout -s KILL 2 /bin/stat -c '%u|%g|%a|%F|%n' -- /) || :; printf '%s\\n' \"$root_stat\" | grep -q '^0|0|[0-7]*|directory|/$' || fail \"builder root ownership: stat of / in the build step printed '$root_stat', want 0|0|<mode>|directory|/ (see e2e/codex-private-ca/README.md 'Build failure triage')\"; }"],
  ["getfacl missing or unexpected", "{ test -x /usr/bin/getfacl && /usr/bin/getfacl --version | grep -q '^getfacl ' || fail \"getfacl missing or unexpected\"; }"],
  ["setfacl missing", '{ test -x /usr/bin/setfacl || fail "setfacl missing"; }'],
  ["git-http-backend missing", '{ test -x "$(git --exec-path)/git-http-backend" || fail "git-http-backend missing"; }'],
  ["uuidgen output not a lowercase v4 UUID", "{ uuidgen --random | grep -E -q '^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$' || fail \"uuidgen output not a lowercase v4 UUID\"; }"],
];
const ORIGINAL_ROOT_PREDICATE = "/usr/bin/timeout -s KILL 2 /bin/stat -c '%u|%g|%a|%F|%n' -- / | grep -q '^0|0|[0-7]*|directory|/$'";

function dockerfileLogicalRuns(text: string): string[] {
  const runs: string[] = [];
  let fragments: string[] | undefined;

  for (const rawLine of text.split("\n")) {
    const line = rawLine.trim();
    if (line === "" || line.startsWith("#")) continue;

    let fragment = line;
    if (fragments === undefined) {
      const start = /^RUN(?:\s+|$)(.*)$/i.exec(line);
      if (start === null) continue;
      fragments = [];
      fragment = start[1]!;
    }

    const continued = /\\\s*$/.test(fragment);
    fragments.push(fragment.replace(/\\\s*$/, ""));
    if (continued) continue;

    runs.push(fragments.join(" "));
    fragments = undefined;
  }

  return runs;
}

function hasUnsupportedGroupShellSyntax(text: string): boolean {
  return dockerfileLogicalRuns(text).some((run) => {
    const scan = scanShellCommands(run);
    const addgroupIndexes = scan.commands.flatMap((command) =>
      command.flatMap((word, index) =>
        (word.value === "addgroup" && (index === 0 || word.unquoted) ? [index] : [])),
    );
    if (scan.executableSubstitutionHasAddgroup) return true;
    if (addgroupIndexes.length === 0) return false;
    if (scan.unsupportedOperator || addgroupIndexes.some((index) => index !== 0)) return true;
    return scan.commands.some((command) => {
      const first = command[0];
      return first !== undefined && !first.quoted && unsupportedGroupShellWords.has(first.value);
    });
  });
}

function hasCommand(text: string, expected: readonly string[]): boolean {
  return dockerfileLogicalRuns(text).some((run) =>
    scanShellCommands(run).commands.some((command) =>
      expected.every((word, index) => command[index]?.value === word)),
  );
}

function hasRequiredSessionGroupMembership(text: string): boolean {
  return (
    hasCommand(text, ["addgroup", "-g", "10004", "codex-session"]) &&
    hasCommand(text, ["addgroup", "worker", "codex-session"]) &&
    hasCommand(text, ["addgroup", "runner", "codex-session"])
  );
}

// The positional operands of a BusyBox `addgroup [-g GID] [-S] [USER] GROUP` (the Alpine templates'
// only form), so an option before them cannot hide a forbidden membership (#1236). Options may
// appear anywhere until `--`, which is at least as permissive as the real getopt. An option this
// parser does not know returns undefined, which the forbidden checks treat as a match (fail closed).
function addgroupOperands(command: readonly ShellWord[]): string[] | undefined {
  const operands: string[] = [];
  let optionsDone = false;
  for (let i = 1; i < command.length; i++) {
    const value = command[i]!.value;
    if (optionsDone || !value.startsWith("-") || value === "-") {
      operands.push(value);
      continue;
    }
    if (value === "--") {
      optionsDone = true;
      continue;
    }
    if (value.startsWith("--")) return undefined;
    const flags = value.slice(1);
    for (let j = 0; j < flags.length; j++) {
      if (flags[j] === "S") continue;
      if (flags[j] !== "g") return undefined;
      // -g takes the rest of this word, else the next word.
      if (j === flags.length - 1) {
        i++;
        if (i >= command.length) return undefined;
      }
      break;
    }
  }
  return operands;
}

function hasAddgroupMembership(text: string, user: string, group: string): boolean {
  return dockerfileLogicalRuns(text).some((run) =>
    scanShellCommands(run).commands.some((command) => {
      if (command[0]?.value !== "addgroup") return false;
      const operands = addgroupOperands(command);
      return operands === undefined || (operands.length === 2 && operands[0] === user && operands[1] === group);
    }),
  );
}

function hasForbiddenProviderWorkerMembership(text: string): boolean {
  return hasAddgroupMembership(text, "runner", "worker") || hasUnsupportedGroupShellSyntax(text);
}

function hasForbiddenCommandSessionMembership(text: string): boolean {
  return hasAddgroupMembership(text, "runner-cmd", "codex-session") || hasUnsupportedGroupShellSyntax(text);
}

function templateDockerfiles(): { name: string; text: string }[] {
  return fs
    .readdirSync(templatesDir, { withFileTypes: true })
    .filter((e) => e.isDirectory())
    .map((e) => {
      const file = path.join(templatesDir, e.name, "Dockerfile");
      return { name: e.name, text: fs.readFileSync(file, "utf8") };
    });
}

function hasRootEntrypointUser(text: string): boolean {
  const stages = text.split(/^FROM runtime AS release[ \t]*$/m);
  if (stages.length !== 2 || /^\s*USER\s+/mi.test(stages[0]!) || /^\s*FROM\s+/mi.test(stages[1]!)) return false;
  const users = [...stages[1]!.matchAll(/^\s*USER\s+([^\r\n]+)$/gmi)];
  return (users.at(-1)?.[1]?.trim() ?? "root") === "root";
}

describe("worker template Dockerfiles keep guardrail layers", () => {
  const dockerfiles = templateDockerfiles();
  // The pinned-Codex install helper + runner-uid guard (PRD #1156 M3a) are SHARED by
  // every template (the ONE packaging path), so read the guard script once and assert
  // its substance below — the Dockerfiles only wire it in.
  const codexGuardScript = fs.readFileSync(path.resolve(templatesDir, "../codex/assert-codex.sh"), "utf8");
  // The shared install helper (PRD #1332 D3 / M5A C2) also leaves the root-owned runtime
  // receipt both worker images depend on. Read it once and assert its substance below —
  // both templates get it identically because they RUN the SAME script (asserted per
  // template), so the receipt cannot drift between images.
  const codexInstallScript = fs.readFileSync(path.resolve(templatesDir, "../codex/install-codex.sh"), "utf8");

  it("finds at least the base template", () => {
    assert.ok(
      dockerfiles.some((d) => d.name === "base"),
      "expected agent/templates/base/Dockerfile to exist",
    );
  });

  for (const { name, text } of dockerfiles) {
    it(`${name}: the first RUN names each failed assertion and keeps the root-ownership acceptance rule`, () => {
      // Each post-install assertion of the first RUN sits in its own `{ ... || fail "<label>"; }` group,
      // so a failed build prints one `worker image assertion failed: <label>` line instead of a bare
      // exit 1 from an anonymous `grep -q` (recommendation: name the tripped assertion).
      const firstRun = dockerfileLogicalRuns(text).find((run) => run.includes("until apk add --no-cache git "));
      assert.ok(firstRun, `${name}/Dockerfile must keep the package-install RUN`);
      assert.ok(firstRun.startsWith(FAIL_DEF), `${name}/Dockerfile's first RUN must define fail() before the apk loop`);
      const afterLoop = firstRun.slice(firstRun.indexOf("; done") + "; done".length).trim();
      assert.ok(afterLoop.startsWith("&& { "), `${name}/Dockerfile's first assertion must be a labelled group`);
      const groups = afterLoop.slice("&& ".length).split(/\s+&&\s+(?=\{ )/);
      assert.deepEqual(groups, ASSERTION_GROUPS.map(([, group]) => group),
        `${name}/Dockerfile: each assertion keeps its exact body inside its own labelled group`);
      // Compatibility control (not red/green evidence: the unlabelled base RUN also parses).
      const syntax = spawnSync("/bin/sh", ["-n", "-c", firstRun], { encoding: "utf8" });
      assert.equal(syntax.status, 0, `${name}/Dockerfile's first RUN must parse under /bin/sh: ${syntax.stderr}`);

      // Candidate behaviour: run fail() plus the root-ownership group with stub helpers. The extraction
      // rewrites the absolute /usr/bin/timeout and /bin/stat paths to quoted "$STUB_DIR/..." stubs in a
      // temp dir (passed through the environment, so a TMPDIR containing spaces still works).
      const rootGroup = groups[ASSERTION_GROUPS.findIndex(([label]) => label === "builder root ownership")]!;
      const dir = fs.mkdtempSync(path.join(os.tmpdir(), "uzi-root-label-"));
      try {
        fs.writeFileSync(path.join(dir, "timeout"), '#!/bin/sh\nshift 3\nexec "$@"\n', { mode: 0o755 });
        fs.writeFileSync(path.join(dir, "stat"), '#!/bin/sh\n[ -n "$STUB_OUT" ] && printf \'%s\\n\' "$STUB_OUT"\nexit "$STUB_RC"\n', { mode: 0o755 });
        const stubbed = (script: string): string =>
          script.replaceAll("/usr/bin/timeout", '"$STUB_DIR/timeout"').replaceAll("/bin/stat", '"$STUB_DIR/stat"');
        const run = (script: string, out: string, rc: number) => spawnSync("/bin/sh", ["-c", stubbed(script)], {
          encoding: "utf8", env: { PATH: process.env.PATH ?? "/usr/bin:/bin", STUB_DIR: dir, STUB_OUT: out, STUB_RC: String(rc) },
        });
        const candidate = `${FAIL_DEF} ${rootGroup}`;
        const mismatch = run(candidate, "0|10001|2755|directory|/", 0);
        assert.equal(mismatch.status, 1);
        assert.ok(mismatch.stderr.includes(
          "worker image assertion failed: builder root ownership: stat of / in the build step printed '0|10001|2755|directory|/'",
        ), mismatch.stderr);
        const empty = run(candidate, "", 1);
        assert.equal(empty.status, 1);
        assert.ok(empty.stderr.includes("worker image assertion failed: builder root ownership: stat of / in the build step printed ''"), empty.stderr);
        // Same stubs through the unlabelled base predicate: identical pass/fail on every input (the
        // acceptance rule is unchanged), and only the candidate names a failure.
        const cases: ReadonlyArray<readonly [out: string, rc: number, passes: boolean]> = [
          ["0|0|755|directory|/", 0, true],
          ["0|0|755|directory|/", 1, true],
          ["0|0|755|directory|/", 137, true],
          ["0|10001|2755|directory|/", 0, false],
          ["0|0|755|regular file|/", 0, false],
          ["", 1, false],
        ];
        for (const [out, rc, passes] of cases) {
          const now = run(candidate, out, rc);
          const before = run(ORIGINAL_ROOT_PREDICATE, out, rc);
          assert.equal(now.status === 0, passes, `candidate on ${JSON.stringify(out)} rc ${rc}`);
          assert.equal(before.status === 0, passes, `base predicate on ${JSON.stringify(out)} rc ${rc}`);
          assert.ok(!before.stderr.includes("worker image assertion failed"));
        }
      } finally {
        fs.rmSync(dir, { recursive: true, force: true });
      }
    });

    it(`${name}: drops to the non-root worker uid via the root-entry setpriv wrapper (PRD #51 A1)`, () => {
      // The image runs as root and the entrypoint setpriv-drops to `worker`; the
      // runtime stage must keep its root identity, and build-only USER switches
      // in release must restore root before the image's entrypoint runs. Both the
      // credential-holding `worker` and the cap-less `runner` uid must exist, and the
      // util-linux setpriv drop wrapper must be installed (busybox's cannot --reuid).
      assert.equal(hasRootEntrypointUser(text), true, `${name}/Dockerfile must start its entrypoint as root`);
      assert.match(text, /adduser\s+-u\s+10001\s+-G\s+worker\b/, `${name}/Dockerfile must create the worker uid (10001)`);
      assert.match(text, /adduser\s+-u\s+10002\s+-G\s+runner\b/, `${name}/Dockerfile must create the runner uid (10002)`);
      assert.equal(hasRequiredSessionGroupMembership(text), true, `${name}/Dockerfile must create the dedicated provider-session reader group in a RUN instruction`);
      assert.equal(hasForbiddenCommandSessionMembership(text), false, `${name}/Dockerfile must keep command roots out of the provider-session reader group`);
      assert.equal(hasForbiddenProviderWorkerMembership(text), false, `${name}/Dockerfile must not grant the provider runner the broad worker group`);
      assert.match(text, /apk add[^\n]*\bsetpriv\b/, `${name}/Dockerfile must install util-linux setpriv (the A1 drop wrapper)`);
      assert.match(
        text,
        /ENTRYPOINT\s*\[\s*"\/usr\/local\/sbin\/uzi-entrypoint"/,
        `${name}/Dockerfile ENTRYPOINT must be the root-entry drop wrapper`,
      );
    });

    it(`${name}: root-entry user guard rejects missing resets and later non-root stages`, () => {
      const missingReset = text.replace(/^USER root[ \t]*$/gm, "");
      assert.notEqual(missingReset, text, "mutation must remove the real release proof's root reset");
      assert.equal(hasRootEntrypointUser(missingReset), false);
      assert.equal(hasRootEntrypointUser(text + "\nUSER worker\n"), false);
      assert.equal(hasRootEntrypointUser(text.replace(/^FROM runtime AS release/m, "USER runner\nFROM runtime AS release")), false);
      assert.equal(hasRootEntrypointUser(text + "\nFROM runtime AS unexpected\n"), false);
    });

    it(`${name}: bakes its own template identity`, () => {
      // The reported-template drift signal depends on each image baking its name.
      assert.match(
        text,
        new RegExp(`ENV\\s+UZI_WORKER_TEMPLATE=${name}\\b`),
        `${name}/Dockerfile must bake ENV UZI_WORKER_TEMPLATE=${name}`,
      );
    });

    it(`${name}: stamps the release into UZI_AGENT_VERSION, v-stripped, empty when unstamped (PRD #113 M1)`, () => {
      // The worker's self-reported version is only meaningful if EVERY template
      // carries the stamp — a template that forgets it silently reports `unknown`
      // for a released image. jvm is NOT `FROM base`, so this is per-Dockerfile.
      //
      // THIS PINS DOCKERFILE TEXT, NOT BUILD BEHAVIOUR — like every other case in
      // this file, and the distinction matters more here than elsewhere. `${VAR#v}`
      // in an ENV is expanded by the Dockerfile PARSER, not by a shell, so
      // api/Dockerfile's `${UZI_VERSION#v}` (which runs inside a RUN, i.e. POSIX sh)
      // is no precedent for it: older buildkit lexers reject `#` as an unsupported
      // modifier outright. The strip was therefore confirmed by an actual build
      // under the kaniko digest CI pins, and a text assertion cannot replace that.
      assert.match(text, /^\s*ARG\s+UZI_AGENT_VERSION=\s*$/m, `${name}/Dockerfile must declare ARG UZI_AGENT_VERSION with an EMPTY default (unstamped -> unknown, never a fake SemVer)`);
      assert.match(
        text,
        /^\s*ENV\s+UZI_AGENT_VERSION=\$\{UZI_AGENT_VERSION#v\}\s*$/m,
        `${name}/Dockerfile must bake ENV UZI_AGENT_VERSION=\${UZI_AGENT_VERSION#v} (bare Model-B coordinate, matching api/Dockerfile's main.version strip)`,
      );
    });

    it(`${name}: installs the pinned devbox binary + nix at build (PRD #18)`, () => {
      // Every template gains the provisioning stack so it works regardless of which
      // image a worker runs. Pinned build-time installs only — no floating
      // `curl | bash`, no runtime download (the prior blockers). Mirrored across all
      // Dockerfiles (self-contained layout); this pins that.
      assert.match(text, /jetify-com\/devbox\/releases\/download/, `${name}/Dockerfile must download the pinned devbox release`);
      assert.match(text, /install -m 0755 .*\/usr\/local\/bin\/devbox/, `${name}/Dockerfile must install devbox mode 0755 (non-owner exec)`);
      assert.match(text, /nix-installer/, `${name}/Dockerfile must install nix at build time`);
      assert.doesNotMatch(text, /get\.jetify\.com\/devbox/, `${name}/Dockerfile must NOT use the floating devbox launcher`);
      // The checksum grep|sha256sum pipe must run under pipefail — BusyBox
      // sha256sum -c exits 0 on empty stdin, so a no-match grep would else skip
      // verification silently (audit L2).
      assert.match(text, /set -o pipefail/, `${name}/Dockerfile must guard the checksum pipe with 'set -o pipefail'`);
    });

    it(`${name}: ships the docker CLI (client only) with NO daemon and NO baked socket (PRD #83 M1)`, () => {
      // Decision 1: docker-cli + compose + buildx go into `base` (both templates); the
      // CLIENT only — there is NO `dockerd` in any image, the daemon is the sidecar.
      assert.match(text, /apk add[^\n]*\bdocker-cli\b/, `${name}/Dockerfile must apk add docker-cli`);
      assert.match(text, /apk add[^\n]*\bacl\b/, `${name}/Dockerfile must apk add acl (#4486)`);
      assert.ok(text.includes("test -x /usr/bin/getfacl"), `${name}/Dockerfile must assert /usr/bin/getfacl is executable (#4486)`);
      // uuidgen (#5272): the changelog fragment guide names fragments with it; busybox has no applet.
      assert.match(text, /apk add[^\n]*\buuidgen\b/, `${name}/Dockerfile must apk add uuidgen (#5272)`);
      assert.ok(
        text.includes("uuidgen --random | grep -E -q"),
        `${name}/Dockerfile must assert uuidgen prints a lowercase v4 UUID at build time (#5272)`,
      );
      // Alpine ships git-http-backend only in the git-daemon subpackage; the native
      // smart-HTTP recovery-restore and forge-fake tests need it on the worker.
      assert.match(text, /apk add[^\n]*\bgit-daemon\b/, `${name}/Dockerfile must apk add git-daemon (git-http-backend)`);
      assert.ok(
        text.includes('test -x "$(git --exec-path)/git-http-backend"'),
        `${name}/Dockerfile must assert git-http-backend is executable in git's exec path`,
      );
      assert.match(text, /apk add[^\n]*\bdocker-cli-compose\b/, `${name}/Dockerfile must apk add docker-cli-compose (compose v2)`);
      assert.match(text, /apk add[^\n]*\bdocker-cli-buildx\b/, `${name}/Dockerfile must apk add docker-cli-buildx`);
      assert.doesNotMatch(text, /\bapk add[^\n]*\bdockerd\b/, `${name}/Dockerfile must NOT install dockerd (the daemon is the sidecar)`);
      // C1: base must bake NO docker socket (the CLI defaults to /var/run/docker.sock when
      // DOCKER_HOST is unset), and DOCKER_HOST must NOT be baked — set at run time only by
      // the keystone resolver when a sidecar is wired, so a sidecar-less docker fails loudly.
      assert.doesNotMatch(text, /docker\.sock/, `${name}/Dockerfile must bake no docker.sock (C1)`);
      assert.doesNotMatch(text, /^\s*ENV\s+DOCKER_HOST\b/m, `${name}/Dockerfile must NOT bake ENV DOCKER_HOST (set at run time only)`);
    });

    it(`${name}: bakes the go/python default toolchain via devbox-global at build time (PRD #83 Q2)`, () => {
      // The owner's default worker toolchain (go + python + pip) goes through the ONE
      // nix/devbox path (no second apk package path), realized into the baked /nix at build
      // time from the committed pinned manifest, and its profile bin added to ENV PATH.
      // Mirrored across both templates (jvm is NOT `FROM base`).
      assert.match(text, /COPY\s+agent\/devbox-global\/devbox\.json\b/, `${name}/Dockerfile must COPY the committed global manifest`);
      // The committed lock PINS the nixpkgs revision; without this COPY the image never
      // sees it and go/python/pip float per rebuild (violating the "everything PINNED"
      // rule). It must precede `devbox global install`.
      assert.match(text, /COPY\s+agent\/devbox-global\/devbox\.lock\b/, `${name}/Dockerfile must COPY the committed global lock (pins nixpkgs)`);
      // Anchor on the concrete COPY/RUN lines (not the prose, which also names
      // "devbox global install") so the ordering check is real: the lock COPY must precede
      // the install RUN, else the image never sees the lock.
      assert.ok(
        text.indexOf("COPY agent/devbox-global/devbox.lock") < text.indexOf("RUN devbox global install"),
        `${name}/Dockerfile must COPY the lock BEFORE 'RUN devbox global install'`,
      );
      assert.match(text, /devbox global install/, `${name}/Dockerfile must realize the global manifest at build time`);
      // PRD #92 M1: PATH points at the STABLE, immutable /opt/uzi-toolchain/bin handle
      // (readlink -f of the realized profile), NOT the mutable devbox `default` profile
      // symlink that advances every image roll and strands stale-seeded /nix volumes.
      assert.match(
        text,
        /ENV PATH="\/opt\/uzi-toolchain\/bin/,
        `${name}/Dockerfile must put /opt/uzi-toolchain/bin on PATH (the stable, immutable toolchain handle)`,
      );
      assert.doesNotMatch(
        text,
        /ENV PATH="[^"]*devbox\/global\/default\/\.devbox\/nix\/profile\/default\/bin/,
        `${name}/Dockerfile must NOT point PATH at the mutable devbox global profile symlink (PRD #92 M1)`,
      );
      // The stable symlink is created from the readlink -f'd realized profile.
      assert.match(
        text,
        /ln -sfn "\$PROFILE" \/opt\/uzi-toolchain/,
        `${name}/Dockerfile must create the stable /opt/uzi-toolchain symlink to the realized profile`,
      );
      // The store-hash marker M2's version-aware seed keys on (the contract this milestone freezes).
      assert.match(
        text,
        /readlink -f \/opt\/uzi-toolchain > \/etc\/uzi-toolchain-profile/,
        `${name}/Dockerfile must bake the /etc/uzi-toolchain-profile store-hash marker (M2 contract)`,
      );
      // Issue #3153: the layout marker the controller's runner-init checks before it creates
      // the /data/runner/.tmp carve-out (fail-closed controller/image skew gate).
      assert.match(
        text,
        /printf 'runner-shared-v1\\n' > \/etc\/uzi-runner-layout/,
        `${name}/Dockerfile must bake /etc/uzi-runner-layout containing runner-shared-v1 (issue #3153)`,
      );
      assert.match(
        text,
        /chown root:root \/etc\/uzi-runner-layout[\s\S]*?chmod 0644 \/etc\/uzi-runner-layout/,
        `${name}/Dockerfile must keep /etc/uzi-runner-layout root-owned 0644 (issue #3153)`,
      );
      // The INDIRECT nix GC root so the seed tar carries the profile and a runner
      // nix-collect-garbage (issue #91) can't reap it.
      assert.match(
        text,
        /ln -sfn \/opt\/uzi-toolchain \/nix\/var\/nix\/gcroots\/uzi-toolchain/,
        `${name}/Dockerfile must register the /nix/var/nix/gcroots/uzi-toolchain GC root`,
      );
      // The fail-closed build assertion: a broken toolchain fails the BUILD, not a silent 127 at
      // run time.
      //
      // This used to assert four literal `command -v <tool>` clauses. That encoding was the
      // defect: the line named five binaries and never grew with devbox.json, so by 0.11.11 it
      // verified 5 of 13 packages while passing. The guard is now a script whose FIRST check is
      // its own coverage against what devbox actually installed, so the invariant worth pinning
      // here is that the script is wired in — not which binaries it happens to name today.
      assert.match(
        text,
        /COPY\s+agent\/devbox-global\/toolchain-guard\.tsv\b/,
        `${name}/Dockerfile must COPY the toolchain guard map`,
      );
      assert.match(
        text,
        /COPY\s+agent\/devbox-global\/assert-toolchain\.sh\b/,
        `${name}/Dockerfile must COPY the toolchain guard script`,
      );
      assert.match(
        text,
        /RUN\s+bash\s+\/tmp\/assert-toolchain\.sh\s+\/tmp\/toolchain-guard\.tsv\b/,
        `${name}/Dockerfile must RUN the fail-closed toolchain guard`,
      );
      // Ordering is load-bearing and silent if wrong: the guard resolves binaries against
      // /opt/uzi-toolchain/bin, so running it before that lands on PATH would fail every build
      // for the wrong reason.
      assert.ok(
        text.indexOf('ENV PATH="/opt/uzi-toolchain/bin') < text.indexOf("RUN bash /tmp/assert-toolchain.sh"),
        `${name}/Dockerfile must put the toolchain on PATH BEFORE running the guard`,
      );
    });

    it(`${name}: wires the PRD #87 browser (shim + M4 launch ENV + fail-closed guard) in lockstep`, () => {
      // The browser rides the shared toolchain, so EVERY template must carry the same runtime
      // wiring. jvm is NOT `FROM base` and does NOT inherit ENV, so forgetting this block on
      // jvm re-creates the M0 SUID abort on every jvm worker — pin it as an invariant here.

      // M1 crash-close shim baked onto PATH (/usr/local/bin, ahead of the un-PATH'd npm bin).
      assert.match(
        text,
        /COPY --chmod=0755 agent\/bin\/agent-browser \/usr\/local\/bin\/agent-browser/,
        `${name}/Dockerfile must bake the agent-browser crash-close shim onto PATH (M1)`,
      );

      // M4 launch ENV: executable path pinned to the STABLE /opt/uzi-toolchain handle (never a
      // rolling /nix/store path), --no-sandbox mandatory + --disable-dev-shm-usage, idle timeout.
      assert.match(
        text,
        /ENV AGENT_BROWSER_EXECUTABLE_PATH=\/opt\/uzi-toolchain\/bin\/chromium/,
        `${name}/Dockerfile must point AGENT_BROWSER_EXECUTABLE_PATH at the stable toolchain handle (M4)`,
      );
      assert.doesNotMatch(
        text,
        /ENV AGENT_BROWSER_EXECUTABLE_PATH=[^\n]*\/nix\/store/,
        `${name}/Dockerfile must NOT point AGENT_BROWSER_EXECUTABLE_PATH at a rolling /nix/store path`,
      );
      assert.match(
        text,
        /ENV AGENT_BROWSER_ARGS="--no-sandbox,--disable-dev-shm-usage"/,
        `${name}/Dockerfile must force --no-sandbox (mandatory) + --disable-dev-shm-usage (M4)`,
      );
      assert.match(
        text,
        /ENV AGENT_BROWSER_IDLE_TIMEOUT_MS=\d+/,
        `${name}/Dockerfile must set a stale-daemon idle timeout (M4)`,
      );

      // Fonts: fontconfig config so screenshots render glyphs, not tofu.
      assert.match(text, /ENV FONTCONFIG_FILE=/, `${name}/Dockerfile must set FONTCONFIG_FILE so fonts resolve`);

      // Fail-closed build guard: agent-browser resolves AND an exit-bounded headless launch.
      // A bare `--version` would never start Chromium, so require the real headless launch
      // wrapped in `timeout` (a hung browser must FAIL the build, not hang the CI job).
      assert.match(text, /command -v agent-browser\b/, `${name}/Dockerfile must assert agent-browser resolves at build (M3)`);
      // The launch is `timeout N "$AGENT_BROWSER_EXECUTABLE_PATH" \ --headless --no-sandbox …`
      // (the flags wrap onto a continuation line), so check the pieces, not one flat line.
      assert.match(
        text,
        /timeout \d+ "\$AGENT_BROWSER_EXECUTABLE_PATH"/,
        `${name}/Dockerfile must exit-bound the headless Chromium launch with 'timeout' (M3)`,
      );
      assert.match(text, /--headless\b/, `${name}/Dockerfile build guard must launch Chromium headless (M3)`);
      assert.match(text, /--dump-dom/, `${name}/Dockerfile build guard must actually launch Chromium (--dump-dom), not a bare --version`);

      // Issue #1082: the shim must ALSO be run behind a fake glibc `ldd` first on PATH — the
      // condition a provisioned nix glibc.bin creates at run time, which the plain image PATH
      // (musl `ldd`) can never reproduce and which made the npm launcher spawn the glibc binary —
      // and one `open about:blank` must go THROUGH the shim (CLI→daemon→Chromium end to end).
      assert.match(text, /ldd \(GNU libc\)/, `${name}/Dockerfile build guard must create a fake glibc ldd (issue #1082)`);
      assert.match(
        text,
        /PATH="[^"]*fake-glibc[^"]*:\$PATH"\s+timeout \d+ agent-browser --version/,
        `${name}/Dockerfile build guard must RUN agent-browser with the fake glibc ldd FIRST on PATH, not merely create it (issue #1082)`,
      );
      assert.match(
        text,
        /timeout \d+ agent-browser --session \S+ open about:blank/,
        `${name}/Dockerfile build guard must open about:blank THROUGH the shim, exit-bounded (issue #1082)`,
      );
      assert.match(
        text,
        /timeout \d+ agent-browser --session \S+ close/,
        `${name}/Dockerfile build guard must close the session it opened (issue #1082)`,
      );
      // The daemon outlives `close` (idle timeout), so the pair runs under a throwaway HOME with
      // a short timeout and the guard must ASSERT nothing was baked, not merely `rm` and hope.
      assert.match(
        text,
        /HOME=\/tmp\/uzi-ab-home AGENT_BROWSER_IDLE_TIMEOUT_MS=\d+ \\\n\s+timeout \d+ agent-browser --session \S+ open about:blank/,
        `${name}/Dockerfile build guard must run the open under a throwaway HOME and a short idle timeout (issue #1082)`,
      );
      assert.match(
        text,
        /\[ ! -e "\$HOME\/\.agent-browser" \]/,
        `${name}/Dockerfile build guard must assert no root-owned agent-browser state was baked under HOME (issue #1082)`,
      );

      // Issue #3907: the uzi-chromium wrapper is baked, launched by the guard (fail-closed,
      // under a throwaway HOME) and driven end to end by agent-browser through the wrapper,
      // all BEFORE the /nix store-perm normalization (the guard runs as root).
      assert.match(
        text,
        /COPY --chmod=0755 agent\/bin\/uzi-chromium \/usr\/local\/bin\/uzi-chromium/,
        `${name}/Dockerfile must bake the uzi-chromium wrapper onto PATH (issue #3907)`,
      );
      assert.match(
        text,
        /HOME=\/tmp\/uzi-chromium-wrap-home \\\n\s+timeout \d+ \/usr\/local\/bin\/uzi-chromium\b[^\n]*--dump-dom/,
        `${name}/Dockerfile build guard must launch the wrapper headless (--dump-dom) under a throwaway HOME, exit-bounded (issue #3907)`,
      );
      assert.match(
        text,
        /AGENT_BROWSER_EXECUTABLE_PATH=\/usr\/local\/bin\/uzi-chromium \\\n\s+AGENT_BROWSER_IDLE_TIMEOUT_MS=\d+ \\\n\s+timeout \d+ agent-browser --session \S+ open about:blank/,
        `${name}/Dockerfile build guard must open about:blank via agent-browser THROUGH the wrapper (issue #3907)`,
      );
      assert.match(
        text,
        /\[ ! -e \/tmp\/uzi-chromium-wrap-home \][\s\S]*\[ ! -e "\$HOME\/\.uzi-chromium" \][\s\S]*\[ ! -e "\$HOME\/\.uzi-agent-browser" \]/,
        `${name}/Dockerfile build guard must assert no wrapper/shim state was baked (issue #3907)`,
      );
      // Every guard agent-browser call (the --version pair included) runs under the throwaway
      // HOME: the shim creates its run-private XDG dirs under a writable HOME on every call, so
      // a call under the image HOME would bake /home/worker/.uzi-agent-browser as root.
      for (const m of text.matchAll(/^.*timeout \d+ agent-browser\b.*$/gm)) {
        const start = text.lastIndexOf("&&", m.index! + m[0].length);
        assert.match(
          text.slice(start, m.index! + m[0].length),
          /HOME=\/tmp\/uzi-ab-home\b/,
          `${name}/Dockerfile build guard must run every agent-browser call under the throwaway HOME: ${m[0].trim()}`,
        );
      }
      assert.match(
        text,
        /mkdir -p \/tmp\/uzi-ab-home \\\n\s+&& HOME=\/tmp\/uzi-ab-home timeout \d+ agent-browser --version/,
        `${name}/Dockerfile build guard must create the throwaway HOME before the first agent-browser call (issue #3907)`,
      );
      assert.match(
        text,
        /! ls -d \/tmp\/uzi-agent-browser\.\* >\/dev\/null 2>&1 \\\n\s+&& ! ls -d \/tmp\/uzi-chromium\.\* >\/dev\/null 2>&1/,
        `${name}/Dockerfile build guard must assert no per-invocation fallback dir was baked into /tmp (issue #3907)`,
      );
      assert.ok(
        text.indexOf("chmod -R a+rX /nix") > text.search(/timeout \d+ \/usr\/local\/bin\/uzi-chromium\b/),
        `${name}/Dockerfile must run the /nix store-perm chmod AFTER the wrapper launch in the build guard (issue #3907)`,
      );

      // BUG 1 (issue #114): the build guard launches chromium AS ROOT, which creates its
      // bundled `libexec/chromium/extensions` dir root:root 0700 inside the read-only nix
      // store — AFTER `chown -R worker:runner /nix` — and the non-root (uid 10001) seed-nix
      // tar then CrashLoops on it. The store-perm normalization MUST exist and MUST come
      // AFTER the guard's chromium launch (placing it at the earlier chown is a no-op: the
      // dir does not exist yet). Pin BOTH the presence and that ordering.
      assert.match(
        text,
        /chmod -R a\+rX \/nix/,
        `${name}/Dockerfile must normalize /nix store perms with 'chmod -R a+rX /nix' (BUG 1 seed-nix fix)`,
      );
      assert.ok(
        text.indexOf("chmod -R a+rX /nix") > text.search(/timeout \d+ "\$AGENT_BROWSER_EXECUTABLE_PATH"/),
        `${name}/Dockerfile must run the /nix store-perm chmod AFTER the build-guard chromium launch (the guard, running as root, is what creates the root:root 0700 dir — normalizing before it is a no-op)`,
      );
      // The store root must leave the image owner-writable only (group `runner` includes
      // runner-cmd); it must follow the a+rX normalization, which never removes bits.
      assert.ok(
        text.indexOf("chmod g-w /nix/store") > text.indexOf("chmod -R a+rX /nix"),
        `${name}/Dockerfile must drop group write on /nix/store after the a+rX normalization`,
      );
    });

    it(`${name}: packages the pinned Codex native bundle + runner-uid guard in lockstep (PRD #1156 M3a)`, () => {
      // M3a bakes the COMBINED Codex native package (CLI + code-mode host) into a stable,
      // immutable, root-owned /opt/uzi-codex/<version> root, verified fail-closed at build
      // and executed under the real cap-less `runner` uid before the image ships. jvm is NOT
      // `FROM base`, so this is per-Dockerfile — pin the wiring as an invariant in lockstep.

      // (a) COPY the pinned lock + install/guard helpers from agent/codex/.
      assert.match(text, /COPY\s+agent\/codex\/codex-package\.lock\b/, `${name}/Dockerfile must COPY the pinned Codex lock`);
      assert.match(text, /COPY\s+agent\/codex\/install-codex\.sh\b/, `${name}/Dockerfile must COPY the Codex install helper`);
      assert.match(text, /COPY\s+agent\/codex\/assert-codex\.sh\b/, `${name}/Dockerfile must COPY the Codex runner-uid guard`);

      // (b) RUN the install (per-TARGETARCH, fail-closed) into the stable /opt/uzi-codex root.
      assert.match(
        text,
        /RUN\s+bash\s+\/tmp\/codex\/install-codex\.sh\b/,
        `${name}/Dockerfile must RUN the Codex install helper`,
      );
      assert.match(text, /\/opt\/uzi-codex\b/, `${name}/Dockerfile must install Codex into the stable /opt/uzi-codex root`);

      // (c) RUN the runner-uid guard; the Dockerfile documents its contract (setpriv --reuid
      // runner, the exact pinned version, the fake-GNU-ldd PATH case) so the two templates stay
      // honest and in lockstep.
      assert.match(
        text,
        /RUN\s+bash\s+\/tmp\/codex\/assert-codex\.sh\b/,
        `${name}/Dockerfile must RUN the Codex runner-uid build guard`,
      );
      assert.match(text, /setpriv --reuid runner\b/, `${name}/Dockerfile must document the runner-uid setpriv guard`);
      assert.match(text, codexVersionPattern, `${name}/Dockerfile must document the exact pinned Codex version`);
      assert.match(text, /fake-GNU-ldd\b/, `${name}/Dockerfile must document the fake-GNU-ldd PATH case`);
      // ...and the SHARED guard script must carry that substance, not merely the comment: the
      // setpriv --reuid to the runner uid, the `codex --version` exec, the expected `codex-cli`
      // stdout assertion, and the fake glibc `ldd` first on PATH.
      assert.match(codexGuardScript, /--reuid\s+"\$RUNNER_USER"/, "assert-codex.sh must setpriv --reuid to the runner uid");
      assert.match(
        codexGuardScript,
        /RUNNER_USER="\$\{UZI_CODEX_RUNNER_USER:-runner\}"/,
        "assert-codex.sh must default the runner uid to `runner`",
      );
      assert.match(codexGuardScript, /"\$CODEX" --version/, "assert-codex.sh must exec `codex --version`");
      assert.match(codexGuardScript, /codex-cli/, "assert-codex.sh must assert the codex-cli version string");
      assert.match(codexGuardScript, /ldd \(GNU libc\)/, "assert-codex.sh must include the fake glibc ldd PATH case");

      // (d) NO ENV PATH line may add the Codex bundle to PATH — the launcher resolves it by
      // absolute path only (a bundled codex-path/rg or resource shell must never shadow Claude's).
      assert.doesNotMatch(
        text,
        /^\s*ENV\s+PATH=[^\n]*\/opt\/uzi-codex/m,
        `${name}/Dockerfile must NOT put /opt/uzi-codex on PATH (resolve Codex by absolute path only)`,
      );

      // (e) The SHARED installer leaves the root-owned, world-readable runtime receipt the
      // startup capability probe (PRD #1332 D3) re-verifies. Both templates get it identically
      // because they RUN the same script (asserted in (b)); assert its substance on the script.
      assert.match(
        codexInstallScript,
        /RECEIPT="\$\{PREFIX\}\/\$\{CODEX_VERSION\}\.receipt\.json"/,
        "install-codex.sh must write the content-addressed receipt BESIDE the version root",
      );
      assert.match(
        codexInstallScript,
        /chown 0:0 "\$RECEIPT"/,
        "install-codex.sh must make the receipt root-owned when running as root",
      );
      assert.match(
        codexInstallScript,
        /chmod 0644 "\$RECEIPT"/,
        "install-codex.sh must make the receipt world-readable (the worker uid reads it at startup)",
      );
      assert.match(
        codexInstallScript,
        /sha256sum "\$abs"/,
        "install-codex.sh must record each installed member's SHA-256 in the receipt",
      );
      assert.match(
        codexInstallScript,
        /stat -c '%a' "\$abs"/,
        "install-codex.sh must record each installed member's file mode in the receipt",
      );
      assert.match(
        codexInstallScript,
        /"lockDigest": "%s"/,
        "install-codex.sh must bind the pinned lock digest in the receipt",
      );
    });

    it(`${name}: builds + installs the static Go supervisor root-owned 0555 in lockstep (PRD #1156 M3a)`, () => {
      // M3a bakes the immutable trusted process-supervision helper: a STATICALLY LINKED Go
      // binary (CGO_ENABLED=0, no /nix dependency) the untrusted same-uid runner cannot
      // rewrite. jvm is NOT `FROM base`, so this is per-Dockerfile — pin the wiring as an
      // invariant in lockstep. Each assertion is discriminating: it fails if the stanza is
      // stripped or weakened.

      // (a) COPY the supervisor module source into a throwaway /build dir.
      assert.match(
        text,
        /COPY\s+agent\/codex\/supervisor\s+\/build\/uzi-codex-supervisor\b/,
        `${name}/Dockerfile must COPY agent/codex/supervisor into a build dir`,
      );

      // (b) RUN a STATIC (CGO_ENABLED=0) go build producing /usr/local/bin/uzi-codex-supervisor.
      assert.match(
        text,
        /RUN\s+cd\s+\/build\/uzi-codex-supervisor\b/,
        `${name}/Dockerfile must build the supervisor from its copied source dir`,
      );
      assert.match(
        text,
        /CGO_ENABLED=0[^\n]*\bgo build\b[^\n]*-o\s+\/usr\/local\/bin\/uzi-codex-supervisor\b/,
        `${name}/Dockerfile must go build the supervisor with CGO_ENABLED=0 (static) to /usr/local/bin/uzi-codex-supervisor`,
      );
      // Offline, reproducible: built from the committed vendor/ tree, not a network fetch.
      assert.match(
        text,
        /GOFLAGS="[^"]*-mod=vendor[^"]*"[^\n]*\bgo build\b/,
        `${name}/Dockerfile must build the supervisor offline from the vendored module (-mod=vendor)`,
      );

      // (c) chmod 0555 the installed binary — root-owned (build runs as root), immutable to
      // the runner it supervises.
      assert.match(
        text,
        /chmod\s+0555\s+\/usr\/local\/bin\/uzi-codex-supervisor\b/,
        `${name}/Dockerfile must chmod 0555 the installed supervisor (immutable to the runner)`,
      );

      // (d) NO ENV PATH line may add the supervisor to PATH — the launcher resolves it by
      // absolute path only (a trusted, caller-supplied argv0, never model-controlled).
      assert.doesNotMatch(
        text,
        /^\s*ENV\s+PATH=[^\n]*uzi-codex-supervisor/m,
        `${name}/Dockerfile must NOT put the supervisor on PATH (resolve it by absolute path only)`,
      );
    });

    // Issue #3906: pnpm is baked from an integrity-pinned tarball (never corepack, never an
    // unpinned `npm i -g pnpm`) so a repo's pnpm-lock.yaml can be installed by js-deps, and
    // the release stage EXECUTES it through the real install path before the image ships.
    it(`${name}: bakes an integrity-pinned pnpm and proves it through js-deps in the release stage (issue #3906)`, () => {
      const runs = dockerfileLogicalRuns(text);
      const installs = runs.filter((r) => /\bnpm pack --silent pnpm@/.test(r));
      assert.equal(installs.length, 1, `${name}/Dockerfile must have exactly one pnpm install RUN`);
      const run = installs[0]!;
      const version = /\bnpm pack --silent pnpm@(\d+\.\d+\.\d+)(?!\S)/.exec(run)?.[1];
      assert.ok(version, `${name}/Dockerfile must pin an exact pnpm semver`);
      // The REVIEWED pin (issue #3906): bumping it is a deliberate edit here too, with the
      // js-deps.ts flag audit re-done (pnpm 11 dropped managePackageManagerVersions).
      assert.equal(version, "10.34.9", `${name}/Dockerfile must pin the reviewed pnpm version`);
      assert.ok(
        run.includes('"sha512-9JtajqD97bRLs8DB1ldQkqU8KVDZW3rRXfEfF5dId6LeOgHAfpNOmyjOcW5RwJqUlixzBtCb4uHksYqMh2L9Mg=="'),
        `${name}/Dockerfile must verify the reviewed pnpm 10.34.9 tarball integrity`,
      );
      const v = version.replaceAll(".", "\\.");
      assert.match(run, /sha512-[A-Za-z0-9+/]{86}==/, `${name}/Dockerfile must pin the tarball's sha512 integrity`);
      assert.match(
        run,
        new RegExp(`pnpm-${v}\\.tgz "sha512-[A-Za-z0-9+/]{86}=="`),
        `${name}/Dockerfile must verify pnpm-${version}.tgz against the pinned integrity`,
      );
      assert.match(
        run,
        new RegExp(`npm install --global --ignore-scripts [^;]*\\./pnpm-${v}\\.tgz`),
        `${name}/Dockerfile must install the verified tarball globally with --ignore-scripts`,
      );
      assert.match(run, /^set -eu;/, `${name}/Dockerfile pnpm RUN must start with set -eu so any failed step aborts the build`);
      assert.ok(!run.includes("||"), `${name}/Dockerfile pnpm RUN must not use || (it would swallow a failed integrity check or install)`);
      const integrityAt = run.indexOf("process.argv[2]");
      const installAt = run.indexOf("npm install --global");
      assert.ok(integrityAt !== -1 && installAt !== -1, `${name}/Dockerfile pnpm RUN must have both the integrity check and the global install`);
      assert.ok(integrityAt < installAt, `${name}/Dockerfile pnpm RUN must verify the tarball integrity BEFORE installing it`);
      assert.ok(!/\bset\s+(?:\+[a-z]*e|\+o\s+errexit)/.test(run), `${name}/Dockerfile pnpm RUN must not turn errexit back off`);
      assert.match(
        run,
        /(?:^|;)\s*node -e '[^']*process\.argv\[2\][^']*' pnpm-\S+\.tgz "sha512-[^"]+"\s*;/,
        `${name}/Dockerfile pnpm integrity check must be its own ;-terminated statement (not inside an if/!, an && list, a pipeline or the background, which swallow a mismatch)`,
      );
      assert.ok(!/\b(?:if|then|else|elif|fi)\b|(?:^|;)\s*!/.test(run.replace(/'[^']*'/g, "''")),
        `${name}/Dockerfile pnpm RUN must not branch around a failed step`);
      assert.ok(run.includes(`test "$(pnpm --version)" = ${version}`), `${name}/Dockerfile must assert the baked pnpm version`);
      assert.ok(run.includes('test "$(command -v pnpm)" = /usr/local/bin/pnpm'), `${name}/Dockerfile must assert pnpm resolves to /usr/local/bin/pnpm`);
      assert.deepEqual(
        runs.filter((r) => /\bcorepack\b/i.test(r)),
        [],
        `${name}/Dockerfile must not use corepack (it would fetch a repo-declared manager)`,
      );
      assert.doesNotMatch(
        text.split("\n").filter((l) => !l.trim().startsWith("#")).join("\n"),
        /\bcorepack\b/i,
        `${name}/Dockerfile must not mention corepack outside comments`,
      );

      const release = text.split(/^FROM runtime AS release[ \t]*$/m)[1];
      assert.ok(release, `${name}/Dockerfile must have a release stage`);
      const lines = release.split("\n");
      const userRunner = lines.findIndex((l) => /^USER runner[ \t]*$/.test(l));
      assert.notEqual(userRunner, -1, `${name}/Dockerfile release stage must drop to the runner uid for its proofs`);
      assert.equal(
        lines[userRunner + 1],
        "RUN --network=none set -eu; cd /app; UZI_PNPM_IMAGE_PROOF=1 UZI_PNPM_XFS_DIR=/dev/shm UZI_PNPM_XFS_REQUIRED=1 node --import tsx --test --test-timeout=120000 /opt/uzi-src/agent/test/js-deps-pnpm-real.test.ts",
        `${name}/Dockerfile must run the real-pnpm js-deps proof immediately after USER runner, offline, from /app (where tsx resolves)`,
      );
      const goProof = lines.findIndex((l) => /^RUN --network=none set -eu; cd \/opt\/uzi-src; \\$/.test(l));
      assert.ok(goProof > userRunner + 1, `${name}/Dockerfile must run the pnpm proof before the go toolchain proof`);
    });
  }

  // The supervisor build/install line is security-load-bearing (static, root-owned 0555)
  // and MUST be byte-identical across templates — jvm is NOT `FROM base`, so a drift would
  // ship two different trust anchors. Pin the COPY + RUN executable lines equal, mirroring
  // the DEVBOX_VERSION / DinD-pin lockstep checks elsewhere in this file.
  it("the static Go supervisor build/install lines are byte-identical across templates", () => {
    const supervisorLines = (text: string): string[] =>
      text
        .split("\n")
        .filter((l) => /^COPY\s+agent\/codex\/supervisor\b/.test(l) || /^RUN\s+cd\s+\/build\/uzi-codex-supervisor\b/.test(l));
    const perTemplate = dockerfiles.map(({ name, text }) => {
      const lines = supervisorLines(text);
      assert.equal(lines.length, 2, `${name}/Dockerfile must carry exactly the supervisor COPY + RUN lines`);
      return { name, lines: lines.join("\n") };
    });
    const first = perTemplate[0]!;
    for (const t of perTemplate.slice(1)) {
      assert.strictEqual(
        t.lines,
        first.lines,
        `${t.name} and ${first.name} supervisor build/install lines have drifted — keep them byte-identical (one trust anchor, every template)`,
      );
    }
  });

  // Issue #3906: jvm is NOT `FROM base`, so the pnpm pin is mirrored; a drift would ship two
  // different pnpm trust anchors (version or integrity) in sibling images.
  it("the pnpm install RUN is byte-identical across templates (version and integrity pinned once)", () => {
    const perTemplate = dockerfiles.map(({ name, text }) => {
      const runs = dockerfileLogicalRuns(text).filter((r) => /\bnpm pack --silent pnpm@/.test(r));
      assert.equal(runs.length, 1, `${name}/Dockerfile must have exactly one pnpm install RUN`);
      return {
        name,
        run: runs[0]!,
        version: /pnpm@(\d+\.\d+\.\d+)/.exec(runs[0]!)?.[1],
        integrity: /sha512-[A-Za-z0-9+/]{86}==/.exec(runs[0]!)?.[0],
      };
    });
    const first = perTemplate[0]!;
    assert.ok(first.version && first.integrity, `${first.name}/Dockerfile must pin a version and integrity`);
    for (const t of perTemplate.slice(1)) {
      assert.equal(t.version, first.version, `${t.name} and ${first.name} pnpm versions have drifted`);
      assert.equal(t.integrity, first.integrity, `${t.name} and ${first.name} pnpm integrity pins have drifted`);
      assert.strictEqual(t.run, first.run, `${t.name} and ${first.name} pnpm install RUN lines have drifted`);
    }
  });
});

// The shared root-entry drop wrapper (PRD #51 A1) is the single mechanism both
// templates COPY in. It is the security-load-bearing script: it must drop root to
// `worker` keeping ONLY setuid/setgid (ambient), keep tini as PID 1 for SIGTERM, and
// force the join token to 0400 worker with chmod BEFORE chown (the runtime cap set
// has no CAP_FOWNER, so root can chmod the token only while it still owns it).
describe("the shared root-entry drop wrapper", () => {
  const entrypoint = fs.readFileSync(path.join(templatesDir, "entrypoint.sh"), "utf8");

  it("drops root -> worker retaining ONLY setuid/setgid (ambient), tini stays PID 1", () => {
    assert.match(entrypoint, /--reuid\s+"\$WORKER_USER"/, "must setpriv --reuid to the worker uid");
    assert.match(entrypoint, /--ambient-caps\s+-all,\+setuid,\+setgid/, "must keep ONLY setuid/setgid as ambient caps");
    assert.match(entrypoint, /--bounding-set\s+-all,\+setuid,\+setgid/, "must tighten the bounding set to setuid/setgid");
    assert.match(entrypoint, /"\$TINI"\s+--\s+"\$@"/, "tini must stay PID 1 (SIGTERM -> clean worker shutdown), execing the CMD");
  });

  it("forces the join token to 0400 worker with chmod BEFORE chown (no CAP_FOWNER)", () => {
    const chmodAt = entrypoint.search(/"\$CHMOD"\s+0400\s+"\$TOKEN"/);
    const chownAt = entrypoint.search(/"\$CHOWN"\s+"\$WORKER_OWNER"\s+"\$TOKEN"/);
    assert.ok(chmodAt >= 0, "must chmod 0400 the token");
    assert.ok(chownAt >= 0, "must chown the token to worker");
    assert.ok(chmodAt < chownAt, "chmod 0400 must precede chown (runtime has no CAP_FOWNER)");
  });

  it("reclaims the token to root before the chmod so a container RESTART does not abort the entrypoint", () => {
    // A `docker compose restart` keeps the container AND its secret mount, so the second
    // boot finds the file already chowned to `worker` by the first. With no CAP_FOWNER
    // root can no longer chmod it: the call EPERMs and `set -eu` kills the entrypoint
    // before the worker ever starts, so the api sweeps the worker stale and requeues its
    // runs (e2e phase 52 case 4, the only place in the suite that restarts rather than
    // recreates the agent). CAP_CHOWN needs no FOWNER, so the fix is to take the file
    // back first — which also re-asserts the mode every boot, where an ownership-guarded
    // chmod would silently leave a widened one in place.
    const reclaimAt = entrypoint.search(/"\$CHOWN"\s+0:0\s+"\$TOKEN"/);
    const chmodAt = entrypoint.search(/"\$CHMOD"\s+0400\s+"\$TOKEN"/);
    const handOverAt = entrypoint.search(/"\$CHOWN"\s+"\$WORKER_OWNER"\s+"\$TOKEN"/);
    assert.ok(reclaimAt >= 0, "must chown the token back to root before chmod-ing it");
    assert.ok(reclaimAt < chmodAt, "the reclaim must precede the chmod (no CAP_FOWNER at runtime)");
    assert.ok(chmodAt < handOverAt, "the chmod must precede the hand-over to worker");
  });

  it("keeps the root startup window off the runner-writable volumes", () => {
    // PATH excludes /nix and /data so root never resolves a binary from a volume.
    assert.match(entrypoint, /PATH=\/usr\/local\/sbin:\/usr\/local\/bin:\/usr\/sbin:\/usr\/bin:\/sbin:\/bin/);
    assert.doesNotMatch(entrypoint, /PATH=[^\n]*\/nix/, "the root-window PATH must not contain /nix");
    // PRD #92 M3 prohibition: /opt/uzi-toolchain/bin dereferences into runner-writable
    // /nix, so it must NEVER be on any worker PATH= line (it belongs only on the image
    // PATH that becomes UZI_RUNNER_PATH). This pins the guardrail comment as an invariant.
    assert.doesNotMatch(
      entrypoint,
      /PATH=[^\n]*\/opt\/uzi-toolchain/,
      "no PATH= line may carry /opt/uzi-toolchain (PRD #92: it dereferences into runner-writable /nix)",
    );
  });

  it("tolerates a non-root start (PRD #58): single-uid exec precedes the setpriv drop", () => {
    // A non-root start (k8s runAsUser: 10001, no addable caps) must skip the root
    // window and exec tini directly — an unconditional `setpriv --reuid` would
    // EPERM -> CrashLoopBackOff. The uid is read via an ABSOLUTE `id` and branched on.
    assert.match(entrypoint, /uid="\$\("\$ID"\s+-u\)"/, "must read uid via the absolute id binary into a var");
    assert.match(entrypoint, /\[\s*"\$uid"\s*!=\s*"0"\s*\]/, "must branch the non-root path on uid != 0");
    const nonrootExecAt = entrypoint.search(/exec\s+"\$TINI"\s+--\s+"\$@"/);
    const setprivAt = entrypoint.search(/exec\s+"\$SETPRIV"/);
    assert.ok(nonrootExecAt >= 0, "must exec tini directly on the non-root path");
    assert.ok(setprivAt >= 0, "must setpriv-drop on the root path");
    assert.ok(nonrootExecAt < setprivAt, "the non-root single-uid exec must come before the setpriv drop");
    // Fail-safe against operator misconfig (audit M4 LOW): the non-root path clears the
    // split-activation env BEFORE exec, so a stray UZI_UID_SPLIT=1 on a #58 deploy can't
    // make the single-uid worker try (and EPERM) to setpriv-wrap runner spawns.
    const unsetAt = entrypoint.search(/unset\s+UZI_UID_SPLIT\s+UZI_RUNNER_PATH\s+UZI_RUNNER_TMPDIR/);
    assert.ok(unsetAt >= 0 && unsetAt < nonrootExecAt, "the non-root path must unset the split env before exec tini");
  });

  it("issue #120: the non-root branch pins UZI_RUNNER_PATH to the image PATH (the shim must not be shadowed)", () => {
    // The CMD is `npm run start`, and npm's run-script PREPENDS /app/node_modules/.bin to
    // the PATH the worker process sees. With UZI_RUNNER_PATH left unset, runnerPath() fell
    // back to that mutated PATH and the real agent-browser npm CLI shadowed the
    // /usr/local/bin shim that injects --no-sandbox — so browser launches hit the setuid
    // sandbox the PRD #51 hardening makes impossible. The entrypoint runs BEFORE the CMD,
    // so `$PATH` here is still the untouched image PATH (== IMAGE_PATH on the root path).
    const unsetAt = entrypoint.search(/unset\s+UZI_UID_SPLIT\s+UZI_RUNNER_PATH\s+UZI_RUNNER_TMPDIR/);
    const pinAt = entrypoint.search(/export\s+UZI_RUNNER_PATH="\$PATH"/);
    const nonrootExecAt = entrypoint.search(/exec\s+"\$TINI"\s+--\s+"\$@"/);
    assert.ok(pinAt >= 0, 'the non-root branch must export UZI_RUNNER_PATH="$PATH"');
    assert.ok(unsetAt >= 0 && unsetAt < pinAt, "the pin must come AFTER the unset, so a stray operator value is still cleared");
    assert.ok(pinAt < nonrootExecAt, "the pin must come BEFORE the non-root exec tini");

    // ...and the branch must re-export NEITHER of the other two: UZI_UID_SPLIT would
    // activate the split (setpriv EPERMs non-root ⇒ every runner spawn fails ⇒ DoS, the
    // fail-safe the unset exists for), and UZI_RUNNER_TMPDIR would override the pod-spec
    // TMPDIR the k8s docker render depends on (controller/internal/kube/render.go).
    const branch = entrypoint.slice(unsetAt, nonrootExecAt);
    assert.doesNotMatch(branch, /export\s+UZI_UID_SPLIT/, "the non-root branch must never activate the split");
    assert.doesNotMatch(branch, /export\s+UZI_RUNNER_TMPDIR/, "the non-root branch must leave TMPDIR to the pod spec");

    // The compose/A1 path is untouched: it still captures the image PATH BEFORE stripping
    // the worker's own, which is what has always made the shim win there.
    const captureAt = entrypoint.search(/IMAGE_PATH="\$\{PATH\}"/);
    const stripAt = entrypoint.search(/^PATH=\/usr\/local\/sbin:/m);
    assert.ok(captureAt >= 0 && stripAt >= 0 && captureAt < stripAt, "IMAGE_PATH must be captured before the worker PATH is stripped");
  });

  it("issue #120: RUNS the non-root branch — pins the runner PATH, still clears the split env", () => {
    // Behavioural, not textual: execute the real script's non-root branch with the two
    // absolute-path constants stubbed (`id` so the branch is taken regardless of who runs
    // the suite — including a root CI container, where the root branch would chown /nix and
    // /data; `tini` so the exec lands on an env dump instead of PID 1). Everything between
    // — the uid read, the numeric validation, the unset, the pin — is the shipped code.
    // The folder name itself carries a space and a single quote, so every run exercises
    // #5310 whatever TMPDIR is.
    const dir = fs.mkdtempSync(path.join(os.tmpdir(), "uzi entrypoint '120-"));
    try {
      const stubId = path.join(dir, "id");
      const stubTini = path.join(dir, "tini");
      fs.writeFileSync(stubId, "#!/bin/sh\necho 10001\n", { mode: 0o755 });
      fs.writeFileSync(stubTini, "#!/bin/sh\nenv\n", { mode: 0o755 });
      const script = path.join(dir, "entrypoint.sh");
      // The stub paths reach the script through STUB_ID / STUB_TINI and are referenced
      // quoted, never spliced into its text: os.tmpdir() may contain a space, which would
      // split an unquoted `ID=<path>` assignment, or a quote, which would leave it an
      // unterminated quote and a shell syntax error (#5310).
      const patched = entrypoint
        .replace("ID=/usr/bin/id", 'ID="$STUB_ID"')
        .replace("TINI=/sbin/tini", 'TINI="$STUB_TINI"');
      assert.ok(
        patched.includes('ID="$STUB_ID"') && patched.includes('TINI="$STUB_TINI"') &&
          !patched.includes("ID=/usr/bin/id") && !patched.includes("TINI=/sbin/tini"),
        "both constants must be stubbed",
      );
      fs.writeFileSync(script, patched, { mode: 0o755 });

      // The image PATH as the entrypoint sees it (before the CMD's npm mutates it), plus
      // STRAY values for all three split vars — an operator misconfig the branch must clear.
      const IMAGE_PATH = "/opt/uzi-toolchain/bin:/nix/var/nix/profiles/default/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin";
      const r = spawnSync("/bin/sh", [script, "npm", "run", "start"], {
        encoding: "utf8",
        env: {
          PATH: IMAGE_PATH,
          STUB_ID: stubId,
          STUB_TINI: stubTini,
          UZI_UID_SPLIT: "1",
          UZI_RUNNER_PATH: "/stray/operator/value",
          UZI_RUNNER_TMPDIR: "/stray/operator/tmp",
        },
      });
      assert.equal(r.status, 0, `the non-root branch must exec cleanly (stderr: ${r.stderr})`);
      assert.match(r.stderr, /single-uid non-root mode \(PRD #58\)/, "must take the non-root branch");

      const env = new Map(
        r.stdout
          .split("\n")
          .filter((l) => l.includes("="))
          .map((l) => [l.slice(0, l.indexOf("=")), l.slice(l.indexOf("=") + 1)] as [string, string]),
      );
      // The fix: the runner PATH is the image PATH, NOT the stray value and NOT unset.
      assert.equal(env.get("UZI_RUNNER_PATH"), IMAGE_PATH, "UZI_RUNNER_PATH must be pinned to the image PATH");
      // The fail-safe the unset exists for, still intact.
      assert.equal(env.has("UZI_UID_SPLIT"), false, "a stray UZI_UID_SPLIT must still be cleared (setpriv EPERMs non-root)");
      assert.equal(env.has("UZI_RUNNER_TMPDIR"), false, "a stray UZI_RUNNER_TMPDIR must still be cleared (pod-spec TMPDIR wins)");
    } finally {
      fs.rmSync(dir, { recursive: true, force: true });
    }
  });

  it("fails CLOSED on an unreadable uid (never silently takes the non-root branch)", () => {
    // If `id -u` yields empty/non-numeric, the entrypoint must exit — not default to
    // the non-root branch, which would run a ROOT start unhardened (token 0444, full
    // cap_add). The validation must precede the uid != 0 branch.
    const validateAt = entrypoint.search(/''\|\*\[!0-9\]\*\)/);
    const branchAt = entrypoint.search(/\[\s*"\$uid"\s*!=\s*"0"\s*\]/);
    assert.ok(validateAt >= 0, "must reject an empty/non-numeric uid");
    assert.match(entrypoint, /''\|\*\[!0-9\]\*\)[^\n]*exit 1/, "the non-numeric-uid case must exit 1 (fail closed)");
    assert.ok(branchAt >= 0 && validateAt < branchAt, "uid validation must precede the uid != 0 branch");
  });

  it("logs the active containment posture (operator-visible; A1 vs single-uid)", () => {
    assert.match(entrypoint, /A1 uid-split active \(root-started\)/, "root path must log the A1 posture");
    assert.match(entrypoint, /single-uid non-root mode \(PRD #58\)/, "non-root path must log the single-uid posture");
  });

  it("carves out the runner-owned /data subtree ROOTS to worker:runner STICKY 3775, keeping repos/ worker-only (PRD #51 M4 (b); PRD #1493 M2 change 4 / D7)", () => {
    // The runner clone store + SDK/provision HOMEs are runner-writable (worker:runner,
    // setgid+group-write+STICKY); the worker bare cache repos/ (the B2 code-exec surface) is
    // NOT in the carve-out list.
    assert.match(entrypoint, /RUNNER_TREE_OWNER=worker:runner/, "must own the runner subtrees worker:runner");
    assert.match(entrypoint, /for d in runner agent-home provision; do/, "must carve out runner/agent-home/provision");
    assert.doesNotMatch(
      entrypoint,
      /for d in [^\n]*\brepos\b/,
      "the worker bare cache repos/ must NOT be in the runner-writable carve-out",
    );
    // The paths are variables (DATA_DIR/NIX_DIR) so the shell tests can point them at a
    // sandbox; the shipped defaults are the literal /data + /nix.
    assert.match(entrypoint, /^DATA_DIR=\/data$/m, "DATA_DIR defaults to /data");
    assert.match(entrypoint, /^NIX_DIR=\/nix$/m, "NIX_DIR defaults to /nix");
    // chmod 3775 (setgid+group-write+STICKY, change 4 / D7) BEFORE chown (no CAP_FOWNER;
    // setgid+sticky survive a dir chown), so children inherit group `runner` for the
    // runner's per-run dirs while a runner-group member cannot rename/unlink an entry it
    // does not own.
    const chmodAt = entrypoint.search(/"\$CHMOD"\s+3775\s+"\$DATA_DIR\/\$d"/);
    const chownAt = entrypoint.search(/"\$CHOWN"\s+"\$RUNNER_TREE_OWNER"\s+"\$DATA_DIR\/\$d"/);
    assert.ok(chmodAt >= 0 && chownAt >= 0 && chmodAt < chownAt, "chmod 3775 must precede the chown (no CAP_FOWNER)");
    // Sticky must be present (leading 3), never a plain 2775 anywhere in the carve-out.
    assert.doesNotMatch(entrypoint, /"\$CHMOD"\s+2775\s+"\$DATA_DIR\/\$d"/, "the carve-out mode must be sticky 3775, never 2775");
    // Resume guard (PRD #51 M4): the EVERY-BOOT carve-out chown is NON-recursive (roots only)
    // so an every-boot re-own never clobbers the runner's own per-run resume state.
    assert.doesNotMatch(
      entrypoint,
      /"\$CHOWN"\s+-R\s+"\$RUNNER_TREE_OWNER"/,
      "the carve-out chown must be NON-recursive (resume guard) — never chown -R the runner subtrees",
    );
    // Restart-safety (tester e2e crash-on-restart): the EVERY-BOOT carve-out chmod is guarded
    // on root-ownership (`[ -O ]`), so it runs ONLY on a fresh (root-owned) dir. An
    // unconditional chmod on a persisted, now-worker-owned dir EPERMs (no CAP_FOWNER) ->
    // set -eu -> deterministic crash on every restart.
    assert.match(
      entrypoint,
      /\[\s*-O\s+"\$DATA_DIR\/\$d"\s*\]\s*&&\s*"\$CHMOD"\s+3775\s+"\$DATA_DIR\/\$d"/,
      "the every-boot carve-out chmod must be guarded on root-ownership ([ -O ]) for restart safety",
    );
    // The legacy-migration chmod IS unconditional (not [ -O ]-guarded) but is restart-safe by a
    // different mechanism: it is sentinel-gated (one-time, never per-boot) AND each chmod is
    // IMMEDIATELY preceded by a reclaim `"$CHOWN" 0:0` so root owns the dir before chmod-ing it.
    assert.match(
      entrypoint,
      /"\$CHOWN"\s+0:0\s+"\$DATA_DIR\/\$d"\s*[^\n]*\n\s*"\$CHMOD"\s+3775\s+"\$DATA_DIR\/\$d"/,
      "the legacy-migration chmod must be immediately preceded by a reclaim (chown 0:0) — restart-safe without [ -O ]",
    );
  });

  it("PRD #1493 M2 change 1: read-only join token is verified-not-aborted, compose reclaim preserved", () => {
    // Compose (writable secret): the reclaim `chown 0:0` succeeds and today's exact
    // reclaim -> chmod 0400 -> hand-over sequence runs unchanged.
    assert.match(
      entrypoint,
      /if\s+"\$CHOWN"\s+0:0\s+"\$TOKEN"\s+2>\/dev\/null;\s*then\s*\n\s*"\$CHMOD"\s+0400\s+"\$TOKEN"\s*\n\s*"\$CHOWN"\s+"\$WORKER_OWNER"\s+"\$TOKEN"/,
      "on a writable secret the reclaim->chmod 0400->hand-over sequence must be preserved exactly",
    );
    // The reclaim runs inside an `if` (whose failure is exempt from set -e) so an EROFS
    // read-only kube mount does NOT abort the entrypoint.
    assert.match(entrypoint, /if\s+"\$CHOWN"\s+0:0\s+"\$TOKEN"\s+2>\/dev\/null;\s*then/, "the token reclaim must be guarded (EROFS must not abort under set -eu)");
    // Read-only branch: POSITIVELY verify the exact kube posture uid=0 gid=10001 mode=0440
    // (both busybox mode spellings) AND a real worker-read via setpriv, else fail closed.
    assert.match(
      entrypoint,
      /if\s+\[\s+-e\s+"\$TOKEN"\s+\]\s+\|\|\s+\[\s+-L\s+"\$TOKEN"\s+\]/,
      "the token outer guard must also accept an existing symlink so a dangling link reaches the fail-closed branch",
    );
    assert.match(
      entrypoint,
      /"\$BUSYBOX"\s+stat\s+-L\s+-c/,
      "the read-only posture read must dereference the projected-Secret symlink (stat -L), not lstat it",
    );
    assert.match(entrypoint, /"0 10001 440"\|"0 10001 0440"/, "must verify the exact kube token posture (uid=0 gid=10001 mode=0440)");
    assert.match(
      entrypoint,
      /"\$SETPRIV"\s+--reuid\s+"\$WORKER_USER"\s+--regid\s+"\$WORKER_USER"\s+--init-groups\s*\\?\s*\n?\s*--\s+"\$BUSYBOX"\s+cat\s+"\$TOKEN"\s+>\/dev\/null\s+2>&1/,
      "must positively check `worker` can READ the read-only token (setpriv -> busybox cat)",
    );
    assert.match(entrypoint, /refusing to start \(posture:/, "must FAIL CLOSED (exit 1) on any non-matching read-only posture");
    // The read-only branch must NOT chmod/chown the token (a RO mount would EROFS).
    const roBranch = entrypoint.slice(entrypoint.search(/token_posture=/), entrypoint.search(/refusing to start \(posture:/));
    assert.doesNotMatch(roBranch, /"\$CHMOD"[^\n]*"\$TOKEN"/, "the read-only branch must not attempt to chmod the token");
  });

  it("PRD #1493 M2 change 2: private tmpdirs derive beneath an ambient TMPDIR, else /tmp fallback", () => {
    // Docker lane (pod-supplied TMPDIR): derive both private per-uid tmpdirs beneath it so a
    // bind source staged under $TMPDIR resolves in the DinD-shared workdir.
    assert.match(
      entrypoint,
      /if\s+\[\s+-n\s+"\$TMPDIR_NORM"\s+\];\s*then\s*\n\s*WORKER_TMPDIR="\$TMPDIR_NORM\/uzi-worker"\s*\n\s*RUNNER_TMPDIR="\$TMPDIR_NORM\/uzi-runner"/,
      "with an ambient TMPDIR both private tmpdirs must derive beneath it",
    );
    // Compose (no ambient TMPDIR): keep /tmp/uzi-worker + /tmp/uzi-runner EXACTLY as before.
    assert.match(
      entrypoint,
      /else\s*\n\s*WORKER_TMPDIR=\/tmp\/uzi-worker\s*\n\s*RUNNER_TMPDIR=\/tmp\/uzi-runner\s*\n\s*fi/,
      "with no ambient TMPDIR the tmpdirs must stay under /tmp exactly as on compose",
    );
    // The derived worker tmp is still exported as TMPDIR across the drop.
    assert.match(entrypoint, /export TMPDIR="\$WORKER_TMPDIR"/, "the derived worker tmp is exported as TMPDIR across the drop");
    // Issue #3153: under $DATA_DIR/runner (persistent) the per-uid scratch is adopt-or-refuse; the
    // recursive wipe exists ONLY in the non-Docker else branch, never before the lane split.
    const laneAt = entrypoint.indexOf('if [ -n "$SCRATCH_DOCKER_LANE" ]; then');
    const wipeAt = entrypoint.indexOf('"$RM" -rf "$WORKER_TMPDIR" "$RUNNER_TMPDIR"');
    const elseAt = entrypoint.indexOf("\nelse\n", laneAt);
    assert.ok(laneAt > 0 && elseAt > laneAt && wipeAt > elseAt, "the per-uid scratch wipe must live only in the non-Docker branch");
    assert.equal(entrypoint.split('"$RM" -rf').length - 1, 1, "exactly one recursive rm in the whole entrypoint");
    assert.match(entrypoint, /refusing to start: per-uid scratch \$1 cannot be safely adopted \(\$2\); contents preserved; see ADR-3153 operator procedure/);
    // The (a2b) legacy migration must skip the runner-init-owned carve-out.
    assert.match(entrypoint, /\[ "\$tree" = runner \] && \[ "\$c" = "\$DATA_DIR\/runner\/\.tmp" \]; then continue; fi/);
  });

  it("PRD #1493 M2 change 3: sentinel-gated ownership-aware legacy /data migration, codex-session-store untouched", () => {
    // One-time, sentinel-gated like migrate_tree.
    assert.match(entrypoint, /LEGACY_SENTINEL="\$DATA_DIR\/\.uzi-legacy-split-migrated"/, "must gate on a dedicated legacy-migration sentinel");
    assert.match(entrypoint, /if\s+\[\s+!\s+-f\s+"\$LEGACY_SENTINEL"\s+\]/, "the legacy migration must be skipped once the sentinel exists");
    // NEVER a blanket recursive chown of the whole /data tree in either direction.
    assert.doesNotMatch(entrypoint, /"\$CHOWN"\s+-R\s+\S+\s+"\$DATA_DIR"(?!\/)/, "must never chown -R the whole $DATA_DIR (blanket) — the map is per-subtree");
    // Plain-lane clones + provision: re-owned to `runner`, content preserved (never purged).
    assert.match(entrypoint, /for tree in runner provision; do/, "must re-own /data/runner + /data/provision content to runner");
    assert.match(entrypoint, /"\$CHOWN"\s+-R\s+runner:runner\s+"\$c"/, "retained clone/provision content is re-owned recursively to runner (not purged)");
    assert.doesNotMatch(entrypoint, /\brm\s+-rf?\b[^\n]*\$DATA_DIR/, "the migration must NEVER purge (no rm of $DATA_DIR content)");
    // Run HOME root + codex-data root STAY worker:runner (owner worker preserved).
    assert.match(entrypoint, /"\$CHOWN"\s+worker:runner\s+"\$home"/, "the run HOME root stays worker:runner (owner worker, gid runner)");
    assert.match(entrypoint, /"\$CHOWN"\s+worker:runner\s+"\$home\/codex-data"/, "the codex-data root stays worker:runner");
    // Provider epoch trees + Claude SDK descendants become runner-owned.
    assert.match(entrypoint, /"\$CHOWN"\s+-R\s+runner:runner\s+"\$epoch"/, "provider per-epoch trees become runner-owned");
    assert.match(entrypoint, /"\$CHOWN"\s+-R\s+runner:runner\s+"\$entry"/, "ordinary Claude SDK HOME descendants become runner-owned");
    // codex-session-store is NEVER touched (worker-private): it must be in the skip case and
    // never appear as a chown/chmod target.
    assert.match(entrypoint, /case\s+"\$\{entry##\*\/\}"\s+in\s*\n\s*codex-data\|codex-session-store\)\s+continue/, "codex-session-store must be skipped in the descendant walk");
    assert.doesNotMatch(entrypoint, /"\$CHOWN"[^\n]*codex-session-store/, "codex-session-store must never be a chown target");
    assert.doesNotMatch(entrypoint, /"\$CHMOD"[^\n]*codex-session-store/, "codex-session-store must never be a chmod target");
    // No chmod of worker-owned descendants (no CAP_FOWNER): only the reclaim-guarded parents
    // are chmod'd; descendants are chown/chgrp only.
    assert.doesNotMatch(entrypoint, /"\$CHMOD"[^\n]*"\$entry"/, "descendants must not be chmod'd (no CAP_FOWNER on worker-owned files)");
  });

  it("issue #1696: a separate one-time, chown-only, NON-recursive repair of agent-home's dot entries", () => {
    assert.match(
      entrypoint,
      /PROVISION_HOME_SENTINEL="\$DATA_DIR\/\.uzi-provision-home-repaired"/,
      "must gate the repair on its own sentinel (volumes already carry LEGACY_SENTINEL)",
    );
    // The legacy block ends where it persists its sentinel; the repair must come AFTER it, so it
    // runs on volumes whose legacy walk already happened.
    const legacyEnd = entrypoint.search(/echo "uzi-entrypoint: warning: could not persist \$LEGACY_SENTINEL/);
    const repairStart = entrypoint.search(/^PROVISION_HOME_SENTINEL=/m);
    const repairEnd = entrypoint.search(/echo "uzi-entrypoint: warning: could not persist \$PROVISION_HOME_SENTINEL/);
    assert.ok(legacyEnd >= 0 && repairStart > legacyEnd && repairEnd > repairStart, "the repair block must follow the legacy block");
    const repair = entrypoint.slice(repairStart, repairEnd);
    assert.match(repair, /if\s+\[\s+!\s+-f\s+"\$PROVISION_HOME_SENTINEL"\s+\]/, "the repair is skipped once its sentinel exists");
    assert.match(repair, /require_real_carveout_root\s+"\$DATA_DIR\/agent-home"/, "the repair refuses a symlinked agent-home root");
    assert.match(repair, /"\$CHOWN"\s+runner:runner\s+"\$dot"/, "each top-level dot entry is re-owned to runner");
    assert.doesNotMatch(repair, /"\$CHOWN"\s+-R/, "the repair must be NON-recursive (only top-level inodes are damaged)");
    assert.doesNotMatch(repair, /"\$CHMOD"/, "the repair must never chmod (no CAP_FOWNER)");
    assert.match(repair, /"\$BUSYBOX"\s+stat\s+-c\s+%h\s+"\$dot"/, "the repair checks each dot entry's link count");
  });

  it("issue #1696: BOTH agent-home dot loops re-own only a real dir or a single-link regular file", () => {
    // A runner-writable agent-home lets a hardlink to a worker-owned repos/ file be planted as a
    // top-level dot entry; it passes [ -L ] / [ -e ], so each loop must filter on the link count
    // BEFORE its chown, and treat a failed stat as "skip".
    const loops = [...entrypoint.matchAll(/for dot in "\$DATA_DIR"\/agent-home\/[^\n]*; do\n([\s\S]*?)\n\s*done/g)].map((m) => m[1] ?? "");
    assert.equal(loops.length, 2, "expected exactly two agent-home dot loops (legacy walk + (a2c) repair)");
    // Presence + ordering only (the behaviour tests in entrypoint-migration.test.ts plant a symlink,
    // a hardlink and a fifo), so an equivalent rewrite of a guard does not redden this.
    for (const body of loops) {
      const chownAt = body.search(/"\$CHOWN"/);
      for (const [guard, why] of [
        [/\[\s+-L\s+"\$dot"\s+\]/, "skip a symlink"],
        [/\[\s+-f\s+"\$dot"\s+\]/, "skip anything that is neither a dir nor a regular file"],
        [/"\$BUSYBOX"\s+stat\s+-c\s+%h\s+"\$dot"/, "read the link count"],
      ] as const) {
        const at = body.search(guard);
        assert.ok(at >= 0 && at < chownAt, `dot loop must ${why} before its chown:\n${body}`);
      }
    }
  });

  it("PRD #1493 M2 change 5: PVC-root fsGroup alignment, gated on the setgid fingerprint (compose no-op)", () => {
    // The k8s-only signal is captured BEFORE migrate_tree flips /nix's group.
    assert.match(entrypoint, /NIX_HAD_FSGROUP=\s*\n\s*\[\s+-g\s+"\$NIX_DIR"\s+\]\s+&&\s+NIX_HAD_FSGROUP=1/, "must capture the setgid fingerprint before migrate_tree");
    const fingerprintAt = entrypoint.search(/\[\s+-g\s+"\$NIX_DIR"\s+\]\s+&&\s+NIX_HAD_FSGROUP=1/);
    const migrateNixAt = entrypoint.search(/migrate_tree\s+"\$NIX_DIR"/);
    assert.ok(fingerprintAt >= 0 && migrateNixAt >= 0 && fingerprintAt < migrateNixAt, "the fingerprint must be captured BEFORE migrate_tree /nix");
    // Alignment: reclaim -> chmod 2775 (setgid+group-rwx) -> restore owner + group 10001, on
    // the ROOT dir only (non-recursive), gated on the fingerprint.
    assert.match(entrypoint, /align_pvc_root\(\)\s*\{/, "must define an align_pvc_root helper");
    assert.match(
      entrypoint,
      /"\$CHOWN"\s+0:0\s+"\$root"\s*[^\n]*\n\s*"\$CHMOD"\s+2775\s+"\$root"\s*[^\n]*\n\s*"\$CHOWN"\s+"\$owner:\$FSGROUP"\s+"\$root"/,
      "alignment must reclaim -> chmod 2775 -> restore owner:fsGroup on the root dir",
    );
    assert.ok(/if\s+\[\s+-n\s+"\$NIX_HAD_FSGROUP"\s+\];\s*then\s*\n\s*align_pvc_root\s+"\$NIX_DIR"\s+runner\s*\n\s*if\s+\[\s+"\$\{UZI_EPOCH_LOCK-\}"\s+!=\s+1\s+\];\s*then\s*\n\s*align_pvc_root\s+"\$DATA_DIR"\s+"\$WORKER_USER"\s*\n\s*fi\s*\n\s*fi/.test(entrypoint), "the fsGroup fingerprint must gate /nix and legacy /data alignment (Compose no-op); participating Docker startup must skip /data alignment to preserve gid 10001 and setgid");
    assert.match(entrypoint, /^FSGROUP=10001$/m, "the fsGroup restored on the roots is 10001 (the worker gid)");
  });

  it("PRD #1493 M2: the NON-ROOT (single-uid) branch is unchanged and never references the migration vars", () => {
    // The non-root branch runs from `single-uid non-root mode` to its `exec "$TINI"`. It must
    // still unset the split env and exec tini single-uid, and must reference NONE of the
    // root-only migration machinery (DATA_DIR/NIX_DIR/BUSYBOX/FSGROUP/legacy sentinel), which
    // is defined AFTER it in the root branch.
    const branchStart = entrypoint.search(/echo "uzi-entrypoint: single-uid non-root mode/);
    const branchEnd = entrypoint.search(/exec "\$TINI" -- "\$@"/);
    assert.ok(branchStart >= 0 && branchEnd > branchStart, "must locate the non-root branch");
    const branch = entrypoint.slice(branchStart, branchEnd);
    assert.match(branch, /unset UZI_UID_SPLIT UZI_RUNNER_PATH UZI_RUNNER_TMPDIR/, "the non-root branch still unsets the split env");
    for (const token of ["DATA_DIR", "NIX_DIR", "BUSYBOX", "FSGROUP", "NIX_HAD_FSGROUP", "LEGACY_SENTINEL", "PROVISION_HOME_SENTINEL", "align_pvc_root"]) {
      assert.doesNotMatch(branch, new RegExp(token), `the non-root branch must NOT reference the root-only ${token}`);
    }
  });

  it("activates the M4 uid split: /nix runner-owned, worker PATH stripped, split env exported (PRD #51 M4)", () => {
    // /nix is runner-OWNED under the split (worker fully off /nix); the worker→runner owner
    // change re-triggers migrate_tree's sentinel (handling the owner-keyed group guard).
    assert.match(entrypoint, /NIX_OWNER=runner:runner/, "/nix must be runner:runner under the A1 split");
    // The dropped worker keeps ONLY the stripped root-owned PATH — the full image PATH (nix
    // + JDK) is handed to the RUNNER via UZI_RUNNER_PATH, never restored onto the worker.
    assert.doesNotMatch(entrypoint, /export\s+PATH="\$IMAGE_PATH"/, "the worker PATH must NOT be restored to the /nix-bearing image PATH");
    assert.match(entrypoint, /export UZI_UID_SPLIT=1/, "must export UZI_UID_SPLIT=1 to activate the split");
    assert.match(entrypoint, /export UZI_RUNNER_PATH="\$IMAGE_PATH"/, "must hand the full image PATH to the runner via UZI_RUNNER_PATH");
    assert.match(entrypoint, /export UZI_RUNNER_TMPDIR="\$RUNNER_TMPDIR"/, "must export the runner's private TMPDIR");
    // These split-activating exports must be on the ROOT (A1) path, AFTER the non-root
    // single-uid exec (which never activates the split).
    const nonrootExecAt = entrypoint.search(/exec\s+"\$TINI"\s+--\s+"\$@"/);
    const splitAt = entrypoint.search(/export UZI_UID_SPLIT=1/);
    assert.ok(nonrootExecAt >= 0 && splitAt > nonrootExecAt, "the split must activate only on the root path, after the non-root exec");
  });

  it("gives the worker and runner distinct 0700 TMPDIR trees, exporting only the worker's (5-bis)", () => {
    // The worker's private tmp is exported across the drop; the runner's is runner-owned
    // 0700 (owner-only — the worker, a `runner`-GROUP member, still cannot reach it) and
    // is wired into the runner env builders in M4.
    assert.match(entrypoint, /WORKER_TMPDIR=\/tmp\/uzi-worker/, "must define the worker tmp");
    assert.match(entrypoint, /RUNNER_TMPDIR=\/tmp\/uzi-runner/, "must define the runner tmp");
    assert.match(entrypoint, /"\$CHOWN"\s+runner:runner\s+"\$RUNNER_TMPDIR"/, "runner tmp must be runner:runner (0700 owner-only)");
    assert.match(entrypoint, /export TMPDIR="\$WORKER_TMPDIR"/, "must export only the worker tmp across the drop");
  });

  it("gates the volume migration on a post-completion sentinel (not the top-level owner)", () => {
    // The reviewer NIT: the skip decision must be a sentinel written AFTER the chown,
    // so it is robust to the base image's chown -R traversal order (not the top-level
    // owner, which a pre-order chown could set before the children are done).
    assert.match(entrypoint, /sentinel="\$path\/\.uzi-migrated-/, "must key the sentinel by the target owner");
    const skipAt = entrypoint.search(/\[\s*-f\s+"\$sentinel"\s*\]\s*&&\s*return 0/);
    const chownAt = entrypoint.search(/"\$CHOWN"\s+-R\s+"\$owner"\s+"\$path"/);
    const writeAt = entrypoint.search(/:\s*>\s*"\$sentinel"/);
    assert.ok(skipAt >= 0, "must skip when the sentinel exists");
    assert.ok(chownAt >= 0 && writeAt >= 0 && chownAt < writeAt, "the sentinel must be written AFTER the recursive chown");
  });
});

// The provisioning stack must be identical across templates (self-contained
// layout). Pin the devbox version equal everywhere so base/jvm can't drift — now
// meaningful because the version is a real pin, not a dead ENV.
describe("worker templates pin the same devbox version", () => {
  it("ARG DEVBOX_VERSION matches across every template", () => {
    const versions = templateDockerfiles().map(({ name, text }) => {
      const m = /ARG\s+DEVBOX_VERSION=(\S+)/.exec(text);
      assert.ok(m, `${name}/Dockerfile must pin ARG DEVBOX_VERSION`);
      return m![1];
    });
    assert.strictEqual(new Set(versions).size, 1, `templates pin different devbox versions: ${versions.join(", ")}`);
  });
});

// The rootless-DinD sidecar image pin (PRD #83) is a literal in TWO places: the
// compose track (docker-compose.yml `dind`, M2) and the k8s track
// (deploy/chart/values.yaml workers.docker.image, M3). Both tracks must run the
// IDENTICAL daemon — the compose Decision-3 efficacy result is only evidence for k8s
// if the image is the same — so pin them byte-equal here, mirroring the
// DEVBOX_VERSION lockstep above, so a bump to one that misses the other is a red
// build rather than a silent divergence.
describe("the DinD sidecar image is pinned identically on the compose and k8s tracks", () => {
  const repoRoot = path.resolve(templatesDir, "../..");
  const dindPin = /docker:[\w.-]+-dind-rootless@sha256:[0-9a-f]{64}/;
  const pinIn = (rel: string): string => {
    const text = fs.readFileSync(path.resolve(repoRoot, rel), "utf8");
    const m = dindPin.exec(text);
    assert.ok(m, `${rel} must carry a pinned docker:<tag>-dind-rootless@sha256 image`);
    return m![0];
  };
  it("docker-compose.yml == deploy/chart/values.yaml", () => {
    assert.strictEqual(
      pinIn("docker-compose.yml"),
      pinIn("deploy/chart/values.yaml"),
      "the compose and chart DinD image pins have drifted — bump both together (arch §Q6: one pin, two tracks)",
    );
  });
});

// The template name set lives in THREE places (PRD #18): the agent/templates/<name>/
// dirs (the images), api/internal/workertmpl.Names (server registry, validates the
// declared choice), and web/src/lib/workerTemplates.ts (the issuance dropdown). This
// test pins them equal so a new template can't be added in one place and silently
// diverge — the duplication-drift + triple-registry concern.
function parseStringList(text: string, anchor: RegExp): string[] {
  const m = anchor.exec(text);
  if (!m || m[1] === undefined) return [];
  return [...m[1].matchAll(/["']([^"']+)["']/g)].map((x) => x[1]!).sort();
}

// The committed devbox GLOBAL manifest (PRD #83 M1 Q2) is the single source of truth for
// the default worker toolchain both templates bake. Pin that it lists go + python + pip so
// a drop can't silently ship a worker without them. Read as text (devbox.json is HuJSON —
// it carries `//` comments — so JSON.parse would reject it).
// The manifest's package list, DERIVED. devbox.json is HuJSON (it carries `//` comments),
// so JSON.parse rejects it; strip line comments inside the array before pulling the strings.
function manifestPackages(hujson: string): string[] {
  const m = /"packages"\s*:\s*\[([^\]]*)\]/.exec(hujson);
  assert.ok(m, "devbox.json must carry a packages array");
  const body = m![1]!.replace(/\/\/[^\n]*/g, "");
  return [...body.matchAll(/"([^"]+)"/g)].map((x) => x[1]!).sort();
}

function escapeRe(s: string): string {
  return s.replace(/[.*+?^${}()|[\]\\]/g, "\\$&");
}

function manifestToolName(pkg: string): string {
  // Match toolseed's trusted-manifest fragment/Go alias normalization, without
  // treating unrelated flake namespaces as the baked Go compiler.
  const attr = pkg.startsWith("github:NixOS/nixpkgs/") ? pkg.slice(pkg.lastIndexOf("#") + 1) : pkg;
  return attr === "go_1_27" ? "go" : attr;
}

function assertManifestPins(manifest: string, lockText: string): void {
  const locked = (JSON.parse(lockText) as { packages: Record<string, { resolved: string }> }).packages;
  const input = "github:NixOS/nixpkgs/nixpkgs-unstable";
  const stdenv = /^github:NixOS\/nixpkgs\/([0-9a-f]{40})(?:\?[^#]*)?$/.exec(locked[input]?.resolved ?? "");
  assert.ok(stdenv, "lock must pin the toolchain stdenv at a concrete nixpkgs rev");
  const packages = manifestPackages(manifest);
  assert.ok(packages.length > 0, "manifest package list must not parse empty");
  assert.deepEqual(Object.keys(locked).filter(key => key !== input).sort(), packages, "manifest and lock package keys must match");
  for (const pkg of packages) {
    const explicit = /^github:NixOS\/nixpkgs\/([0-9a-f]{40})#(.+)$/.exec(pkg);
    const rev = explicit?.[1] ?? stdenv[1];
    const attr = explicit?.[2] ?? pkg;
    assert.match(locked[pkg]!.resolved, new RegExp(`^github:NixOS/nixpkgs/${rev}(?:\\?[^#]*)?#${escapeRe(attr)}$`),
      `devbox.lock must preserve ${pkg}'s ${explicit ? "explicit" : "stdenv"} pin`);
  }
}

describe("devbox-global default toolchain manifest", () => {
  const manifest = fs.readFileSync(path.resolve(templatesDir, "../devbox-global/devbox.json"), "utf8");
  const lock = fs.readFileSync(path.resolve(templatesDir, "../devbox-global/devbox.lock"), "utf8");
  it("lists go + python3 + pip", () => {
    const tools = manifestPackages(manifest).map(manifestToolName);
    assert.equal(tools.filter(name => name === "go").length, 1, "manifest must supply one Go compiler");
    assert.ok(tools.includes("python3"), "manifest must list python3");
    assert.ok(tools.includes("python3Packages.pip") || tools.includes("pip"), "manifest must list pip");
    assert.notEqual(manifestToolName("github:example/tools/" + "a".repeat(40) + "#go_1_27"), "go");
  });
  // openssl is a baked base crypto/TLS CLI (cert gen / `openssl rand` / hashing), promoted
  // from tier-2 (run dd06c0ed) so its absence can't silently ship a worker that 127s any
  // repo's e2e/cert step.
  it("lists openssl.bin (baked crypto/TLS CLI, run dd06c0ed)", () => {
    // MUST be the `.bin` output — bare `openssl` installs only libs/man (no CLI), so the
    // build guard's `command -v openssl` 127s. See the manifest comment.
    assert.match(manifest, /"openssl\.bin"/, "manifest must list openssl.bin (the CLI-bearing output)");
    assert.doesNotMatch(manifest, /"openssl"\s*[,\]]/, "must NOT list bare openssl (installs no CLI)");
  });
  // PRD #87: the browser for the web-ux role rides this SAME shared toolchain, so a drop can't
  // silently ship a worker without a browser or its fonts (which would render every screenshot
  // as tofu). chromium is the browser; fontconfig + a font package make text legible.
  it("lists chromium + fontconfig + a font package (PRD #87)", () => {
    assert.match(manifest, /"chromium"/, "manifest must list chromium (the web-ux browser)");
    assert.match(manifest, /"fontconfig"/, "manifest must list fontconfig");
    assert.match(manifest, /"dejavu_fonts"|"liberation_ttf"/, "manifest must list a font package (else screenshots are tofu)");
  });
  // Every manifest package must be pinned in the sibling lock at the SAME nixpkgs rev (the
  // pin the Dockerfiles COPY in before `devbox global install`); an unpinned package floats.
  //
  // DERIVED from the manifest, not a hardcoded list. This test used to name four packages
  // literally, which is the same defect the build guard had: `file`, `perl`, `coreutils`,
  // `kubernetes-helm` and `kubeconform` were added in 0.11.11 and this test kept passing
  // without checking a single one of their pins. A list written once in a test rots exactly
  // like a list written once in a Dockerfile.
  it("pins EVERY raw package at stdenv and preserves every explicit flake pin", () => {
    assertManifestPins(manifest, lock);
  });

  it("rejects raw revision drift, explicit pin drift, and orphan lock keys", () => {
    const original = JSON.parse(lock);
    const raw = structuredClone(original);
    raw.packages.gcc.resolved = "github:NixOS/nixpkgs/" + "0".repeat(40) + "#gcc";
    assert.throws(() => assertManifestPins(manifest, JSON.stringify(raw)), /stdenv pin/);
    const explicit = structuredClone(original);
    const go = manifestPackages(manifest).find(pkg => pkg.endsWith("#go_1_27"))!;
    assert.ok(go, "mutation needs the real explicit Go key");
    explicit.packages[go].resolved = "github:NixOS/nixpkgs/" + "0".repeat(40) + "#go_1_27";
    assert.throws(() => assertManifestPins(manifest, JSON.stringify(explicit)), /explicit pin/);
    const orphan = structuredClone(original);
    orphan.packages.unused = {};
    assert.throws(() => assertManifestPins(manifest, JSON.stringify(orphan)), /package keys must match/);
  });

  // The build guard (agent/devbox-global/assert-toolchain.sh) enforces this at IMAGE BUILD
  // time against what devbox actually installed, which is the authoritative check. This is
  // the same invariant asserted statically so it fails in `test:agent` in seconds instead of
  // nine minutes into `build:agent` — and, more importantly, so it fails at all on an MR
  // whose build jobs never run because an earlier stage went red.
  it("guards EVERY manifest package in toolchain-guard.tsv (both directions)", () => {
    const guardText = fs.readFileSync(path.resolve(templatesDir, "../devbox-global/toolchain-guard.tsv"), "utf8");
    const guarded = guardText
      .split("\n")
      .filter((l) => l.trim() !== "" && !l.trimStart().startsWith("#"))
      .map((l) => l.split("\t")[0]!.trim())
      .sort();
    const packages = manifestPackages(manifest);
    assert.ok(packages.length > 0, "manifest package list must not parse empty");
    assert.deepStrictEqual(
      guarded,
      packages,
      "every devbox.json package needs a toolchain-guard.tsv row and vice versa — " +
        "an unguarded package ships a silent exit 127 to every subagent",
    );
  });
});

describe("worker template registry stays in sync (three sources)", () => {
  const dirNames = templateDockerfiles()
    .map((d) => d.name)
    .sort();

  it("agent/templates/ dirs match the server registry (workertmpl.Names)", () => {
    const goFile = path.resolve(templatesDir, "../../api/internal/workertmpl/workertmpl.go");
    const names = parseStringList(fs.readFileSync(goFile, "utf8"), /var Names = \[\]string\{([^}]*)\}/);
    assert.deepStrictEqual(names, dirNames, "template dirs must equal workertmpl.Names");
  });

  it("agent/templates/ dirs match the web registry (WORKER_TEMPLATES)", () => {
    const webFile = path.resolve(templatesDir, "../../web/src/lib/workerTemplates.ts");
    const names = parseStringList(fs.readFileSync(webFile, "utf8"), /WORKER_TEMPLATES\s*=\s*\[([^\]]*)\]/);
    assert.deepStrictEqual(names, dirNames, "template dirs must equal web WORKER_TEMPLATES");
  });
});

describe("worker template Dockerfile group-membership parser", () => {
  it("detects a forbidden provider-to-worker membership on a continued RUN instruction", () => {
    const dockerfile = `RUN addgroup -g 10004 codex-session && addgroup worker codex-session && addgroup runner codex-session && \\
    addgroup runner worker\n`;
    assert.equal(hasForbiddenProviderWorkerMembership(dockerfile), true);
  });

  it("does not accept required membership words that occur only in a shell comment", () => {
    const dockerfile = "RUN addgroup -g 10004 codex-session # addgroup worker codex-session && addgroup runner codex-session\n";
    assert.equal(hasRequiredSessionGroupMembership(dockerfile), false);
  });

  it("does not treat a quoted hash as a comment that hides a later forbidden command", () => {
    const dockerfile = "RUN printf '%s\\n' 'marker # not a comment' && addgroup runner worker\n";
    assert.equal(hasForbiddenProviderWorkerMembership(dockerfile), true);
  });

  it("does not split quoted command text on a semicolon", () => {
    const dockerfile = "RUN printf '%s\\n' 'harmless; addgroup runner worker extra'\n";
    assert.equal(hasForbiddenProviderWorkerMembership(dockerfile), false);
  });

  it("detects a continued command-runner membership", () => {
    const dockerfile = ["RUN addgroup runner-cmd " + String.fromCharCode(92), "    codex-session"].join("\n");
    assert.equal(hasForbiddenCommandSessionMembership(dockerfile), true);
  });

  it("detects a forbidden provider membership nested in compound shell syntax", () => {
    const dockerfile = "RUN if true; then addgroup runner worker; fi\n";
    assert.equal(hasForbiddenProviderWorkerMembership(dockerfile), true);
  });

  it("detects forbidden provider membership inside a subshell", () => {
    assert.equal(hasForbiddenProviderWorkerMembership("RUN (addgroup runner worker)\n"), true);
  });

  it("detects a negated forbidden provider membership", () => {
    assert.equal(hasForbiddenProviderWorkerMembership("RUN ! addgroup runner worker\n"), true);
  });

  it("detects forbidden provider membership on the right side of a pipeline", () => {
    assert.equal(hasForbiddenProviderWorkerMembership("RUN true | addgroup runner worker\n"), true);
  });

  it("does not treat a quoted reserved word as compound syntax", () => {
    const dockerfile = "RUN printf '%s' 'if' && addgroup -g 10004 codex-session && addgroup worker codex-session && addgroup runner codex-session\n";
    assert.equal(hasForbiddenProviderWorkerMembership(dockerfile), false);
    assert.equal(hasRequiredSessionGroupMembership(dockerfile), true);
  });

  it("detects forbidden provider membership inside a quoted command substitution", () => {
    const dockerfile = `RUN printf '%s' "$(addgroup runner worker)"\n`;
    assert.equal(hasForbiddenProviderWorkerMembership(dockerfile), true);
  });

  it("detects forbidden provider membership inside a quoted backtick substitution", () => {
    const dockerfile = "RUN printf '%s' \"`addgroup runner worker`\"\n";
    assert.equal(hasForbiddenProviderWorkerMembership(dockerfile), true);
  });

  it("does not treat a fully quoted addgroup argument as executable", () => {
    const dockerfile = "RUN printf '%s' 'addgroup'\n";
    assert.equal(hasForbiddenProviderWorkerMembership(dockerfile), false);
  });

  // #1236: the forbidden checks compare addgroup's operands after its options.
  it("detects a forbidden provider membership behind addgroup options", () => {
    for (const dockerfile of [
      "RUN addgroup -S runner worker\n",
      "RUN addgroup -g 10001 runner worker\n",
      "RUN addgroup -g10001 runner worker\n",
      "RUN addgroup -Sg 10001 runner worker\n",
      "RUN addgroup -- runner worker\n",
      "RUN addgroup runner -S worker\n",
    ]) {
      assert.equal(hasForbiddenProviderWorkerMembership(dockerfile), true, dockerfile);
    }
  });

  it("detects a forbidden command-runner membership behind addgroup options", () => {
    assert.equal(hasForbiddenCommandSessionMembership("RUN addgroup -S runner-cmd codex-session\n"), true);
  });

  it("fails closed on an addgroup option the parser does not know", () => {
    assert.equal(hasForbiddenProviderWorkerMembership("RUN addgroup --system runner worker\n"), true);
    assert.equal(hasForbiddenProviderWorkerMembership("RUN addgroup -x runner\n"), true);
    assert.equal(hasForbiddenProviderWorkerMembership("RUN addgroup -g\n"), true);
  });

  it("does not flag group creation or other memberships that carry options", () => {
    for (const dockerfile of [
      "RUN addgroup -S -g 10002 runner\n",
      "RUN addgroup -g 10004 codex-session\n",
      "RUN addgroup -S worker runner\n",
      "RUN addgroup -S runner codex-session\n",
      "RUN printf '%s\\n' 'addgroup -S runner worker'\n",
    ]) {
      assert.equal(hasForbiddenProviderWorkerMembership(dockerfile), false, dockerfile);
    }
  });
});
