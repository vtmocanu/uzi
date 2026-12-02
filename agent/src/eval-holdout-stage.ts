import { createHash } from "node:crypto";
import { constants } from "node:fs";
import { chmod, lstat, mkdir, open, opendir, realpath, rm } from "node:fs/promises";
import path from "node:path";
import { performance } from "node:perf_hooks";
import { promisify, toUSVString } from "node:util";
import { inflate } from "node:zlib";

const stagePath = "/var/lib/uzi-holdout/stage";
const MiB = 1024 * 1024;
const limits = { entries: 20_000, readBytes: 272 * MiB, stageBytes: 256 * MiB, timeoutMs: 180_000 };
const activeStages = new Set<string>();
const utf8 = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });
const inflateObject = promisify(inflate);
// Longest supported kind, space, up to nine decimal digits, and NUL.
const maxLooseHeader = 6 + 1 + 9 + 1;

type Failure = "holdout_stage_precondition" | "holdout_stage_invalid_base" |
  "holdout_stage_invalid_overlay" | "holdout_stage_budget" | "holdout_stage_io" | "overlay_conflict";

class StageError extends Error {
  constructor(readonly code: Failure) {
    super(code);
  }
}

export function isHoldoutOverlayConflict(error: unknown): boolean {
  return error instanceof StageError && error.code === "overlay_conflict";
}

interface StageInput {
  readonly commit: string;
  /** The tree reconstructed and verified by the trial acquisition helper. */
  readonly treeSha?: string;
  /** The files of a validated API v1 manifest, including its configuration path policy. */
  readonly files: readonly { readonly path: string; readonly content: string }[];
}

type Entry =
  | { kind: "tree"; oid?: string }
  | { kind: "blob"; oid?: string; executable: boolean; overlay?: Buffer }
  | { kind: "unsupported" };

function checkOverlayPaths(overlay: ReadonlyMap<string, Buffer>, base: Map<string, Entry>, trial: Map<string, Entry>): void {
  for (const name of overlay.keys()) {
    const parts = name.split("/");
    let parent = "";
    for (const part of parts.slice(0, -1)) {
      parent = parent ? `${parent}/${part}` : part;
      const before = base.get(parent)?.kind;
      const after = trial.get(parent)?.kind;
      if (before !== after || (after !== undefined && after !== "tree")) {
        throw new StageError("overlay_conflict");
      }
    }
    const before = base.get(name);
    const after = trial.get(name);
    if (!before && !after) continue;
    if (before?.kind !== "blob" || after?.kind !== "blob" ||
        before.oid !== after.oid || before.executable !== after.executable) {
      throw new StageError("overlay_conflict");
    }
  }
}

function validComponent(component: string): boolean {
  return component !== "" && component !== "." && component !== ".." &&
    component.toLowerCase() !== ".git" && !component.includes("/") && !component.includes("\0");
}

function decodePath(bytes: Buffer): string {
  try {
    return utf8.decode(bytes);
  } catch {
    throw new StageError("holdout_stage_invalid_base");
  }
}

