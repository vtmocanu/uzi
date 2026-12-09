import { inflateSync } from "node:zlib";
import { spawn } from "node:child_process";
import { constants } from "node:fs";
import * as fs from "node:fs/promises";
import path from "node:path";
import type { GitCache } from "./git.js";
import { assertResidueQuarantineOpen } from "./residue-quarantine.js";
import { EVAL_ARTIFACT_LIMIT } from "./eval-trial.js";

const SHA = /^[0-9a-f]{40}$/;
// The base tree is bounded by GitCache.evalBaseCeilings (the trial preflight's ceilings). The graded
// tree is base + patch, so it is bounded relative to the base it was measured against:
/** Leaf paths the graded tree may hold that the base does not. */
const MAX_FILES = 8192;
/** Blob bytes the graded tree may hold beyond the base's own per-path total. */
const MAX_EXPORT_BYTES = 128 * 1024 * 1024;
/** Listing bytes the graded tree may hold beyond the base's own. */
const MAX_LIST_BYTES = 2 * 1024 * 1024;
/** Expansion limit for the binary hunks checkBinaryExpansion reads (their advertised sizes plus delta targets); independent of the export budget. */
const MAX_PATCH_EXPANSION_BYTES = 128 * 1024 * 1024;
const MAX_SYMLINK_BYTES = 4096;
/** The longest `<oid> blob <size>` header line the batch reader accepts. */
const MAX_RECORD_HEADER_BYTES = 128;
/** What one `cat-file` record adds to its blob: the header line and the closing line feed (at most 59 bytes). */
const RECORD_OVERHEAD_BYTES = 64;
const MAX_RECONSTRUCTION_MS = 120_000;

export class EvalGradeArtifactMismatch extends Error {
  constructor() { super("artifact_mismatch"); }
}

class GradeGitError extends Error {
  constructor() { super("eval grade git command failed"); }
}

