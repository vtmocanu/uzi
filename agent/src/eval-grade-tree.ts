import { inflateSync } from "node:zlib";
import { spawn } from "node:child_process";
import { constants } from "node:fs";
import * as fs from "node:fs/promises";
import path from "node:path";
import type { GitCache } from "./git.js";
import { assertResidueQuarantineOpen } from "./residue-quarantine.js";
import { EVAL_ARTIFACT_LIMIT } from "./eval-trial.js";

const SHA = /^[0-9a-f]{40}$/;
const MAX_FILES = 8192;
const MAX_EXPORT_BYTES = 128 * 1024 * 1024;
const MAX_LIST_BYTES = 2 * 1024 * 1024;
const MAX_RECONSTRUCTION_MS = 120_000;

export class EvalGradeArtifactMismatch extends Error {
  constructor() { super("artifact_mismatch"); }
}

class GradeGitError extends Error {
  constructor() { super("eval grade git command failed"); }
}

async function gitStream(cwd: string, env: NodeJS.ProcessEnv, signal: AbortSignal,
  args: string[], maxBytes: number, input?: Buffer, write?: (chunk: Buffer) => Promise<void>): Promise<Buffer> {
  signal.throwIfAborted();
  assertResidueQuarantineOpen("git");
  const proc = spawn("git", ["--no-replace-objects", "-c", "core.hooksPath=/dev/null", ...args], {
    cwd, env, signal, killSignal: "SIGKILL", stdio: ["pipe", "pipe", "ignore"],
  });
  let failed = false;
  const closed = new Promise<number | null>(resolve => proc.once("close", resolve));
  proc.on("error", () => { failed = true; });
  proc.stdin.on("error", () => { failed = true; });
  proc.stdin.end(input);
  const chunks: Buffer[] = [];
  let size = 0;
  try {
    for await (const chunk of proc.stdout as AsyncIterable<Buffer>) {
      size += chunk.length;
      if (size > maxBytes) throw new Error("eval grade export exceeds byte limit");
      if (write) await write(chunk);
      else chunks.push(chunk);
    }
  } finally {
    if (proc.exitCode === null && proc.signalCode === null && !proc.stdout.readableEnded) proc.kill("SIGKILL");
    await closed;
  }
  signal.throwIfAborted();
  if (failed || await closed !== 0) throw new GradeGitError();
  return Buffer.concat(chunks);
}

type GradeGit = (args: string[], maxBytes: number, input?: Buffer,
  write?: (chunk: Buffer) => Promise<void>) => Promise<Buffer>;

const decoder = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });

async function listTree(tree: string, git: GradeGit) {
  const listing = await git(["ls-tree", "-rlz", tree], MAX_LIST_BYTES);
  const entries = decoder.decode(listing).split("\0");
  if (entries.pop() !== "" || entries.length > MAX_FILES) throw new Error("eval grade tree exceeds path limit");
  let bytes = 0;
  return entries.map(entry => {
    const fields = /^(100644|100755|120000) blob ([a-f0-9]{40}) +([0-9]+)\t([\s\S]+)$/.exec(entry);
    if (!fields) throw new Error("unsupported eval grade tree entry");
    const mode = fields[1]!;
    const object = fields[2]!;
    const name = fields[4]!;
    bytes += Number(fields[3]);
    if (bytes > MAX_EXPORT_BYTES) throw new Error("eval grade tree exceeds byte limit");
    if (name.split("/").some(part => !part || part === "." || part === ".." || part.toLowerCase() === ".git")) {
      throw new Error("invalid eval grade tree path");
    }
    return { mode, object, name };
  });
}

