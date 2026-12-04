import { randomUUID } from "node:crypto";
const holdoutStagePath = "/var/lib/uzi-holdout/stage";

const GiB = 1024 ** 3;
const scratchBytes = 512 * 1024 ** 2;
const deadlineMs = 180_000;
const maxManifestBytes = 2 * 1024 ** 2;
const digestPattern = /^sha256:[0-9a-f]{64}$/;

interface OuterLimitsEvidence {
  // Effective hard limits observed by the trusted provisioning layer.
  readonly cpuMillis: number;
  readonly memoryBytes: number;
  readonly pids: number;
}

interface LocalImage {
  readonly id: string;
  readonly repoDigests: readonly string[];
  // Docker automatically mounts image-declared VOLUMEs even on a read-only root.
  readonly volumes: readonly string[];
}

interface HoldoutCreateRequest {
  readonly name: string;
  // Docker's built-in seccomp profile must be in effect. The client must refuse
  // create if it cannot enforce this profile with the supplied Docker config.
  readonly seccomp: "docker-default";
  readonly config: {
    readonly Image: string;
    readonly User: "65532:65532";
    readonly Entrypoint: readonly ["/usr/local/bin/uzi-holdout-launcher"];
    readonly Cmd: readonly [];
    readonly Healthcheck: { readonly Test: readonly ["NONE"] };
    readonly AttachStdin: true;
    readonly AttachStdout: true;
    readonly AttachStderr: true;
    readonly OpenStdin: true;
    readonly StdinOnce: true;
    readonly Tty: false;
    readonly WorkingDir: "/stage";
    readonly Env: readonly ["PATH=/usr/local/bin:/usr/bin:/bin"];
    readonly HostConfig: {
      readonly Mounts: readonly [{
        readonly Type: "bind";
        readonly Source: string;
        readonly Target: "/stage";
        readonly ReadOnly: true;
        readonly BindOptions: { readonly Propagation: "rprivate"; readonly ReadOnlyForceRecursive: true };
      }];
      readonly Tmpfs: Readonly<Record<"/scratch", string>>;
      readonly Init: false;
      readonly AutoRemove: false;
      readonly NetworkMode: "none";
      readonly IpcMode: "none";
      readonly PidMode: "";
      readonly Privileged: false;
      readonly ReadonlyRootfs: true;
      readonly SecurityOpt: readonly ["no-new-privileges"];
      readonly CapDrop: readonly ["ALL"];
      readonly LogConfig: { readonly Type: "none" };
    };
  };
}

type LauncherOutcome =
  | { readonly kind: "setup_failed" | "compile_failed" | "dependency_unavailable" | "oom" }
  | {
      readonly kind: "test_completed";
      readonly exitCode: number;
      // The launcher supplies a verdict only after a successful build and
      // validation of the bounded report for the exact declared assertion.
      readonly declaredCase: "passed" | "failed" | "invalid";
    };

export interface HoldoutDockerClient {
  /** Persist a pod-scoped one-shot reservation shared across launcher instances. */
  reserveLaunch(signal: AbortSignal): Promise<boolean>;
  /**
   * Resolve a digest from local image metadata only. For a bare digest, find
   * its repository digest in the local inventory rather than treating it as an image ID.
   */
  inspectLocalImage(reference: string, signal: AbortSignal): Promise<LocalImage | null>;
  /**
   * Create under the reserved name and verify the effective sandbox on that
   * container before returning its ID. The caller owns cleanup on any failure.
   */
  create(request: HoldoutCreateRequest, signal: AbortSignal): Promise<{ readonly id: string }>;
  /**
   * Start this container and return only the trusted launcher's typed evidence.
   * Unexpected container death and launcher protocol failures are setup failures.
   * OOM requires evidence from the private Docker daemon.
   */
  startAndWait(id: string, launcherInput: Buffer, signal: AbortSignal, trial?: true): Promise<LauncherOutcome>;
}

