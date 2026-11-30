import { spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { constants } from "node:fs";
import { chmod, lstat, mkdir, open, opendir, realpath, rm } from "node:fs/promises";
import path from "node:path";
import { performance } from "node:perf_hooks";
import { toUSVString } from "node:util";

const stagePath = "/var/lib/uzi-holdout/stage";
const MiB = 1024 * 1024;
const limits = { entries: 20_000, readBytes: 272 * MiB, stageBytes: 256 * MiB, timeoutMs: 180_000 };
const activeStages = new Set<string>();
const utf8 = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });
const gitEnv = {
  PATH: "/usr/bin:/bin",
  LC_ALL: "C",
  GIT_CONFIG_NOSYSTEM: "1",
  GIT_CONFIG_GLOBAL: "/dev/null",
  GIT_TERMINAL_PROMPT: "0",
  GIT_NO_REPLACE_OBJECTS: "1",
  GIT_NO_LAZY_FETCH: "1",
  GIT_ALLOW_PROTOCOL: "none",
  GIT_OPTIONAL_LOCKS: "0",
};

type Failure = "holdout_stage_precondition" | "holdout_stage_invalid_base" |
  "holdout_stage_invalid_overlay" | "holdout_stage_budget" | "holdout_stage_io";

class StageError extends Error {
  constructor(readonly code: Failure) {
    super(code);
  }
}

interface StageInput {
  readonly commit: string;
  /** The files of a validated API v1 manifest, including its configuration path policy. */
  readonly files: readonly { readonly path: string; readonly content: string }[];
}

type Entry =
  | { kind: "tree"; oid?: string }
  | { kind: "blob"; oid?: string; executable: boolean; overlay?: Buffer };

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

/**
 * Bind a worker-provisioned Git directory to the private attempt mount. The Git
 * directory and all object storage it references must remain under trusted
 * acquisition custody until staging returns. Neither path comes from a claim,
 * manifest, checkout, or ambient Git environment.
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
  return async ({ commit, files }) => {
    if (typeof commit !== "string" || ![40, 64].includes(commit.length) || /[^a-f0-9]/.test(commit) ||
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
      const remainingTime = () => {
        const remaining = Math.floor(deadline - performance.now());
        if (remaining < 1) throw new StageError("holdout_stage_budget");
        return remaining;
      };
      const git = (args: string[], maxBytes: number) => {
        const timeout = remainingTime();
        return new Promise<Buffer>((resolve, reject) => {
          const child = spawn("/usr/bin/git", ["--git-dir", gitDir, "cat-file", ...args], {
            cwd: root, env: gitEnv, stdio: ["ignore", "pipe", "ignore"],
          });
          const chunks: Buffer[] = [];
          let received = 0;
          let failure: Failure | undefined;
          const stop = (reason: Failure) => {
            if (failure) return;
            failure = reason;
            child.kill("SIGKILL");
          };
          const timer = setTimeout(() => stop("holdout_stage_budget"), timeout);
          child.stdout.on("data", (chunk: Buffer) => {
            if (failure) return;
            if (chunk.length > maxBytes - received) {
              stop("holdout_stage_budget");
              return;
            }
            chunks.push(chunk);
            received += chunk.length;
          });
          child.stdout.on("error", () => stop("holdout_stage_io"));
          child.on("error", () => { failure ??= "holdout_stage_io"; });
          child.on("close", code => {
            clearTimeout(timer);
            if (failure || code !== 0) reject(new StageError(failure ?? "holdout_stage_invalid_base"));
            else resolve(Buffer.concat(chunks, received));
          });
        });
      };
      let readBytes = 0;
      let stageBytes = 0;
      const oidSize = commit.length / 2;
      // Each raw tree record has at most six mode bytes, a space, a filename,
      // NUL, and the binary OID. Reject oversized listings before reading them.
      const maxTreeObject = budget.entries * (6 + 1 + 255 + 1 + oidSize);
      const readObject = async (kind: "commit" | "tree" | "blob", oid: string, emitBase = false) => {
        const sizeText = (await git(["-s", oid], 32)).toString("ascii");
        if (!/^\d+\n$/.test(sizeText)) throw new StageError("holdout_stage_invalid_base");
        const size = Number(sizeText);
        if (size > budget.readBytes - readBytes || (kind === "tree" && size > maxTreeObject) ||
            (kind === "commit" && size > MiB) || (emitBase && size > budget.stageBytes - stageBytes)) {
          throw new StageError("holdout_stage_budget");
        }
        readBytes += size;
        if (emitBase) stageBytes += size;
        const data = await git([kind, oid], size);
        const hash = createHash(oidSize === 20 ? "sha1" : "sha256")
          .update(`${kind} ${size}\0`).update(data).digest("hex");
        if (data.length !== size || hash !== oid) throw new StageError("holdout_stage_invalid_base");
        return data;
      };

      const commitData = await readObject("commit", commit);
      if (commitData.indexOf(10) !== 5 + commit.length) throw new StageError("holdout_stage_invalid_base");
      const firstLine = commitData.subarray(0, 5 + commit.length).toString("latin1");
      const treeOid = firstLine.slice(5);
      if (!firstLine.startsWith("tree ") || treeOid.length !== commit.length || !/^[a-f0-9]+$/.test(treeOid)) {
        throw new StageError("holdout_stage_invalid_base");
      }
      const entries = new Map<string, Entry>();
      const add = (name: string, entry: Entry) => {
        if (entries.size === budget.entries || Buffer.byteLength(name) + Buffer.byteLength(root) > 4094 ||
            name.split("/").length > 64) {
          throw new StageError("holdout_stage_budget");
        }
        entries.set(name, entry);
      };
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
              add(name, { kind: "tree", oid: child });
              pending.push({ name, oid: child });
              break;
            case "100644":
            case "100755":
              add(name, { kind: "blob", oid: child, executable: mode === "100755" });
              break;
            default:
              throw new StageError("holdout_stage_invalid_base");
          }
        }
      }

      for (const [name, content] of overlay) {
        const parts = name.split("/");
        let parent = "";
        for (const part of parts.slice(0, -1)) {
          parent = parent ? `${parent}/${part}` : part;
          const entry = entries.get(parent);
          if (entry?.kind === "blob") throw new StageError("holdout_stage_invalid_overlay");
          if (!entry) add(parent, { kind: "tree" });
        }
        const entry = entries.get(name);
        if (entry?.kind === "tree") throw new StageError("holdout_stage_invalid_overlay");
        if (entry) entry.overlay = content;
        else add(name, { kind: "blob", executable: false, overlay: content });
        stageBytes += content.length;
        if (stageBytes > budget.stageBytes) throw new StageError("holdout_stage_budget");
      }

      // Entries are inserted parent-first. Only directories created here can
      // be traversed, and exclusive creation prevents opening existing files.
      for (const [name, entry] of entries) {
        remainingTime();
        const target = path.join(root, name);
        const topLevel = !name.includes("/");
        if (entry.kind === "tree") {
          await mkdir(target, { mode: 0o755 });
          if (topLevel) owned.add(target);
          await chmod(target, 0o755);
          continue;
        }
        const base = entry.oid === undefined ? undefined : await readObject("blob", entry.oid, !entry.overlay);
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
      remainingTime();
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