class GradeByteLimitError extends Error {
  constructor() { super("eval grade export exceeds byte limit"); }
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
      if (size > maxBytes) throw new GradeByteLimitError();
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

type Entry = { mode: string; object: string; name: string };
type Leaf = Entry & { size: number };

// A directory row counts toward the listing bytes and is not an entry.
const TREE_ROW = /^040000 tree [0-9a-f]{40}\t/;
const LEAF_ROW = /^(100644|100755|120000) blob ([0-9a-f]{40})\t([\s\S]+)$/;
const BLOB_SIZE_LINE = /^([0-9a-f]{40}) blob ([0-9]+)$/;

/**
 * The leaves of `ls-tree -r -t -z`, with the length of that listing (directory rows included).
 * `overflow` is the error for a listing longer than `maxBytes`. A gitlink, any other entry kind
 * or an unexportable path is refused.
 */
async function listLeaves(tree: string, git: GradeGit, maxBytes: number, overflow: string) {
  let listing: Buffer;
  try {
    listing = await git(["ls-tree", "-r", "-t", "-z", tree], maxBytes);
  } catch (error) {
    throw error instanceof GradeByteLimitError ? new Error(overflow) : error;
  }
  const entries: Entry[] = [];
  for (let start = 0; start < listing.length;) {
    const end = listing.indexOf(0, start);
    if (end < 0) throw new Error("invalid eval grade tree listing");
    const row = decoder.decode(listing.subarray(start, end));
    start = end + 1;
    if (TREE_ROW.test(row)) continue;
    const fields = LEAF_ROW.exec(row);
    if (!fields) throw new Error("unsupported eval grade tree entry");
    const name = fields[3]!;
    if (name.split("/").some(part => !part || part === "." || part === ".." || part.toLowerCase() === ".git")) {
      throw new Error("invalid eval grade tree path");
    }
    entries.push({ mode: fields[1]!, object: fields[2]!, name });
  }
  return { entries, listingBytes: listing.length };
}

/** Each entry's blob size, in order, from one `cat-file --batch-check`. A missing or non-blob object is refused. */
async function measureLeaves(entries: readonly Entry[], git: GradeGit): Promise<Leaf[]> {
  if (entries.length === 0) return [];
  const answer = await git(["cat-file", "--batch-check"], RECORD_OVERHEAD_BYTES * entries.length,
    Buffer.from(entries.map(entry => entry.object + "\n").join("")));
  const lines = answer.toString("latin1").split("\n");
  if (lines.pop() !== "" || lines.length !== entries.length) throw new Error("unreadable eval grade blob sizes");
  return entries.map((entry, index) => {
    const fields = BLOB_SIZE_LINE.exec(lines[index]!);
    const size = fields ? Number(fields[2]) : NaN;
    if (!fields || fields[1] !== entry.object || !Number.isSafeInteger(size)) throw new Error("unreadable eval grade blob size");
    return { ...entry, size };
  });
}

function blobBytes(leaves: readonly Leaf[]): number {
  let total = 0;
  for (const { size } of leaves) total += size;
  return total;
}

type BaseTree = { names: Set<string>; listingBytes: number; blobBytes: number };

/** Measure the base against the trial preflight's ceilings (the same listing metric, leaf count and per-path blob total). */
async function admitBase(commit: string, git: GradeGit, ceilings: GitCache["evalBaseCeilings"]): Promise<BaseTree> {
  const base = await listLeaves(commit, git, ceilings.listingBytes, "eval grade base listing exceeds byte limit");
  if (base.entries.length > ceilings.leaves) throw new Error("eval grade base exceeds leaf limit");
  const total = blobBytes(await measureLeaves(base.entries, git));
  if (total > ceilings.blobBytes) throw new Error("eval grade base exceeds blob byte limit");
  return { names: new Set(base.entries.map(entry => entry.name)), listingBytes: base.listingBytes, blobBytes: total };
}

/**
 * The graded tree is rechecked on its own, against what it adds to the base: new paths, listing
 * bytes and blob bytes. Everything is decided before the export starts. `budget` is the blob bytes
 * the export may write.
 */
async function admitGraded(tree: string, base: BaseTree, git: GradeGit): Promise<{ leaves: Leaf[]; budget: number }> {
  const graded = await listLeaves(tree, git, base.listingBytes + MAX_LIST_BYTES, "eval grade tree listing exceeds byte limit");
  let added = 0;
  for (const { name } of graded.entries) {
    if (!base.names.has(name) && ++added > MAX_FILES) throw new Error("eval grade tree exceeds path limit");
  }
  const leaves = await measureLeaves(graded.entries, git);
  const budget = base.blobBytes + MAX_EXPORT_BYTES;
  if (blobBytes(leaves) > budget) throw new Error("eval grade tree exceeds byte limit");
  if (leaves.some(leaf => leaf.mode === "120000" && leaf.size > MAX_SYMLINK_BYTES)) {
    throw new Error("eval grade symlink target exceeds length limit");
  }
  return { leaves, budget };
}

/**
 * Writes the records of one `git cat-file --batch` stream into `root`, one entry per record and in
 * the order of `entries`. A record is `<oid> blob <size>\n`, exactly `size` content bytes, then
 * `\n`; its header must equal the one the listing predicts, so a missing, reordered, short or
 * extra record is refused. The caller puts every regular file before the first symlink: a symlink
 * is created only when its own record completes, so it can never be a write destination or parent.
 * Chunks may split a record anywhere; the stream's backpressure is the awaited `write`.
 */
class RecordWriter {
  private index = 0;
  private phase: "header" | "content" | "terminator" = "header";
  private header: Buffer[] = [];
  private headerLength = 0;
  private remaining = 0;
  private handle: fs.FileHandle | undefined;
  private target: Buffer[] = [];

  constructor(private readonly entries: readonly Leaf[], private readonly root: string, private budget: number) {}

  async write(chunk: Buffer): Promise<void> {
    let offset = 0;
    while (offset < chunk.length) {
      if (this.phase === "header") {
        if (this.index >= this.entries.length) throw new Error("eval grade export has trailing bytes");
        const lineFeed = chunk.indexOf(10, offset);
        const stop = lineFeed < 0 ? chunk.length : lineFeed;
        this.headerLength += stop - offset;
        if (this.headerLength > MAX_RECORD_HEADER_BYTES) throw new Error("eval grade export record header is too long");
        this.header.push(chunk.subarray(offset, stop));
        offset = lineFeed < 0 ? chunk.length : lineFeed + 1;
        if (lineFeed >= 0) await this.begin();
      } else if (this.phase === "content") {
        const take = Math.min(this.remaining, chunk.length - offset);
        await this.accept(chunk.subarray(offset, offset + take));
        offset += take;
        this.remaining -= take;
        if (this.remaining === 0) this.phase = "terminator";
      } else {
        if (chunk[offset++] !== 10) throw new Error("eval grade export record is not terminated");
        await this.complete();
      }
    }
  }

  /** The stream ended: it must have ended on a record boundary having delivered every entry. */
  finish(): void {
    if (this.phase !== "header" || this.headerLength !== 0 || this.index !== this.entries.length) {
      throw new Error("eval grade export is incomplete");
    }
  }

  /** Close the open file, if any. The caller runs this on every exit. */
  async close(): Promise<void> {
    const handle = this.handle;
    this.handle = undefined;
    await handle?.close();
  }