interface HoldoutRunInput {
  // Validated manifest metadata. The stager consumes the overlays separately.
  readonly manifest: {
    readonly version: 1;
    readonly image_digest: string;
    readonly build_argv: readonly string[];
    readonly test_argv: readonly string[];
    readonly assertion: string;
  };
  // Optional repository-qualified local lookup of the same manifest digest.
  readonly imageDigest?: string;
  // Prepared by the trusted stager, which enforces tree size and ownership.
  readonly stagePath: string;
  readonly outerLimits: OuterLimitsEvidence;
  readonly signal?: AbortSignal;
  readonly trial?: true;
}

type BaseVerdict = "base_red" | "base_green" | "base_setup_failed" | "inconsistent_result";

interface HoldoutRunResult {
  readonly verdict: BaseVerdict | "compile_failed" | "dependency_unavailable" | "oom" | "timeout";
  readonly cleanup: {
    // The owner must stop and remove the named container, or fence and tear
    // down the private daemon. A missing container before in-flight requests
    // settle is insufficient evidence of teardown.
    readonly kind: "reconcile_container";
    readonly name: string;
  } | null;
}

function limitsEnforced({ cpuMillis, memoryBytes, pids }: OuterLimitsEvidence): boolean {
  return Number.isSafeInteger(cpuMillis) && cpuMillis > 0 && cpuMillis <= 1000
    && Number.isSafeInteger(memoryBytes) && memoryBytes > 0 && memoryBytes <= 2 * GiB
    && Number.isSafeInteger(pids) && pids > 0 && pids <= 128;
}

function classify(outcome: LauncherOutcome): BaseVerdict {
  if (outcome.kind !== "test_completed" || outcome.declaredCase === "invalid"
    || !Number.isInteger(outcome.exitCode) || outcome.exitCode < 0 || outcome.exitCode > 255) {
    return "base_setup_failed";
  }
  if (outcome.declaredCase === "passed") {
    return outcome.exitCode === 0 ? "base_green" : "inconsistent_result";
  }
  if (outcome.declaredCase === "failed") {
    return outcome.exitCode === 0 ? "inconsistent_result" : "base_red";
  }
  return "base_setup_failed";
}

function createRequest(name: string, imageId: string, stagePath: string): HoldoutCreateRequest {
  return {
    name,
    seccomp: "docker-default",
    config: {
      Image: imageId,
      User: "65532:65532",
      Entrypoint: ["/usr/local/bin/uzi-holdout-launcher"],
      Cmd: [],
      Healthcheck: { Test: ["NONE"] },
      AttachStdin: true,
      AttachStdout: true,
      AttachStderr: true,
      OpenStdin: true,
      StdinOnce: true,
      Tty: false,
      WorkingDir: "/stage",
      Env: ["PATH=/usr/local/bin:/usr/bin:/bin"],
      HostConfig: {
        Mounts: [{
          Type: "bind",
          Source: stagePath,
          Target: "/stage",
          ReadOnly: true,
          BindOptions: { Propagation: "rprivate", ReadOnlyForceRecursive: true },
        }],
        Tmpfs: { "/scratch": `rw,nosuid,nodev,uid=65532,gid=65532,mode=0700,size=${scratchBytes}` },
        Init: false,
        AutoRemove: false,
        NetworkMode: "none",
        IpcMode: "none",
        PidMode: "",
        Privileged: false,
        ReadonlyRootfs: true,
        SecurityOpt: ["no-new-privileges"],
        CapDrop: ["ALL"],
        LogConfig: { Type: "none" },
      },
    },
  };
}