function prepareOverlay(files: StageInput["files"]): Map<string, Buffer> {
  if (!Array.isArray(files) || files.length > 64) throw new StageError("holdout_stage_invalid_overlay");
  const overlay = new Map<string, Buffer>();
  let bytes = 0;
  for (const file of files) {
    if (!file) throw new StageError("holdout_stage_invalid_overlay");
    const { path: name, content } = file;
    if (typeof name !== "string" || typeof content !== "string" || Buffer.byteLength(name) > 240 ||
        toUSVString(name) !== name ||
        /[\p{Cc}\p{Cf}\p{Zl}\p{Zp}\\:<>"|?*]/u.test(name) ||
        name.split("/").some(part => !validComponent(part) || part.startsWith(".") ||
          part.trim() !== part || part.endsWith("."))) {
      throw new StageError("holdout_stage_invalid_overlay");
    }
    const size = Buffer.byteLength(content);
    bytes += Buffer.byteLength(name) + size;
    if (size > 256 * 1024 || bytes > 2 * MiB || toUSVString(content) !== content || overlay.has(name)) {
      throw new StageError("holdout_stage_invalid_overlay");
    }
    overlay.set(name, Buffer.from(content));
  }
  return overlay;
}

async function privateDirectory(directory: string): Promise<void> {
  try {
    if (path.isAbsolute(directory) && path.normalize(directory) === directory &&
        await realpath(directory) === directory && (await lstat(directory)).isDirectory()) return;
  } catch {
    // Report path failures without including provisioned paths or syscall details.
  }
  throw new StageError("holdout_stage_precondition");
}

function commitTree(data: Buffer, oidLength: number): string {
  const invalid = new StageError("holdout_stage_invalid_base");
  const oid = new RegExp(`^[a-f0-9]{${oidLength}}$`);
  let offset = 0;
  const nextLine = () => {
    const end = data.indexOf(10, offset);
    if (end === -1) throw invalid;
    const line = data.toString("latin1", offset, end);
    if (line.includes("\0") || line.includes("\r")) throw invalid;
    offset = end + 1;
    return line;
  };
  const tree = nextLine();
  if (!tree.startsWith("tree ") || !oid.test(tree.slice(5))) throw invalid;

  let line = nextLine();
  while (line.startsWith("parent ")) {
    // Parents are syntax-checked only. Acquisition need not retain history.
    if (!oid.test(line.slice(7))) throw invalid;
    line = nextLine();
  }
  const identity = /^[^<>]* <[^<>]*> (0|[1-9][0-9]{0,19}) [+-][0-9]{4}$/;
  for (const header of ["author ", "committer "]) {
    const match = identity.exec(line.slice(header.length));
    if (!line.startsWith(header) || !match || BigInt(match[1]!) > 0x7fff_ffff_ffff_ffffn) throw invalid;
    line = nextLine();
  }
  while (line !== "") {
    const key = /^[!-~]+(?= )/.exec(line)?.[0];
    if (!key || ["tree", "parent", "author", "committer"].includes(key)) throw invalid;
    do {
      line = nextLine();
    } while (line.startsWith(" "));
  }
  return tree.slice(5);
}

async function readLooseFile(
  objects: string,
  oid: string,
  maxBytes: number,
  checkTime: () => void,
): Promise<Buffer> {
  const invalid = new StageError("holdout_stage_invalid_base");
  const bucket = path.join(objects, oid.slice(0, 2));
  try {
    // The acquisition directory stays private and stable for this attempt.
    // Check both intermediate directories before opening the loose object.
    if (!(await lstat(objects)).isDirectory() || !(await lstat(bucket)).isDirectory()) throw invalid;
    const file = await open(path.join(bucket, oid.slice(2)), constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
    try {
      const stat = await file.stat();
      if (!stat.isFile()) throw invalid;
      const { size } = stat;
      if (size === 0) throw invalid;
      // Reserve one byte within the budget to check EOF even if the file grew
      // since stat. Read at most this fixed allocation in bounded chunks.
      if (size >= maxBytes) throw new StageError("holdout_stage_budget");
      const compressed = Buffer.allocUnsafe(size + 1);
      let offset = 0;
      while (offset < compressed.length) {
        checkTime();
        const { bytesRead } = await file.read(compressed, offset, Math.min(64 * 1024, compressed.length - offset), offset);
        if (bytesRead === 0) break;
        offset += bytesRead;
      }
      if (offset > size) throw new StageError("holdout_stage_budget");
      if (offset !== size) throw invalid;
      return compressed.subarray(0, size);
    } finally {
      await file.close();
    }
  } catch (error) {
    if (["ENOENT", "ENOTDIR", "ELOOP"].includes((error as NodeJS.ErrnoException).code ?? "")) throw invalid;
    throw error;
  }
}

/**
 * Bind a worker-provisioned Git directory to the private attempt mount. Trusted
 * acquisition validates the pack and unpacks it under quota and memory/time
 * limits before staging. The Git directory and its regular loose objects must
 * remain private and stable until staging returns. Neither path comes from a
 * claim, manifest, checkout, or ambient Git environment.
 *
 * The mount must be empty, exclusive to this worker and readable by the
 * sandbox's daemon. Call the launcher only after the stager succeeds.
 * The optional mount and lower limits are for isolated tests.
 */
export function createHoldoutStager(
  gitDir: string,
  provisioning: { readonly stagePath?: string; readonly limits?: Partial<typeof limits> } = {},
): (input: StageInput) => Promise<string> {
  const root = provisioning.stagePath ?? stagePath;
  const budget = { ...limits, ...provisioning.limits };
  return async ({ commit, treeSha, files }) => {
    if (typeof commit !== "string" || ![40, 64].includes(commit.length) || /[^a-f0-9]/.test(commit) ||
        (treeSha !== undefined && (typeof treeSha !== "string" || treeSha.length !== commit.length || /[^a-f0-9]/.test(treeSha))) ||
        activeStages.has(root) ||
        Object.entries(limits).some(([key, ceiling]) => {
          const value = budget[key as keyof typeof limits];
          return !Number.isSafeInteger(value) || value < 1 || value > ceiling;
        })) {
      throw new StageError("holdout_stage_precondition");
    }
    activeStages.add(root);
    const owned = new Set<string>();
    try {
      const overlay = prepareOverlay(files);
      await privateDirectory(root);
      await privateDirectory(gitDir);
      if (gitDir === root || gitDir.startsWith(root + "/") || root.startsWith(gitDir + "/")) {
        throw new StageError("holdout_stage_precondition");
      }
      const directory = await opendir(root);
      try {
        if (await directory.read()) throw new StageError("holdout_stage_precondition");
      } finally {
        await directory.close();
      }

      const deadline = performance.now() + budget.timeoutMs;
      const checkTime = () => {
        if (performance.now() >= deadline) throw new StageError("holdout_stage_budget");
      };
      let compressedBytes = 0;
      let readBytes = 0;
      let stageBytes = 0;
      const objects = path.join(gitDir, "objects");
      const oidSize = commit.length / 2;
      // Each raw tree record has at most six mode bytes, a space, a filename,
      // NUL, and the binary OID.
      const maxTreeObject = budget.entries * (6 + 1 + 255 + 1 + oidSize);
      const readObject = async (kind: "commit" | "tree" | "blob", oid: string, emitBase = false) => {
        checkTime();
        const remainingRead = budget.readBytes - readBytes;
        const bodyLimit = Math.min(remainingRead, kind === "commit" ? MiB : kind === "tree" ? maxTreeObject : Infinity,
          emitBase ? budget.stageBytes - stageBytes : Infinity);
        if (remainingRead === 0) throw new StageError("holdout_stage_budget");
        const maxOutputLength = Math.min(remainingRead, bodyLimit + maxLooseHeader);
        // Allow for zlib overhead on incompressible objects from acquisition,
        // while limiting both individual files and total compressed reads.
        const maxCompressed = Math.min(budget.readBytes - compressedBytes,
          maxOutputLength + Math.ceil(maxOutputLength / 1024) + 64);
        const compressed = await readLooseFile(objects, oid, maxCompressed, checkTime);
        compressedBytes += compressed.length;
        checkTime();
        let raw: Buffer;
        try {
          raw = await inflateObject(compressed, { maxOutputLength, rejectGarbageAfterEnd: true });
        } catch (error) {
          if ((error as NodeJS.ErrnoException).code === "ERR_BUFFER_TOO_LARGE") throw new StageError("holdout_stage_budget");
          throw new StageError("holdout_stage_invalid_base");
        }
        checkTime();
        readBytes += raw.length;
        const nul = raw.subarray(0, maxLooseHeader).indexOf(0);
        const size = raw.length - nul - 1;
        if (nul === -1 || raw.toString("latin1", 0, nul) !== `${kind} ${size}` ||
            createHash(oidSize === 20 ? "sha1" : "sha256").update(raw).digest("hex") !== oid) {
          throw new StageError("holdout_stage_invalid_base");
        }
        if (size > bodyLimit) throw new StageError("holdout_stage_budget");
        if (emitBase) stageBytes += size;
        return raw.subarray(nul + 1);
      };

      const baseTree = commitTree(await readObject("commit", commit), commit.length);
      const add = (entries: Map<string, Entry>, name: string, entry: Entry) => {
        if (entries.size === budget.entries || Buffer.byteLength(name) + Buffer.byteLength(root) > 4094 ||
            name.split("/").length > 64) {
          throw new StageError("holdout_stage_budget");
        }
        entries.set(name, entry);
      };
      async function listTree(treeOid: string): Promise<Map<string, Entry>> {
        const entries = new Map<string, Entry>();
        const pending = [{ name: "", oid: treeOid }];
        while (pending.length) {
          const { name: parent, oid } = pending.pop()!;
          const tree = await readObject("tree", oid);
          for (let offset = 0; offset < tree.length;) {
            const space = tree.subarray(offset, offset + 7).indexOf(32) + offset;
            const nul = tree.subarray(space + 1, space + 257).indexOf(0) + space + 1;
            if (space < offset || nul <= space + 1 || nul + 1 + oidSize > tree.length) {
              throw new StageError("holdout_stage_invalid_base");
            }
            const mode = tree.toString("latin1", offset, space);
            const component = decodePath(tree.subarray(space + 1, nul));
            const name = parent ? `${parent}/${component}` : component;
            if (!validComponent(component) || Buffer.byteLength(component) > 255 || entries.has(name)) {
              throw new StageError("holdout_stage_invalid_base");
            }
            offset = nul + 1 + oidSize;
            const child = tree.toString("hex", nul + 1, offset);
            switch (mode) {
              case "40000":
                add(entries, name, { kind: "tree", oid: child });
                pending.push({ name, oid: child });
                break;
              case "100644":
              case "100755":
                add(entries, name, { kind: "blob", oid: child, executable: mode === "100755" });
                break;
              case "120000":
              case "160000":
                if (treeSha === undefined) throw new StageError("holdout_stage_invalid_base");
                add(entries, name, { kind: "unsupported" });
                break;
              default:
                throw new StageError("holdout_stage_invalid_base");
            }
          }
        }
        return entries;
      }

      const entries = await listTree(treeSha ?? baseTree);
      if (treeSha !== undefined && overlay.size > 0) {
        const baseEntries = treeSha === baseTree ? entries : await listTree(baseTree);
        checkOverlayPaths(overlay, baseEntries, entries);
      }

      for (const [name, content] of overlay) {
        const parts = name.split("/");
        let parent = "";
        for (const part of parts.slice(0, -1)) {
          parent = parent ? `${parent}/${part}` : part;
          const entry = entries.get(parent);
          if (entry && entry.kind !== "tree") throw new StageError("holdout_stage_invalid_overlay");
          if (!entry) add(entries, parent, { kind: "tree" });
        }
        const entry = entries.get(name);
        if (entry && entry.kind !== "blob") throw new StageError("holdout_stage_invalid_overlay");
        if (entry) entry.overlay = content;
        else add(entries, name, { kind: "blob", executable: false, overlay: content });
        stageBytes += content.length;
        if (stageBytes > budget.stageBytes) throw new StageError("holdout_stage_budget");
      }

      // Entries are inserted parent-first. Only directories created here can
      // be traversed, and exclusive creation prevents opening existing files.
      for (const [name, entry] of entries) {
        checkTime();
        const target = path.join(root, name);
        const topLevel = !name.includes("/");
        if (entry.kind === "tree") {
          await mkdir(target, { mode: 0o755 });
          if (topLevel) owned.add(target);
          await chmod(target, 0o755);
          continue;
        }
        if (entry.kind === "unsupported") throw new StageError("holdout_stage_invalid_base");
        const base = entry.oid === undefined ? undefined : await readObject("blob", entry.oid, entry.overlay === undefined);
        const content = entry.overlay ?? base!;
        const mode = entry.executable ? 0o755 : 0o644;
        const file = await open(target, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | constants.O_NOFOLLOW, mode);
        if (topLevel) owned.add(target);
        try {
          await file.writeFile(content);
          await file.chmod(mode);
        } finally {
          await file.close();
        }
      }
      checkTime();
      return root;
    } catch (error) {
      // A partially populated attempt is never returned to the launcher.
      let cleanupFailed = false;
      for (const entry of owned) {
        try {
          await rm(entry, { recursive: true, force: true });
        } catch {
          cleanupFailed = true;
        }
      }
      if (cleanupFailed || !(error instanceof StageError)) throw new StageError("holdout_stage_io");
      throw error;
    } finally {
      activeStages.delete(root);
    }
  };
}