  private async begin(): Promise<void> {
    const entry = this.entries[this.index]!;
    const header = Buffer.concat(this.header).toString("latin1");
    this.header = [];
    this.headerLength = 0;
    if (header !== `${entry.object} blob ${entry.size}`) throw new Error("eval grade export record does not match its listing");
    this.remaining = entry.size;
    this.phase = entry.size === 0 ? "terminator" : "content";
    if (entry.mode === "120000") {
      this.target = [];
      return;
    }
    const file = path.join(this.root, entry.name);
    await fs.mkdir(path.dirname(file), { recursive: true, mode: 0o755 });
    this.handle = await fs.open(file, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | constants.O_NOFOLLOW,
      entry.mode === "100755" ? 0o755 : 0o644);
  }

  private async accept(bytes: Buffer): Promise<void> {
    this.budget -= bytes.length;
    // A backstop behind the header pin to the listed size and the sum admitGraded already bounded.
    if (this.budget < 0) throw new GradeByteLimitError();
    if (this.handle) await this.handle.writeFile(bytes);
    else this.target.push(Buffer.from(bytes));
  }

  private async complete(): Promise<void> {
    if (this.handle) await this.close();
    else await this.link(this.entries[this.index]!);
    this.index++;
    this.phase = "header";
  }

  private async link(entry: Leaf): Promise<void> {
    const target = decoder.decode(Buffer.concat(this.target));
    this.target = [];
    const file = path.join(this.root, entry.name);
    // Relative targets may use .. inside the tree. The whole chain is verified after every link exists.
    if (!target || path.isAbsolute(target) || target.includes("\0") ||
      target.split("/").some(part => part.toLowerCase() === ".git")) {
      throw new Error("invalid eval grade symlink");
    }
    const relative = path.relative(this.root, path.resolve(path.dirname(file), target));
    if (relative === ".." || relative.startsWith("../")) throw new Error("eval grade symlink escapes tree");
    await fs.mkdir(path.dirname(file), { recursive: true, mode: 0o755 });
    await fs.symlink(target, file);
  }
}

async function exportTree(leaves: readonly Leaf[], root: string, git: GradeGit, budget: number): Promise<void> {
  // Regular files first. A symlink can never become a write destination or parent.
  const links = leaves.filter(leaf => leaf.mode === "120000");
  const ordered = [...leaves.filter(leaf => leaf.mode !== "120000"), ...links];
  if (ordered.length === 0) return;
  const writer = new RecordWriter(ordered, root, budget);
  try {
    await git(["cat-file", "--batch"], budget + RECORD_OVERHEAD_BYTES * ordered.length,
      Buffer.from(ordered.map(leaf => leaf.object + "\n").join("")), chunk => writer.write(chunk));
    writer.finish();
  } finally {
    // Only a failed export has a file open here, and its own error is the one to report.
    await writer.close().catch(() => undefined);
  }
  for (const { name } of links) {
    const relative = path.relative(root, await fs.realpath(path.join(root, name)));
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
  for (let factor = 1; factor <= MAX_PATCH_EXPANSION_BYTES; factor *= 128) {
    const next = instructions[offset++];
    if (next === undefined) break;
    bytes += (next & 127) * factor;
    if (bytes > MAX_PATCH_EXPANSION_BYTES) break;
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
      if (total > MAX_PATCH_EXPANSION_BYTES) throw new EvalGradeArtifactMismatch();
      const compressed: Buffer[] = [];
      while (lines[++i]) compressed.push(decodeBinaryPatchLine(lines[i]!));
      if (compressed.length === 0) throw new EvalGradeArtifactMismatch();
      if (header[1] !== "delta") continue;
      const instructions = inflateSync(Buffer.concat(compressed), { maxOutputLength: Math.max(1, size) });
      if (instructions.length !== size) throw new EvalGradeArtifactMismatch();
      const source = deltaHeaderSize(instructions, 0);
      const target = deltaHeaderSize(instructions, source.end);
      total += target.bytes;
      if (total > MAX_PATCH_EXPANSION_BYTES) throw new EvalGradeArtifactMismatch();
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
        const base = await admitBase(input.baseSha, git, cache.evalBaseCeilings);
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
        const graded = await admitGraded(input.treeSha, base, git);
        const checkout = path.join(await fs.realpath(directory), "tree");
        await fs.mkdir(checkout, { mode: 0o755 });
        await exportTree(graded.leaves, checkout, git, graded.budget);
        bounded.throwIfAborted();
        assertResidueQuarantineOpen("git");
        return checkout;
      } finally {
        await fs.rm(privateGit, { recursive: true, force: true });
      }
    });
  });
}