/** Construct exactly one runner for the lifetime of a private holdout pod. */
export function createHoldoutRunner(docker: HoldoutDockerClient) {
  let reserved = false;

  return async function runHoldout(input: HoldoutRunInput): Promise<HoldoutRunResult> {
    const setupFailed = "base_setup_failed";
    if (reserved) return { verdict: setupFailed, cleanup: null };
    reserved = true;

    const { manifest, stagePath, outerLimits } = input;
    const imageDigest = input.imageDigest ?? manifest.image_digest;
    const digest = imageDigest.slice(imageDigest.lastIndexOf("@") + 1);
    if (digest !== manifest.image_digest || !digestPattern.test(digest) || (imageDigest !== digest && !/^[a-z0-9][a-z0-9._:/-]*@sha256:[0-9a-f]{64}$/.test(imageDigest)) || stagePath !== holdoutStagePath || !limitsEnforced(outerLimits)) {
      return { verdict: setupFailed, cleanup: null };
    }

    const deadline = new AbortController();
    let trialDeadline: number | undefined;
    let timeout = input.trial ? undefined : setTimeout(() => deadline.abort(), deadlineMs);
    const signal = input.signal ? AbortSignal.any([input.signal, deadline.signal]) : deadline.signal;
    let cleanup: HoldoutRunResult["cleanup"] = null;

    async function launch(): Promise<HoldoutRunResult["verdict"]> {
      try {
        signal.throwIfAborted();
        const launcherInput = Buffer.from(JSON.stringify({
          version: manifest.version,
          image_digest: digest,
          build_argv: manifest.build_argv,
          test_argv: manifest.test_argv,
          assertion: manifest.assertion,
          files: [],
        }));
        if (launcherInput.length > maxManifestBytes) return setupFailed;
        const image = await docker.inspectLocalImage(imageDigest, signal);
        signal.throwIfAborted();
        if (!image || !digestPattern.test(image.id) || image.volumes.length !== 0
          || !image.repoDigests.some((reference) => imageDigest === digest
            ? reference.endsWith(`@${digest}`)
            : reference === imageDigest)) {
          return setupFailed;
        }

        const reservationStarted = performance.now();
        if (!(await docker.reserveLaunch(signal))) return setupFailed;
        signal.throwIfAborted();
        if (input.trial) {
          // Use the acknowledged grant as the execution boundary. Charge the
          // bounded round trip conservatively to leave room for the result RPC.
          trialDeadline = reservationStarted + deadlineMs;
          const executionBudget = trialDeadline - performance.now();
          if (executionBudget <= 0) {
            deadline.abort();
            return "timeout";
          }
          timeout = setTimeout(() => deadline.abort(), executionBudget);
        }
        const name = `uzi-holdout-${randomUUID()}`;
        cleanup = { kind: "reconcile_container", name };
        const container = await docker.create(createRequest(name, image.id, stagePath), signal);
        signal.throwIfAborted();
        if (!/^[0-9a-f]{64}$/.test(container.id)) return setupFailed;
        const outcome = await docker.startAndWait(container.id, launcherInput, signal, input.trial);
        signal.throwIfAborted();
        if (input.trial && (outcome.kind === "compile_failed" || outcome.kind === "dependency_unavailable" || outcome.kind === "oom")) {
          return outcome.kind;
        }
        return classify(outcome);
      } catch {
        return setupFailed;
      }
    }

    let onAbort: (() => void) | undefined;
    const aborted = new Promise<BaseVerdict>((resolve) => {
      onAbort = () => resolve(setupFailed);
      if (signal.aborted) onAbort();
      else signal.addEventListener("abort", onAbort, { once: true });
    });
    try {
      const verdict = await Promise.race([aborted, launch()]);
      if (signal.aborted) {
        return { verdict: input.trial && deadline.signal.aborted ? "timeout" : setupFailed, cleanup };
      }
      if (trialDeadline !== undefined && performance.now() >= trialDeadline) {
        return { verdict: "timeout", cleanup };
      }
      return { verdict, cleanup };
    } finally {
      clearTimeout(timeout);
      if (onAbort) signal.removeEventListener("abort", onAbort);
    }
  };
}