async function exportTree(tree: string, root: string, git: GradeGit): Promise<void> {
  const entries = await listTree(tree, git);
  // Materialize regular files first. A symlink can never become a write destination or parent.
  const links: Array<{ file: string; object: string }> = [];
  let remaining = MAX_EXPORT_BYTES;
  for (const { mode, object, name } of entries) {
    const file = path.join(root, name);
    if (mode === "120000") {
      links.push({ file, object });
      continue;
    }
    await fs.mkdir(path.dirname(file), { recursive: true, mode: 0o755 });
    const handle = await fs.open(file, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | constants.O_NOFOLLOW,
      mode === "100755" ? 0o755 : 0o644);
    try {
      await git(["cat-file", "blob", object], remaining, undefined, async chunk => {
        remaining -= chunk.length;
        await handle.writeFile(chunk);
      });
    } finally {
      await handle.close();
    }
  }
  for (const { file, object } of links) {
    const bytes = await git(["cat-file", "blob", object], Math.min(4096, remaining));
    remaining -= bytes.length;
    const target = decoder.decode(bytes);
    // Relative targets may use .. inside the tree. Verify the full chain after all links exist.
    if (!target || path.isAbsolute(target) || target.includes("\0") ||
      target.split("/").some(part => part.toLowerCase() === ".git")) {
      throw new Error("invalid eval grade symlink");
    }
    const relative = path.relative(root, path.resolve(path.dirname(file), target));
    if (relative === ".." || relative.startsWith("../")) throw new Error("eval grade symlink escapes tree");
    await fs.mkdir(path.dirname(file), { recursive: true, mode: 0o755 });
    await fs.symlink(target, file);
  }
  for (const { file } of links) {
    const relative = path.relative(root, await fs.realpath(file));
    if (relative === ".." || relative.startsWith("../")) throw new Error("eval grade symlink escapes tree");
  }
}

const gitBase85 = "0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz!#$%&()*+-;<=>?@^_`{|}~";

function decodeBinaryPatchLine(line: string): Buffer {
  const prefix = line.charCodeAt(0);
  const size = prefix >= 65 && prefix <= 90 ? prefix - 64 : prefix >= 97 && prefix <= 122 ? prefix - 70 : 0;
  if (size === 0 || line.length !== 1 + Math.ceil(size / 4) * 5) throw new EvalGradeArtifactMismatch();
  const decoded = Buffer.alloc(Math.ceil(size / 4) * 4);
  for (let off = 1, out = 0; off < line.length; off += 5, out += 4) {
    let value = 0;
    for (let digit = 0; digit < 5; digit++) {
      const index = gitBase85.indexOf(line[off + digit]!);
      if (index < 0) throw new EvalGradeArtifactMismatch();
      value = 85 * value + index;
    }
    if (value > 0xffffffff) throw new EvalGradeArtifactMismatch();
    decoded.writeUInt32BE(value, out);
  }
  return decoded.subarray(0, size);
}

function deltaHeaderSize(instructions: Buffer, offset: number): { bytes: number; end: number } {
  let bytes = 0;
  for (let factor = 1; factor <= MAX_EXPORT_BYTES; factor *= 128) {
    const next = instructions[offset++];
    if (next === undefined) break;
    bytes += (next & 127) * factor;
    if (bytes > MAX_EXPORT_BYTES) break;
    if ((next & 128) === 0) return { bytes, end: offset };
  }
  throw new EvalGradeArtifactMismatch();
}

// A delta header's length bounds the instruction stream, not the target blob.
// Git's delta parser allocates the target size encoded inside that stream.
function checkBinaryExpansion(patch: Buffer): void {
  const lines = patch.toString("latin1").split("\n");
  let total = 0;
  for (let i = 0; i < lines.length; i++) {
    if (lines[i] !== "GIT binary patch") continue;
    while (true) {
      const header = /^(literal|delta) ([0-9]+)$/.exec(lines[++i] ?? "");
      if (!header) break;
      const size = Number(header[2]);
      total += size;
      if (total > MAX_EXPORT_BYTES) throw new EvalGradeArtifactMismatch();
      const compressed: Buffer[] = [];
      while (lines[++i]) compressed.push(decodeBinaryPatchLine(lines[i]!));
      if (compressed.length === 0) throw new EvalGradeArtifactMismatch();
      if (header[1] !== "delta") continue;
      const instructions = inflateSync(Buffer.concat(compressed), { maxOutputLength: Math.max(1, size) });
      if (instructions.length !== size) throw new EvalGradeArtifactMismatch();
      const source = deltaHeaderSize(instructions, 0);
      const target = deltaHeaderSize(instructions, source.end);
      total += target.bytes;
      if (total > MAX_EXPORT_BYTES) throw new EvalGradeArtifactMismatch();
    }
    i--;
  }
}
/** Reconstruct under the bare lock. The caller owns a fresh, worker-controlled directory and its cleanup. */
export async function reconstructEvalGradeTree(cache: GitCache, input: {
  repoUrl: string; fetchPat?: string; username?: string; baseSha: string; treeSha: string; patch: Buffer;
}, directory: string, deadline: number, signal: AbortSignal): Promise<string> {
  if (!SHA.test(input.baseSha) || !SHA.test(input.treeSha) || !input.patch.length || input.patch.length > EVAL_ARTIFACT_LIMIT) {
    throw new EvalGradeArtifactMismatch();
  }
  try {
    checkBinaryExpansion(input.patch);
  } catch {
    throw new EvalGradeArtifactMismatch();
  }
  return cache.withRecoveryOperation(signal, Math.min(deadline, Date.now() + MAX_RECONSTRUCTION_MS), async bounded => {
    const bare = await cache.ensureEvalBase(input.repoUrl, input.baseSha, input.fetchPat, input.username, { grading: true });
    return cache.withBareLock(bare, async () => {
      bounded.throwIfAborted();
      assertResidueQuarantineOpen("git");
      const privateGit = await fs.mkdtemp(path.join(directory, "objects-"));
      try {
        const env = {
          PATH: process.env.PATH, LANG: "C", GIT_CONFIG_NOSYSTEM: "1", GIT_CONFIG_GLOBAL: "/dev/null",
          GIT_ATTR_NOSYSTEM: "1", GIT_NO_LAZY_FETCH: "1", GIT_ALLOW_PROTOCOL: "", GIT_TERMINAL_PROMPT: "0",
        };
        await gitStream(privateGit, env, bounded, ["init", "--bare", "--template=", "--object-format=sha1"], 4096);
        const objects = path.join(bare, "objects");
        if (objects.includes("\n") || objects.includes("\r")) throw new Error("invalid bare object path");
        await fs.writeFile(path.join(privateGit, "objects", "info", "alternates"), objects + "\n", { flag: "wx" });
        const git = (args: string[], maxBytes: number, stdin?: Buffer, write?: (chunk: Buffer) => Promise<void>) =>
          gitStream(privateGit, env, bounded, args, maxBytes, stdin, write);
        await listTree(input.baseSha, git);
        await git(["read-tree", input.baseSha], 4096);
        try {
          await git(["apply", "--cached", "--check", "--binary", "--whitespace=nowarn", "-"], 4096, input.patch);
          await git(["apply", "--cached", "--binary", "--whitespace=nowarn", "-"], 4096, input.patch);
        } catch (error) {
          if (error instanceof GradeGitError) throw new EvalGradeArtifactMismatch();
          throw error;
        }
        const exact = await git(["write-tree"], 4096);
        if (exact.toString("ascii") !== input.treeSha + "\n") throw new EvalGradeArtifactMismatch();
        const checkout = path.join(await fs.realpath(directory), "tree");
        await fs.mkdir(checkout, { mode: 0o755 });
        await exportTree(input.treeSha, checkout, git);
        bounded.throwIfAborted();
        assertResidueQuarantineOpen("git");
        return checkout;
      } finally {
        await fs.rm(privateGit, { recursive: true, force: true });
      }
    });
  });
}
