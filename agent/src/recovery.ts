import { AsyncLocalStorage } from "node:async_hooks";
import type { ProcessQuiescence } from "./run-quiescence.js";
import { MaintenanceBudget } from "./maintenance-budget.js";
import { terminalPreservationActive, type TerminalPreservationTestHooks } from "./terminal-preservation.js";
import {
  canonicalTerminalJson, decodeTerminalRecord, isTerminalGeneration, isTerminalRunId, mergeTerminalRecord, runTerminalOperation, TERMINAL_RECORD_MAX_BYTES,
  type TerminalDelta, type TerminalManifest, type TerminalOperationDeps, type TerminalOperationResult, type TerminalInvokeResult, type TerminalOperationRecord, type TerminalOperationStore,
  type TerminalReadResult, type TerminalRediscovery, type TerminalUpdateResult,
} from "./terminal-operation.js";
import { hibernationWriters } from "./hibernation-inventory.js";
import { AuthorityLockBusy, AuthorityRefusal } from "./authority-lock.js";
import type { AuthorityScope, AuthorityWait, RetirementHandle, RetirementView } from "./authority-runtime.js";
import {
  decodeCompletionSourceShape, serializeSourceFence, sourceFenceOf, type CompletionSourceFence, type CompletionSourceV2,
} from "./completion-source.js";
import type { ExclusionRefusal, MaintenanceExclusion, MaintenanceWriterExclusion } from "./maintenance-exclusion.js";
import { MaintenanceResources as M1MaintenanceResources, RecoveryMaintenance, type MaintenanceAdmission } from "./recovery-maintenance.js";
import { classifyRecoveryOrigin } from "./recovery-origin.js";
import { prepareFrozenHeld, prepareFrozenHeldPinned, validFrozenHeldPolicy, type FrozenHeldPolicy, type HeldGit, type TerminalDigestGit } from "./frozen-held.js";
import { checkManifestCoverage, classifyTerminalOutput, readTerminalSourceUniverse, type TerminalUniverse } from "./terminal-inventory.js";
// Durable run recovery: worker capture, authenticated journal, and model-free
// restart-safe upload (PRD #1296 M3, decisions D1/D3/D5/D6/D9).
//
// This module owns the WORKER side of the archive primitive: at the protected
// finalization boundary the runner PINS the original committed head H into an
// AUTHENTICATED local journal (unconditional, credential-free — {@link pin}); on a
// finalization failure it produces an independently-usable Git bundle and streams it to
// the API ({@link captureAndUpload}); on a successful full publication it releases the
// run's custody ({@link release}); and on worker restart it re-uploads any journaled
// bundle BYTE-IDENTICALLY with NO forge PAT ({@link resumePending}).
//
// The journal is authenticated so a plain editable JSON cannot authorize releasing or
// substituting the last original (D1): each record carries a domain-separated per-worker
// HMAC keyed by a key DERIVED from the worker join token. A tampered/invalid/missing
// record is treated as needs_action, NEVER a guessed head or a silent release.
//
// The journal store is a DISTINCT /data subtree (`GitCache.recoveryRoot`) — separate from
// the runner clone (torn down) and from the unrelated issue #1187 git-config
// recovery-capture journal. It survives runner-clone removal and worker restart.

import { createHash, createHmac, randomUUID, timingSafeEqual } from "node:crypto";
import fs from "node:fs/promises";
import type { FileHandle } from "node:fs/promises";
import { constants, createReadStream } from "node:fs";
import path from "node:path";
import type { Readable } from "node:stream";
import { setTimeout as retryDelay } from "node:timers/promises";

import type { NeedleResolution } from "./run-env-scan.js";
import type { ScanNeedle } from "./run-env-forms.js";
import { RUN_KINDS, HELD_FINAL_FALLBACK_REASONS, HELD_FINAL_RETAINED_REASONS, isRecoveryPrerequisiteClosureStatus, type HeldFinalRetainedReason } from "./protocol.js";
import { RequestError, UnjournaledSelectionVeto, withReleaseDispatchGuard, isRunOwnershipLost, type WorkerClient } from "./client.js";
import type { Logger } from "./log.js";
import { RecoveryClosureLimitError } from "./recovery-closure.js";
import { residueQuarantine } from "./residue-quarantine.js";
import { CustodyFenceRefusal } from "./custody-authority.js";
import { RunDiskLocks } from "./run-disk-locks.js";
import type {
  CompletedPublicationReceipt,
  RecoveryArchiveRedundancyRequest,
  RecoveryArchiveRedundancyResponse,
  RecoveryReconcileRequest,
  RecoveryReconcileResponse,
  RecoveryFinalDisposition,
  RunOwnershipResponse,
  RecoveryCaptureStatusResponse,
  RecoveryHold,
  RecoveryExactHold,
  RecoveryHoldsResponse,
  RecoveryReserveRequest,
  RecoveryReserveResponse,
  RecoveryUploadManifest,
  RunKind,
} from "./protocol.js";
import { readRecoveryBundleHeader, RECOVERY_CHUNK_BYTES, RecoveryBundleTooLargeError, RecoveryCoverageReuseRefused, type RecoveryBundleResult, type PositiveOwedCandidateContext, type OwedCandidateContext, type HistoricalOwedContext, type OwedCandidate, type RecoveryCoverage, type RecoveryCoverageClaim, type FetchAgentBranchOptions, type TrackingUpdateResult, type GitCache, type RetainedSourceEvidence } from "./git.js";

type RemediationRestrictionFacts = Awaited<ReturnType<GitCache["readRemediationRestrictionFacts"]>>;

/** Ephemeral execution metadata only; never custody or production admission authority. */
export type ClosedSourceObservation = Readonly<{
  genesis: Readonly<{ runId: string; generation: number; clonePath: string; attemptId: string }>;
  originalContext?: Readonly<{
    barePath: string; branch: string; key: string; kind: RunKind; defaultBranch: string;
    cloneUrl: string; repoId: string; baseCommit: string; context: PositiveOwedCandidateContext;
  }>;
  terminal: "normal_park" | "normal_failed" | "normal_blocked";
  family?: Readonly<{
    originals: ReadonlyArray<ClosedSourceObservation["genesis"] & { identity: string }>;
    observedExecution: Readonly<{ runId: string; generation: number }>;
    metadata: string;
  }>;
}>;

// randomUUID(): lowercase RFC 4122 v4. Ordinary capture ids and both temp suffixes use it.
const UUID_V4 = "[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}";
const ORDINARY_TEMP_RE = new RegExp(`^${UUID_V4}(?:\\.json\\.${UUID_V4}\\.tmp|\\.${UUID_V4}\\.bundle\\.tmp|\\.bundle)(?![\\s\\S])`);

/** A record or bundle temp name this coordinator writes (writeRecordUnlocked, bundleTmpPath) for an
 *  ordinary capture, whose id is always randomUUID(), or an ordinary bundle whose record was already
 *  removed (removeGenerationRecordsUnlocked deletes the record first and tolerates a failed bundle rm). */
function ordinaryTempEntry(name: string): boolean {
  return ORDINARY_TEMP_RE.test(name);
}

/** Retiring-manifest item prefixes. A bare absolute path is the clone or its paired skills dir (the destructive footprint). */
const FENCE_ITEM = "fence:";
const BUNDLE_ITEM = "bundle:";
const RECORD_ITEM = "record:";

/**
 * The exact artifacts a completed generation's retirement destroys, in the ORDER forgetCompletedGeneration
 * actually deletes them, so what remains at any moment is a suffix: the clone and the journal fence (both go
 * in GitCache.retireRunnerClone's one step: the clone is moved, then the journal entry is cleared), then the
 * paired skills dir (only when present; removed by removeCompletionSkillsDir after that step), the bundle
 * files that exist, the cohort's records and the receipt-bearing record last.
 *
 * The manifest names files and the fence, not Git refs or recovery pins. The ref and pin deletions of
 * cleanupRecoveryGeneration are bound through the RECORDS instead: a retry derives its pins and recovery
 * sources only from the generation's records still on disk, and residueExplained refuses any such record the
 * manifest does not name or that does not carry the retiring source, so a retry cannot delete a ref or pin
 * the retiring generation's own manifest-bound records do not account for.
 */
function retiringManifest(input: { clonePath: string; skillsPath: string | undefined; fence: CompletionSourceFence;
  bundles: string[]; records: string[]; authorityRecord: string }): string[] {
  return [
    input.clonePath,
    FENCE_ITEM + serializeSourceFence(input.fence),
    ...(input.skillsPath === undefined ? [] : [input.skillsPath]),
    ...[...input.bundles].sort().map(file => BUNDLE_ITEM + file),
    ...input.records.filter(file => file !== input.authorityRecord).sort().map(file => RECORD_ITEM + file),
    RECORD_ITEM + input.authorityRecord,
  ];
}

/** Issue #3031 staged groundwork: new-origin admission (charged WIP capture after a terminal
 *  source) stays unreachable in production until the verified transfer, archive handoff and
 *  boot rediscovery ship with it. Saved-evidence replay is unaffected. Not configurable; the
 *  enabling change deletes this guard. */
export const TERMINAL_ORIGIN_ADMISSION_ENABLED: boolean = false;

/** The six forge-finalizing run kinds that reach code publication (PRD #1296 In-scope).
 *  `chat` and `judge` never publish code, so they never open a custody hold and never
 *  capture. A run kind absent from this set is not archived. */
export const CODE_PUBLISHING_KINDS: ReadonlySet<RunKind> = new Set<RunKind>([
  "issue",
  "ci_fix",
  "self_improve",
  "prompt",
  "task",
  "mr_rework",
]);

/** True iff the resolved run kind reaches code publication and so is archive-eligible. */
export function isCodePublishingKind(kind: RunKind): boolean {
  return CODE_PUBLISHING_KINDS.has(kind);
}

/** Local capture lifecycle in the durable journal. Distinct from the SERVER capture
 *  lifecycle (preparing/uploading/available/…): this tracks the worker's own progress so a
 *  restart knows what to re-do.
 *   - `pinned`: H is journaled; no verified bundle yet (the unconditional boundary pin).
 *   - `bundled`: a verified bundle FILE is journaled (D5: journal the file BEFORE binding
 *     its manifest), ready to (re-)upload with no PAT.
 *   - `uploaded`: the bundle bytes were accepted by the API (durable capture).
 *   - `needs_action`: a producer/upload/quota/oversize failure; the source is retained. */
export type RecoveryLocalState = "pinned" | "bundled" | "uploaded" | "needs_action";

/** Completing attempt provenance stored within an authenticated generation record. */
export interface CompletionSource {
  context: PositiveOwedCandidateContext;
  clonePath: string;
  attemptId?: string;
  expectedHead: string;
  roots: Array<{ sha: string; contexts: OwedCandidate["contexts"] }>;
}

/** The durability barriers of a published-source record write. Tests inject failures and count calls. */
export interface PublicationFsOps {
  syncFile(handle: FileHandle): Promise<void>;
  syncDir(handle: FileHandle): Promise<void>;
  rename(from: string, to: string): Promise<void>;
}

/** Publication refused or failed before the slot could be published; nothing eligible exists. */
class CompletionPublicationError extends Error {
  constructor(message: string) { super(message); this.name = "CompletionPublicationError"; }
}

/** One authenticated journal record; its MAC covers every field. */
export interface RecoveryRecord {
  version: 1;
  inventoryGuarded?: boolean;
  /** Original disposition source stays separate from the synthetic archive source. */
  originalSourceSha?: string;
  /** Exact tree source used to construct the aggregate, distinct from its synthetic tip. */
  inventoryCurrentSha?: string;
  originalRoots?: Array<{ sha: string; contexts: OwedCandidate["contexts"] }>;
  coverageDigest?: string;
  coverageContext?: PositiveOwedCandidateContext;
  /** Original hold identity authenticated at freeze or learned with immutable closed custody. */
  exactHoldBinding?: { holdId: string; repoId: string };
  heldPolicy?: FrozenHeldPolicy;
  heldCreateUncertain?: boolean;
  /** Validated closed-hold evidence stops publication without granting cleanup authority. */
  holdSettlement?: RecoveryExactHold;
  /** Typed archive refusal, never inferred from status or error prose. */
  archiveRefusal?: "oversize" | "quota";
  finalRequest?: { disposition: RecoveryFinalDisposition; evidence?: string };
  finalAcknowledged?: boolean;
  /** Completion proof is independent of archive coverage and never covers another generation. */
  completionReceipt?: CompletedPublicationReceipt;
  /** Exact completing attempt provenance, not a pending terminal intent. A V2 source (issue #3404 M2 U4)
   *  is the same core plus the authority publication fields and certificate; it is written ONLY by
   *  {@link RecoveryCoordinator.publishCompletionSource} and confers nothing without the matching slot. */
  completionSource?: CompletionSource | CompletionSourceV2;
  /** The run this capture belongs to. Uniqueness by run_id (a per-run UUID) prevents a
   *  later run on the same ISSUE from overwriting or adopting this capture (D1). */
  runId: string;
  /** Stable source-journal identity, also the legacy reservation key. Replacement
   *  reservations use reserveIdempotencyKey without changing journal paths or pins. */
  captureId: string;
  /** Authenticated reservation identity; absent on legacy records. */
  reserveIdempotencyKey?: string;
  /** The original committed head H (40-hex). NEVER the post-align H', a checkpoint tip, or
   *  the private origin/<default> (D1). */
  sourceSha: string;
  /** The attempted publication head H' (provenance only; omitted when no publish was
   *  attempted). Recording it is provenance, never permission to substitute it. */
  attemptedHeadSha?: string;
  /** Issue #1324: EVERY transformed publication candidate pinned for this generation, in the order attempted
   *  (the first equals `attemptedHeadSha`), bounded by {@link MAX_ATTEMPTED_HEADS}. Provenance only, like
   *  `attemptedHeadSha`; a base align followed by a bridge pins both rather than only the first. */
  attemptedHeadShas?: string[];
  /** Run kind (provenance). */
  kind: RunKind;
  /** The run's branch, used to name the bundle's source ref. */
  branch: string;
  /** The exact claim generation this record's custody hold was taken at (PRD #1349 M1/M2,
   *  D1). Populated from `claim.claim_generation` at every pin call site — the early
   *  generation-evidence pin (after clone), the finalization pin, and the park / early-terminal
   *  disposition — so a release or capture targets the ONE hold this generation owns and never
   *  a sibling's. Optional only for a pre-#1296 payload from an older server that omits
   *  `claim_generation`; a v1 record then settles by run+worker rather than by exact generation. */
  generation?: number;
  /** Epoch ms of the pin. */
  createdAt: number;
  state: RecoveryLocalState;
  /** Absolute path of the verified bundle FILE (set at `bundled`). */
  bundlePath?: string;
  /** MAC-covered basename for the transient recovery pin; installed only with fresh bundle bytes. */
  recoveryPinBareDir?: string;
  /** Complete-bundle byte size (set at `bundled`). */
  byteSize?: number;
  /** Lowercase hex SHA-256 of the bundle bytes (set at `bundled`). */
  checksum?: string;
  /** Expected ordered-chunk inventory (set at `bundled`). */
  chunkCount?: number;
  /** Verified public prerequisite closure the bundle imports against (set at `bundled`). */
  prerequisiteShas?: string[];
  /** True when the bundle is self-contained (no forge-reachable prerequisite). */
  selfContained?: boolean;
  /** The server-minted capture id, bound after the reserve ACK. */
  serverCaptureId?: string;
  /** A bounded reason on `needs_action`. */
  reason?: string;
  /** issue #1742 D4(a): the BASENAME of the private bare (`bareDirName`) the finalization pin's
   *  `sourceSha` lives in, so the restart sweep can re-resolve it through the git cache. Set only
   *  by the finalization pin. MAC-covered; absent on older records. Never a path. */
  bareDir?: string;
  /** issue #1742 D4(a): the repo default branch the finalization pin was taken against, so the
   *  restart sweep can prove "already published" without a forge fetch. */
  defaultBranch?: string;
  /** issue #1742 D4(a): true ONLY while `sourceSha` is the finalization pin's committed head H.
   *  Every unflagged `pinned` record (the early start-tip pin, and the shutdown / pause /
   *  restore-point pins of `pinRecoveryGeneration`) is never read by a restart as proof of "no
   *  unpublished work" and is never bundled by it. A later non-finalization pin that re-points
   *  `sourceSha` in the same generation CLEARS this flag and `bareDir`/`defaultBranch`, since the
   *  label is only true for the finalization head. */
  finalizationPin?: boolean;
}

/** Status evidence must agree with the authenticated bundle manifest. */
function validInventoryStatus(status: RecoveryCaptureStatusResponse, record: RecoveryRecord): boolean {
  return !!status && status.capture_id === record.serverCaptureId &&
    ["preparing", "uploading", "available", "expired", "discarded", "needs_action"].includes(status.state) &&
    typeof status.manifest_bound === "boolean" &&
    (status.checksum === undefined || (typeof status.checksum === "string" && /^[0-9a-f]{64}$/.test(status.checksum) && status.checksum === record.checksum)) &&
    (status.byte_size === undefined || (Number.isSafeInteger(status.byte_size) && status.byte_size! >= 0 && status.byte_size === record.byteSize)) &&
    (!status.manifest_bound || (status.checksum !== undefined && status.byte_size !== undefined)) &&
    (status.reason === undefined || typeof status.reason === "string") &&
    (status.expires_at === undefined || (typeof status.expires_at === "string" && Number.isFinite(Date.parse(status.expires_at))));
}

function healthyInventoryStatus(status: RecoveryCaptureStatusResponse, record: RecoveryRecord, now: number): boolean {
  return validInventoryStatus(status, record) && status.state === "available" && status.manifest_bound &&
    !status.reason && Date.parse(status.expires_at ?? "") > now;
}

const CLOSURE_FEATURE = "recovery_prerequisite_closure_v1";
const HELD_V1_FEATURE = "recovery_held_publication_v1";
const HELD_V2_FEATURE = "recovery_held_publication_v2";
export const KNOWN_RUN_STATUSES: ReadonlySet<string> = new Set(["queued", "claimed", "running", "awaiting_approval", "awaiting_input",
  "awaiting_followup", "limit_wait", "pool_wait", "paused", "recovery_wait", "completed", "failed", "cancelled"]);

/**
 * Whether a new thin archive FINAL may be minted in this call. Transient: it is a function argument,
 * never journaled, and every caller of the finalize chain names it explicitly. `deny` is the default.
 */
type ClosureMint = "grant" | "deny";

/** Mint requirement 6: the status names exactly this capture's pinned closure. */
function pinnedClosureMatches(status: RecoveryCaptureStatusResponse, record: RecoveryRecord): boolean {
  const closure = status.prerequisite_closure;
  return isRecoveryPrerequisiteClosureStatus(closure) && closure.state === "pinned" && !closure.reason &&
    Array.isArray(closure.prerequisite_shas) && canonicalJson(closure.prerequisite_shas) === canonicalJson(record.prerequisiteShas) &&
    closure.checksum === record.checksum;
}

/** Contradictory observed integrity evidence cannot authorize a replacement. */
function replaceableInventoryStatus(status: RecoveryCaptureStatusResponse, record: RecoveryRecord, now: number): boolean {
  if (!validInventoryStatus(status, record) || status.reason === "archive integrity check failed") return false;
  switch (status.state) {
    case "available": return status.manifest_bound && !status.reason && Date.parse(status.expires_at ?? "") <= now;
    case "needs_action": return ["upload_retry_window_exhausted", "storage quota exceeded", "upload failed; retry available"].includes(status.reason ?? "");
    case "preparing":
    case "uploading":
    case "discarded": return !status.reason;
    case "expired": return true;
    default: return false;
  }
}

/** issue #2213: a latched capture writes nothing and retains the clone and pin. */
function quarantinedOutcome(captureId: string): RecoveryOutcome {
  return { state: "needs_action", captureId, reason: "worker_quarantined" };
}

/** The outcome of a capture attempt, surfaced to the runner for logging. */
export interface RecoveryOutcome {
  state: RecoveryLocalState;
  captureId: string;
  reason?: string;
  /** Issue #2545: set only by a held_publication FINAL attempt. `acked` = the api released the hold
   *  against the forge ref; `kept` = the journaled held FINAL stays (non-definitive); `fallback` = the
   *  held FINAL was cleared (definitive refusal or a downgrade 400) and the caller must capture. */
  held?: "acked" | "kept" | "fallback" | "settled";
  /** Set with `held: "fallback"` when the held FINAL was cleared without a server-stated reason (a bare
   *  downgrade 400 is indistinguishable from a body-read or proxy 400), so it never attests the fallback. */
  heldUnattested?: true;
  /** Set only by an operation run under a {@link PredecessorOperation} scope when its integrity channel latched
   *  (see {@link classifyPredecessorRefusal}); the first latched code wins. Absent otherwise. A thrown
   *  {@link PredecessorAuthorityLost} carries no outcome: the caller stops on the throw itself. */
  predecessor?: { integrityFailure?: string };
}

/** Byte/time accounting a predecessor operation fills in for its caller. Mutated in place, never journaled. */
export interface PredecessorMeasurements {
  /** Bytes whose upload completed. */
  uploadedBytes: number;
  /** Bytes charged against the allowance (charged at upload dispatch and never refunded, so a lost ACK still counts). */
  chargedBytes: number;
  uploadCount: number;
  /** Journaled bundle bytes left unuploaded (allowance refusal or a failed upload). */
  retainedUnuploadedBytes: number;
  /** Bytes of a bundle that was already journaled when this operation found it. */
  reusedBytes: number;
}

/**
 * The in-memory authority a runner hands the coordinator to settle a LOWER generation's guarded hold while a later
 * claim generation of the same run is executing. Never journaled, never serialized; it is honoured only for the
 * single record it names (see {@link FrozenOperationOptions.predecessor}).
 */
export interface PredecessorOperation {
  /** The executing (successor) claim generation. The operated record's generation must be strictly lower. */
  claimGeneration: number;
  /** The repo id the exact hold observation names (the claim's repo). */
  repoId: string;
  /** Opaque runner token handed back to the source boundary as {@link InventorySourceBoundaryContext.predecessor}. */
  boundary: object;
  /** Synchronous: is the runner's scope (exact tail, held scope, deadline) still valid? Read at every authority check. */
  live: () => boolean;
  /** Remaining bytes this operation may upload; mutated (charged) before each upload dispatch. */
  uploadAllowance: { remaining: number };
  measurements?: PredecessorMeasurements;
  /** Caller-owned sink for the integrity latch, written when the operation ends either way. A throw after the latch
   *  (a post-action budget check, a capture cycle's catch) carries no {@link RecoveryOutcome}, so this is the only
   *  channel that cannot be lost. The first latched code wins. */
  integrity?: { failure?: string };
}

/** Thrown at an authority checkpoint once a predecessor scope's {@link PredecessorOperation.live} is false. The
 *  caller must stop the whole predecessor pass: nothing was written or dispatched at the throwing checkpoint. */
export class PredecessorAuthorityLost extends Error {
  constructor() {
    super("predecessor authority lost");
    this.name = "PredecessorAuthorityLost";
  }
}

/** A terminal record whose serialized bytes exceed what the strict reader accepts; thrown before any file operation. */
class TerminalRecordOversized extends Error {
  constructor() {
    super("terminal record oversized");
    this.name = "TerminalRecordOversized";
  }
}

/**
 * How a refusal code recorded under a predecessor scope is classified. `integrity` latches
 * {@link RecoveryOutcome.predecessor} (the runner then stops the pass and keeps custody); `ordinary` is a
 * clean skip. A code absent from both lists is integrity.
 */
export const PREDECESSOR_REFUSAL_CLASSES: { readonly integrity: readonly string[]; readonly ordinary: readonly string[] } = {
  integrity: ["bundle_header", "local_bytes_unverified", "frozen_coverage", "source_proof", "bundle_failed",
    "bundle_file_missing", "incomplete_local_inputs", "local_bundle_mismatch", "capture_exception",
    "record_unauthenticated", "record_removed", "inventory_snapshot_changed", "inventory_quiescence_breach",
    "source_advanced", "coverage_context", "refusal_seal"],
  ordinary: ["record_or_run_state", "restrictions", "bundle", "mint_denied", "capture_state",
    "capture_status", "hold_not_open", "hold_settled", "oversized", "predecessor_observation_refused",
    "predecessor_upload_budget", "predecessor_decoded_budget", "custody_fence", "unjournaled_selection_held"],
};

/** Captures whose bytes a sink already counts as retained-unuploaded: counted once, released when they upload. */
const retainedCounted = new WeakMap<PredecessorMeasurements, Set<string>>();
function retainUnuploaded(sink: PredecessorMeasurements | undefined, record: RecoveryRecord): void {
  if (!sink) return;
  const counted = retainedCounted.get(sink) ?? new Set<string>();
  retainedCounted.set(sink, counted);
  if (counted.has(record.captureId)) return;
  counted.add(record.captureId);
  sink.retainedUnuploadedBytes += record.byteSize ?? 0;
}
function releaseUnuploaded(sink: PredecessorMeasurements, record: RecoveryRecord): void {
  if (retainedCounted.get(sink)?.delete(record.captureId)) sink.retainedUnuploadedBytes -= record.byteSize ?? 0;
}

export function classifyPredecessorRefusal(code: string): "integrity" | "ordinary" {
  return PREDECESSOR_REFUSAL_CLASSES.ordinary.includes(code) ? "ordinary" : "integrity";
}

interface PredecessorScope {
  readonly runId: string;
  readonly generation: number;
  readonly captureId: string;
  readonly claimGeneration: number;
  readonly repoId: string;
  readonly boundary: object;
  readonly live: () => boolean;
  readonly allowance: { remaining: number };
  readonly measurements?: PredecessorMeasurements;
  integrityFailure?: string;
  /** The denial {@link RecoveryCoordinator}'s mint check last reported inside this scope, for the refusal code. */
  lastMintDenial?: string;
  /** Set when the scope's operation returns or throws: a continuation that outlives it has no authority. */
  ended: boolean;
}

/** The archive RPC subset {@link RecoveryCoordinator} needs — WorkerClient satisfies it
 *  structurally; a test supplies a fake. */
export interface RecoveryArchiveClient {
  withAcknowledgedFinalReportCustody?: WorkerClient["withAcknowledgedFinalReportCustody"];
  hasFeature?(feature: string): boolean;
  hasHeldPublicationV2?: WorkerClient["hasHeldPublicationV2"];
  /** issue #4158: the shared custody authority (WorkerClient); absent on fakes. */
  custody?: WorkerClient["custody"];
  /** The negotiated feature cache as a fresh array: one snapshot per read. */
  readonly protocolFeatures?: readonly string[];
  publishHeld?: WorkerClient["publishHeld"];
  getExactRecoveryHold?: WorkerClient["getExactRecoveryHold"];
  getBindinglessRecoveryHold?: WorkerClient["getBindinglessRecoveryHold"];
  observeTerminalMaintenanceHold?: WorkerClient["observeTerminalMaintenanceHold"];
  isCurrentTerminalMaintenanceHold?: WorkerClient["isCurrentTerminalMaintenanceHold"];
  reconcileRecoveryCapture?(runId: string, captureId: string, req: RecoveryReconcileRequest, signal?: AbortSignal): Promise<RecoveryReconcileResponse>;
  reserveRecoveryCapture(runId: string, req: RecoveryReserveRequest, signal?: AbortSignal): Promise<RecoveryReserveResponse>;
  getRecoveryCaptureStatus(runId: string, captureId: string, options?: { signal?: AbortSignal; deadline: number }): Promise<RecoveryCaptureStatusResponse>;
  uploadRecoveryBundle(
    runId: string,
    captureId: string,
    manifest: RecoveryUploadManifest,
    bundle: Readable,
    signal?: AbortSignal,
  ): Promise<RecoveryCaptureStatusResponse>;
  /** Release the run's custody. A v2 caller names the EXACT generation so the server settles
   *  only the hold taken at that claim generation (PRD #1349 M1/M2, D1/D2); an omitted
   *  generation is the v1 settle-by-run+worker fallback. `releaseEvidence` stamps the release's
   *  evidence class (PRD #1392 M1/M2, fact 9), allowlisted server-side; omitted stores NULL. */
  releaseRecoveryCustody: WorkerClient["releaseRecoveryCustody"];
  /** Issue #2625: claim a completed run's archive is redundant with its published branch. Optional
   *  and gated on `recovery_archive_redundancy_v1`; the answer is only ever logged. */
  proveRecoveryArchiveRedundancy?(runId: string, captureId: string, req: RecoveryArchiveRedundancyRequest, signal?: AbortSignal): Promise<RecoveryArchiveRedundancyResponse>;
  getRunOwnership?(runId: string, options?: AbortSignal | { signal?: AbortSignal; deadline: number }): Promise<RunOwnershipResponse>;
  /** The worker's own open custody holds on a run — the post-clone generation-exact inventory
   *  (PRD #1349 M1/M2, D3). */
  listRecoveryHolds(runId: string, signal?: AbortSignal): Promise<RecoveryHoldsResponse>;
}

/** The bundle-producer subset {@link RecoveryCoordinator} needs — GitCache satisfies it. */
export interface RecoveryBundleProducer {
  importMaintenanceTip?: GitCache["importMaintenanceTip"];
  matchMaintenanceSourceFamily?: GitCache["matchMaintenanceSourceFamily"];
  maintenanceOriginDigest?: GitCache["maintenanceOriginDigest"];
  worktreeHead?: GitCache["worktreeHead"];
  readonly recoveryDecodedLimitBytes?: number;
  resolveCheckpointRange?: HeldGit["resolveCheckpointRange"];
  secretScanCheckpointRange?: HeldGit["secretScanCheckpointRange"];
  /** PRD 4416 M2: the exact-value scan of a bundle file's objects, run before every upload of that file. */
  scanBundleForRunEnv?: GitCache["scanBundleForRunEnv"];
  rangeTouchesWorkflows?: HeldGit["rangeTouchesWorkflows"];
  changedFilesNoRenames?: HeldGit["changedFilesNoRenames"];
  checkpointPack?: HeldGit["checkpointPack"];
  withReportProofBudget?: GitCache["withReportProofBudget"];
  withBareLock?: GitCache["withBareLock"];
  readAcknowledgedReportSourcesUnderLock?: GitCache["readAcknowledgedReportSourcesUnderLock"];
  readInventoryCloneHeadsUnderLock?: GitCache["readInventoryCloneHeadsUnderLock"];
  enumerateOwedUnderLock?: GitCache["enumerateOwedUnderLock"];
  cleanupRecoveryGeneration?: GitCache["cleanupRecoveryGeneration"];
  /** Operator local-record resolution (issue #3885): read-only source identity and the pending-deletion proof. */
  recoveryRefSnapshot?: GitCache["recoveryRefSnapshot"];
  assertRecoveryBareClear?: GitCache["assertRecoveryBareClear"];
  /** issue #3404 M2 U5: restart retirement reads the completing journal's fence and removes the paired skills dir. */
  readCompletionSourceFence?: GitCache["readCompletionSourceFence"];
  removeCompletionSkillsDir?: GitCache["removeCompletionSkillsDir"];
  readInventoryCloneHeads?: GitCache["readInventoryCloneHeads"];
  committedTrackingOwnership?: GitCache["committedTrackingOwnership"];
  ancestry?: GitCache["ancestry"];
  readRemediationRestrictionFacts?: GitCache["readRemediationRestrictionFacts"];
  withRemediationRestrictionFacts?: GitCache["withRemediationRestrictionFacts"];
  enumerateOwedCandidates?(barePath: string, runId: string): Promise<OwedCandidate[]>;
  /** issue #4481: the durable refusal release gate and the write-once release seal. */
  refusalReleaseGate?: GitCache["refusalReleaseGate"];
  sealRefusalRelease?: GitCache["sealRefusalRelease"];
  discoverOwedCandidates?(skipContext?: (context: OwedCandidateContext | HistoricalOwedContext) => Promise<boolean>): ReturnType<GitCache["discoverOwedCandidates"]>;
  retainCurrentOwedCandidate?(barePath: string, options: FetchAgentBranchOptions): Promise<TrackingUpdateResult>;
  buildRecoveryCoverage?(barePath: string, context: PositiveOwedCandidateContext, roots: string[], currentSha: string,
    opts?: { reuseCoveredCurrent?: "if-covered" | "required" }): Promise<RecoveryCoverage>;
  /** Operator replay: the read-only counterpart of buildRecoveryCoverage (writes nothing). */
  verifyRecoveryCoverage?: GitCache["verifyRecoveryCoverage"];
  /** Issue #2625: read-only redundancy claim for a previously built coverage aggregate. */
  readRecoveryCoverageClaim?(barePath: string, opts: {
    sourceSha: string; fingerprint: string; roots: string[]; currentSha: string; witnessHead?: string;
  }): Promise<RecoveryCoverageClaim | undefined>;
  /** Runs `action` under a local recovery clock: every git child and queued repo lock inside it
   *  is clipped to `deadline` and aborted with `signal` ({@link GitCache.withRecoveryOperation}). */
  withRecoveryOperation?<T>(signal: AbortSignal, deadline: number, action: (signal: AbortSignal) => Promise<T>,
    budget?: MaintenanceBudget, opts?: { closureBudget?: { delivered: number; limit: number } }): Promise<T>;
  produceRecoveryBundle(
    barePath: string,
    opts: { sourceSha: string; outPath: string; forgeTip?: string; guardedDefaultBranch?: string; maxBytes?: number },
    signal?: AbortSignal,
  ): Promise<RecoveryBundleResult>;
  fetchDefaultTip(
    barePath: string,
    defaultBranch: string,
    pat?: string,
    cloneUrl?: string,
    username?: string,
  ): Promise<string>;
  resolveRecoveryBareDir?(bareDir: string): Promise<string | undefined>;
  /** Optional: delete the transient recovery pin of an archived (uploaded) record. A producer
   *  without it never cleans a pin (see {@link RecoveryCoordinator}'s archived-pin cleanup). */
  cleanupArchivedRecoveryPin?: GitCache["cleanupArchivedRecoveryPin"];
  /** issue #1742 D4(a): resolve a journaled bare-dir basename under the private repos root and
   *  classify `sourceSha` against it (see `GitCache.resolveRestartSource`). Optional: a producer
   *  without it makes every finalization-pinned record `source_not_verifiable_after_restart`. */
  resolveRestartSource?(
    bareDir: string,
    sourceSha: string,
    defaultBranch: string,
  ): Promise<{ status: "missing_bare" | "missing_sha" | "on_default" | "unpublished"; barePath?: string }>;
}

export interface PinInput {
  inventoryGuarded?: boolean;
  runId: string;
  sourceSha: string;
  kind: RunKind;
  branch: string;
  attemptedHeadSha?: string;
  generation?: number;
  /** issue #1742 D4(a): set ONLY by the finalization pin (see RecoveryRecord). */
  bareDir?: string;
  defaultBranch?: string;
  finalizationPin?: boolean;
}

export interface FrozenOperationOptions {
  /** The runner has reaped its own source before its terminal ACK. Live callers omit this. */
  foreground?: boolean;
  terminal?: { status: "failed" | "cancelled" | "completed"; fail_origin?: string };
  prepare?: (record: RecoveryRecord) => Promise<{ pack: Buffer } | { reason: string }>;
  /** In-memory only. Settles a lower generation's guarded hold under a successor's execution; see {@link PredecessorOperation}. */
  predecessor?: PredecessorOperation;
}

export interface CaptureInput {
  /** Transient notification after actual upload and authenticated readback; never serialized. */
  onArchiveAccepted?: (record: RecoveryRecord) => void;
  /** Foreground attempts hand their first observed cancellation back to the flight. Never serialized. */
  onCancellationObserved?: () => MaintenanceBudget;
  /** Transient, never serialized. Default deny: no new thin archive FINAL is minted. `retained_claim` asks
   *  captureAndUpload to evaluate only the retained-claim grants (missing held metadata, or a feature
   *  snapshot with the closure feature and no held feature); no caller can pass a grant directly. */
  closureMint?: "deny" | "retained_claim";
  record: RecoveryRecord;
  barePath: string;
  /** The fresh-forge-tip inputs (D5). The PAT is used ONLY here, on the failure path
   *  inside the reap-before-credentialed-git boundary, to fetch the verified forge tip. */
  defaultBranch: string;
  forgePat?: string;
  cloneUrl?: string;
  forgeUsername?: string;
  attemptedHeadSha?: string;
  signal?: AbortSignal;
}

const INVENTORY_READ_CAUSES = [
  "attribution_unreadable", "clone_ancestor_invalid", "clone_path_invalid",
  "clone_head_unreadable", "git_or_filesystem_error", "other",
] as const;
const INVENTORY_SOURCE_CHECKS = [
  "execution_tail_present", "boundary_exception", "inventory_read_not_verified",
  "non_linux_host", "live_attempt_path", "process_not_quiescent_before_git",
  "process_not_quiescent_after_git", "worktree_status_dirty", "worktree_status_unreadable",
  "source_identity_changed", "physical_sources_without_boundary",
  "source_lock_unavailable", "source_settlement_unproven",
] as const;
type InventorySourceCheck = typeof INVENTORY_SOURCE_CHECKS[number];
type ProcessSourceCheck = "process_not_quiescent_before_git" | "process_not_quiescent_after_git";
const INVENTORY_PROCESS_CODES = [
  "status_unreadable", "status_unparsable", "unreadable_unattributed", "unreadable_no_other_claim",
  "own_attempt", "live_attempt_conflict", "terminal_attempt", "unmarked_in_scope",
  "unattributed_in_scope", "exclusive_idle_identity_unreadable", "exclusive_idle_status_unreadable",
  "exclusive_idle_status_unparsable", "exclusive_idle_writer_present",
] as const;
interface InventoryProcessSummary {
  quiescence_state: "survivors" | "unverified" | "missing";
  quiescence_process_counts: Record<string, number>;
  killed: number;
  other_claim_in_flight?: boolean;
}
function missingInventoryProcessSummary(otherClaimInFlight?: boolean): InventoryProcessSummary {
  return { quiescence_state: "missing", quiescence_process_counts: {}, killed: 0,
    ...(typeof otherClaimInFlight === "boolean" ? { other_claim_in_flight: otherClaimInFlight } : {}) };
}

/** Diagnostic projection only: no process identity or free text crosses this seam. */
export function inventoryProcessDiagnostic(
  check: ProcessSourceCheck, process: ProcessQuiescence | undefined, otherClaimInFlight: boolean,
): InventorySourceDiagnostic {
  let summary = missingInventoryProcessSummary(otherClaimInFlight);
  try {
    if (process) {
      const counts: Record<string, number> = {};
      let admitted = 0;
      for (const entry of process.processes) {
        const reason: unknown = entry.reason;
        const known = typeof reason === "string" && INVENTORY_PROCESS_CODES.some(code => code === reason);
        const key = known && (Object.hasOwn(counts, reason) || admitted < 8) ? reason : "other";
        if (key !== "other" && !Object.hasOwn(counts, key)) admitted++;
        counts[key] = (counts[key] ?? 0) + 1;
      }
      if (process.state === "survivors" || process.state === "unverified")
        summary = { quiescence_state: process.state, quiescence_process_counts: counts,
          killed: process.killed.length, other_claim_in_flight: otherClaimInFlight };
    }
  } catch { /* Summary failure must preserve the original refusal and request boolean. */ }
  return { check, summary };
}

/** Revalidate callback data independently; malformed summaries carry no process evidence. */
function projectInventoryProcessSummary(diagnostic: { summary?: unknown }): InventoryProcessSummary {
  let otherClaimInFlight: boolean | undefined;
  try {
    const summary = diagnostic.summary as InventoryProcessSummary | undefined;
    if (!summary) return missingInventoryProcessSummary();
    const requestBoolean = summary.other_claim_in_flight;
    if (typeof requestBoolean === "boolean") otherClaimInFlight = requestBoolean;
    const state = summary.quiescence_state;
    const killed = summary.killed;
    const rawCounts = summary.quiescence_process_counts;
    if (!["survivors", "unverified", "missing"].includes(state) ||
        (requestBoolean !== undefined && typeof requestBoolean !== "boolean") ||
        !Number.isSafeInteger(killed) || killed < 0 ||
        !rawCounts || typeof rawCounts !== "object" || Array.isArray(rawCounts))
      return missingInventoryProcessSummary(otherClaimInFlight);
    const counts: Record<string, number> = {};
    let admitted = 0;
    for (const [key, count] of Object.entries(rawCounts)) {
      if ((key !== "other" && !INVENTORY_PROCESS_CODES.some(code => code === key)) ||
          !Number.isSafeInteger(count) || count < 0)
        return missingInventoryProcessSummary(otherClaimInFlight);
      if (key !== "other" && ++admitted > 8) return missingInventoryProcessSummary(otherClaimInFlight);
      if (count > 0) counts[key] = count;
    }
    return { quiescence_state: state, quiescence_process_counts: counts, killed,
      ...(otherClaimInFlight === undefined ? {} : { other_claim_in_flight: otherClaimInFlight }) };
  } catch { return missingInventoryProcessSummary(otherClaimInFlight); }
}
type InventoryReadCause = typeof INVENTORY_READ_CAUSES[number];
export type InventorySourceDiagnostic =
  | { check: "inventory_read_not_verified"; cause: InventoryReadCause }
  | { check: ProcessSourceCheck; summary?: InventoryProcessSummary }
  | { check: Exclude<InventorySourceCheck, "inventory_read_not_verified" | ProcessSourceCheck> };
export interface InventorySourceBoundaryContext {
  runId: string;
  generation: number;
  barePath: string;
  reportDiagnostic?: (diagnostic: InventorySourceDiagnostic) => unknown;
  /** The opaque {@link PredecessorOperation.boundary} token, present only for a boundary entered under a predecessor
   *  scope that names this run and generation. Selects the runner's predecessor boundary; absent for every other caller. */
  predecessor?: object;
  /** Operator Case B record disposition (issue #3885): the boundary proves the physical sources are quiescent and
   *  UNCHANGED against `expectedClones` (the {@link inventoryCloneKey} the operator confirmed) and, unlike the
   *  ordinary FINAL proof, does not require them clean: the sources are left in place. */
  recordDisposition?: { expectedClones: string };
}

/** Canonical key of a clone set's [clonePath, branch, head, dev:ino] tuples, or undefined when any head/identity is
 *  absent. The ONE definition shared by the runner's boundaries and the operator's Case B source descriptor. */
export function inventoryCloneKey(clones: ReadonlyArray<{ clonePath: string; branch: string; head?: string; identity?: string }>): string | undefined {
  const tuples: string[][] = [];
  for (const c of clones) {
    if (typeof c.head !== "string" || typeof c.identity !== "string") return undefined;
    tuples.push([c.clonePath, c.branch, c.head, c.identity]);
  }
  return JSON.stringify(tuples.sort((a, b) => (a[0]! < b[0]! ? -1 : a[0]! > b[0]! ? 1 : 0)));
}

/**
 * issue #3644 plan 3.9: whether the inventory read reports a retained RESTORE predecessor whose generation is at or above
 * `generation`. The inventory readers exclude the predecessor's clone (it is opaque) and report it only as
 * `retainedPredecessors`, so an exclusion alone would read as "nothing physical is left" and make that generation FINAL-eligible
 * the moment the successor stopped executing. Every consumer that would settle, prove or retire a record of generation
 * `generation` must refuse while this is true; the hold closes only by the owner's guarded discard through the restore exit,
 * which is what removes the worker-side P bytes. The server's verified-merge discard (the existing server-side
 * DiscardMergedPredecessorHolds reconciliation) closes only the server custody holds; no agent code path takes part in it
 * and it never removes P's worker-side bytes.
 * A missing or unsafe generation holds (fail closed). The successor's own, higher generation is unaffected.
 */
export function restorePredecessorHolds(
  inventory: { retainedPredecessors?: ReadonlyArray<{ generation: number }> } | undefined, generation: number | undefined,
): boolean {
  const retained = inventory?.retainedPredecessors;
  if (!retained || retained.length === 0) return false;
  return retained.some(p => typeof generation !== "number" || !Number.isSafeInteger(generation) || generation <= p.generation);
}

export function inventoryReadCause(inventory: unknown): InventoryReadCause {
  const cause = (inventory as { cause?: unknown } | undefined)?.cause;
  return INVENTORY_READ_CAUSES.find(known => known === cause) ?? "other";
}

/** First failure wins locally before observer delivery. Observer failures confer no authority. */
export function inventorySourceReporter(context: InventorySourceBoundaryContext): (diagnostic: InventorySourceDiagnostic) => false {
  let reported = false;
  return diagnostic => {
    if (!reported) {
      reported = true;
      try {
        // Promise resolution guards thenable access/setup and consumes rejection without waiting.
        const result = context.reportDiagnostic?.(diagnostic);
        void Promise.resolve(result).catch(() => {});
      } catch { MaintenanceBudget.current()?.check(); /* Diagnostics must never change the proof's decision. */ }
    }
    return false;
  };
}

function inventorySourceReason(diagnostic?: InventorySourceDiagnostic): string {
  if (!diagnostic) return "inventory_source_not_quiescent";
  return "inventory_source_not_quiescent:" + diagnostic.check +
    (diagnostic.check === "inventory_read_not_verified" ? ":" + diagnostic.cause : "");
}

/**
 * issue #3404 M2 U5: what the completion-source boundary needs when the release rests on durable authority
 * rather than on this process's memory. Built only after the coordinator verified the published (or retiring)
 * slot, the whole physical cohort and the journal fence, under the outer authority transaction A.
 */
export interface DurableCompletionRetirement {
  /** The fence the completing bare journal must still carry; retireRunnerClone refuses anything else. */
  expectedFence: CompletionSourceFence;
  /** A retiring record already authorizes the cleanup: the clone may already be gone and the fence cleared. */
  resumed: boolean;
  /** Enter `retiring` (idempotent): awaited immediately before the first destructive effect. */
  enter(): Promise<void>;
  /**
   * Deny-only observer: the boundary calls it (errors swallowed) with the reason immediately before it
   * returns `"retained"`. It grants nothing and never changes what the boundary returns; it only lets the
   * coordinator tell a transient veto from a positive identity change.
   */
  noteRetained?(reason: RetainedBoundaryReason): void;
}

/** Why a completion-source boundary retained the source (see {@link DurableCompletionRetirement.noteRetained}). */
export type RetainedBoundaryReason = "vetoed" | "not_quiescent" | "identity_changed" | "unsupported_platform" | "error";

/**
 * The typed outcome of retiring one completed generation. `retired`: the source, its journal fence and its
 * records are gone. `pending`: nothing is wrong, the retirement just cannot run now. `invalid`: a positive
 * fact says this source is not retirable as published. `uncertain`: an I/O or boundary failure proved
 * nothing either way. `unsupported`: this coordinator cannot retire a completed source at all.
 */
export type CompletedRetirement =
  | { kind: "retired" }
  | { kind: "pending"; why: "executing" | "quarantine" | "unresolved_operation" | "preflight" | "not_removed" | "vetoed" |
      "not_quiescent" | "no_receipt" | "episode_bearing" | "cycle_busy" | "authority_busy" |
      "action_failed" }
  | { kind: "invalid"; why: "no_receipt" | "no_authority_record" | "mismatch" | "unverified" | "identity_changed" |
      "multiple_generations" | "path_mismatch" }
  | { kind: "uncertain"; why: "verify_error" | "boundary_error" | "unreadable_record" | "slot_present" | "classify_unavailable" |
      "preparation_error" }
  | { kind: "unsupported"; why: "no_boundary" | "no_cleanup" | "no_retirement_scope" | "platform" };

/** What {@link RecoveryCoordinator.retireCompletedSourceForHandoff} answers: `not_completion` means no record
 *  of the owner is this fence's completion source (and, when classifying, no authority slot covers the path). */
export type HandoffRetirement = CompletedRetirement | { kind: "not_completion" };

/** The narrow input of {@link RecoveryCoordinator.retireCompletedSourceForHandoff}. */
export interface HandoffRetirementInput {
  runId: string;
  clonePath: string;
  attemptId?: string;
  /** The exact fence the owner's bare journal carries. */
  fence: CompletionSourceFence;
  /** Whether the owner run reported `completed`: a missing receipt is then still to come, not a refusal. */
  ownerCompleted: boolean;
  /** How long, and until what signal, acquiring A may wait. */
  wait: AuthorityWait;
  mode?: "retire" | "classify";
}

/** The durable authority for retiring one completed generation, or why there is none. */
type DurableRetirementVerdict =
  | { kind: "plan"; plan: DurableRetirementPlan }
  | { kind: "invalid" | "pending" | "uncertain" | "unsupported" };

interface DurableRetirementPlan {
  view: RetirementView; v2: CompletionSourceV2; fence: CompletionSourceFence;
  expected: { runId: string; clonePath: string; attemptId?: string };
}

export type CleanupPendingReason =
  | "missing_ack" | "ack_quiescence_breach" | "ack_snapshot_changed" | "unacknowledged_sibling_final"
  | "missing_frozen_source_heads" | "source_coverage_bare_unavailable" | "source_coverage_bare_mismatch"
  | "source_coverage_proof_unavailable" | "source_coverage_unverified" | "multiple_saved_finals"
  | "unpaired_final_evidence" | "missing_frozen_anchor" | "multiple_frozen_anchors";

type CleanupDetail = { state: "legacy" | "acknowledged" } | { state: "pending"; cleanupPendingReason: CleanupPendingReason };

/** What {@link RecoveryCoordinator.forgetGenerationWithinCycle} did, one name per exit. Only `forgotten` means
 * the generation's refs, bundles and records were removed; every other value retained them (or, for
 * `legacy_removed`, took the legacy exact-release branch). `operator_refused` and `not_guarded` exist only
 * for the operator path. */
export type ForgetOutcome =
  | "forgotten" | "legacy_removed" | "no_records" | "cleanup_pending" | "cleanup_unavailable" | "source_protected"
  | "ack_incomplete" | "bare_mismatch" | "bundle_path_unknown" | "pending_generation_report" | "cleanup_retained"
  | "not_guarded" | "operator_refused";

/** The operator's client left (or its request was otherwise cancelled) before the first mutation: nothing was
 * touched. Thrown by the `beforeFirstMutation` callback and by every pre-destruction checkpoint. */
class OperatorCancelledBeforeMutation extends Error {
  constructor() { super("operator request ended before any mutation"); this.name = "OperatorCancelledBeforeMutation"; }
}

/** The three signals every operator request carries. `requestSignal` follows the client connection and is
 * consulted only before the destructive boundary; `shutdownSignal` and the wall-clock `deadlineAt` bound the rest. */
export interface OperatorRequestSignals { requestSignal: AbortSignal; shutdownSignal: AbortSignal; deadlineAt: number }

/** One generation of one run, as {@link RecoveryCoordinator.describeLocalRecords} classifies it. `classification`
 * is `case_a_ack` or `case_a_replay` (then `digest`, `holdId` and `repoId` are present and the generation can be
 * confirmed) or the named blocker. */
export interface LocalRecordGeneration {
  generation: number;
  classification: string;
  cleanupPendingReason?: CleanupPendingReason;
  digest?: string;
  holdId?: string;
  repoId?: string;
  captureIds: string[];
  /** Present only for Case B (`case_b_owner_discard`, `case_b_released_mismatch`): the resolve request must carry it. */
  action?: "case_b";
  /** Case B only: each later guarded generation whose cleanup state differs with and without this generation's records. */
  laterCleanup?: Array<{ generation: number; before: string; after: string }>;
}
export type DescribeLocalRecordsResult =
  | { kind: "described"; runId: string; generations: LocalRecordGeneration[]; blockers: string[] }
  | { kind: "refused"; reason: string };
/** `retired`: refs, bundles and records of the generation are gone. `refused`: nothing was touched. `partial`:
 * the destructive boundary was crossed and the outcome is not known to be complete, or (from the operator
 * channel) the outcome is unknown; re-describe before retrying. */
export type ResolveLocalRecordResult =
  | { kind: "retired"; generation: number; remaining: number }
  | { kind: "refused"; reason: string }
  | { kind: "partial"; reason: string };

/** The single bounded read of a run's recovery directory an operator request classifies from. */
export type OperatorJournal =
  | { kind: "ok"; records: RecoveryRecord[]; names: string[]; unbound: string[] }
  | { kind: "inventory_incomplete" | "record_unverified" };
interface OperatorForget {
  budget: { signal: AbortSignal; deadline: number };
  /** Awaited under the journal lock with the one bounded read; a returned string is a named refusal. */
  expect: (journal: OperatorJournal) => Promise<string | undefined>;
  /** Called once, immediately before the first actual mutation. May throw {@link OperatorCancelledBeforeMutation}. */
  beforeFirstMutation: () => void;
}
interface OperatorIO extends OperatorRequestSignals {
  readonly budget: MaintenanceBudget;
  readonly journal: { signal: AbortSignal; deadline: number };
}
interface OperatorObserved {
  settlementNames: string[]; terminal: boolean; holds: "unknown" | ReadonlySet<number>;
  /** The run-wide open-hold count when the api reported it (absent is unknown, never zero). */
  runOpenHolds?: number;
}
type OperatorCase = "case_a_ack" | "case_a_replay" | "case_b_owner_discard" | "case_b_released_mismatch";
type OperatorVerdict =
  | { ok: false; classification: string; cleanupPendingReason?: CleanupPendingReason }
  | { ok: true; case: OperatorCase; digest: string; anchor: RecoveryRecord; bare: string;
      holdId: string; repoId: string; captureIds: string[]; exact: RecoveryExactHold;
      /** Case B only: the {@link inventoryCloneKey} the source boundary must find unchanged, and the later-generation effect. */
      expectedClones?: string; laterCleanup?: Array<{ generation: number; before: string; after: string }> };

/** The Case B source evidence an operator request reads: the clone inventory (E1, with per-clone identity) and the
 *  worker-wide retained-source inspection (E2, no selector and no bare filter). */
export interface OperatorSourceEvidence {
  e1: Awaited<ReturnType<GitCache["readInventoryCloneHeads"]>>;
  e2: Awaited<ReturnType<GitCache["inspectRetainedSources"]>>;
}

/** The fields of a closed-hold observation that can never change once the hold is closed. Mutable fields (run status,
 *  claim generation, claim released, run worker, recovery wait cause) are deliberately absent. */
function immutableExact(exact: RecoveryExactHold): Record<string, unknown> {
  return {
    hold_id: exact.hold_id, repo_id: exact.repo_id, generation: exact.generation, inventory_guarded: exact.inventory_guarded,
    state: exact.state, release_evidence: exact.release_evidence ?? null, final_receipt: exact.final_receipt ?? null,
    completed_publication_receipt: exact.completed_publication_receipt ?? null,
    original_worker_id: exact.original_worker_id, original_worker_identity: exact.original_worker_identity,
  };
}

/** A named refusal raised inside the Case B disposition: before the first unlink it refuses, after it the request is partial. */
class OperatorDisposeRefusal extends Error {
  constructor(readonly reason: string) { super(reason); this.name = "OperatorDisposeRefusal"; }
}
/**
 * The opt-in scope of an operator replay (case A2): the existing saved-FINAL finalizer run with every
 * fallback turned into a named refusal and every write before the single release POST withheld. Outside it
 * no existing caller behaves differently. `verified` is the exact closed-hold observation the operator
 * confirmed; it stands in for a persisted `holdSettlement` (which is never written here).
 */
interface OperatorReplayScope {
  readonly io: OperatorIO;
  readonly verified: RecoveryExactHold;
  /** Set synchronously, immediately before the one release POST; never reset. */
  posted: boolean;
  /** Called once immediately before the POST. Throws {@link OperatorCancelledBeforeMutation} for a departed client. */
  readonly beforeFirstMutation: () => void;
  /** The first named refusal the finalizer reported (later ones never replace it). */
  refusal?: string;
  /** issue #4158: the custody dispatch check refused the release (certain no POST), though `posted` is set. */
  custodyRefused?: boolean;
  /** An error that a source-boundary wrapper swallowed inside the finalizer. */
  failure?: { error: unknown };
}
const OPERATOR_MAX_JSON = 64;
const OPERATOR_MAX_NAMES = 256;
const OPERATOR_RECORD_MAX_BYTES = 1024 * 1024;
const OPERATOR_RPC_MS = 10_000;
const OPERATOR_AUTHORITY_WAIT_MS = 30_000;
const OPERATOR_RUN_ID = /^[a-zA-Z0-9_-]{1,128}(?![\s\S])/;
const OPERATOR_TERMINAL_STATUSES: ReadonlySet<string> = new Set(["completed", "failed", "cancelled"]);
/** The closed-hold observation carries exactly the receipt this saved FINAL request would have produced. */
function receiptMatches(observed: RecoveryExactHold, request: NonNullable<RecoveryRecord["finalRequest"]>): boolean {
  return observed.state === "released" && !!observed.final_receipt &&
    canonicalJson(observed.final_receipt) === canonicalJson(request.disposition) &&
    (request.evidence === undefined || request.evidence === observed.release_evidence);
}

/** The accepted reconcile answer carries exactly the receipt the saved FINAL request would have produced
 *  (shared by reconcileInventory's accepted branch and the pre-gate accepted-only recovery). */
function acceptedReceiptMatchesSaved(response: RecoveryReconcileResponse, saved: NonNullable<RecoveryRecord["finalRequest"]>): boolean {
  const receipt = response.final_receipt;
  if (!receipt || response.reason !== undefined ||
      typeof receipt.coverage_digest !== "string" || !/^[0-9a-f]{64}$/.test(receipt.coverage_digest) ||
      (receipt.kind === "archive" && (typeof receipt.capture_id !== "string" ||
        typeof receipt.source_sha !== "string" || !/^[0-9a-f]{40}$/.test(receipt.source_sha))) ||
      (receipt.kind === "settled" && (receipt.capture_id !== undefined || receipt.source_sha !== undefined ||
        !["publication", "forge_no_output"].includes(response.release_evidence ?? ""))) ||
      // Issue #2545: the api echoes a held receipt with its publication id; it is accepted only
      // when it equals the saved request exactly (the equality below), never on its own.
      (receipt.kind === "held_publication" && (receipt.capture_id !== undefined ||
        typeof receipt.publication_id !== "string" || !HELD_PUBLICATION_ID_RE.test(receipt.publication_id) ||
        typeof receipt.source_sha !== "string" || !/^[0-9a-f]{40}$/.test(receipt.source_sha))) ||
      canonicalJson(receipt) !== canonicalJson(saved.disposition) ||
      response.release_evidence !== saved.evidence ||
      (receipt.kind !== "archive" && receipt.kind !== "settled" && receipt.kind !== "held_publication")) return false;
  return true;
}

/** Issue #5162: operation-scoped authority to clean up ONE generation whose custody hold is exactly, binding-checked
 *  closed (an accepted operator resolve verdict, or a predecessor settlement that matched the hold it released). It
 *  travels only as an explicit argument and lets that one operation set a held unjournaled selection aside; it is
 *  never stored, never process-wide, and a bindingless read or a persisted settlement never constructs it. The veto
 *  check compares only `runId` and `generation`: exactness rests on the two construction sites, and `holdId` is
 *  carried but not read. */
export interface ExactCleanupAuthority { runId: string; generation: number; holdId: string }

export interface RecoveryCoordinatorOptions {
  /** TEST-ONLY, constructor-only (#4007 slice B): turns the production-dark terminal-preservation gate on for this
   *  instance. Never passed by main.ts or worker.ts; see terminal-preservation.ts. */
  terminalPreservationTestOverride?: TerminalPreservationTestHooks;
  /** Test seam (never set in production): awaited inside the journal lock of an operator resolution, before its expectation. */
  onForgetJournalLockedForTest?: () => void | Promise<void>;
  /** Test seam (never set in production): awaited immediately before and after every unlink and the final rmdir of an
   *  operator Case B record disposition, after the destructive boundary was crossed for the first of them. */
  onOperatorDisposeStepForTest?: (step: { kind: "bundle" | "record" | "anchor" | "rmdir"; path: string;
    phase: "before" | "after" }) => void | Promise<void>;
  /** Operator Case B source evidence (issue #3885). Absent: every Case B classification refuses `source_evidence_unavailable`.
   *  The runner wires readInventoryCloneHeads(bare, run, { cloneIdentity: true }) and an UNFILTERED inspectRetainedSources. */
  operatorSourceEvidence?: (runId: string, bare: string, signal?: AbortSignal) => Promise<OperatorSourceEvidence>;
  /** issue #3404 M2: opens (or borrows) the authority transaction A. Every capture cycle that can
   *  reach a hooked Git effect is entered inside it, so A is taken BEFORE the cycle lock C, the
   *  source reservation S, the journal lock J and the bare lock B (order A -> C -> S -> J -> B).
   *  Absent: legacy behaviour (unit tests). */
  authority?: AuthorityScope;
  /** Issue #3031: the claim-gate writer exclusion every new terminal production runs inside. */
  writerExclusion?: Pick<MaintenanceWriterExclusion, "run">;
  /** After a terminal boundary returns: whether its children actually joined. False keeps claims gated. */
  terminalSettlementConfirmed?: (runId: string) => boolean;
  withTerminalSourceBoundary?: <T>(runId: string, paths: readonly string[], action: (ctx: {
    open: () => boolean; quiesce: (paths: string[]) => Promise<boolean>;
    isLivePath: (clonePath: string) => boolean;
    captureWip?: GitCache["captureMaintenanceWip"];
    withMaintenanceTransfer?: <V>(action: (check: () => void) => Promise<V>) => Promise<V>;
  }) => Promise<T>, signal?: AbortSignal) => Promise<{ entered: false } | { entered: true; value: T }>;
  /** Notification only, after exact-source and generation cleanup actually completed. */
  onCompletionSourceForgotten?: (source: CompletionSource) => void;
  /** issue #3404 M2 U5: whether a binder for this source's identity is still pending in the process. No retired
   *  tombstone is written while one is: not by this coordinator's retirement (forgetCompletedGeneration leaves
   *  the slot `retiring`) and not by AuthorityRuntime's finisher, which consults the same pending-binder state
   *  through the runner's registration (AuthorityRuntime.registerBinderPending). Absent: nothing is pending. */
  completionBinderPending?: (source: CompletionSource) => boolean;
  /** Notification only, after guarded archive/FINAL cleanup removed the full generation. */
  onCompletionGenerationForgotten?: (runId: string, generation: number) => void;
  withCompletionSourceBoundary?: (
    source: CompletionSource,
    /** `quiesceSkills` proves the paired skills dir's writers gone (and, on a Docker-wired worker, that no
     *  container is known to mount it), the same proof the guarded operator discard demands before it deletes. */
    action: (canDelete: () => boolean, quiesceSkills?: (paths: string[]) => Promise<boolean>) => Promise<void>,
    durable?: DurableCompletionRetirement,
  ) => Promise<"passed" | "retained">;
  /** Tests only: the file/directory barriers of {@link RecoveryCoordinator.publishCompletionSource}. */
  publicationOps?: PublicationFsOps;
  withInventorySourceBoundary?: (
    context: InventorySourceBoundaryContext,
    action: (prove: () => Promise<boolean>) => Promise<void>,
  ) => Promise<"passed" | "retained">;
  isExecuting?: (runId: string) => boolean;
  /** PRD 4416 M2: where the exact-value scan needles of a run's secret variables come from when this coordinator
   *  publishes (a bundle upload, a held or terminal pack): the live claim's set, else the api's maintenance
   *  answer; a withhold stops the publish and keeps custody. Required so a new construction site cannot
   *  forget it; a coordinator whose value is absent at runtime still withholds every publish (fail closed). */
  scanNeedlesFor: (runId: string, signal?: AbortSignal) => Promise<NeedleResolution>;
  terminalRecordProtection?: (runId: string) => Promise<boolean>;
  /** Exact reports still need their authenticated generation evidence after FINAL.
   * Read synchronously so cleanup rechecks it at every destructive boundary. */
  pendingGenerationReport?: (runId: string, generation: number) => boolean;
  /** Issue #5162: a process-local unjournaled terminal selection is held for the generation. Read apart from
   *  pendingGenerationReport: it vetoes every cleanup read except one that carries an {@link ExactCleanupAuthority}. */
  unjournaledSelectionHeld?: (runId: string, generation: number) => boolean;
  onAuthoritativeGenerationReleased?: (runId: string, generation: number) => void;
  client: RecoveryArchiveClient;
  git: RecoveryBundleProducer;
  log: Logger;
  /** `GitCache.recoveryRoot` = join(dataDir, "recovery"). */
  recoveryRoot: string;
  /** The worker join token — the MAC key is DERIVED from it (never stored). Absent ⇒
   *  recovery is DISABLED (every method is a no-op), so a token-less test harness is
   *  unaffected. */
  workerToken?: string;
  now?: () => number;
  /** issue #1995: the live re-drive's per-pass record cap (default {@link LIVE_MAX_PER_PASS}). */
  liveMaxPerPass?: number;
  /** issue #1995: the live re-drive's pass spacing, and the backoff base after a transient pass. */
  liveBackoffBaseMs?: number;
  /** issue #1995: the ceiling of the live re-drive's exponential backoff. */
  liveBackoffCapMs?: number;
  /** In-process delay before a settled (`deleted` / `already_absent`) archived-pin cleanup is attempted
   *  again for the same capture (default {@link LIVE_PIN_SETTLE_MS}). A restart re-checks every record once. */
  livePinSettleMs?: number;
  /** Delays between the bounded retries of {@link RecoveryCoordinator.settleUnadoptedGuardedGeneration}. */
  unadoptedSettleRetryDelaysMs?: readonly number[];
  /** Test seams (never set in production). */
  testHooks?: {
    /** Awaited by {@link RecoveryCoordinator.pin} between its unlocked record observation and
     *  its locked re-read, so a test can interleave a capture there. */
    afterPinObserve?: () => Promise<void>;
    /** Schedules the redundancy abort; tests fire it at an observed boundary and return a disposer. */
    redundancyTimer?: (fire: () => void, ms: number) => () => void;
    /** Clock (ms) for the retained-cohort claim throttle, default `Date.now()`. */
    now?: () => number;
    maintenanceBudget?: () => MaintenanceBudget;
    /** Awaited by {@link RecoveryCoordinator.retireCompletedSourceForHandoff} right after it selected the
     *  generation (holding A only), before the cycle lock is tried. */
    afterHandoffSelect?: () => Promise<void>;
    /** Awaited after {@link afterHandoffSelect}, immediately before the capture cycle is entered in `skip` mode. */
    beforeHandoffCycle?: () => Promise<void>;
  };
}

/** issue #1995: what the worker hands the live re-drive. */
export interface ResumeLiveOptions {
  /** True while the runner is executing `runId` (its flight owns the run's records). */
  isExecuting: (runId: string) => boolean;
  /** The SEND time of the successful heartbeat that triggered this pass. */
  authenticatedAtMs: number;
  signal?: AbortSignal;
}

/** Canonical empty inventory digest from api/internal/recovery/final_inventory.go. */
const EMPTY_INVENTORY_DIGEST = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855";
/** Delays before each retry of the unadopted-generation settled release (bounded: len + 1 attempts). */
const UNADOPTED_SETTLE_RETRY_DELAYS_MS: readonly number[] = [500, 2_000, 8_000];

/** Issue #2625: one deadline bounds every redundancy claim a single cleanup submits. */
const REDUNDANCY_DEADLINE_MS = 30_000;

/** Runs `start` and resolves with its result, or with undefined once `signal` aborts, whichever is
 *  first. The abort wait is armed BEFORE `start` runs: a callee that aborts synchronously would
 *  otherwise fire the event unheard, and an aborted signal never fires again. A rejection of
 *  `start` propagates; a late one after abort is swallowed. */
async function withinBudget<T>(signal: AbortSignal, start: () => Promise<T>): Promise<T | undefined> {
  if (signal.aborted) return undefined;
  let onAbort: (() => void) | undefined;
  const expired = new Promise<undefined>(resolve => {
    onAbort = () => resolve(undefined);
    signal.addEventListener("abort", onAbort, { once: true });
  });
  try {
    const pending = start();
    pending.catch(() => undefined);
    return await Promise.race([pending, expired]);
  } finally {
    if (onAbort) signal.removeEventListener("abort", onAbort);
  }
}
/** Retained reasons that say nothing final about the archive: a later cleanup may claim again. */
const TRANSIENT_REDUNDANCY_REASONS: ReadonlySet<string> = new Set([
  "ancestry_unknown", "forge_timeout", "cooling_down", "invalid_response",
]);

/** A claim built under the journal lock and submitted after it is released. */
interface PendingRedundancyClaim {
  runId: string; generation: number; captureId: string; request: RecoveryArchiveRedundancyRequest;
  /** Built for a retained all-legacy cohort: dispatch is stamped in {@link RecoveryCoordinator.redundancyRetainedDispatchAt}. */
  throttled?: true;
}
/** One hour: a retained all-legacy capture is claimed at most this often per coordinator. */
const RETAINED_CLAIM_THROTTLE_MS = 3_600_000;
/** Issue #2625: the ONE deadline for a cleanup's redundancy work, started before claims are built
 *  so building (under the journal lock) and submitting (after it) share it. */
interface RedundancyBudget { signal: AbortSignal; deadline: number; dispose(): void }

/** Archived-pin cleanup: per-record cap, and the shared boot-sweep budget for all of them. */
const PIN_CLEANUP_RECORD_MS = 10_000;
const PIN_CLEANUP_BOOT_MS = 60_000;
export type UploadedPinCleanupMode = "capture" | "sweep" | "live" | "boot";
export type UploadedPinCleanupResult =
  | { state: "deleted" | "already_absent" }
  | { state: "retained"; reason: string };

/** The archive proof for deleting a pin: an authenticated, plain (non-guarded) `uploaded` record
 *  whose bundle was self-contained with no prerequisites, so the archive alone holds the head. */
function archiveProvesPin(r: RecoveryRecord): boolean {
  return r.state === "uploaded" && !r.inventoryGuarded && r.coverageDigest === undefined &&
    r.finalRequest === undefined && r.completionReceipt === undefined &&
    typeof r.serverCaptureId === "string" && r.serverCaptureId !== "" &&
    typeof r.checksum === "string" && /^[0-9a-f]{64}$/.test(r.checksum) &&
    typeof r.byteSize === "number" && Number.isSafeInteger(r.byteSize) && r.byteSize >= 0 &&
    r.selfContained === true && Array.isArray(r.prerequisiteShas) && r.prerequisiteShas.length === 0;
}

const LIVE_MAX_PER_PASS = 4;
/** Cap on the deduplication map behind the "recovery: re-drive exit" diagnostic. */
const REDRIVE_EXIT_LOG_MAX = 256;
type RedrivePath = "boot" | "live" | "terminal_source";
type InactiveField = "executing" | "inventory_feature" | "ownership_unsupported" | "generation" | "ownership_lookup_failed" |
  "ownership_lost_no_hold" | "claim_generation" | "inventory_guarded" | "status";
const LIVE_BACKOFF_BASE_MS = 30_000;
const LIVE_BACKOFF_CAP_MS = 15 * 60_000;
const LIVE_PIN_SETTLE_MS = 6 * 60 * 60_000;

/** Dispositions of a journaled bundle's upload that no retry can change: the api refused the
 *  capture for good, or the local bytes no longer match what was journaled. Written into the
 *  existing `reason` string (never a new record field: an older worker recomputes the MAC from the
 *  fields it knows). Checked at every entry point; a record carrying one is never uploaded again. */
export const PERMANENT_UPLOAD_REASONS: ReadonlySet<string> = new Set([
  "stale_ownership",
  "upload_rejected",
  "archive_constraint",
  "local_bundle_mismatch",
]);

/** Bounded server reconciliation reasons that retain custody for owner attention. */
const INVENTORY_RECONCILE_ATTENTION_REASONS: ReadonlySet<string> = new Set([
  "hold_released_without_final_receipt", "hold_not_open", "hold_not_original_worker",
  "capture_not_replaceable", "capture_manifest_integrity_mismatch", "available_capture_manifest_unbound",
  "capture_manifest_invalid", "capture_failure_requires_attention", "available_capture_expiry_invalid",
  "capture_state_unknown",
]);

/** The `needs_action` reasons a live pass may retry (all need a journaled bundle). */
const LIVE_RETRY_REASONS: ReadonlySet<string> = new Set([
  "capture_error",
  // PRD 4416 M2: a withheld exact-value scan is retried by the live lane under its own backoff, not only at restart.
  "publish_scan_withheld",
  "restart_upload_failed",
  "upload_transient",
  "storage_quota_exceeded",
  "credential_rejected",
  "final_retry_refused",
  "final_retry_unknown",
  "inventory_hold_settled",
  "inventory_source_not_quiescent",
  "inventory_source_not_quiescent:inventory_read_not_verified",
  ...INVENTORY_SOURCE_CHECKS.filter(check => check !== "inventory_read_not_verified")
    .map(check => "inventory_source_not_quiescent:" + check),
  ...INVENTORY_READ_CAUSES.map(cause => "inventory_source_not_quiescent:inventory_read_not_verified:" + cause),
]);

/** Which entry point is uploading: picks the transient retry reason and the failure log. */
type UploadMode = "capture" | "sweep" | "live";
const TRANSIENT_UPLOAD_REASON: Readonly<Record<UploadMode, string>> = {
  capture: "capture_error",
  sweep: "restart_upload_failed",
  live: "upload_transient",
};

/** A record that journaled a complete verified bundle (file path plus every manifest fact). */
type JournaledBundleRecord = RecoveryRecord & {
  bundlePath: string;
  byteSize: number;
  checksum: string;
  chunkCount: number;
};

function hasJournaledBundle(record: RecoveryRecord): record is JournaledBundleRecord {
  return (
    !!record.bundlePath && typeof record.byteSize === "number" && !!record.checksum && typeof record.chunkCount === "number"
  );
}

/** Shared ordinary pre-FINAL replacement classification; never effect authority. */
function isReplaceableInventoryRecord(record: RecoveryRecord): boolean {
  return classifyRecoveryOrigin(record.captureId) === "ordinary" &&
    record.reason === "inventory_snapshot_changed" && !record.finalRequest && !record.finalAcknowledged && !record.completionReceipt;
}

/** Guarded FINAL retries may include uploaded records.
 *  Legacy records need a journaled bundle that is bundled or needs_action for a
 *  transient/credential reason; pinned, bundle-less and permanent legacy records are skipped. */
function isLiveCandidate(record: RecoveryRecord): boolean {
  if (record.inventoryGuarded && (record.finalAcknowledged || record.completionReceipt)) return true;
  if (settledRefusesWork(record)) return false;
  if (record.inventoryGuarded && record.coverageDigest && !record.finalAcknowledged) {
    if (record.reason === "inventory_quiescence_breach" || record.reason === "inventory_snapshot_changed") return false;
    return record.state !== "needs_action" || (!!record.reason && LIVE_RETRY_REASONS.has(record.reason));
  }
  if (!hasJournaledBundle(record)) return false;
  if (record.state === "bundled") return true;
  return record.state === "needs_action" && !!record.reason && LIVE_RETRY_REASONS.has(record.reason);
}

/** Refusal-only scheduling; ACK/completion and exact immutable replay retain their own guards. */
function settledRefusesWork(record: RecoveryRecord): boolean {
  if (!record.holdSettlement || record.finalAcknowledged || record.completionReceipt) return false;
  const settled = record.holdSettlement, request = record.finalRequest;
  return !(request && settled.state === "released" && settled.final_receipt &&
    canonicalJson(settled.final_receipt) === canonicalJson(request.disposition) &&
    (request.evidence === undefined || request.evidence === settled.release_evidence));
}

/** Settlement is tied to the same verified source/archive, while closeout fields may advance. */
function settlementIdentity(record: RecoveryRecord): string {
  const { finalRequest: _final, finalAcknowledged: _ack, completionReceipt: _receipt,
    completionSource: _completion, reason: _reason, state: _state,
    exactHoldBinding: _binding, holdSettlement: _settlement, ...identity } = record;
  return canonicalJson(identity);
}

/** True when `current`'s pinned source differs from the one `snapshot`'s bytes were produced from. */
function pinFactsDiffer(snapshot: RecoveryRecord, current: RecoveryRecord): boolean {
  return (
    snapshot.sourceSha !== current.sourceSha ||
    snapshot.finalizationPin !== current.finalizationPin ||
    snapshot.bareDir !== current.bareDir ||
    snapshot.defaultBranch !== current.defaultBranch ||
    snapshot.generation !== current.generation
  );
}

/** Issue #1324: the bound on the transformed publication candidates one generation's record remembers. */
const MAX_ATTEMPTED_HEADS = 16;

/** Apply a pin to the CURRENT record under the journal lock; returns `current` itself when nothing
 *  changes. Only a `pinned` record may re-point its source or take the finalization facts; any other
 *  state may only fill an absent attempted head or generation (issue #1995). */
function applyPin(current: RecoveryRecord, input: PinInput): RecoveryRecord {
  if (current.coverageDigest || current.completionReceipt) return current; // acknowledged authority is immutable
  const next: RecoveryRecord = { ...current };
  let changed = false;
  if (input.inventoryGuarded === true && current.inventoryGuarded !== true) {
    next.inventoryGuarded = true;
    changed = true;
  }
  // Advance the pinned source to the newest restore point for THIS generation (base →
  // committed head), but NEVER re-point a record that already produced or uploaded a
  // bundle: its source is bound to journaled bytes, so moving it would strand them.
  if (current.state === "pinned" && current.sourceSha !== input.sourceSha) {
    next.sourceSha = input.sourceSha;
    changed = true;
    // issue #1742: the finalization label describes the finalization head ONLY. A later
    // non-finalization pin (shutdown / pause / restore-point transfer) that moves the source
    // to a different head must not leave the old label (and its bare/default-branch facts) on it.
    if (input.finalizationPin !== true) {
      delete next.finalizationPin;
      delete next.bareDir;
      delete next.defaultBranch;
    }
  }
  // issue #1742 D4(a): the finalization pin persists the restart-sweep facts on the
  // generation's record. Only while `pinned` (a bundled/uploaded record is bound to
  // journaled bytes and is never altered), and only when it is the finalization pin, so the
  // early pin can never set the flag.
  if (current.state === "pinned" && input.finalizationPin === true && input.bareDir && input.defaultBranch) {
    if (
      next.bareDir !== input.bareDir ||
      next.defaultBranch !== input.defaultBranch ||
      next.finalizationPin !== true
    ) {
      next.bareDir = input.bareDir;
      next.defaultBranch = input.defaultBranch;
      next.finalizationPin = true;
      changed = true;
    }
  }
  // Record the provenance H' once it is known and was not yet recorded.
  if (input.attemptedHeadSha && !next.attemptedHeadSha) {
    next.attemptedHeadSha = input.attemptedHeadSha;
    changed = true;
  }
  // Issue #1324: and every further distinct candidate, in order, up to the bound. The list starts with the
  // single recorded head so an older record gains the rest without losing it.
  if (input.attemptedHeadSha) {
    const heads = next.attemptedHeadShas ?? (next.attemptedHeadSha ? [next.attemptedHeadSha] : []);
    if (!heads.includes(input.attemptedHeadSha) && heads.length < MAX_ATTEMPTED_HEADS) {
      next.attemptedHeadShas = [...heads, input.attemptedHeadSha];
      changed = true;
    } else if (next.attemptedHeadShas === undefined && heads.length > 0) {
      next.attemptedHeadShas = heads;
      changed = true;
    }
  }
  // Fill the generation in if an earlier v1-shaped pin created the record without one.
  if (next.generation === undefined && input.generation !== undefined) {
    next.generation = input.generation;
    changed = true;
  }
  return changed ? next : current;
}

// issue #1995: the per-capture cycle lock. A capture cycle (authenticated re-read → short-circuits
// → production + install → reserve + upload → failure marking) is one critical section per record,
// so two entry points can never produce twice or stream concurrently. It is OUTER to the per-run
// journal lock (withJournalLock). Most inner helpers take it only briefly; a few hold it across
// bounded Git work (the archived-pin cleanup, cleanupUploadedRecoveryPin, holds it from the journal
// re-read through the destructive Git call). Process memory on
// purpose, like recoveryJournalLocks: one worker process owns each data dir.
const captureCycleTails = new Map<string, Promise<void>>();

function maintenanceSignal(signal?: AbortSignal): AbortSignal | undefined {
  MaintenanceBudget.current()?.check();
  const pending = MaintenanceBudget.signal();
  return pending ? (signal ? AbortSignal.any([signal, pending]) : pending) : signal;
}

function maintenanceSignalArgs(): [] | [AbortSignal] {
  const signal = maintenanceSignal();
  return signal ? [signal] : [];
}

/** Owned operations settle before their lock or child ownership can be released. */
async function ownedRecoveryIO<T>(action: () => T | Promise<T>): Promise<T> {
  MaintenanceBudget.current()?.check();
  MaintenanceBudget.ownedSignal()?.throwIfAborted();
  const value = await action();
  MaintenanceBudget.current()?.check();
  MaintenanceBudget.ownedSignal()?.throwIfAborted();
  return value;
}

/** Run `fn` as the capture cycle of `key`. `wait` queues behind the current holder and returns
 *  `fn`'s value; `skip` returns `{ ran: false }` at once when the cycle is busy. */
function runCaptureCycle<T>(key: string, mode: "wait", fn: () => Promise<T>): Promise<T>;
function runCaptureCycle<T>(
  key: string,
  mode: "skip",
  fn: () => Promise<T>,
): Promise<{ ran: true; value: T } | { ran: false }>;
async function runCaptureCycle<T>(
  key: string,
  mode: "wait" | "skip",
  fn: () => Promise<T>,
): Promise<T | { ran: true; value: T } | { ran: false }> {
  MaintenanceBudget.current()?.check();
  const previous = captureCycleTails.get(key);
  if (mode === "skip" && previous) return { ran: false };
  let release!: () => void;
  const held = new Promise<void>((resolve) => {
    release = resolve;
  });
  // Installed synchronously, so a later waiter queues behind this holder.
  const tail = (previous ?? Promise.resolve()).then(() => held);
  captureCycleTails.set(key, tail);
  try {
    // An expired waiter releases only its placeholder, behind the earlier holder.
    await MaintenanceBudget.waitFor(previous ?? Promise.resolve());
    MaintenanceBudget.current()?.check();
    const value = await fn();
    MaintenanceBudget.current()?.check();
    return mode === "skip" ? { ran: true, value } : value;
  } finally {
    release();
    void tail.then(() => {
      if (captureCycleTails.get(key) === tail) captureCycleTails.delete(key);
    });
  }
}

/** The typed disposition of a failed reserve/upload RPC (issue #1995). */
export type UploadFailureClass =
  | { kind: "transient"; reason?: "storage_quota_exceeded"; archiveRefusal?: "quota" }
  | { kind: "permanent"; reason: string; archiveRefusal?: "oversize" }
  | { kind: "credential"; reason: "credential_rejected" };

/** Recompute the size, SHA-256 and chunk count of the journaled bundle file and compare them with
 *  the journaled facts. False on a mismatch or an unreadable file. */
async function verifyJournaledBytes(record: RecoveryRecord, signal?: AbortSignal): Promise<boolean> {
  signal = maintenanceSignal(signal);
  if (!hasJournaledBundle(record)) return false;
  try {
    const hash = createHash("sha256");
    let size = 0;
    for await (const chunk of createReadStream(record.bundlePath, { signal })) {
      const buf = Buffer.isBuffer(chunk) ? chunk : Buffer.from(chunk as string);
      size += buf.length;
      if (size > record.byteSize) return false;
      hash.update(buf);
    }
    return (
      size === record.byteSize &&
      hash.digest("hex") === record.checksum &&
      Math.max(1, Math.ceil(size / RECOVERY_CHUNK_BYTES)) === record.chunkCount
    );
  } catch { MaintenanceBudget.current()?.check();
    return false;
  }
}

/** The api's typed error reason (`{"error","reason"}`, issue #1995 M1), or undefined. */
function errorReason(err: RequestError): string | undefined {
  try {
    const parsed: unknown = JSON.parse(err.body);
    if (typeof parsed === "object" && parsed !== null) {
      const reason = (parsed as Record<string, unknown>).reason;
      if (typeof reason === "string") return reason;
    }
  } catch { MaintenanceBudget.current()?.check();
    // an untyped (or proxy) body: the status is the signal
  }
  return undefined;
}

/**
 * Classify a failed reserve/upload RPC (issue #1995). The body's typed `reason` wins; the status is
 * the fallback for an api without the typed bodies. Permanent: the api refused this capture for good
 * (`stale_ownership`, `upload_rejected`, `archive_constraint`) or the local bytes no longer match the
 * journaled facts (`local_bundle_mismatch`, an integrity rejection the bytes confirm). Credential: a
 * 401. Everything else is transient, including any non-HTTP failure (network, timeout, fs). A 422
 * integrity rejection is transient only when `record`'s journaled bytes still verify.
 */
export async function classifyUploadFailure(err: unknown, record?: RecoveryRecord): Promise<UploadFailureClass> {
  if (!(err instanceof RequestError)) return { kind: "transient" };
  const permanent = (reason: string): UploadFailureClass => ({ kind: "permanent", reason });
  const integrity = async (): Promise<UploadFailureClass> =>
    record && (await verifyJournaledBytes(record)) ? { kind: "transient" } : permanent("local_bundle_mismatch");
  if (err.status === 401) return { kind: "credential", reason: "credential_rejected" };
  switch (errorReason(err)) {
    case "not_authorized":
      return permanent("stale_ownership");
    case "ambiguous_generation":
    case "capture_not_found":
    case "not_available":
    case "manifest_conflict":
    case "bad_request":
      return permanent("upload_rejected");
    case "oversize":
      return { kind: "permanent", reason: "archive_constraint", archiveRefusal: "oversize" };
    case "integrity":
      return integrity();
    case "quota":
      return { kind: "transient", reason: "storage_quota_exceeded", archiveRefusal: "quota" };
    case "busy":
    case "internal":
      return { kind: "transient" };
    default:
      break;
  }
  switch (err.status) {
    case 400:
    case 403:
    case 404:
    case 409:
      return permanent("upload_rejected");
    case 413:
      return permanent("archive_constraint");
    case 422:
      return integrity();
    default:
      return { kind: "transient" }; // 408, 429, 5xx (incl. 507), anything else
  }
}

// Domain-separation label for the journal-key derivation (D1). Binding a distinct label
// into the derived key keeps this MAC unusable for any other worker-token-keyed purpose.
const JOURNAL_KEY_LABEL = "uzi-recovery-journal-v1";
const JOURNAL_VERSION = 1 as const;

/** The server's non-transient HeldRefusal reasons (api/internal/workersvc/held_publish.go HeldReason*),
 *  sent on 409/413/422. forge_unavailable (503) is transient and deliberately absent; create_refused
 *  arrives only as a 200 body state "refused", handled separately. */
const HELD_REFUSAL_REASONS: ReadonlySet<string> = new Set([
  "not_failed", "excluded_origin", "generation_mismatch", "identity_changed",
  "unsupported", "hold_missing", "pack_invalid", "pack_too_large", "tip_missing", "ci_config_guard",
]);
const HELD_REFUSAL_STATUSES: ReadonlySet<number> = new Set([409, 413, 422]);
/** A held publication id is the api's UUID (lowercase hex, hyphenated). */
const HELD_PUBLICATION_ID_RE = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/;

/** Stable, key-sorted JSON so the MAC is deterministic regardless of insertion order. Shared
 *  with the issue #1582 settlement journal (recovery-settlement.ts). */
export function canonicalJson(value: unknown): string {
  if (value === null || typeof value !== "object") return JSON.stringify(value) ?? "null";
  if (Array.isArray(value)) return `[${value.map((v) => canonicalJson(v)).join(",")}]`;
  const obj = value as Record<string, unknown>;
  const keys = Object.keys(obj).sort();
  const parts: string[] = [];
  for (const k of keys) {
    if (obj[k] === undefined) continue; // omit undefined so an absent optional is stable
    parts.push(`${JSON.stringify(k)}:${canonicalJson(obj[k])}`);
  }
  return `{${parts.join(",")}}`;
}

// All coordinators in this worker process share the configured recovery directory. Reuse the
// keyed FIFO mutex for local journal IO only; one worker process owns each data directory.
const recoveryJournalLocks = new RunDiskLocks();

/** The optional git seams a terminal-preservation replay needs; a producer without them refuses (no send). */
type TerminalReplayGit = RecoveryBundleProducer & TerminalDigestGit & Partial<Pick<GitCache, "listRunBares" |
  "readTerminalAttribution" | "readTerminalCloneLocalRefs" | "commitTreeOid" | "worktreeStatus">>;

/**
 * The persistent, authenticated durable-recovery coordinator (PRD #1296 M3).
 *
 * Every method is best-effort from the runner's perspective and MUST NOT disturb the run's
 * honest terminal reporting: the caller wraps them, and they also guard internally. The
 * source is protected by the unconditional local pin plus the server custody hold, so an
 * upload can safely happen after (or across a restart from) the terminal report.
 */
export class RecoveryCoordinator {
  private readonly authority: AuthorityScope | undefined;
  private readonly terminalPreservationTestOverride: TerminalPreservationTestHooks | undefined;

  /** #4007 slice B production-dark gate: the first statement of every terminal-preservation entry point. Not private
   *  only because no production caller exists yet (noUnusedLocals would reject an unread private member). */
  terminalPreservationEnabled(): boolean {
    return terminalPreservationActive(this.terminalPreservationTestOverride);
  }

  // ── #4007 slice B: terminal operation records (production-dark; every entry point checks the gate first) ──

  private terminalRoot(): string { return path.join(path.dirname(this.recoveryRoot), "terminal-preservation"); }
  private terminalRunDir(runId: string): string { return path.join(this.terminalRoot(), runId); }
  private terminalFile(runId: string, generation: number): string { return path.join(this.terminalRunDir(runId), `g${generation}.json`); }

  private terminalMac(record: TerminalOperationRecord): string {
    if (!this.key) throw new Error("recovery: MAC key unavailable");
    return createHmac("sha256", this.key).update("terminal-operation-v1\n" + canonicalTerminalJson(record)).digest("hex");
  }

  /** Authenticated read of one record; the caller holds the run's journal lock. Distinguishes absent from corrupt. */
  private async terminalReadUnlocked(runId: string, generation: number): Promise<TerminalReadResult> {
    if (!this.key) return { kind: "corrupt" };
    for (const dir of [this.terminalRoot(), this.terminalRunDir(runId)]) {
      try {
        const st = await fs.lstat(dir);
        if (!st.isDirectory()) return { kind: "corrupt" };
      } catch (error) {
        return (error as NodeJS.ErrnoException).code === "ENOENT" ? { kind: "absent" } : { kind: "corrupt" };
      }
    }
    let handle: FileHandle;
    try {
      handle = await fs.open(this.terminalFile(runId, generation), constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
    } catch (error) {
      return (error as NodeJS.ErrnoException).code === "ENOENT" ? { kind: "absent" } : { kind: "corrupt" };
    }
    try {
      const st = await handle.stat();
      if (!st.isFile() || st.size > TERMINAL_RECORD_MAX_BYTES || st.size === 0) return { kind: "corrupt" };
      const buf = Buffer.alloc(st.size);
      const { bytesRead } = await handle.read(buf, 0, st.size, 0);
      if (bytesRead !== st.size) return { kind: "corrupt" };
      const parsed: unknown = JSON.parse(buf.toString("utf8"));
      if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) return { kind: "corrupt" };
      const { mac, ...body } = parsed as Record<string, unknown>;
      const record = decodeTerminalRecord(body);
      if (!record || typeof mac !== "string" || record.runId !== runId || record.generation !== generation) return { kind: "corrupt" };
      const want = Buffer.from(this.terminalMac(record), "hex"), got = Buffer.from(mac, "hex");
      if (want.length !== got.length || !timingSafeEqual(want, got)) return { kind: "corrupt" };
      return { kind: "ok", record };
    } catch {
      return { kind: "corrupt" };
    } finally {
      await handle.close().catch(() => undefined);
    }
  }

  /** Durable write: parents created 0700 with the new dir and its parent synced, temp O_EXCL|O_NOFOLLOW 0600, file
   *  fsync, rename, directory fsync. The caller holds the run's journal lock. */
  private async terminalWriteUnlocked(record: TerminalOperationRecord): Promise<void> {
    // Same authority chokepoint as writeRecordUnlocked: a lost predecessor scope writes nothing.
    this.assertPredecessorAuthority();
    const raw = JSON.stringify({ ...record, mac: this.terminalMac(record) });
    // The strict reader refuses a file over the byte bound, so an oversized record must never reach the disk (the
    // decoder bounds UTF-16 length, which can serialize to several times as many bytes).
    if (Buffer.byteLength(raw, "utf8") > TERMINAL_RECORD_MAX_BYTES) throw new TerminalRecordOversized();
    const sync = async (dir: string) => {
      const h = await fs.open(dir, constants.O_RDONLY | constants.O_DIRECTORY | constants.O_NOFOLLOW);
      try { await h.sync(); } finally { await h.close(); }
    };
    let parent = path.dirname(this.terminalRoot());
    for (const dir of [this.terminalRoot(), this.terminalRunDir(record.runId)]) {
      try {
        if (!(await fs.lstat(dir)).isDirectory()) throw new Error("terminal operation: unsafe directory");
      } catch (error) {
        if ((error as NodeJS.ErrnoException).code !== "ENOENT") throw error;
        // The shared root is created by whichever run writes first: losing that race (EEXIST) is success, provided
        // the winner left a real directory, never a symlink or file.
        try { await fs.mkdir(dir, { mode: 0o700 }); } catch (mkdirError) {
          if ((mkdirError as NodeJS.ErrnoException).code !== "EEXIST") throw mkdirError;
        }
        if (!(await fs.lstat(dir)).isDirectory()) throw new Error("terminal operation: unsafe directory");
        await sync(dir); await sync(parent);
      }
      parent = dir;
    }
    const dst = this.terminalFile(record.runId, record.generation), tmp = `${dst}.${randomUUID()}.tmp`;
    const file = await fs.open(tmp, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | constants.O_NOFOLLOW, 0o600);
    try {
      try { await file.writeFile(raw); await file.sync(); } finally { await file.close(); }
      // The scope can die during the awaited IO above: recheck immediately before publishing.
      await ownedRecoveryIO(async () => { this.assertPredecessorAuthority(); await fs.rename(tmp, dst); });
    } catch (error) {
      await fs.unlink(tmp).catch(() => undefined);
      throw error;
    }
    await sync(this.terminalRunDir(record.runId));
  }

  /** Whether any record of the run carries a local block, a flagged commit or a secret closure; corrupt or excessive
   *  state counts as blocked. The caller holds the run's journal lock. */
  private async terminalRunBlockedUnlocked(runId: string): Promise<string | undefined> {
    let names: string[];
    try { names = await fs.readdir(this.terminalRunDir(runId)); } catch (error) {
      return (error as NodeJS.ErrnoException).code === "ENOENT" ? undefined : "record_unreadable";
    }
    const files = names.filter(n => /^g[1-9][0-9]*\.json$/.test(n));
    if (files.length > 64) return "too_many_records";
    for (const name of files) {
      const res = await this.terminalReadUnlocked(runId, Number(name.slice(1, -5)));
      if (res.kind === "corrupt") return "record_corrupt";
      if (res.kind === "ok" && (res.record.localBlock.length > 0 || res.record.flaggedCommits.length > 0 ||
          res.record.closedReason === "secret_found")) return res.record.localBlock[0] ?? "secret_found";
    }
    return undefined;
  }

  /** The durable terminal operation records. Reads and writes are brief and take only the run's journal lock; with the
   *  gate off every method does nothing and creates nothing. */
  terminalOperationStore(): TerminalOperationStore {
    const valid = (runId: string, generation: number) => isTerminalRunId(runId) && isTerminalGeneration(generation);
    /** Nothing is written unless the record passes the strict reader's decoder (so a write can never wedge the run). */
    const readable = (record: TerminalOperationRecord): boolean => decodeTerminalRecord(JSON.parse(JSON.stringify(record))) !== undefined;
    const failure = (error: unknown): { kind: "error"; reason: string } =>
      ({ kind: "error", reason: error instanceof PredecessorAuthorityLost ? "authority_lost" : error instanceof Error ? error.message.slice(0, 120) : "write_failed" });
    const mutate = async (runId: string, generation: number, delta: TerminalDelta, opts?: { signal?: AbortSignal }): Promise<TerminalUpdateResult> => {
      if (!this.terminalPreservationEnabled()) return { kind: "disabled" };
      if (!valid(runId, generation)) return { kind: "error", reason: "invalid_id" };
      try {
        return await this.withJournalLock(runId, async (): Promise<TerminalUpdateResult> => {
          const cur = await this.terminalReadUnlocked(runId, generation);
          if (cur.kind !== "ok") return cur;
          const merged = mergeTerminalRecord(cur.record, delta);
          if (!merged.ok) return { kind: "rejected", reason: merged.reason };
          if (!readable(merged.record)) return { kind: "rejected", reason: "bound" };
          await this.terminalWriteUnlocked(merged.record);
          return { kind: "ok", record: merged.record };
        }, opts?.signal);
      } catch (error) {
        return failure(error);
      }
    };
    return {
      read: async (runId, generation, opts) => {
        if (!this.terminalPreservationEnabled() || !valid(runId, generation)) return { kind: "absent" };
        return this.withJournalLock(runId, () => this.terminalReadUnlocked(runId, generation), opts?.signal);
      },
      create: async (record) => {
        if (!this.terminalPreservationEnabled()) return { kind: "disabled" };
        if (!valid(record.runId, record.generation) || !readable(record)) return { kind: "error", reason: "invalid_record" };
        try {
          return await this.withJournalLock(record.runId, async () => {
            if ((await this.terminalReadUnlocked(record.runId, record.generation)).kind !== "absent") return { kind: "exists" as const };
            await this.terminalWriteUnlocked(record);
            return { kind: "created" as const, record };
          });
        } catch (error) {
          return failure(error);
        }
      },
      update: mutate,
      addLocalBlock: (runId, generation, reasons, flaggedCommits) =>
        mutate(runId, generation, { addLocalBlock: reasons, ...(flaggedCommits?.length ? { addFlaggedCommits: flaggedCommits } : {}) }),
      runBlock: async (runId) => {
        if (!this.terminalPreservationEnabled()) return { kind: "blocked", reason: "disabled" };
        if (!isTerminalRunId(runId)) return { kind: "error", reason: "invalid_id" };
        try {
          return await this.withJournalLock(runId, async () => {
            const blocked = await this.terminalRunBlockedUnlocked(runId);
            return blocked === undefined ? { kind: "clear" as const } : { kind: "blocked" as const, reason: blocked };
          });
        } catch (error) {
          return failure(error);
        }
      },
      invoke: async (runId, generation, at): Promise<TerminalInvokeResult> => {
        if (!this.terminalPreservationEnabled()) return { kind: "disabled" };
        if (!valid(runId, generation)) return { kind: "error", reason: "invalid_id" };
        try {
          return await this.withJournalLock(runId, async (): Promise<TerminalInvokeResult> => {
            this.assertPredecessorAuthority();
            const cur = await this.terminalReadUnlocked(runId, generation);
            if (cur.kind !== "ok") return cur;
            const blocked = await this.terminalRunBlockedUnlocked(runId);
            if (blocked !== undefined) return { kind: "blocked", reason: blocked };
            const merged = mergeTerminalRecord(cur.record, { appendInvocations: [{ at, outcome: "invoked" }] });
            if (!merged.ok) return { kind: "rejected", reason: merged.reason };
            if (!readable(merged.record)) return { kind: "rejected", reason: "bound" };
            await this.terminalWriteUnlocked(merged.record);
            return { kind: "invoked", record: merged.record };
          });
        } catch (error) {
          return failure(error);
        }
      },
    };
  }

  /** The operation owner lane for one run generation: held by the producer across its whole operation. Latch writers
   *  never take it (they use the journal lock only), so they can land while a send is in flight. */
  terminalOperationOwner(runId: string, generation: number): <T>(fn: () => Promise<T>) => Promise<T> {
    return <T>(fn: () => Promise<T>): Promise<T> => {
      if (!this.terminalPreservationEnabled()) throw new Error("terminal preservation disabled");
      return runCaptureCycle(`terminal:${runId}:g${generation}`, "wait", fn);
    };
  }

  /**
   * Restart rediscovery from disk only: capturing/captured records become `incomplete` (record and refs retained);
   * prepared records are returned for a later caller to resume. Never sends, never touches git or the source.
   */
  async resumeTerminalOperations(signal?: AbortSignal): Promise<TerminalRediscovery> {
    const out: TerminalRediscovery = { resumePending: [], incomplete: 0, corrupt: 0, truncated: false };
    if (!this.terminalPreservationEnabled() || !this.key) return out;
    const deadline = this.now() + 30_000;
    const over = () => signal?.aborted === true || this.now() > deadline;
    // Bounds only the wait for a run's journal lock: a waiter that gives up never acquires later.
    const wait = (): AbortSignal => {
      const t = AbortSignal.timeout(Math.max(0, deadline - this.now()));
      return signal ? AbortSignal.any([signal, t]) : t;
    };
    let stop = false;
    let runs: string[];
    try { runs = (await fs.readdir(this.terminalRoot())).filter(isTerminalRunId).sort(); } catch { return out; }
    if (runs.length > 4096) { runs = runs.slice(0, 4096); out.truncated = true; }
    const store = this.terminalOperationStore();
    for (const runId of runs) {
      if (over()) { out.truncated = true; break; }
      let files: string[];
      try {
        if (!(await fs.lstat(this.terminalRunDir(runId))).isDirectory()) { out.corrupt++; continue; }
        files = (await fs.readdir(this.terminalRunDir(runId))).filter(n => /^g[1-9][0-9]*\.json$/.test(n));
      } catch { out.corrupt++; continue; }
      files.sort((a, b) => Number(a.slice(1, -5)) - Number(b.slice(1, -5)));
      if (files.length > 64) { files = files.slice(0, 64); out.truncated = true; }
      for (const name of files) {
        if (over()) { out.truncated = true; break; }
        const generation = Number(name.slice(1, -5));
        let res: TerminalReadResult;
        const rs = wait();
        // Only a forfeited lock wait ends the pass as truncated; any other failure still reaches the caller's log.
        try { res = await store.read(runId, generation, { signal: rs }); } catch (error) {
          if (!rs.aborted) throw error;
          out.truncated = true; stop = true; break;
        }
        if (res.kind === "absent") continue;
        if (res.kind === "corrupt") {
          out.corrupt++;
          this.log.warn("terminal preservation: corrupt operation record kept", { runId, generation });
          continue;
        }
        const rec = res.record;
        if (rec.phase === "capturing" || rec.phase === "captured") {
          // A live operation holds the lane; only an idle one is restart residue.
          const w = wait();
          const cycle = await runCaptureCycle(`terminal:${runId}:g${generation}`, "skip",
            () => store.update(runId, generation, { phase: "incomplete", closedReason: "restart_incomplete" }, { signal: w }));
          if (cycle.ran && cycle.value.kind === "ok") out.incomplete++;
          else if (cycle.ran && cycle.value.kind === "error" && w.aborted) { out.truncated = true; stop = true; break; }
        } else if (rec.phase === "prepared" && rec.localBlock.length === 0) {
          out.resumePending.push({ runId, generation, record: rec });
        }
      }
      if (stop) break;
    }
    return out;
  }

  // ── #4007 slice B M6-V: guarded replay of a frozen open held record (production-dark) ──

  /** The frozen attempt this replay is about: the completing source when the record names one, else the single present
   *  clone of the record's branch. Undefined when no usable binding exists. */
  private async terminalReplayCurrent(record: RecoveryRecord, barePath: string, git: TerminalReplayGit,
    signal: AbortSignal): Promise<{ attemptId: string; clonePath: string; identity: string } | undefined> {
    let clonePath: string | undefined, attemptId: string | undefined;
    const source = record.completionSource;
    if (source?.clonePath !== undefined && source.attemptId !== undefined) {
      clonePath = source.clonePath; attemptId = source.attemptId;
    } else {
      const inv = await git.readInventoryCloneHeads!(barePath, record.runId, { cloneIdentity: true });
      if (inv.kind !== "verified") return undefined;
      const mine = inv.clones.filter(c => c.branch === record.branch);
      if (mine.length !== 1) return undefined;
      const attr = await git.readTerminalAttribution!(barePath, record.runId, { signal, deadline: Date.now() + 30_000 });
      if (attr.kind !== "verified") return undefined;
      const hits = attr.attempts.filter(a => a.clonePath === mine[0]!.clonePath);
      if (hits.length !== 1) return undefined;
      clonePath = hits[0]!.clonePath; attemptId = hits[0]!.attemptId;
    }
    try {
      const st = await fs.lstat(clonePath);
      if (!st.isDirectory() || st.isSymbolicLink()) return undefined;
      return { attemptId, clonePath, identity: `${st.dev}:${st.ino}` };
    } catch { return undefined; }
  }

  /** Bounded measure of the frozen clone's uncommitted bytes for a `cold_dirty` extent; undefined when unmeasurable. */
  private async terminalReplayDirtyExtents(clonePath: string, git: TerminalReplayGit): Promise<{ files: number; bytes: number } | undefined> {
    const lines = await git.worktreeStatus!(clonePath);
    if (lines === null || lines.length > 4096) return undefined;
    let bytes = 0;
    for (const line of lines) {
      const rel = line.slice(3);
      if (line.length < 4 || rel.startsWith("\"") || rel.includes(" -> ") || rel.split("/").some(s => s === ".." || s === "")) return undefined;
      try {
        const st = await fs.lstat(path.join(clonePath, rel));
        if (st.isDirectory()) return undefined;
        bytes += st.size;
      } catch (error) {
        if ((error as NodeJS.ErrnoException).code !== "ENOENT") return undefined;
      }
    }
    return Number.isSafeInteger(bytes) ? { files: lines.length, bytes } : undefined;
  }

  /** The newest tip this worker durably recorded for an earlier generation of the run; "unknown" refuses. */
  private async terminalReplayPriorTip(runId: string, generation: number,
    store: TerminalOperationStore): Promise<{ tip?: string } | "unknown"> {
    if (generation > 65) return "unknown";
    let tip: string | undefined;
    for (let g = 1; g < generation; g++) {
      const res = await store.read(runId, g);
      if (res.kind === "absent") continue;
      if (res.kind !== "ok") return "unknown";
      const rec = res.record;
      const final = rec.invocations.some(i => i.outcome === "published" || i.outcome === "recorded");
      if (final && rec.tip) tip = rec.tip;
      else if (rec.invocations.length > 0) return "unknown";
    }
    return { tip };
  }

  /**
   * One terminal preservation operation for a frozen OPEN guarded hold, run inside the inventory source boundary
   * (`prove` is that boundary's proof). It never reopens a hold and never captures new work: the frozen sourceSha is
   * the tip, the universe must be exactly the frozen attempt with every root reachable from it, and the only abandoned
   * extent is the frozen clone's measurable uncommitted bytes.
   */
  private async runGuardedTerminalPreservation(record: RecoveryRecord, input: { barePath: string; signal?: AbortSignal },
    ctx: { failOrigin?: string; prove: () => Promise<boolean> }): Promise<TerminalOperationResult> {
    const kept = (reason: string): TerminalOperationResult => ({ outcome: "kept", reason });
    if (!this.terminalPreservationEnabled()) return kept("disabled");
    const { runId, generation, heldPolicy: policy, exactHoldBinding: binding, coverageContext } = record;
    const git = this.git as TerminalReplayGit;
    const client = this.client as RecoveryArchiveClient & { publishTerminalPreservation?: WorkerClient["publishTerminalPreservation"] };
    if (generation === undefined || !policy || !binding || !coverageContext || !client.publishTerminalPreservation ||
        !client.getExactRecoveryHold || !git.listRunBares || !git.readInventoryCloneHeads || !git.readTerminalAttribution ||
        !git.readTerminalCloneLocalRefs || !git.commitTreeOid || !git.worktreeStatus || !git.ancestry) return kept("seams_unavailable");
    const signal = input.signal ?? new AbortController().signal;
    const barePath = input.barePath;
    let workerId: string;
    try {
      const exact = await this.recoveryRPC(() => client.getExactRecoveryHold!(runId, generation, binding, maintenanceSignal(input.signal)));
      if (!exact || exact.run_id !== runId || exact.generation !== generation || exact.hold_id !== binding.holdId ||
          exact.repo_id !== binding.repoId || exact.inventory_guarded !== true || exact.state !== "open" ||
          typeof exact.original_worker_id !== "string" || exact.original_worker_id.length === 0) return kept("hold_unproved");
      workerId = exact.original_worker_id;
    } catch { MaintenanceBudget.current()?.check(); return kept("hold_unproved"); }
    const current0 = await this.terminalReplayCurrent(record, barePath, git, signal).catch(() => undefined);
    if (!current0) return kept("universe_current_missing");
    const store = this.terminalOperationStore();
    const prior = await this.terminalReplayPriorTip(runId, generation, store);
    if (prior === "unknown") return kept("prior_tip_unknown");
    const existing = await store.read(runId, generation);
    const mode = existing.kind === "ok" && existing.record.phase === "prepared" ? "resume" : "initial";
    const boundary = { open: true };
    let proved: Extract<TerminalUniverse, { kind: "proved" }> | undefined;
    const pinned = git as HeldGit & TerminalDigestGit;
    const deps: TerminalOperationDeps = {
      enabled: () => this.terminalPreservationEnabled(),
      store,
      owner: this.terminalOperationOwner(runId, generation),
      failureFirst: () => policy.blocked ? "secret_remediation_pending"
        : ctx.failOrigin === "push_secret_blocked" || ctx.failOrigin === "worker_residue_blocked" ? ctx.failOrigin
        : residueQuarantine() !== undefined ? "residue_quarantine" : undefined,
      universe: async () => {
        proved = undefined;
        const current = await this.terminalReplayCurrent(record, barePath, git, signal).catch(() => undefined);
        if (!current) return { kind: "unproved", reason: "current_missing" };
        const universe = await readTerminalSourceUniverse({ git: git as unknown as Parameters<typeof readTerminalSourceUniverse>[0]["git"], recovery: this, runId, current, signal, deadline: Date.now() + 30_000 });
        if (universe.kind !== "proved") return universe;
        if (universe.sources.length !== 1 || universe.sources[0]!.attemptId !== current.attemptId) {
          return { kind: "unproved", reason: "non_current_clone_present" };
        }
        for (const root of universe.roots) {
          if (root.commit !== record.sourceSha && await ownedRecoveryIO(() => git.ancestry!(barePath, root.commit, record.sourceSha)) !== "ancestor") {
            // G10: a root the frozen tip does not contain would be left out of the pack.
            return { kind: "unproved", reason: "g10_unreachable_root" };
          }
        }
        proved = universe;
        return universe;
      },
      capture: async onPhase => {
        const universe = proved;
        if (!universe) return { kind: "refused", reason: "universe_unavailable" };
        const source = universe.sources[0]!;
        const roots: TerminalManifest["roots"] = [];
        for (const root of universe.roots) {
          const tree = await git.commitTreeOid!(barePath, root.commit);
          if (!tree) return { kind: "refused", reason: "tree_unreadable" };
          roots.push({ source_id: source.sourceId, attempt_id: source.attemptId, commit: root.commit, tree });
        }
        const refs = { cloneRef: `clone:${path.basename(source.clonePath)}@${source.head}`, bareRef: `bare:${path.basename(barePath)}@${record.sourceSha}` };
        await onPhase("capturing", refs);
        const extents = await this.terminalReplayDirtyExtents(source.clonePath, git);
        if (!extents) return { kind: "refused", reason: "dirty_unmeasurable" };
        await onPhase("captured", { ...refs, commit: source.head });
        return { kind: "ok", base: record.sourceSha, extraRoots: [], manifest: {
          run_id: runId, generation, worker_id: workerId, roots,
          abandoned: extents.files > 0 ? [{ class: "cold_dirty", source_id: source.sourceId, extents }] : [],
        } };
      },
      aggregate: async ({ base, extraRoots }) => extraRoots.length === 0 ? { tip: base } : { refused: "extra_roots" },
      prepare: async (range, expectDigests, tip) => {
        if (tip !== record.sourceSha) return { reason: "tip_mismatch" };
        if (!pinned.resolveCheckpointRange || !pinned.secretScanCheckpointRange || !pinned.ancestry ||
            !pinned.rangeTouchesWorkflows || !pinned.changedFilesNoRenames || !pinned.checkpointPack) return { reason: "preparation_unavailable" };
        try {
          // PRD 4416 M2: the pack's range is searched for the run's secret variable values, or not packed at all.
          const packNeedles = await this.packNeedles(record.runId, input.signal);
          return await prepareFrozenHeldPinned({
            git: pinned, barePath, branch: record.branch, sourceSha: record.sourceSha, policy, deadlineMs: 30_000,
            ...packNeedles,
            literals: [], perCommitCi: true, ciTarget: coverageContext.defaultIdentity.sha, expectDigests,
            remediationHold: async () => !await this.restrictionsAllowCapturedC(record),
          }, range);
        } catch { MaintenanceBudget.current()?.check(); return { reason: "preparation_failed" }; }
      },
      coverage: (universe, manifest, snapshot) => checkManifestCoverage(universe, manifest, { currentFlight: false, ...(snapshot ? { snapshot } : {}) }),
      recheck: async () => {
        if (!await ctx.prove()) return "boundary_unproved";
        if (!await this.restrictionsAllowCapturedC(record)) return "restrictions";
        const latest = await this.readLatest(record);
        if (latest.kind !== "ok" || latest.record.heldPolicy?.blocked !== false) return "secret_remediation_pending";
        return residueQuarantine() !== undefined ? "residue_quarantine" : undefined;
      },
      boundaryValid: () => boundary.open && !input.signal?.aborted,
      send: (req, sendSignal) => client.publishTerminalPreservation!(runId, req, sendSignal),
      now: () => this.now(),
    };
    try {
      return await runTerminalOperation(deps, {
        runId, workerId, generation, authorityClass: "open_guarded_hold", clonePath: current0.clonePath,
        ...(prior.tip !== undefined ? { priorTip: prior.tip } : {}), mode, signal: input.signal,
      });
    } finally { boundary.open = false; }
  }

  private readonly onForgetJournalLockedForTest: RecoveryCoordinatorOptions["onForgetJournalLockedForTest"];
  private readonly onOperatorDisposeStepForTest: RecoveryCoordinatorOptions["onOperatorDisposeStepForTest"];
  private readonly operatorSourceEvidence: RecoveryCoordinatorOptions["operatorSourceEvidence"];
  private readonly withInventorySourceBoundary: RecoveryCoordinatorOptions["withInventorySourceBoundary"];
  private readonly withCompletionSourceBoundary: RecoveryCoordinatorOptions["withCompletionSourceBoundary"];
  private readonly onCompletionSourceForgotten: RecoveryCoordinatorOptions["onCompletionSourceForgotten"];
  private readonly completionBinderPending: RecoveryCoordinatorOptions["completionBinderPending"];
  private readonly publicationOps: PublicationFsOps;
  private readonly onCompletionGenerationForgotten: RecoveryCoordinatorOptions["onCompletionGenerationForgotten"];
  private readonly isExecuting: (runId: string) => boolean;
  private bootOwed: Awaited<ReturnType<NonNullable<RecoveryBundleProducer["discoverOwedCandidates"]>>> = [];
  private readonly terminalRecordProtection: RecoveryCoordinatorOptions["terminalRecordProtection"];
  private readonly scanNeedlesFor: RecoveryCoordinatorOptions["scanNeedlesFor"];
  private readonly pendingGenerationReport: RecoveryCoordinatorOptions["pendingGenerationReport"];
  private readonly unjournaledSelectionHeld: RecoveryCoordinatorOptions["unjournaledSelectionHeld"];
  private readonly onAuthoritativeGenerationReleased: RecoveryCoordinatorOptions["onAuthoritativeGenerationReleased"];
  private readonly withTerminalSourceBoundary: RecoveryCoordinatorOptions["withTerminalSourceBoundary"];
  private readonly writerExclusion: RecoveryCoordinatorOptions["writerExclusion"];
  private readonly terminalSettlementConfirmed: RecoveryCoordinatorOptions["terminalSettlementConfirmed"];
  private readonly maintenance: RecoveryMaintenance | undefined;
  private readonly client: RecoveryArchiveClient;
  private readonly git: RecoveryBundleProducer;
  private readonly log: Logger;
  private readonly recoveryRoot: string;
  private readonly now: () => number;
  private readonly key: Buffer | undefined;
  readonly enabled: boolean;
  private readonly liveMaxPerPass: number;
  private readonly liveBackoffBaseMs: number;
  private readonly liveBackoffCapMs: number;
  private readonly livePinSettleMs: number;
  private readonly testHooks: RecoveryCoordinatorOptions["testHooks"];
  private readonly unadoptedSettleRetryDelaysMs: readonly number[];
  /** In-flight passes (the boot sweep, a live pass): {@link resumeLive} is a no-op while non-empty. */
  private readonly passes = new Set<Promise<void>>();
  private readonly passShutdown = new AbortController();
  private readonly passSignal = new AsyncLocalStorage<AbortSignal>();
  // Attempt/pass-local only: an unknown read or failed write gets no observer retry lane.
  private readonly bindinglessObservations = new AsyncLocalStorage<Map<string, "legacy" | "unknown">>();
  /** The earliest time the next live pass may run (the coordinator's `now()` clock). */
  private nextPassAt = 0;
  /** issue #2213: the quarantine skip of a live pass is logged once. */
  private loggedQuarantineSkip = false;
  /** Consecutive live passes that ended with a transient failure (drives the backoff). */
  private transientPasses = 0;
  /** Set by any 401: a live pass runs only for a heartbeat sent after it. */
  private credentialBlockedAt: number | undefined;
  private readonly lastAttemptAt = new Map<string, number>();
  /** Automatic saved-FINAL retries remain eligible indefinitely, paced independently of peers.
   * Process-local only: restart permits one fresh attempt. Counts saturate at the delay cap. */
  private readonly finalRetry = new Map<string, { identity: string; failures: number; nextAt: number }>();
  /** Latest transition per fixed retainFinal predicate; bounded to four entries per capture. */
  private readonly finalRefusalLogged = new Map<string, { identity: string; transitions: Map<string, string> }>();

  private finalRetryIdentity(record: RecoveryRecord): string | undefined {
    return record.inventoryGuarded && record.finalRequest && !record.finalAcknowledged && !record.completionReceipt
      ? canonicalJson([record.runId, record.generation, record.captureId, record.serverCaptureId, record.finalRequest])
      : undefined;
  }

  private finalRetryReady(record: RecoveryRecord): boolean {
    const identity = this.finalRetryIdentity(record);
    const retry = this.finalRetry.get(record.captureId);
    if (retry && retry.identity !== identity) this.finalRetry.delete(record.captureId);
    if (this.finalRefusalLogged.get(record.captureId)?.identity !== identity) this.finalRefusalLogged.delete(record.captureId);
    return !identity || retry?.identity !== identity || retry.nextAt <= this.now();
  }

  private pruneFinalRetries(records: RecoveryRecord[]): void {
    const seen = new Set(records.map(record => record.captureId));
    for (const record of records) this.finalRetryReady(record);
    for (const id of this.finalRetry.keys()) if (!seen.has(id)) this.finalRetry.delete(id);
    for (const id of this.finalRefusalLogged.keys()) if (!seen.has(id)) this.finalRefusalLogged.delete(id);
  }

  private async retainFinal(record: RecoveryRecord, reason: "final_retry_refused" | "final_retry_unknown" | "inventory_hold_settled" | "credential_rejected", err?: unknown, persist = true): Promise<void> {
    const identity = this.finalRetryIdentity(record);
    if (!identity || residueQuarantine() !== undefined) return;
    const current = persist ? await this.writeExistingRecord(record, cur =>
      this.finalRetryIdentity(cur) === identity && cur.reason !== reason && !["inventory_snapshot_changed", "inventory_quiescence_breach"].includes(cur.reason ?? "")
        && !INVENTORY_RECONCILE_ATTENTION_REASONS.has(cur.reason ?? "")
        ? { ...cur, reason } : undefined) : await this.requireRecord(record);
    if (this.finalRetryIdentity(current) !== identity) return;
    // Only known protocol reasons can enter diagnostics; RequestError text/body is untrusted.
    const known = new Set(["not_authorized", "ambiguous_generation", "capture_not_found", "not_available",
      "manifest_conflict", "bad_request", "oversize", "integrity", "quota", "busy", "internal"]);
    const parsed = err instanceof RequestError ? errorReason(err) : undefined;
    const code = parsed && known.has(parsed) ? parsed : "unknown";
    const status = err instanceof RequestError && Number.isInteger(err.status) && err.status >= 100 && err.status <= 599
      ? err.status : undefined;
    const transition = canonicalJson([reason, code, status]);
    const prior = this.finalRefusalLogged.get(record.captureId);
    const transitions = prior?.identity === identity ? prior.transitions : new Map<string, string>();
    if (transitions.get(reason) === transition || (err === undefined && transitions.has(reason))) return;
    transitions.set(reason, transition);
    this.finalRefusalLogged.set(record.captureId, { identity, transitions });
    this.log.warn("recovery: FINAL retry retained", {
      run_id: current.runId.slice(0, 160), generation: current.generation,
      capture_id: current.captureId.slice(0, 160),
      ...(current.exactHoldBinding ? { hold_id: current.exactHoldBinding.holdId } : {}),
      reason: code, refusal_code: status ?? "unknown", refusing_predicate: reason,
      disposition: current.holdSettlement?.state ?? "unknown",
    });
  }

  private async paceFinalRetry(record: RecoveryRecord, outcome: RecoveryOutcome | void): Promise<void> {
    if (residueQuarantine() !== undefined || !outcome?.reason ||
        (!["upload_transient", "storage_quota_exceeded", "final_retry_refused", "final_retry_unknown",
          "stale_ownership", "upload_rejected"].includes(outcome.reason) &&
          !INVENTORY_RECONCILE_ATTENTION_REASONS.has(outcome.reason))) return;
    const latest = await this.readLatest(record);
    if (latest.kind !== "ok" || this.finalRetryIdentity(latest.record) !== this.finalRetryIdentity(record) ||
        !this.finalRetryIdentity(latest.record)) {
      this.finalRetry.delete(record.captureId);
      this.finalRefusalLogged.delete(record.captureId);
      return;
    }
    if (["inventory_snapshot_changed", "inventory_quiescence_breach"].includes(latest.record.reason ?? "")) return;
    if (latest.record.reason === "credential_rejected") return;
    if (latest.record.holdSettlement && !await this.finalHoldAllowsReplay(latest.record, "settled")) return;
    const identity = this.finalRetryIdentity(latest.record)!;
    const previous = this.finalRetry.get(record.captureId);
    const maxFailures = Math.max(1, Math.ceil(Math.log2(this.liveBackoffCapMs / this.liveBackoffBaseMs)));
    const failures = Math.min((previous?.identity === identity ? previous.failures : 0) + 1, maxFailures);
    this.finalRetry.set(record.captureId, { identity, failures,
      nextAt: this.now() + Math.min(this.liveBackoffBaseMs * 2 ** failures, this.liveBackoffCapMs) });
    if (outcome.reason === "final_retry_unknown" && latest.record.reason !== "final_retry_refused" && latest.record.reason !== "final_retry_unknown") {
      await this.retainFinal(latest.record, "final_retry_unknown");
    }
  }
  /** Per-capture exponential backoff of the live archived-pin cleanup (pruned like lastAttemptAt). */
  private readonly pinCleanupBackoff = new Map<string, { failures: number; nextAt: number }>();
  /** One diagnostic per retained ACK; pruned with the live journal snapshot. */
  private readonly pendingReportLogged = new Set<string>();
  /** serverCaptureIds whose redundancy claim got a final answer (expired, or a non-transient retained). */
  private readonly redundancySettled = new Set<string>();
  /** serverCaptureId -> time (ms) its retained all-legacy claim was last dispatched; expired entries are pruned when the next
   *  throttled claim is stamped. */
  private readonly redundancyRetainedDispatchAt = new Map<string, number>();
  /** Last logged re-drive exit per run/generation/capture (bounded; pruned with the live journal snapshot). */
  private readonly redriveExitLogged = new Map<string, { captureId: string; value: string }>();
  // Separate lifetime: a reconstruction context may have no capture to prune yet.
  // Share the bounded logger, without changing exit-channel progress clearing.
  private readonly inventoryDiagnosticLogged = new Map<string, { captureId: string; value: string }>();
  // Diagnostic context only: neither the journal nor recovery authority depends on it.
  private readonly inventoryDiagnosticPath = new AsyncLocalStorage<"boot" | "live">();

  private redriveExitKey(record: Pick<RecoveryRecord, "runId" | "generation" | "captureId">): string {
    return canonicalJson([record.runId, record.generation ?? null, record.captureId]);
  }

  /** One info line per transition and diagnostic channel; diagnostics only, never throws. */
  private noteRedriveExit(path: RedrivePath, record: Pick<RecoveryRecord, "runId" | "generation" | "captureId">, reason: string, field?: string, inventory = false, diagnostic?: { outcome: string; why?: string; cleanupPendingReason?: CleanupPendingReason }): void {
    try {
      const key = this.redriveExitKey(record);
      const logged = inventory ? this.inventoryDiagnosticLogged : this.redriveExitLogged;
      const value = diagnostic ? canonicalJson([reason, field, diagnostic]) : field ? `${reason}:${field}` : reason;
      if (logged.get(key)?.value === value) return;
      logged.delete(key);
      logged.set(key, { captureId: record.captureId, value });
      while (logged.size > REDRIVE_EXIT_LOG_MAX) {
        const oldest = logged.keys().next();
        if (oldest.done) break;
        logged.delete(oldest.value);
      }
      this.log.info(inventory ? "recovery: inventory reconstruction" : "recovery: re-drive exit", {
        path, reason, ...(field ? { field } : {}), ...diagnostic,
        run_id: record.runId, generation: record.generation,
        ...(!inventory || record.captureId ? { capture_id: record.captureId } : {}),
      });
    } catch { /* diagnostics must not change control flow */ }
  }

  private noteInventoryDiagnostic(record: Pick<RecoveryRecord, "runId" | "generation" | "captureId">,
    reason: string, path = this.inventoryDiagnosticPath.getStore()): void {
    if (path) this.noteRedriveExit(path, record, reason, undefined, true);
  }

  private clearRedriveExit(record: RecoveryRecord): void {
    try { this.redriveExitLogged.delete(this.redriveExitKey(record)); } catch { /* diagnostics only */ }
  }

  /** Issue #5162: whether a held unjournaled selection vetoes cleanup of (runId, gen). Only an operation that carries
   *  an {@link ExactCleanupAuthority} for exactly this run and generation sets it aside. */
  private selectionVetoes(runId: string, gen: number, authority?: ExactCleanupAuthority): boolean {
    return this.unjournaledSelectionHeld?.(runId, gen) === true &&
      !(authority !== undefined && authority.runId === runId && authority.generation === gen);
  }

  /** Issue #5162: the dispatch guard handed to a release POST. It re-reads the held selection synchronously at the
   *  transport boundary, after every awaited proof, and throws {@link UnjournaledSelectionVeto} (no POST).
   *  Undefined when no selection hook is wired: the caller then enters no dispatch-guard scope at all. */
  private selectionDispatchGuard(runId: string, gen: number): (() => void) | undefined {
    if (this.unjournaledSelectionHeld === undefined) return undefined;
    return () => { if (this.selectionVetoes(runId, gen)) throw new UnjournaledSelectionVeto(); };
  }

  /** First failing clause of the live-pass candidate filter, in its original short-circuit order. */
  private liveFilterDisqualifier(r: RecoveryRecord, opts: ResumeLiveOptions, credentialsBlocked: boolean): string | undefined {
    if (!isLiveCandidate(r)) return "not_live_candidate";
    if (!this.finalRetryReady(r)) return "final_retry_backoff";
    if (opts.isExecuting(r.runId)) return "executing";
    // Issue #5162: a held selection pends every guarded record (acknowledged or not); the pending report only an acknowledged one.
    if (r.inventoryGuarded && typeof r.generation === "number" &&
        ((r.finalAcknowledged && this.pendingGenerationReport?.(r.runId, r.generation)) || this.selectionVetoes(r.runId, r.generation))) return "pending_generation_report";
    if (credentialsBlocked && !(r.inventoryGuarded && (r.finalAcknowledged || r.completionReceipt))) return "credentials_blocked";
    return undefined;
  }

  /**
   * Run `fn` inside the authority transaction (borrowed when one is already active). Use it ONLY for a
   * capture cycle that can reach a mutating authority hook (cleanupArchivedRecoveryPin,
   * cleanupRecoveryGeneration, deleteRecoveryPin via forgetGeneration): A must be outermost there (A -> C).
   * A cycle whose only hook is assertBareClear (freezeInventory's buildRecoveryCoverage) takes no A.
   *
   * The wait for A ends with the maintenance budget the caller runs under, if any: its signal ends the wait
   * and its remaining time is the explicit deadline. A cycle that uploads (captureCycle / uploadCycle) holds
   * A for the upload because A must precede the capture-cycle lock C that serializes uploads of one record
   * (see captureCycleTails): A cannot be released and retaken beneath C.
   */
  private inAuthority<T>(fn: () => Promise<T>): Promise<T> {
    if (!this.authority) return fn();
    const signal = maintenanceSignal();
    const remaining = MaintenanceBudget.current()?.remainingMs();
    return this.authority.withTransaction(() => fn(), {
      ...(signal ? { signal } : {}),
      ...(remaining === undefined ? {} : { timeoutMs: Math.max(1, remaining) }),
    });
  }

  constructor(opts: RecoveryCoordinatorOptions) {
    this.authority = opts.authority;
    this.terminalPreservationTestOverride = opts.terminalPreservationTestOverride;
    this.onForgetJournalLockedForTest = opts.onForgetJournalLockedForTest;
    this.onOperatorDisposeStepForTest = opts.onOperatorDisposeStepForTest;
    this.operatorSourceEvidence = opts.operatorSourceEvidence;
    this.withTerminalSourceBoundary = opts.withTerminalSourceBoundary;
    this.writerExclusion = opts.writerExclusion;
    this.terminalSettlementConfirmed = opts.terminalSettlementConfirmed;
    // A coordinator built without a recovery root (a token-only unit fixture) has no ledger to
    // place; admission then refuses as an invalid context, exactly as with no token.
    this.maintenance = opts.workerToken && opts.recoveryRoot ? new RecoveryMaintenance({
      root: path.join(opts.recoveryRoot, "..", "recovery-maintenance"), workerToken: opts.workerToken,
    }) : undefined;
    this.withInventorySourceBoundary = opts.withInventorySourceBoundary;
    this.withCompletionSourceBoundary = opts.withCompletionSourceBoundary;
    this.onCompletionSourceForgotten = opts.onCompletionSourceForgotten;
    this.completionBinderPending = opts.completionBinderPending;
    this.publicationOps = opts.publicationOps ?? {
      syncFile: handle => handle.sync(), syncDir: handle => handle.sync(), rename: (from, to) => fs.rename(from, to),
    };
    this.onCompletionGenerationForgotten = opts.onCompletionGenerationForgotten;
    this.isExecuting = opts.isExecuting ?? (() => false);
    this.terminalRecordProtection = opts.terminalRecordProtection;
    this.scanNeedlesFor = opts.scanNeedlesFor;
    this.pendingGenerationReport = opts.pendingGenerationReport;
    this.unjournaledSelectionHeld = opts.unjournaledSelectionHeld;
    this.onAuthoritativeGenerationReleased = opts.onAuthoritativeGenerationReleased;
    this.client = opts.client;
    this.git = opts.git;
    this.log = opts.log;
    this.recoveryRoot = opts.recoveryRoot;
    this.now = opts.now ?? (() => Date.now());
    this.liveMaxPerPass = opts.liveMaxPerPass ?? LIVE_MAX_PER_PASS;
    this.liveBackoffBaseMs = opts.liveBackoffBaseMs ?? LIVE_BACKOFF_BASE_MS;
    this.liveBackoffCapMs = opts.liveBackoffCapMs ?? LIVE_BACKOFF_CAP_MS;
    this.livePinSettleMs = opts.livePinSettleMs ?? LIVE_PIN_SETTLE_MS;
    this.testHooks = opts.testHooks;
    this.unadoptedSettleRetryDelaysMs = opts.unadoptedSettleRetryDelaysMs ?? UNADOPTED_SETTLE_RETRY_DELAYS_MS;
    // The MAC key is DERIVED from the (stable) worker join token, so it re-derives
    // identically on restart. A token-less coordinator is disabled.
    this.key = opts.workerToken
      ? createHmac("sha256", opts.workerToken).update(JOURNAL_KEY_LABEL).digest()
      : undefined;
    this.enabled = this.key !== undefined;
  }

  // ── D1: source pin + authenticated journal ─────────────────────────────────────

  /**
   * Pin H into the authenticated local journal without a forge PAT. Creating a new guarded
   * journal requires a fresh exact open-hold read; unavailable or closed custody refuses
   * creation. Updates to existing journals and legacy pins remain local. Reuses an existing
   * verified source record for the same run and claim generation, or for the same run and
   * source SHA when the legacy input has no generation.
   *
   * Returns the record, or undefined when recovery is disabled or the pin failed (the
   * caller treats undefined as "no capture to drive", never as a release authority).
   */
  async pin(input: PinInput): Promise<RecoveryRecord | undefined> {
    if (!this.enabled || input.kind === "eval_holdout") return undefined;
    if (!(await this.guardedGeneration(input))) return this.pinCycle(input);
    return runCaptureCycle(await this.cycleKey({ ...input, captureId: "" }), "wait", () => this.pinCycle(input));
  }

  private async pinCycle(input: PinInput): Promise<RecoveryRecord | undefined> {
    try {
      // Idempotency key (PRD #1349 M2, D1): a v2 worker always carries claim_generation, so ONE
      // record represents the ONE custody hold this run took at that exact generation. The EARLY
      // generation-evidence pin (the restore point the run starts from) and the later
      // finalization / park-terminal disposition pin then UPDATE the same record — its source
      // advances from the start tip to the committed head as the run progresses, so no orphan
      // base record is left behind for the restart sweep to flag needs_action. A v1 worker (no
      // generation) falls back to (runId, sourceSha) matching, exactly as before.
      const matches =
        input.generation !== undefined
          ? (r: RecoveryRecord): boolean => r.generation === input.generation && !r.coverageDigest && classifyRecoveryOrigin(r.captureId) === "ordinary"
          : (r: RecoveryRecord): boolean => r.sourceSha === input.sourceSha && !r.coverageDigest && classifyRecoveryOrigin(r.captureId) === "ordinary";
      // The unlocked observation only identifies WHICH record this pin updates; every decision and
      // write below is made on a re-read under the journal lock (issue #1995), so a concurrent
      // capture that bundled or uploaded the record meanwhile is never overwritten with a stale view.
      const observed = await this.findRecord(input.runId, matches);
      await this.testHooks?.afterPinObserve?.();
      return await this.withJournalLock(input.runId, async () => {
        let current: RecoveryRecord | null | undefined;
        if (observed) {
          current = await this.readRecord(this.recordPath(observed));
          // Removed (or no longer authenticating) since the observation: never recreate it.
          if (!current) return undefined;
        } else {
          // Creation re-checks under the lock: a concurrent pin may have created the record already.
          current = (await this.listRecords(input.runId)).find(matches);
        }
        if (current) {
          if (!this.newProductionAllowed(current)) return undefined;
          const next = applyPin(current, input);
          if (next === current) return current;
          await this.writeRecordUnlocked(next);
          return next;
        }
        if (!await this.newReconstructionRecords(input.runId, input.generation)) return undefined;
        // No surviving journal is permission to reopen a closed/discarded guarded hold.
        // Inventory-protocol creation requires a fresh exact open hold. An indeterminate
        // read retains the source without manufacturing a new journal.
        if ((await this.guardedGeneration(input)) && !(await this.openInventoryHold(input))) return undefined;
        const record: RecoveryRecord = {
          version: JOURNAL_VERSION,
          runId: input.runId,
          captureId: randomUUID(),
          sourceSha: input.sourceSha,
          attemptedHeadSha: input.attemptedHeadSha,
          kind: input.kind,
          branch: input.branch,
          generation: input.generation,
          inventoryGuarded: input.inventoryGuarded,
          createdAt: this.now(),
          state: "pinned",
          ...(input.finalizationPin === true && input.bareDir && input.defaultBranch
            ? { bareDir: input.bareDir, defaultBranch: input.defaultBranch, finalizationPin: true }
            : {}),
        };
        await this.writeRecordUnlocked(record);
        this.log.info("recovery: pinned source head", {
          run_id: input.runId,
          capture_id: record.captureId,
          finalization_pin: record.finalizationPin === true,
        });
        return record;
      });
    } catch (err) { MaintenanceBudget.current()?.check();
      this.log.warn("recovery: failed to pin source head (source stays protected by the server hold)", {
        run_id: input.runId,
        error: errText(err),
      });
      return undefined;
    }
  }

  /** Snapshot every unresolved root of this run under a generation-wide recovery lock.
   * No retry here: a discovery/proof failure retains pins and stops this snapshot. */
  async freezeInventory(input: {
    context: PositiveOwedCandidateContext; currentSha: string; originalSourceSha?: string;
    defaultBranch: string; settledEvidence?: "publication" | "forge_no_output";
    /** Trusted repo identity from the original claim, never reconstructed from Git. */
    repoId?: string;
    heldPolicy?: FrozenHeldPolicy;
    /** Caller proved the local process reaped; permits freezing before the terminal RPC. */
    locallyQuiescent?: boolean;
    /** Foreground cancellation budget belongs to the flight, including later FINAL work. */
    onCancellationObserved?: () => MaintenanceBudget;
  }): Promise<RecoveryRecord | undefined> {
    const { context } = input;
    if (!this.enabled || context.kind === "eval_holdout") return undefined;
    // No A: the only authority hook this cycle reaches is assertBareClear (buildRecoveryCoverage), a read.
    return this.withCancellationAttempt({ runId: context.runId, generation: context.generation, inventoryGuarded: true } as RecoveryRecord, async () =>
      runCaptureCycle(await this.cycleKey({ runId: context.runId, generation: context.generation, captureId: "", inventoryGuarded: true }), "wait", async () => {
      const existing = await this.newReconstructionRecords(context.runId, context.generation);
      if (!existing || await this.settledInventoryContext(context, existing)) return undefined;
      if (!this.git.enumerateOwedCandidates || !this.git.buildRecoveryCoverage) throw new Error("inventory Git support unavailable");
      const candidates = await ownedRecoveryIO(() => this.git.enumerateOwedCandidates!(context.barePath, context.runId));
      const probe = { runId: context.runId, generation: context.generation } as RecoveryRecord;
      if (!input.locallyQuiescent && !(await this.inactiveInventory(probe))) return undefined;
      if (!(await this.openInventoryHold(probe))) return undefined;
      let exactHoldBinding: RecoveryRecord["exactHoldBinding"];
      if (input.repoId && this.client.getExactRecoveryHold) {
        const response = await this.recoveryRPC(() => this.client.listRecoveryHolds(context.runId, ...this.passSignalArgs()));
        const holds = response.run_id === context.runId && Array.isArray(response.holds)
          ? response.holds.filter(h => h.generation === context.generation && h.inventory_guarded === true) : [];
        if (holds.length === 1 && HELD_PUBLICATION_ID_RE.test(holds[0]!.hold_id) && HELD_PUBLICATION_ID_RE.test(input.repoId)) {
          const binding = { holdId: holds[0]!.hold_id, repoId: input.repoId };
          const exact = await this.recoveryRPC(() => this.client.getExactRecoveryHold!(context.runId, context.generation, binding, ...maintenanceSignalArgs()));
          if (exact && exact.run_id === context.runId && exact.generation === context.generation &&
              exact.hold_id === binding.holdId && exact.repo_id === binding.repoId && exact.inventory_guarded === true) {
            if (exact.run_status === "cancelled" && Number.isSafeInteger(exact.current_claim_generation) &&
                exact.current_claim_generation >= context.generation) MaintenanceBudget.observeCancellation();
            if (exact.state === "released" || exact.state === "discarded") return undefined;
            if (exact.state === "open") exactHoldBinding = binding;
          }
        }
      }
      const freezeRemaining = async (): Promise<RecoveryRecord | undefined> => {
        MaintenanceBudget.current()?.check();
        if (input.settledEvidence === "publication") {
          try {
            const own = await this.recoveryRPC(() => this.client.getRunOwnership!(context.runId, ...this.passSignalArgs()));
            if (own.status === "cancelled" && own.claim_generation === context.generation && own.inventory_guarded === true) MaintenanceBudget.observeCancellation();
            if (own.status !== "completed" || own.claim_generation !== context.generation || own.inventory_guarded !== true) return undefined;
          } catch { MaintenanceBudget.current()?.check(); return undefined; }
        }
        if (!validInventoryContext(context, context.runId) ||
            candidates.some(c => !/^[0-9a-f]{40}$/.test(c.sha) || !c.contexts.length ||
              c.contexts.some(producer => !validInventoryContext(producer, context.runId, context.barePath)))) {
          throw new Error("inventory producer context malformed");
        }
        const roots = snapshotRoots(candidates);
        const originalSourceSha = input.originalSourceSha ?? input.currentSha;
        const aggregateRoots = [...new Set([...roots.map(r => r.sha), originalSourceSha])].sort();
        let sourceSha: string, digest: string;
        if (!roots.length && input.settledEvidence) {
          digest = EMPTY_INVENTORY_DIGEST;
          sourceSha = input.currentSha;
        } else {
          const coverage = await ownedRecoveryIO(() => this.git.buildRecoveryCoverage!(context.barePath, context, aggregateRoots,
            input.currentSha, { reuseCoveredCurrent: "if-covered" }));
          sourceSha = coverage.sha;
          digest = coverage.fingerprint;
        }
        return this.withJournalLock(context.runId, async () => {
          const records = await this.newReconstructionRecords(context.runId, context.generation);
          if (!records) return undefined;
          const matches = records.filter(r => r.generation === context.generation && r.inventoryGuarded &&
            r.coverageDigest === digest && r.sourceSha === sourceSha &&
            r.inventoryCurrentSha === input.currentSha && r.originalSourceSha === originalSourceSha &&
            canonicalJson(r.coverageContext) === canonicalJson(context) &&
            canonicalJson(r.originalRoots) === canonicalJson(roots));
          let matching = matches.find(r => !isReplaceableInventoryRecord(r));
          if (!matching) {
            const invalidated = matches.find(isReplaceableInventoryRecord);
            // Clone/journal heads are not part of the fingerprint. A persistent
            // uncovered head must retain this identity, not create one upload per pass.
            if (invalidated && await this.frozenSourceAncestry(invalidated, candidates) !== "verified") matching = invalidated;
          }
          if (matching) {
            this.noteInventoryDiagnostic(matching, matching.reason === "inventory_snapshot_changed" || matching.reason === "inventory_quiescence_breach"
              ? "invalidated_snapshot_reused" : "matching_snapshot_reused");
            if (exactHoldBinding && !matching.exactHoldBinding) {
              const bound = { ...matching, exactHoldBinding };
              await this.writeRecordUnlocked(bound);
              return bound;
            }
            return matching;
          }
          const pending = records.find(r => r.generation === context.generation && r.inventoryGuarded &&
            r.finalRequest && !r.finalAcknowledged);
          if (pending) {
            this.noteInventoryDiagnostic(pending, "pending_final");
            this.log.warn("recovery: inventory_quiescence_breach; pending identity retained", {
              run_id: context.runId, generation: context.generation,
            });
            return undefined;
          }
          const record: RecoveryRecord = {
            version: JOURNAL_VERSION, runId: context.runId, captureId: randomUUID(),
            generation: context.generation, inventoryGuarded: true, sourceSha,
            originalSourceSha, originalRoots: roots, inventoryCurrentSha: input.currentSha,
            coverageDigest: digest, coverageContext: context,
            ...(exactHoldBinding ? { exactHoldBinding } : {}),
            ...(input.heldPolicy && validFrozenHeldPolicy(input.heldPolicy, context) ? { heldPolicy: input.heldPolicy } : {}),
            branch: context.branch, kind: context.kind, createdAt: this.now(), state: "pinned",
            bareDir: path.basename(context.barePath), defaultBranch: input.defaultBranch,
            finalizationPin: true,
            ...(!roots.length && input.settledEvidence ? {
              finalRequest: { disposition: { kind: "settled" as const, coverage_digest: digest }, evidence: input.settledEvidence },
            } : {}),
          };
          await this.writeRecordUnlocked(record);
          this.noteInventoryDiagnostic(record, "snapshot_created");
          return record;
        });
      };
      return freezeRemaining();
    }), undefined, input.onCancellationObserved);
  }

  /**
   * issue #1924: settle the EMPTY guarded hold of a generation that adopted no source. A guarded
   * claim that parked or failed before its clone has no bare, record or pin, so no inventory
   * freeze ever reaches it, and the api keeps a guarded hold open until a final disposition: it
   * would count toward the owner's hold limit and block worker deletion forever. This sends the
   * `settled` final release (empty-inventory digest, `forge_no_output`) for that EXACT generation.
   *
   * Fail closed: the release goes out only when "nothing adopted" is positively proven locally:
   * no journal record (authenticated read) for the generation; the claim repo's bare is either
   * absent (ENOENT) or verified to hold no owed candidate of this run and no retained clone of
   * it. Any unreadable, unknown or non-empty answer keeps the hold. The caller must have sent the
   * park/failure report first: the api refuses the release until the generation has ended. A
   * refusal or transport failure is retried a bounded number of times (the retry delays), and a
   * replay after a lost ACK is an idempotent echo. Never throws.
   */
  async settleUnadoptedGuardedGeneration(input: {
    runId: string; generation: number; barePath: string; signal?: AbortSignal;
  }): Promise<"settled" | "retained"> {
    // issue #2213: this release is the ADR-2213 "pre-clone park's hold release, where no source
    // exists" exemption: it is sent only after a positive local proof that the generation adopted
    // no source (no record, no owed candidate, no clone), so a latched worker loses nothing by it
    // and refusing it would strand the hold. It stays ungated on purpose.
    const { runId, generation, barePath } = input;
    if (!this.enabled || !Number.isSafeInteger(generation) || generation <= 0 ||
        !this.client.hasFeature?.("recovery_inventory_v1")) return "retained";
    try {
      if ((await this.checkedRecords(runId)).some(r => r.generation === generation)) return "retained";
      let bareExists = true;
      try { await fs.lstat(barePath); }
      catch (err) { MaintenanceBudget.current()?.check();
        if ((err as NodeJS.ErrnoException).code !== "ENOENT") return "retained";
        bareExists = false;
      }
      if (bareExists) {
        if (!this.git.resolveRecoveryBareDir || !this.git.enumerateOwedCandidates || !this.git.readInventoryCloneHeads ||
            await ownedRecoveryIO(() => this.git.resolveRecoveryBareDir!(path.basename(barePath))) !== barePath) return "retained";
        const owed = await ownedRecoveryIO(() => this.git.enumerateOwedCandidates!(barePath, runId));
        if (owed.some(c => c.contexts.some(x => x.runId === runId))) return "retained";
        const clones = await ownedRecoveryIO(() => this.git.readInventoryCloneHeads!(barePath, runId));
        if (clones.kind !== "verified" || clones.clones.length > 0 || clones.heads.length > 0) return "retained";
        // issue #3644 3.9: a generation at or below a retained restore predecessor's is never "unadopted": its source is the
        // opaque predecessor, so the hold stays.
        if (restorePredecessorHolds(clones, generation)) return "retained";
      }
    } catch (err) { MaintenanceBudget.current()?.check();
      this.log.warn("recovery: unadopted-generation proof unavailable; custody retained", { run_id: runId, generation, error: errText(err) });
      return "retained";
    }
    for (let attempt = 0; ; attempt++) {
      // Issue #5162: a held unjournaled selection keeps the hold; rechecked every iteration, before the awaited hold read.
      if (this.selectionVetoes(runId, generation)) return "retained";
      try {
        const open = (await this.guardedHolds(runId)).filter(h => h.generation === generation);
        if (open.length === 0) return "settled"; // already closed (a replayed or concurrent settle)
        if (open.length !== 1) return "retained";
        const guard = this.selectionDispatchGuard(runId, generation);
        const release = () => (MaintenanceBudget.current() ? this.client.releaseRecoveryCustody(runId, generation, "forge_no_output",
          { kind: "settled", coverage_digest: EMPTY_INVENTORY_DIGEST }, MaintenanceBudget.current()!.signal) : this.client.releaseRecoveryCustody(runId, generation, "forge_no_output",
          { kind: "settled", coverage_digest: EMPTY_INVENTORY_DIGEST }));
        const ack = await this.recoveryRPC(() => guard ? withReleaseDispatchGuard(guard, release) : release());
        if (ack.run_id === runId && ack.generation === generation && ack.released === true &&
            ack.holds_released === 1 && !ack.retained) return "settled";
        this.log.warn("recovery: unadopted-generation release not confirmed; custody retained", { run_id: runId, generation });
        return "retained";
      } catch (err) { MaintenanceBudget.current()?.check();
        // issue #4158: a definite custody refusal (no POST) ends in `retained` with no retry.
        if (err instanceof CustodyFenceRefusal) {
          this.log.warn("recovery: unadopted-generation release fenced by custody; custody retained", { run_id: runId, generation });
          return "retained";
        }
        // Issue #5162: a selection veto sent no POST; retained with no retry.
        if (err instanceof UnjournaledSelectionVeto) {
          this.log.warn("recovery: unadopted-generation release vetoed by a held unjournaled selection; custody retained", { run_id: runId, generation });
          return "retained";
        }
        const delay = this.unadoptedSettleRetryDelaysMs[attempt];
        if (delay === undefined || input.signal?.aborted) {
          this.log.warn("recovery: unadopted-generation release failed; custody retained", { run_id: runId, generation, error: errText(err) });
          return "retained";
        }
        const budget = MaintenanceBudget.current();
        budget?.check();
        const signals = [MaintenanceBudget.signal(), input.signal].filter((s): s is AbortSignal => s !== undefined);
        const signal = signals.length ? AbortSignal.any(signals) : undefined;
        await retryDelay(Math.min(delay, budget?.remainingMs() ?? delay), undefined, { signal, ref: false });
        MaintenanceBudget.current()?.check();
      }
    }
  }

  private async inactiveInventory(record: RecoveryRecord): Promise<boolean> {
    return (await this.inactiveInventoryDisqualifier(record)) === undefined;
  }

  /** The first reason the run is not provably inactive, or undefined when it is. Throws exactly as
   *  `inactiveInventory` always has; the field is a fixed code for the re-drive exit diagnostic. */
  private async inactiveInventoryDisqualifier(record: RecoveryRecord): Promise<InactiveField | undefined> {
    const generation = record.generation;
    if (this.isExecuting(record.runId) && !this.predecessorExecutionExempt(record)) {
      // Inside a predecessor scope that is no longer live this is lost authority, not an ordinary "the run executes".
      this.assertPredecessorAuthority();
      return "executing";
    }
    if (!this.client.hasFeature?.("recovery_inventory_v1")) return "inventory_feature";
    if (!this.client.getRunOwnership) return "ownership_unsupported";
    if (typeof generation !== "number" || !Number.isSafeInteger(generation) || generation <= 0) return "generation";
    let own;
    try { own = await this.recoveryRPC(() => this.client.getRunOwnership!(record.runId, ...this.passSignalArgs())); }
    catch (err) { MaintenanceBudget.current()?.check();
      this.rethrowPredecessorAuthority(err);
      if (!isRunOwnershipLost(err, record.runId)) return "ownership_lookup_failed";
      // A MAC-authenticated immutable FINAL may only replay; new work needs the exact open hold.
      return (!!(record.inventoryGuarded && record.finalRequest) || await this.openInventoryHold(record))
        ? undefined : "ownership_lost_no_hold";
    }
    if (!Number.isSafeInteger(own.claim_generation) || own.claim_generation! < generation) return "claim_generation";
    if (own.status === "cancelled" && own.inventory_guarded === true) {
      MaintenanceBudget.observeCancellation();
    }
    // A later claim ends this exact generation, even while the successor is active or unguarded.
    // The MAC-covered original guard and exact hold checks remain the custody authority.
    if (own.claim_generation! > generation) return undefined;
    if (own.inventory_guarded !== true) return "inventory_guarded";
    return ["completed", "failed", "cancelled", "paused", "recovery_wait", "limit_wait"].includes(own.status)
      ? undefined : "status";
  }

  /** The run's open guarded holds, strictly validated: only a boolean false flag may exclude a hold, so a
   *  missing or non-boolean flag, a bad generation or a foreign run throws instead of reading as "no
   *  guarded hold". Callers use it where absence would release or unprotect custody. */
  private async guardedHolds(runId: string): Promise<Array<{ generation: number }>> {
    const response = await this.recoveryRPC(() => this.client.listRecoveryHolds(runId, ...this.passSignalArgs()));
    if (!response || response.run_id !== runId || !Array.isArray(response.holds)) throw new Error("malformed recovery holds response");
    const out: Array<{ generation: number }> = [];
    for (const h of response.holds as unknown[]) {
      const hold = h as { inventory_guarded?: unknown; generation?: unknown } | null;
      if (typeof hold !== "object" || hold === null || typeof hold.inventory_guarded !== "boolean") throw new Error("malformed recovery hold flag");
      if (hold.inventory_guarded === false) continue;
      if (typeof hold.generation !== "number" || !Number.isSafeInteger(hold.generation) || hold.generation <= 0) throw new Error("malformed guarded hold generation");
      out.push({ generation: hold.generation });
    }
    return out;
  }

  /** One read per boundary, no retries. Unknown evidence retains all sources and blocks writes.
   * A validated closed hold is settled, never a release ACK or local cleanup permission. */
  async heldOperationState(record: RecoveryRecord, signal?: AbortSignal, observeOnly = false): Promise<"open" | "settled" | "unknown"> {
    const replay = this.operatorReplay.getStore();
    if (replay && !observeOnly) return this.operatorHeldState(record, replay);
    if (!this.bindinglessObservations.getStore() || !MaintenanceBudget.isAttempt(`${record.runId}:${record.generation}`)) {
      return this.withCancellationAttempt(record, () => this.heldOperationState(record, signal, observeOnly));
    }
    try {
      const current = await this.requireRecord(record);
      if (current.holdSettlement) return "settled";
      const bindingless = !current.exactHoldBinding;
      const identity = settlementIdentity(current);
      let exact: RecoveryExactHold | undefined;
      if (bindingless) {
        if (current.inventoryGuarded && Number.isSafeInteger(current.generation) && current.generation! > 0 &&
            this.client.getBindinglessRecoveryHold) {
          const observations = this.bindinglessObservations.getStore()!;
          const key = canonicalJson([current.runId, current.generation]);
          if (!observations.has(key)) {
            // Mark before dispatch: exceptions and write refusals cannot add attempts.
            observations.set(key, "unknown");
            try {
              exact = await this.recoveryRPC(() => this.client.getBindinglessRecoveryHold!(
                current.runId, current.generation!, maintenanceSignal(signal)));
            } catch (err) {
              MaintenanceBudget.current()?.check();
              this.rethrowPredecessorAuthority(err);
              observations.set(key, "legacy");
            }
            if (exact && (exact.run_id !== current.runId || exact.generation !== current.generation ||
                exact.inventory_guarded !== true)) exact = undefined;
            if (exact?.run_status === "cancelled" && Number.isSafeInteger(exact.current_claim_generation) &&
                exact.current_claim_generation >= current.generation!) MaintenanceBudget.observeCancellation();
            if (!exact || exact.state === "open") observations.set(key, "legacy");
          }
          if (!exact && observations.get(key) === "unknown") return "unknown";
        }
        // Open/unknown observations never backfill binding or publication policy.
        if (!exact || exact.state === "open") return !observeOnly && await this.openInventoryHold(current) ? "open" : "unknown";
      } else {
        exact = await this.recoveryRPC(() => this.client.getExactRecoveryHold?.(current.runId, current.generation!,
          current.exactHoldBinding!, maintenanceSignal(signal)));
      }
      if (!exact || exact.run_id !== current.runId || exact.generation !== current.generation ||
          (current.exactHoldBinding && (exact.hold_id !== current.exactHoldBinding.holdId ||
            exact.repo_id !== current.exactHoldBinding.repoId)) ||
          exact.inventory_guarded !== true) return "unknown";
      if (exact.run_status === "cancelled" && Number.isSafeInteger(exact.current_claim_generation) &&
          exact.current_claim_generation >= current.generation!) {
        MaintenanceBudget.observeCancellation();
      }
      if (exact.state === "open") return "open";
      if (exact.state !== "released" && exact.state !== "discarded") return "unknown";
      const settlement = exact;
      // coerceRecord accepts only canonical lowercase IDs; persisting any other form would make the journal unreadable.
      if (!HELD_PUBLICATION_ID_RE.test(settlement.hold_id) || !HELD_PUBLICATION_ID_RE.test(settlement.repo_id)) return "unknown";
      const binding = current.exactHoldBinding ?? { holdId: settlement.hold_id, repoId: settlement.repo_id };
      await this.writeExistingRecord(current, cur =>
        settlementIdentity(cur) === identity && !cur.holdSettlement &&
          canonicalJson(cur.exactHoldBinding) === canonicalJson(current.exactHoldBinding)
          ? { ...cur, exactHoldBinding: binding, holdSettlement: settlement } : undefined);
      const durable = await this.requireRecord(current);
      return settlementIdentity(durable) === identity &&
        canonicalJson(durable.exactHoldBinding) === canonicalJson(binding) &&
        canonicalJson(durable.holdSettlement) === canonicalJson(settlement) ? "settled" : "unknown";
    } catch (err) { MaintenanceBudget.current()?.check(); this.rethrowPredecessorAuthority(err); return "unknown"; }
  }

  /**
   * {@link heldOperationState} for an operator replay: the same exact read and the same validation (there is no
   * bindingless branch), but nothing is ever written. A persisted settlement stands as it is; otherwise the
   * observation must equal the one the operator confirmed (`scope.verified`) and is kept in memory only.
   * Never returns "open": every other outcome is "unknown" with the named refusal recorded in the scope.
   */
  private async operatorHeldState(record: RecoveryRecord, scope: OperatorReplayScope): Promise<"settled" | "unknown"> {
    const unknown = (reason: string): "unknown" => { this.operatorRefuse(reason); return "unknown"; };
    try {
      const current = await this.requireRecord(record);
      if (current.holdSettlement) return "settled";
      const binding = current.exactHoldBinding;
      if (!binding || !current.inventoryGuarded || !this.client.getExactRecoveryHold) return unknown("holds_unknown");
      const exact = await this.operatorRpc(scope.io, signal =>
        this.client.getExactRecoveryHold!(current.runId, current.generation!, binding, signal));
      if (!exact || exact.run_id !== current.runId || exact.generation !== current.generation ||
          exact.hold_id !== binding.holdId || exact.repo_id !== binding.repoId ||
          exact.inventory_guarded !== true) return unknown("holds_unknown");
      if (exact.run_status === "cancelled" && Number.isSafeInteger(exact.current_claim_generation) &&
          exact.current_claim_generation >= current.generation!) {
        MaintenanceBudget.observeCancellation();
      }
      if (exact.state === "open") return unknown("hold_open");
      if (exact.state !== "released" && exact.state !== "discarded") return unknown("holds_unknown");
      if (!HELD_PUBLICATION_ID_RE.test(exact.hold_id) || !HELD_PUBLICATION_ID_RE.test(exact.repo_id)) return unknown("holds_unknown");
      if (canonicalJson(exact) !== canonicalJson(scope.verified)) return unknown("descriptor_changed");
      return "settled";
    } catch (err) {
      if (err instanceof OperatorCancelledBeforeMutation) throw err;
      MaintenanceBudget.current()?.check();
      return unknown("holds_unknown");
    }
  }

  /** Only an existing immutable request can use replay authority. Closed observations
   * never authorize capture, upload, clearing a request, or a replacement FINAL. */
  private async finalHoldAllowsReplay(record: RecoveryRecord, state: "open" | "settled" | "unknown"): Promise<boolean> {
    if (state === "open") return true;
    const current = await this.requireRecord(record);
    if (!current.finalRequest) return false;
    const replay = this.operatorReplay.getStore();
    // A saved, MAC-authenticated request may recover its original ACK even after
    // an API rollback removes exact observations. This grants no new FINAL or fallback.
    // The operator replay has no such latitude: it needs the closed-hold receipt it confirmed.
    if (state === "unknown") return !replay;
    const settled = current.holdSettlement ?? replay?.verified;
    return settled?.state === "released" && !!settled.final_receipt &&
      canonicalJson(settled.final_receipt) === canonicalJson(current.finalRequest.disposition) &&
      (current.finalRequest.evidence === undefined || current.finalRequest.evidence === settled.release_evidence);
  }

  private async heldStopped(record: RecoveryRecord, state: "settled" | "unknown"): Promise<RecoveryOutcome> {
    if (this.operatorReplay.getStore()) {
      // A named refusal; the operator replay never writes a retained-FINAL reason.
      this.operatorRefuse(state === "settled" ? "inventory_hold_settled" : "inventory_hold_unknown");
    } else if (record.finalRequest && !record.finalAcknowledged) {
      await this.retainFinal(record, state === "settled" ? "inventory_hold_settled" : "final_retry_unknown");
    }
    return { state: record.state, captureId: record.captureId,
      reason: state === "settled" ? "inventory_hold_settled" : "inventory_hold_unknown",
      held: state === "settled" ? "settled" : "kept" };
  }

  private async openInventoryHold(record: Pick<RecoveryRecord, "runId" | "generation">): Promise<boolean> {
    if (!this.client.hasFeature?.("recovery_inventory_v1") || !Number.isSafeInteger(record.generation) || record.generation! <= 0) return false;
    const response = await this.recoveryRPC(() => this.client.listRecoveryHolds(record.runId, ...this.passSignalArgs()));
    return response.run_id === record.runId && Array.isArray(response.holds) &&
      response.holds.filter(h => h.generation === record.generation && h.inventory_guarded === true &&
        typeof h.hold_id === "string" && h.hold_id.length > 0).length === 1;
  }

  private inventorySourceDiagnostics(context: InventorySourceBoundaryContext, captureId?: string) {
    let first: InventorySourceDiagnostic | undefined;
    let logged = false;
    const logRetention = () => {
      if (logged) return;
      logged = true;
      try {
        this.log.warn("recovery: inventory source boundary retained", {
          run_id: context.runId, generation: context.generation,
          ...(captureId ? { capture_id: captureId } : {}),
          source_boundary_reason: first?.check ?? "inventory_source_not_quiescent",
          ...(first?.check === "inventory_read_not_verified" ? { inventory_read_cause: first.cause } : {}),
          ...(first?.check === "process_not_quiescent_before_git" || first?.check === "process_not_quiescent_after_git"
            ? first.summary : {}),
        });
      } catch { MaintenanceBudget.current()?.check(); /* Logging cannot affect custody. */ }
    };
    return {
      context: { ...context, reportDiagnostic: (diagnostic: InventorySourceDiagnostic) => {
        if (first) return;
        const check = diagnostic.check;
        if (!INVENTORY_SOURCE_CHECKS.includes(check)) return;
        // Latch the validated check before any optional summary accessor can fail.
        first = check === "inventory_read_not_verified"
          ? { check, cause: inventoryReadCause(diagnostic) } : { check };
        if (check === "process_not_quiescent_before_git" || check === "process_not_quiescent_after_git")
          first = { check, summary: projectInventoryProcessSummary(diagnostic as { summary?: unknown }) };
        logRetention();
      } },
      reason: () => inventorySourceReason(first),
      retained: logRetention,
    };
  }

  private async inventorySourceBoundary(
    ambient: InventorySourceBoundaryContext,
    action: (prove: () => Promise<boolean>) => Promise<void>,
  ): Promise<"passed" | "retained"> {
    // Only a boundary for the scope's own run and generation carries the runner's predecessor token.
    const scope = this.predecessorScope.getStore();
    const context: InventorySourceBoundaryContext = scope && !scope.ended && ambient.runId === scope.runId &&
      ambient.generation === scope.generation ? { ...ambient, predecessor: scope.boundary } : ambient;
    if (this.withInventorySourceBoundary) return this.withInventorySourceBoundary(context, action);
    // Only positive discovery of zero physical sources permits a callback-free producer.
    const refuse = inventorySourceReporter(context);
    const prove = async () => {
      const inventory = await ownedRecoveryIO(() => this.git.readInventoryCloneHeads?.(context.barePath, context.runId));
      if (inventory?.kind !== "verified" || !Array.isArray(inventory.clones))
        return refuse({ check: "inventory_read_not_verified", cause: inventoryReadCause(inventory) });
      if (inventory.clones.length !== 0) return refuse({ check: "physical_sources_without_boundary" });
      // issue #3644 3.9: the retained restore predecessor is a physical source this boundary cannot prove.
      if (restorePredecessorHolds(inventory, context.generation)) return refuse({ check: "physical_sources_without_boundary" });
      return true;
    };
    try {
      if (!await prove()) return "retained";
      await action(prove);
      return "passed";
    } catch (err) { MaintenanceBudget.current()?.check();
      refuse({ check: "boundary_exception" });
      throw err;
    }
  }

  private async finalizeInventory(snapshot: RecoveryRecord, reconcile: boolean, closureMint: ClosureMint): Promise<RecoveryOutcome | void> {
    // #3031 F1: while its live slot holds the run boundary, this slot's own producer record mints
    // no NEW FINAL; the ordinary pass mints it later from the immutable evidence. A saved FINAL
    // (request or ACK) and every other record keep their existing replay and proofs.
    if (await this.deferProducerFinalization(snapshot)) {
      this.operatorRefuse("producer_finalization_deferred");
      return { state: snapshot.state, captureId: snapshot.captureId };
    }
    return this.withCancellationAttempt(snapshot, () => this.finalizeInventoryInAttempt(snapshot, reconcile, closureMint));
  }

  private async finalizeInventoryInAttempt(snapshot: RecoveryRecord, reconcile: boolean, closureMint: ClosureMint): Promise<RecoveryOutcome | void> {
    const replay = this.operatorReplay.getStore();
    if (!snapshot.coverageContext || typeof snapshot.generation !== "number") return this.unmet("coverage_context");
    // Exact closure can refuse work before mutable health/source probes. It grants no ACK or cleanup.
    const current = await this.requireRecord(snapshot);
    if (current.inventoryGuarded && !current.finalAcknowledged && !current.completionReceipt &&
        (current.holdSettlement || current.finalRequest && current.exactHoldBinding ||
          !current.exactHoldBinding && this.client.getBindinglessRecoveryHold)) {
      const bindingless = !current.exactHoldBinding;
      const hold = await this.heldOperationState(current, undefined, bindingless);
      // The operator replay proceeds only on a closed hold it can account for.
      if (replay && hold !== "settled") return this.heldStopped(current, "unknown");
      // Bindingless observation only adds refusal evidence here. Unknown/open legacy
      // paths keep their inventory checks inside finalizeInventoryWithinBoundary.
      if ((hold === "settled" || !bindingless && !current.finalRequest && hold !== "open") &&
          !await this.finalHoldAllowsReplay(current, hold)) return this.heldStopped(current, hold);
    }
    let outcome: RecoveryOutcome | void = undefined;
    let sourceVerified = true;
    const diagnostics = this.inventorySourceDiagnostics({ ...snapshot.coverageContext, generation: snapshot.generation }, snapshot.captureId);
    const result = await this.inventorySourceBoundary(diagnostics.context, async prove => {
      try {
        outcome = await this.finalizeInventoryWithinBoundary(snapshot, async () => {
          sourceVerified = await prove();
          return sourceVerified;
        }, reconcile, closureMint);
      } catch (err) {
        // A source-boundary wrapper may turn an escaping error into "retained"; the replay keeps the cause.
        if (replay) replay.failure ??= { error: err };
        throw err;
      }
    });
    if (result === "retained" || !sourceVerified) {
      diagnostics.retained();
      if (replay) {
        // Byte-neutral: the diagnostic reason is not written for an operator replay.
        replay.refusal ??= "source_boundary_retained";
        return { state: snapshot.state, captureId: snapshot.captureId, reason: diagnostics.reason() };
      }
      const retained = await this.writeExistingRecord(snapshot, cur => ({ ...cur,
        state: cur.state === "uploaded" ? "uploaded" : "needs_action", reason: diagnostics.reason() }));
      return { state: retained.state, captureId: retained.captureId, reason: retained.reason };
    }
    return outcome;
  }

  /** ACK-only report retirement never settles or rewrites recovery evidence. */
  async retireAcknowledgedFinalReport(
    runId: string, generation: number,
    budget: { signal: AbortSignal; deadline: number },
    reserve: (action: (ownTailEligible: () => boolean) => Promise<void>) => Promise<void>,
    inspectSources: (bare: string, covered: (head: string) => Promise<boolean>,
      laterHead: (head: string) => boolean) => Promise<boolean>,
    remove: (ownTailEligible: () => boolean) => Promise<void>,
  ): Promise<void> {
    return this.withCancellationAttempt({ runId, generation, inventoryGuarded: true } as RecoveryRecord,
      () => this.retireAcknowledgedFinalReportWithinAttempt(runId, generation, budget, reserve, inspectSources, remove));
  }

  private async retireAcknowledgedFinalReportWithinAttempt(
    runId: string, generation: number,
    budget: { signal: AbortSignal; deadline: number },
    reserve: (action: (ownTailEligible: () => boolean) => Promise<void>) => Promise<void>,
    inspectSources: (bare: string, covered: (head: string) => Promise<boolean>,
      laterHead: (head: string) => boolean) => Promise<boolean>,
    remove: (ownTailEligible: () => boolean) => Promise<void>,
  ): Promise<void> {
    if (!this.enabled || !Number.isSafeInteger(generation) || generation <= 0 ||
        !this.git.withBareLock || !this.git.withReportProofBudget ||
        !this.git.enumerateOwedUnderLock || !this.git.readInventoryCloneHeads ||
        !this.git.ancestry || !this.client.getRunOwnership || !this.client.withAcknowledgedFinalReportCustody) return;
    const check = () => {
      budget.signal.throwIfAborted();
      if (Date.now() >= budget.deadline || residueQuarantine() !== undefined) throw new Error("report proof unavailable");
    };
    await runCaptureCycle(path.resolve(this.runDir(runId), `generation-${generation}`), "skip",
      () => reserve(ownTailEligible => this.withJournalLock(runId, async () => {
        check();
        const sources = await this.checkedRecords(runId, budget);
        const ackRecords = sources.filter(r => r.generation === generation && r.inventoryGuarded === true &&
          r.finalAcknowledged === true && r.finalRequest?.disposition.kind === "archive");
        if (ackRecords.length !== 1) return;
        const records = ackRecords.filter(r => r.generation === generation && r.inventoryGuarded === true &&
          r.state === "uploaded" && r.serverCaptureId && r.coverageDigest && r.coverageContext &&
          r.originalSourceSha && r.inventoryCurrentSha && Array.isArray(r.originalRoots) &&
          /^[0-9a-f]{40}$/.test(r.sourceSha) && /^[0-9a-f]{64}$/.test(r.checksum ?? "") &&
          Number.isSafeInteger(r.byteSize) && r.byteSize! > 0 &&
          r.reason !== "inventory_snapshot_changed" && r.reason !== "inventory_quiescence_breach");
        if (records.length !== 1) return;
        const archive = records[0]!;
        const unresolved = sources.filter(r => r.finalRequest && r.finalAcknowledged !== true);
        if (unresolved.length !== 1 || unresolved.some(r => r.generation !== generation || r.inventoryGuarded !== true ||
            r.finalRequest?.disposition.kind !== "settled" || r.finalRequest.evidence !== "publication" ||
            r.coverageDigest !== EMPTY_INVENTORY_DIGEST || r.originalRoots?.length !== 0 ||
            canonicalJson(r.coverageContext) !== canonicalJson(archive.coverageContext) ||
            !r.originalSourceSha || !r.inventoryCurrentSha ||
            r.reason === "inventory_snapshot_changed" || r.reason === "inventory_quiescence_breach")) return;
        for (const record of records) {
          check();
          const bare = record.bareDir && await ownedRecoveryIO(() => this.git.withReportProofBudget!(budget,
            () => this.git.resolveRecoveryBareDir?.(record.bareDir!) ?? Promise.resolve(undefined)));
          if (!bare || bare !== record.coverageContext!.barePath) continue;
          const removed = await ownedRecoveryIO(() => this.git.withReportProofBudget!(budget, () => this.git.withBareLock!(bare, async () => {
            check();
            const ownership = await this.recoveryRPC(() => this.client.getRunOwnership!(runId, budget));
            if (ownership?.status === "cancelled" && ownership.claim_generation === generation && ownership.inventory_guarded === true) MaintenanceBudget.observeCancellation();
            if (!ownership || ownership.status !== "completed" ||
                !Number.isSafeInteger(ownership.claim_generation) || ownership.claim_generation !== generation ||
                ownership.inventory_guarded !== true) return false;
            const status = await this.recoveryRPC(() => this.client.getRecoveryCaptureStatus(runId, record.serverCaptureId!, budget));
            if (!healthyInventoryStatus(status, record, this.now())) return false;
            check();
            const owed = await ownedRecoveryIO(() => this.git.enumerateOwedUnderLock!(bare, runId));
            const settledEarlier = await this.settledEarlierGenerations(sources, generation);
            const laterContext = (c: OwedCandidate["contexts"][number]) =>
              Number.isSafeInteger(c.generation) && c.generation! > generation;
            const laterHead = (sha: string) => {
              const journals = sources.filter(r => !r.coverageDigest && r.sourceSha === sha);
              const producers = owed.filter(c => c.sha === sha).flatMap(c => c.contexts);
              return journals.length + producers.length > 0 &&
                journals.every(r => Number.isSafeInteger(r.generation) && r.generation! > generation) &&
                producers.every(laterContext);
            };
            const covered = async (head: string) => {
              check();
              return /^[0-9a-f]{40}$/.test(head) &&
                await ownedRecoveryIO(() => this.git.ancestry!(bare, head, record.sourceSha)) === "ancestor";
            };
            for (const source of sources) {
              if (source.captureId === record.captureId ||
                  (Number.isSafeInteger(source.generation) &&
                    (source.generation! > generation || settledEarlier.has(source.generation!)))) continue;
              if (source.coverageDigest && (!source.originalSourceSha || !source.inventoryCurrentSha ||
                  !Array.isArray(source.originalRoots))) return false;
              if (source.coverageDigest && canonicalJson(source.coverageContext) !== canonicalJson(record.coverageContext)) return false;
              // Earlier aggregates' synthetic tips need not be archive ancestors; only a competing
              // unacknowledged FINAL's own source must be covered (its frozen heads alone are not).
              const heads = source.coverageDigest
                ? [...(source.finalRequest && !source.finalAcknowledged ? [source.sourceSha] : []), source.originalSourceSha!, source.inventoryCurrentSha!, ...source.originalRoots!.map(r => r.sha)]
                : [source.sourceSha];
              for (const head of heads) if (!await covered(head)) return false;
            }
            for (const root of owed) {
              const contexts = root.contexts.filter(c => !laterContext(c) &&
                !(Number.isSafeInteger(c.generation) && settledEarlier.has(c.generation!)));
              if (!contexts.length) continue;
              if (!record.originalRoots!.some(frozen => root.sha === frozen.sha &&
                  contexts.every(c => frozen.contexts.some(p => canonicalJson(p) === canonicalJson(c)))) ||
                  !await covered(root.sha)) return false;
            }
            // Frozen original/current heads remain requirements even if their pins disappeared.
            for (const head of [record.originalSourceSha!, record.inventoryCurrentSha!,
                ...record.originalRoots!.map(r => r.sha)]) if (!await covered(head)) return false;
            if (!await inspectSources(bare, covered, laterHead)) return false;
            check();
            if (canonicalJson(await this.checkedRecords(runId, budget)) !== canonicalJson(sources) ||
                canonicalJson(await ownedRecoveryIO(() => this.git.enumerateOwedUnderLock!(bare, runId))) !== canonicalJson(owed)) return false;
            if (!ownTailEligible() || !healthyInventoryStatus(status, record, this.now())) return false;
            await this.client.withAcknowledgedFinalReportCustody!(runId, generation, budget, async custodyEligible => {
              MaintenanceBudget.current()?.check();
              const eligible = () => ownTailEligible() && custodyEligible() && !budget.signal.aborted &&
                Date.now() < budget.deadline && residueQuarantine() === undefined &&
                healthyInventoryStatus(status, record, this.now());
              if (eligible()) await remove(eligible);
              MaintenanceBudget.current()?.check();
            });
            return true;
          })));
          if (removed) return;
        }
      }, budget.signal)));
  }


  /** C -> S -> J -> B -> O. This operation consumes archive observations only;
   * the callback performs the conditional exact unlink before any boundary releases.
   * At most 256 journals and their captures are considered; a bad candidate retains
   * its report, without granting FINAL, capture or cleanup authority. */
  async retireArchivedReport(
    runId: string, generation: number,
    budget: { signal: AbortSignal; deadline: number },
    reserve: (action: (ownTailEligible: () => boolean) => Promise<void>) => Promise<void>,
    inspectSources: (bare: string, covered: (head: string) => Promise<boolean>,
      laterHead: (head: string) => boolean) => Promise<boolean>,
    remove: (ownTailEligible: () => boolean) => Promise<void>,
  ): Promise<void> {
    return this.withCancellationAttempt({ runId, generation, inventoryGuarded: true } as RecoveryRecord,
      () => this.retireArchivedReportWithinAttempt(runId, generation, budget, reserve, inspectSources, remove));
  }

  private async retireArchivedReportWithinAttempt(
    runId: string, generation: number,
    budget: { signal: AbortSignal; deadline: number },
    reserve: (action: (ownTailEligible: () => boolean) => Promise<void>) => Promise<void>,
    inspectSources: (bare: string, covered: (head: string) => Promise<boolean>,
      laterHead: (head: string) => boolean) => Promise<boolean>,
    remove: (ownTailEligible: () => boolean) => Promise<void>,
  ): Promise<void> {
    if (!this.enabled || !Number.isSafeInteger(generation) || generation <= 0 ||
        !this.git.withBareLock || !this.git.withReportProofBudget ||
        !this.git.enumerateOwedUnderLock || !this.git.readInventoryCloneHeads ||
        !this.git.ancestry || !this.client.getRunOwnership) return;
    const check = () => {
      budget.signal.throwIfAborted();
      if (Date.now() >= budget.deadline || residueQuarantine() !== undefined) throw new Error("report proof unavailable");
    };
    await runCaptureCycle(path.resolve(this.runDir(runId), `generation-${generation}`), "skip",
      () => reserve(ownTailEligible => this.withJournalLock(runId, async () => {
        check();
        const sources = await this.checkedRecords(runId, budget);
        const records = sources.filter(r => r.generation === generation && r.inventoryGuarded === true &&
          r.state === "uploaded" && r.serverCaptureId && r.coverageDigest && r.coverageContext &&
          r.originalSourceSha && r.inventoryCurrentSha && Array.isArray(r.originalRoots) &&
          /^[0-9a-f]{40}$/.test(r.sourceSha) && /^[0-9a-f]{64}$/.test(r.checksum ?? "") &&
          Number.isSafeInteger(r.byteSize) && r.byteSize! > 0 &&
          r.reason !== "inventory_snapshot_changed" && r.reason !== "inventory_quiescence_breach");
        if (records.length !== 1) return;
        for (const record of records) {
          check();
          const bare = record.bareDir && await ownedRecoveryIO(() => this.git.withReportProofBudget!(budget,
            () => this.git.resolveRecoveryBareDir?.(record.bareDir!) ?? Promise.resolve(undefined)));
          if (!bare || bare !== record.coverageContext!.barePath) continue;
          const removed = await ownedRecoveryIO(() => this.git.withReportProofBudget!(budget, () => this.git.withBareLock!(bare, async () => {
            check();
            const ownership = await this.recoveryRPC(() => this.client.getRunOwnership!(runId, budget));
            if (ownership?.status === "cancelled" && ownership.claim_generation === generation && ownership.inventory_guarded === true) MaintenanceBudget.observeCancellation();
            if (!ownership || !["completed", "failed", "cancelled"].includes(ownership.status) ||
                !Number.isSafeInteger(ownership.claim_generation) || ownership.claim_generation !== generation ||
                (ownership.inventory_guarded !== undefined && typeof ownership.inventory_guarded !== "boolean")) return false;
            const status = await this.recoveryRPC(() => this.client.getRecoveryCaptureStatus(runId, record.serverCaptureId!, budget));
            if (!healthyInventoryStatus(status, record, this.now())) return false;
            check();
            const owed = await ownedRecoveryIO(() => this.git.enumerateOwedUnderLock!(bare, runId));
            const settledEarlier = await this.settledEarlierGenerations(sources, generation);
            const laterContext = (c: OwedCandidate["contexts"][number]) =>
              Number.isSafeInteger(c.generation) && c.generation! > generation;
            const laterHead = (sha: string) => {
              const journals = sources.filter(r => !r.coverageDigest && r.sourceSha === sha);
              const producers = owed.filter(c => c.sha === sha).flatMap(c => c.contexts);
              return journals.length + producers.length > 0 &&
                journals.every(r => Number.isSafeInteger(r.generation) && r.generation! > generation) &&
                producers.every(laterContext);
            };
            const covered = async (head: string) => {
              check();
              return /^[0-9a-f]{40}$/.test(head) &&
                await ownedRecoveryIO(() => this.git.ancestry!(bare, head, record.sourceSha)) === "ancestor";
            };
            for (const source of sources) {
              if (source.captureId === record.captureId ||
                  (Number.isSafeInteger(source.generation) &&
                    (source.generation! > generation || settledEarlier.has(source.generation!)))) continue;
              if (source.coverageDigest && (!source.originalSourceSha || !source.inventoryCurrentSha ||
                  !Array.isArray(source.originalRoots))) return false;
              const heads = source.coverageDigest
                ? [...(source.finalRequest && !source.finalAcknowledged ? [source.sourceSha] : []), source.originalSourceSha!, source.inventoryCurrentSha!, ...source.originalRoots!.map(r => r.sha)]
                : [source.sourceSha];
              for (const head of heads) if (!await covered(head)) return false;
            }
            for (const root of owed) {
              const contexts = root.contexts.filter(c => !laterContext(c) &&
                !(Number.isSafeInteger(c.generation) && settledEarlier.has(c.generation!)));
              if (!contexts.length) continue;
              if (!record.originalRoots!.some(frozen => root.sha === frozen.sha &&
                  contexts.every(c => frozen.contexts.some(p => canonicalJson(p) === canonicalJson(c)))) ||
                  !await covered(root.sha)) return false;
            }
            // Frozen original/current heads remain requirements even if their pins disappeared.
            for (const head of [record.originalSourceSha!, record.inventoryCurrentSha!,
                ...record.originalRoots!.map(r => r.sha)]) if (!await covered(head)) return false;
            if (!await inspectSources(bare, covered, laterHead)) return false;
            check();
            if (canonicalJson(await this.checkedRecords(runId, budget)) !== canonicalJson(sources) ||
                canonicalJson(await ownedRecoveryIO(() => this.git.enumerateOwedUnderLock!(bare, runId))) !== canonicalJson(owed)) return false;
            if (!ownTailEligible()) return false;
            await remove(ownTailEligible);
            return true;
          })));
          if (removed) return;
        }
      }, budget.signal)));
  }

  /** Read-only ancestry evidence shared by reconstruction and FINAL. "unavailable"
   * preserves the old unstamped refusal; an actual non-positive ancestry result
   * is "unproven". Cancellation/budget errors retain their existing propagation. */
  private async frozenSourceAncestry(record: RecoveryRecord,
    unresolved: readonly OwedCandidate[]): Promise<"verified" | "unavailable" | "unproven"> {
    if (!record.coverageContext || !this.git.readInventoryCloneHeads || !this.git.ancestry) return "unavailable";
    // Inspection skips unreadable files; authority requires every physical source MAC.
    let sources: RecoveryRecord[];
    try { sources = await this.checkedRecords(record.runId); } catch { MaintenanceBudget.current()?.check(); return "unavailable"; }
    const clones = await ownedRecoveryIO(() => this.git.readInventoryCloneHeads!(record.coverageContext!.barePath, record.runId));
    if (clones.kind !== "verified") return "unavailable";
    // issue #3644 3.9: the opaque restore predecessor's content cannot be compared, so ancestry is never proven for a generation
    // at or below it.
    if (restorePredecessorHolds(clones, record.generation)) return "unproven";
    const laterHead = (sha: string): boolean => {
      const journals = sources.filter(r => !r.coverageDigest && r.sourceSha === sha);
      const producers = unresolved.filter(c => c.sha === sha).flatMap(c => c.contexts);
      return (journals.length + producers.length > 0) &&
        journals.every(r => typeof r.generation === "number" && r.generation > record.generation!) &&
        producers.every(c => typeof c.generation === "number" && c.generation > record.generation!);
    };
    const settledEarlier = await this.settledEarlierGenerations(sources, record.generation!);
    const sourceHeads = sources.filter(r => !r.coverageDigest &&
      !(typeof r.generation === "number" && (r.generation > record.generation! || settledEarlier.has(r.generation)))).map(r => r.sourceSha);
    // Unknown attribution still requires positive ancestry; only proven later
    // generations and independently settled earlier sources can be excluded.
    const heads = [...new Set([...sourceHeads, ...clones.heads.filter(h => !laterHead(h))])];
    for (const head of heads) {
      if (await ownedRecoveryIO(() => this.git.ancestry!(record.coverageContext!.barePath, head, record.sourceSha)) !== "ancestor") return "unproven";
    }
    return "verified";
  }

  /** issue #4481: the durable refusal gate on the record's own source. `none` (no refusals, below the cap)
   *  and `eligible` pass; `ineligible` keeps custody. A producer without the seam (older fakes) passes: a
   *  GitCache always implements it. */
  private async refusalGateAllows(record: RecoveryRecord): Promise<boolean> {
    if (!this.git.refusalReleaseGate) return true;
    const context = record.coverageContext;
    if (!context || !Number.isSafeInteger(context.generation) || context.generation < 1) return true;
    const gate = await ownedRecoveryIO(() => this.git.refusalReleaseGate!(context.barePath, record.runId, context.generation, record.sourceSha, context.branch));
    if (gate.kind === "ineligible") {
      this.log.warn("recovery: refusal release gate ineligible; custody retained", { run_id: record.runId, generation: context.generation, reason: gate.reason });
      return false;
    }
    return true;
  }

  /** issue #4481: the write-once release seal, taken immediately before a guarded FINAL is sent. `none`
   *  leaves the ordinary path untouched; `sealed` and `matches` proceed; anything else sends nothing. */
  private async refusalSealAllows(record: RecoveryRecord): Promise<boolean> {
    if (!this.git.sealRefusalRelease) return true;
    const context = record.coverageContext;
    if (!context || !Number.isSafeInteger(context.generation) || context.generation < 1) return true;
    const sealed = await ownedRecoveryIO(() => this.git.sealRefusalRelease!(context.barePath, record.runId, context.generation, record.sourceSha, context.branch));
    if (sealed === "none" || sealed === "sealed" || sealed === "matches") return true;
    this.log.warn("recovery: refusal release seal refused; custody retained", { run_id: record.runId, generation: context.generation, seal: sealed });
    return false;
  }

  private async frozenCoverageProven(record: RecoveryRecord, gateChecked = false): Promise<boolean> {
    // Every still-unresolved root must be covered; an earlier archive cannot close a later inventory.
    if (!record.coverageContext || !this.git.enumerateOwedCandidates) return false;
    if (!gateChecked && !await this.refusalGateAllows(record)) return false;
    const unresolved = await ownedRecoveryIO(() => this.git.enumerateOwedCandidates!(record.coverageContext!.barePath, record.runId));
    const frozenRoots = record.originalRoots ?? [];
    const ancestry = await this.frozenSourceAncestry(record, unresolved);
    const replay = this.operatorReplay.getStore();
    if (ancestry !== "verified") {
      if (ancestry === "unproven") {
        this.noteInventoryDiagnostic(record, "source_ancestry_unproven");
        if (replay) { this.operatorRefuse("replay_precondition_unmet:source_ancestry_unproven"); return false; }
        this.predecessorNote(record.finalRequest ? "inventory_quiescence_breach" : "inventory_snapshot_changed");
        await this.writeExistingRecord(record, cur => ({ ...cur, reason: cur.finalRequest
          ? "inventory_quiescence_breach" : "inventory_snapshot_changed" }));
      }
      return false;
    }
    const laterContext = (c: OwedCandidate["contexts"][number]): boolean =>
      typeof c.generation === "number" && c.generation > record.generation!;
    // Confirmed checkpoints may have removed pins since upload. The immutable archive
    // still covers those roots; only a new or differently attributed root invalidates it.
    if (snapshotRoots(unresolved.map(root => ({ ...root, contexts: root.contexts.filter(c => !laterContext(c)) }))
      .filter(root => root.contexts.length > 0)).some(root => !frozenRoots.some(frozen =>
      root.sha === frozen.sha && root.contexts.every(context =>
        frozen.contexts.some(producer => canonicalJson(producer) === canonicalJson(context)))))) {
      this.noteInventoryDiagnostic(record, "root_context_uncovered");
      if (replay) { this.operatorRefuse("replay_precondition_unmet:root_context_uncovered"); return false; }
      this.predecessorNote(record.finalRequest ? "inventory_quiescence_breach" : "inventory_snapshot_changed");
      await this.writeExistingRecord(record, cur => ({ ...cur, reason: cur.finalRequest
        ? "inventory_quiescence_breach" : "inventory_snapshot_changed" }));
      return false;
    }
    if (!record.inventoryCurrentSha || !record.originalSourceSha || !this.git.buildRecoveryCoverage) return false;
    if (record.originalRoots?.length || record.finalRequest?.disposition.kind !== "settled") {
      const roots = [...new Set([...frozenRoots.map(c => c.sha), record.originalSourceSha])].sort();
      // Use the producer's full proof. Optional archive-redundancy claims impose
      // smaller head/body/encoding limits that cannot become FINAL eligibility limits.
      // Nonempty legacy coverage always added a parented object. Equality identifies
      // reuse, excluding settled-empty records, without changing the journal schema.
      const reused = record.coverageDigest !== EMPTY_INVENTORY_DIGEST && record.sourceSha === record.inventoryCurrentSha;
      if (replay) {
        // The operator replay writes nothing before its POST, so it cannot rebuild the coverage. The
        // read-only verifier performs every check the build performs; the build's deterministic
        // aggregate-sha equality becomes structural equality on the recorded sourceSha (fingerprint,
        // root and current-source ancestry, tree, and the coverage pin at that sha).
        if (!this.git.verifyRecoveryCoverage) return false;
        try {
          return await ownedRecoveryIO(() => this.git.verifyRecoveryCoverage!(record.coverageContext!.barePath,
            record.coverageContext!, roots, record.inventoryCurrentSha!,
            { sha: record.sourceSha, fingerprint: record.coverageDigest! }, reused ? { reuseCoveredCurrent: "required" } : {}));
        } catch { MaintenanceBudget.current()?.check(); return false; }
      }
      let coverage: RecoveryCoverage;
      try {
        coverage = await ownedRecoveryIO(() => this.git.buildRecoveryCoverage!(record.coverageContext!.barePath, record.coverageContext!,
          roots, record.inventoryCurrentSha!, reused ? { reuseCoveredCurrent: "required" } : {}));
      } catch (error) {
        MaintenanceBudget.current()?.check();
        if (reused && error instanceof RecoveryCoverageReuseRefused) return false;
        throw error;
      }
      if (coverage.sha !== record.sourceSha || coverage.fingerprint !== record.coverageDigest) return false;
    }
    return true;
  }

  private async finalizeInventoryWithinBoundary(snapshot: RecoveryRecord, prove: () => Promise<boolean>, reconcile: boolean, closureMint: ClosureMint): Promise<RecoveryOutcome | void> {
    let record = await this.requireRecord(snapshot);
    // issue #2213 (ADR-2213 "Nothing is uploaded or released while latched"): the guarded FINAL is a
    // custody release of an inactive run's inventory. Neither named exemption (a completed run's
    // release, the pre-clone park's source-less hold release) covers it, so a latched worker holds it
    // and keeps the record, bundle and pins; the next unlatched pass replays the same request.
    if (residueQuarantine() !== undefined) { this.operatorRefuse("worker_quarantined"); return quarantinedOutcome(record.captureId); }
    if (!record.inventoryGuarded || record.finalAcknowledged || record.reason === "inventory_quiescence_breach" || !record.coverageDigest ||
        !(await this.inactiveInventory(record))) return this.unmet("record_or_run_state");
    if (!await this.restrictionsAllowCapturedC(record)) return this.unmet("restrictions");
    // Archive FINAL releases local custody only with positive, retained-byte evidence.
    // Settled FINAL has its own independently verified empty-inventory proof.
    // Issue #2545: a held_publication FINAL rests on the forge ref the api verified, not on retained
    // archive bytes, so it needs no bundle; every other check below still applies to it.
    const heldFinal = record.finalRequest?.disposition.kind === "held_publication";
    let thinArchive = false;
    if (record.finalRequest?.disposition.kind !== "settled" && !heldFinal) {
      if (!Array.isArray(record.prerequisiteShas) || !record.bundlePath) return this.unmet("bundle");
      let header: Awaited<ReturnType<typeof readRecoveryBundleHeader>>;
      try { header = await readRecoveryBundleHeader(record.bundlePath, record.sourceSha); }
      catch { MaintenanceBudget.current()?.check(); return this.unmet("bundle_header"); }
      if (record.selfContained === true) {
        if (record.prerequisiteShas.length !== 0 || !header.selfContained || header.prerequisiteShas.length !== 0) return this.unmet("bundle_header");
      } else if (record.selfContained === false) {
        // A saved thin archive FINAL replays on the MAC-authenticated record plus an exact header match;
        // it depends on no pin, expiry, knob, capability or closure status and mints nothing.
        // Fresh negative restriction evidence still gates replay and ACK. A NEW thin
        // FINAL needs the transient grant and every mint requirement.
        if (record.prerequisiteShas.length === 0 || header.selfContained ||
            canonicalJson(header.prerequisiteShas) !== canonicalJson(record.prerequisiteShas)) return this.unmet("bundle_header");
        if (record.finalRequest) {
          if (record.finalRequest.disposition.kind !== "archive") return this.unmet("bundle_header");
        } else if (!await this.closureMintAllowed(record, closureMint)) {
          // Outside a predecessor scope every denial keeps its single historical code; inside one the integrity-bearing
          // causes are told apart from a plain absence of mint authority.
          const scope = this.predecessorScope.getStore();
          return this.unmet(scope ? scope.lastMintDenial ?? "mint_denied" : "bundle_header");
        }
        thinArchive = true;
      } else return this.unmet("bundle_header");
    }
    // issue #4481: an ineligible refusal gate keeps custody, but a saved FINAL the api already accepted is
    // recovered first (accepted-only, nothing is POSTed); anything else stays gated.
    let gateChecked = false;
    if (record.finalRequest && !this.operatorReplay.getStore()) {
      if (!await this.refusalGateAllows(record)) {
        const recovered = await this.recoverAcceptedFinalBeforeGate(record, prove);
        if (recovered === "acked") return;
        if (recovered) return recovered;
        return this.unmet("frozen_coverage");
      }
      gateChecked = true;
    }
    if (!await this.frozenCoverageProven(record, gateChecked)) return this.unmet("frozen_coverage");
    // A new mint requires healthy capture status. For a saved thin archive FINAL,
    // status is diagnostic: send before looking it up, and reconcile first on failure.
    // Local header, source/coverage and inactivity proofs above still apply.
    let observedStatus: RecoveryCaptureStatusResponse | undefined;
    const savedThinReplay = thinArchive && record.finalRequest?.disposition.kind === "archive";
    if (record.finalRequest?.disposition.kind !== "settled" && !heldFinal) {
      if (record.state !== "uploaded" || !record.serverCaptureId!) return this.unmet("capture_state");
      if (!savedThinReplay) {
        try { observedStatus = await this.recoveryRPC(() => this.client.getRecoveryCaptureStatus(record.runId, record.serverCaptureId!)); }
        catch (err) { MaintenanceBudget.current()?.check(); this.rethrowPredecessorAuthority(err);
          if (reconcile) return this.reconcileInventory(record, prove); return this.unmet("capture_status"); }
        if (residueQuarantine() !== undefined) { this.operatorRefuse("worker_quarantined"); return quarantinedOutcome(record.captureId); }
        if (!healthyInventoryStatus(observedStatus, record, this.now())) {
          if (reconcile) return this.reconcileInventory(record, prove, observedStatus);
          return this.unmet("capture_status");
        }
        if (thinArchive && !record.finalRequest && !pinnedClosureMatches(observedStatus, record)) return this.unmet("capture_status");
      }
    }
    if (!record.finalRequest) {
      // An operator replay replays a saved FINAL only; it never mints one.
      if (this.operatorReplay.getStore()) { this.operatorRefuse("no_saved_final"); return; }
      const hold = await this.heldOperationState(record);
      if (hold !== "open") return this.heldStopped(record, hold);
      if (!(await this.openInventoryHold(record)) || !await prove() || residueQuarantine() !== undefined) return;
      // The archive FINAL request is journaled only while the predecessor scope is still live.
      this.assertPredecessorAuthority();
      record = await this.writeRestrictionCheckedRecord(record, cur => {
        // Refuse only a new archive mint. Saved requests retain their exact replay
        // identity, and held-publication mint sites keep their separate policy.
        if (cur.finalRequest || cur.finalAcknowledged || cur.reason === "inventory_snapshot_changed") return undefined;
        return { ...cur, finalRequest: { disposition: { kind: "archive", capture_id: cur.serverCaptureId!,
          source_sha: cur.sourceSha, coverage_digest: cur.coverageDigest! } } };
      });
      if (!record.finalRequest) return;
    }
    const request = record.finalRequest!;
    if (request.disposition.kind === "held_publication") return this.releaseHeldFinal(record, request, prove);
    // The journaled identity was frozen under the exact open guarded hold.
    // Publication proof was checked at minting; replay grants no reserve/upload authority.
    try {
      const replay = this.operatorReplay.getStore();
      if (!this.client.hasFeature?.("recovery_inventory_v1") || !(await this.inactiveInventory(record))) return this.unmet("record_or_run_state");
      if (!await prove() || !await this.inactiveInventory(record)) return this.unmet("source_proof");
      this.assertPredecessorAuthority();
      // issue #2213: synchronous check immediately before the release (nothing awaited in between).
      if (residueQuarantine() !== undefined) { this.operatorRefuse("worker_quarantined"); return quarantinedOutcome(record.captureId); }
      const hold = await this.heldOperationState(record);
      if (hold !== "open" && !await this.finalHoldAllowsReplay(record, hold)) return this.heldStopped(record, hold);
      if (residueQuarantine() !== undefined) { this.operatorRefuse("worker_quarantined"); return quarantinedOutcome(record.captureId); }
      if (!await this.restrictionsAllowCapturedC(record)) return this.unmet("restrictions");
      if (!await this.refusalSealAllows(record)) return this.unmet("refusal_seal");
      // issue #4481: the seal awaits git I/O, so a latch that landed meanwhile is re-checked synchronously here.
      if (residueQuarantine() !== undefined) { this.operatorRefuse("worker_quarantined"); return quarantinedOutcome(record.captureId); }
      // issue #4158: synchronous custody pre-check before the point of no return (a refusal is the catch arm's).
      // Issue #5162: a held unjournaled selection keeps the saved FINAL pending; rechecked here, after the awaited proofs.
      if (!replay && this.selectionVetoes(record.runId, record.generation!)) return this.unmet("unjournaled_selection_held");
      this.checkCustody(record.runId, record.generation);
      // The operator's last client checkpoint and point of no return; nothing is awaited before the POST.
      if (replay) this.operatorBeforePost(replay);
      // The release POST goes through recoveryRPC, which refuses a scope that is no longer live at dispatch,
      // with the saved request untouched. Outside an operator replay the transport re-runs the selection veto at dispatch.
      const guard = replay ? undefined : this.selectionDispatchGuard(record.runId, record.generation!);
      const release = () => (MaintenanceBudget.current() ? this.client.releaseRecoveryCustody(record.runId, record.generation, request.evidence, request.disposition, MaintenanceBudget.current()!.signal) : this.client.releaseRecoveryCustody(record.runId, record.generation, request.evidence, request.disposition));
      const ack = await this.recoveryRPC(() => guard ? withReleaseDispatchGuard(guard, release) : release());
      if (ack.run_id !== record.runId || ack.generation !== record.generation || ack.released !== true ||
          ack.holds_released !== 1 || ack.retained) {
        // The operator replay never reconciles (that path can capture, upload and write).
        if (replay) { this.operatorRefuse("replay_ack_mismatch"); return; }
        return this.reconcileInventory(record, prove, observedStatus);
      }
      // issue #2213: the server release cannot be recalled. A latch that landed while it was in
      // flight keeps the local evidence unacknowledged; the identical request replays once unlatched.
      if (residueQuarantine() !== undefined) {
        this.log.warn("recovery: final inventory release returned while the worker is quarantined; local evidence kept unacknowledged",
          { run_id: record.runId, generation: record.generation });
        this.operatorRefuse("worker_quarantined");
        return quarantinedOutcome(record.captureId);
      }
      const acknowledged = await this.writeRestrictionCheckedRecord(record, cur =>
        canonicalJson(cur.finalRequest) === canonicalJson(request)
          ? { ...cur, finalAcknowledged: true } : undefined);
      if (!acknowledged.finalAcknowledged) { this.operatorRefuse("replay_ack_not_persisted"); return; }
      MaintenanceBudget.current()?.check();
      this.onAuthoritativeGenerationReleased?.(record.runId, record.generation!);
      // The operator resolution runs the cleanup itself, under its own expectation.
      if (!replay) await this.forgetGenerationWithinCycle(record.runId, record.generation!);
      return { state: "uploaded", captureId: record.captureId };
    } catch (err) { MaintenanceBudget.current()?.check();
      this.rethrowPredecessorAuthority(err);
      // issue #4158: a definite custody refusal sent no POST. The saved FINAL is retained unchanged: no
      // retainFinal write, no reconcile, no attempt charge, no invented outcome.
      if (err instanceof CustodyFenceRefusal) return this.custodyFence();
      // Issue #5162: a selection veto sent no POST; same posture (no retainFinal, no reconcile, no attempt charge).
      if (err instanceof UnjournaledSelectionVeto) return this.unmet("unjournaled_selection_held");
      const replay = this.operatorReplay.getStore();
      // Before the POST an operator replay writes and reconciles nothing: the error is the caller's.
      if (replay && !replay.posted) throw err;
      const cls = await classifyUploadFailure(err, record);
      const retainedReason = cls.kind === "credential" ? "credential_rejected" :
        err instanceof RequestError && [403, 409].includes(err.status) ? "final_retry_refused" : "final_retry_unknown";
      await this.retainFinal(record, retainedReason, err,
        cls.kind === "credential" || (err instanceof RequestError && [403, 409].includes(err.status)));
      if (cls.kind === "credential") this.credentialBlockedAt = this.now();
      if (replay) {
        this.operatorRefuse("replay_failed:" + retainedReason);
        return { state: record.state, captureId: record.captureId,
          reason: cls.kind === "transient" ? cls.reason ?? "upload_transient" : cls.reason };
      }
      // retainFinal changed the authenticated journal. Reconciliation's guarded reason
      // write must compare against that snapshot, while keeping the same saved FINAL.
      const latest = await this.readLatest(record);
      const reconciled = latest.kind === "ok" && this.finalRetryIdentity(latest.record) === this.finalRetryIdentity(record)
        ? await this.reconcileInventory(latest.record, prove, observedStatus) : undefined;
      if (reconciled && reconciled.reason !== "final_retry_unknown") return reconciled;
      return { state: record.state, captureId: record.captureId,
        reason: cls.kind === "transient" ? cls.reason ?? "upload_transient" : cls.reason };
    }
  }

  /** Negative evidence only: never supplies a closure grant or changes the saved FINAL.
   * Custody queries use the authenticated record, without selecting a live source.
   * Each root is checked once per read pair (bounded by the Git query's root limit);
   * one unavailable or non-divergent result holds this record.
   */
  private async restrictionsAllowCapturedC(record: RecoveryRecord): Promise<boolean> {
    // Older producer fakes have no restriction seam. GitCache always implements it.
    if (!this.git.readRemediationRestrictionFacts) return true;
    try {
      const current = await this.requireRecord(record);
      const identity = (r: RecoveryRecord) => canonicalJson(r);
      if (identity(current) !== identity(record)) return false;
      const context = current.coverageContext;
      if (!context || context.runId !== current.runId || context.generation !== current.generation ||
          !/^[0-9a-f]{40}$/.test(current.sourceSha)) return false;
      const read = () => ownedRecoveryIO(() => this.git.readRemediationRestrictionFacts!(
        context.barePath, context.branch, current.runId));
      const facts = await read();
      if (!await this.restrictionFactsAllowCapturedC(current, facts)) return false;
      // An ancestry wait must not carry stale durable evidence into release or ACK.
      const after = await read();
      return !after.blocked && after.fingerprint === facts.fingerprint &&
        identity(await this.requireRecord(current)) === identity(current) && residueQuarantine() === undefined;
    } catch (err) { MaintenanceBudget.current()?.check(); this.rethrowPredecessorAuthority(err); return false; }
  }

  /** Each excluded root must be divergent from actual captured C. One bounded pass
   * over the query's root limit; any unavailable relation holds the whole record.
   */
  private async restrictionFactsAllowCapturedC(record: RecoveryRecord, facts: RemediationRestrictionFacts): Promise<boolean> {
    if (facts.blocked) return false;
    if (!facts.enrolled) return true;
    if (!record.coverageContext || !this.git.ancestry || !Array.isArray(facts.roots) ||
        !Array.isArray(facts.flaggedOIDs) || facts.flaggedOIDs.some(oid => !facts.roots.includes(oid))) return false;
    for (const root of facts.roots) {
      if (await ownedRecoveryIO(() => this.git.ancestry!(record.coverageContext!.barePath, root, record.sourceSha)) !== "divergent")
        return false;
    }
    return true;
  }

  /** J -> B, as for custody cleanup: authenticate the complete expected snapshot
   * before consuming fresh negative evidence, retaining both locks through the write.
   * No RPC, source-use acquisition, J acquisition or B-taking query runs in the consumer.
   */
  private async writeRestrictionCheckedRecord(
    record: RecoveryRecord,
    mutate: (current: RecoveryRecord) => RecoveryRecord | undefined,
  ): Promise<RecoveryRecord> {
    const snapshot = canonicalJson(record);
    return this.withJournalLock(record.runId, async () => {
      const current = await this.requireRecord(record);
      if (canonicalJson(current) !== snapshot) return current;
      const context = current.coverageContext;
      let writing = false;
      const consume = async (facts?: RemediationRestrictionFacts): Promise<RecoveryRecord> => {
        if (facts && !await this.restrictionFactsAllowCapturedC(current, facts)) return current;
        // An ancestry wait may observe lifecycle expiry or an externally changed journal.
        const latest = await ownedRecoveryIO(() => this.requireRecord(current));
        if (canonicalJson(latest) !== snapshot || residueQuarantine() !== undefined) return latest;
        const next = mutate(latest);
        if (!next) return latest;
        writing = true;
        await ownedRecoveryIO(() => this.writeRecordUnlocked(next));
        return next;
      };
      if (!this.git.withRemediationRestrictionFacts) {
        // Explicit legacy producer fakes have neither seam. A query alone cannot
        // atomically consume mutable evidence and must never authorize a write.
        return this.git.readRemediationRestrictionFacts ? current : consume();
      }
      if (!context || context.runId !== current.runId || context.generation !== current.generation ||
          !/^[0-9a-f]{40}$/.test(current.sourceSha)) return current;
      try {
        return await ownedRecoveryIO(() => this.git.withRemediationRestrictionFacts!(
          context.barePath, context.branch, current.runId, consume));
      } catch (error) {
        this.rethrowPredecessorAuthority(error);
        if (writing) throw error;
        return ownedRecoveryIO(() => this.requireRecord(current));
      }
    });
  }

  /** Mint requirements 1-4 for a NEW thin archive FINAL (5 and 6 follow the status read). Inside a predecessor scope
   *  the first denial is also left in the scope for the caller's refusal code. */
  private async closureMintAllowed(record: RecoveryRecord, closureMint: ClosureMint): Promise<boolean> {
    const verdict = await this.closureMintVerdict(record, closureMint);
    const scope = this.predecessorScope.getStore();
    if (scope) scope.lastMintDenial = verdict;
    return verdict === undefined;
  }

  /** The mint requirements above as a verdict: undefined when allowed,
   *  else the first denial. The checks are exactly those of {@link verifiedLocalCapture} plus the identity match;
   *  only the denial is named. `mint_denied` is an absent grant/feature/origin or no journaled bundle (ordinary);
   *  the others say the journaled bytes or record could not be proven (integrity, see PREDECESSOR_REFUSAL_CLASSES). */
  private async closureMintVerdict(record: RecoveryRecord, closureMint: ClosureMint):
    Promise<"mint_denied" | "local_bytes_unverified" | "record_unauthenticated" | "record_removed" | undefined> {
    if (closureMint !== "grant" || !this.client.hasFeature?.(CLOSURE_FEATURE) ||
        classifyRecoveryOrigin(record.captureId) !== "ordinary") return "mint_denied";
    try {
      const latest = await this.readLatest(record);
      if (latest.kind !== "ok") return latest.kind === "gone" ? "record_removed" : "record_unauthenticated";
      const local = latest.record;
      if (!hasJournaledBundle(local)) return "mint_denied";
      if (!await verifyJournaledBytes(local, MaintenanceBudget.current()?.signal)) return "local_bytes_unverified";
      const header = await readRecoveryBundleHeader(local.bundlePath, local.sourceSha);
      if (header.selfContained !== local.selfContained ||
          canonicalJson(header.prerequisiteShas) !== canonicalJson(local.prerequisiteShas)) return "local_bytes_unverified";
      return local.captureId === record.captureId && local.sourceSha === record.sourceSha &&
        local.checksum === record.checksum && local.selfContained === false ? undefined : "local_bytes_unverified";
    } catch (err) { MaintenanceBudget.current()?.check(); this.rethrowPredecessorAuthority(err); return "local_bytes_unverified"; }
  }

  /** Grant 4: one feature snapshot naming the closure feature and neither held feature. */
  private closureOnlyFeatureSnapshot(): boolean {
    const features = this.client.protocolFeatures;
    return Array.isArray(features) && features.includes(CLOSURE_FEATURE) &&
      !features.includes(HELD_V1_FEATURE) && !features.includes(HELD_V2_FEATURE);
  }

  /** The retained-claim caller evaluates only grants 1 (missing held metadata) and 4 (feature snapshot). */
  private async retainedClaimMint(input: CaptureInput): Promise<ClosureMint> {
    const latest = await this.readLatest(input.record);
    if (latest.kind !== "ok" || latest.record.heldCreateUncertain === true) return "deny";
    const record = latest.record;
    const missingMetadata = this.client.hasHeldPublicationV2?.() === true &&
      (!record.exactHoldBinding || !record.heldPolicy);
    return missingMetadata || this.closureOnlyFeatureSnapshot() ? "grant" : "deny";
  }

  /**
   * Issue #2545: send the journaled held_publication FINAL and classify the answer.
   *  - released exactly once: record the ACK and run the same local cleanup as an archive FINAL;
   *  - retained with a definitive reason (the forge ref is gone or foreign, the hold is no longer
   *    eligible, the api withdrew the feature) or a downgrade 400 from an api that does not know the
   *    kind: clear the held request and report `fallback`, so the caller captures an archive;
   *  - anything else (`held_publication_unavailable`, a transport error, an unreadable answer, a
   *    client-side feature absence thrown before sending): keep the journaled request and the open
   *    hold. A held FINAL is never cleared for lack of fresh proof.
   * The caller holds the record's capture-cycle lock.
   */
  private async releaseHeldFinal(record: RecoveryRecord, request: NonNullable<RecoveryRecord["finalRequest"]>,
    prove: () => Promise<boolean>): Promise<RecoveryOutcome | void> {
    const replay = this.operatorReplay.getStore();
    const kept = (reason?: string): RecoveryOutcome => ({ state: record.state, captureId: record.captureId,
      ...(reason ? { reason } : {}), held: "kept" });
    const clearHeld = async (why: string): Promise<RecoveryOutcome> => {
      if (replay) {
        // The operator replay never clears the held request or falls back to an archive.
        this.operatorRefuse("held_fallback_required:" + why);
        return kept(why);
      }
      const hold = await this.heldOperationState(record);
      if (hold !== "open") return this.heldStopped(record, hold);
      if (!this.newProductionAllowed(record)) return kept();
      const cleared = await this.writeRestrictionCheckedRecord(record, cur =>
        !cur.finalAcknowledged && canonicalJson(cur.finalRequest) === canonicalJson(request)
          ? (() => { const next = { ...cur }; delete next.finalRequest; delete next.reason; return next; })()
          : undefined);
      if (cleared.finalRequest !== undefined) return kept(why);
      this.log.warn("recovery: held publication final cleared; falling back to the archive", {
        run_id: record.runId, generation: record.generation, reason: why });
      return { state: cleared.state, captureId: cleared.captureId, reason: why, held: "fallback",
        ...(HELD_FINAL_FALLBACK_REASONS.has(why) ? {} : { heldUnattested: true as const }) };
    };
    try {
      if (!this.client.hasFeature?.("recovery_inventory_v1") || !(await this.inactiveInventory(record))) return this.unmet("record_or_run_state", kept());
      if (!await prove() || !await this.inactiveInventory(record)) return this.unmet("source_proof", kept());
      if (residueQuarantine() !== undefined) { this.operatorRefuse("worker_quarantined"); return { ...quarantinedOutcome(record.captureId), held: "kept" }; }
      const hold = await this.heldOperationState(record);
      if (hold !== "open" && !await this.finalHoldAllowsReplay(record, hold)) return this.heldStopped(record, hold);
      if (residueQuarantine() !== undefined) { this.operatorRefuse("worker_quarantined"); return { ...quarantinedOutcome(record.captureId), held: "kept" }; }
      if (hold === "settled" && ((await this.requireRecord(record)).holdSettlement ?? replay?.verified)?.state !== "released") return this.heldStopped(record, "settled");
      let replayProof: RecoveryExactHold | undefined;
      if (hold === "settled" && !this.client.hasFeature?.("recovery_held_publication_v1") &&
          !this.client.hasHeldPublicationV2?.()) {
        // Re-read the MAC-verified journal after observation: only its unchanged saved body
        // and exact binding can recover an ACK. Policy settlements never qualify.
        const current = await this.requireRecord(record);
        const settled = current.holdSettlement ?? replay?.verified;
        if (!current.exactHoldBinding || settled?.state !== "released" ||
            settled.final_receipt?.kind !== "held_publication" ||
            settled.run_id !== current.runId || settled.generation !== current.generation ||
            settled.hold_id !== current.exactHoldBinding.holdId || settled.repo_id !== current.exactHoldBinding.repoId ||
            canonicalJson(current.finalRequest) !== canonicalJson(request) ||
            canonicalJson(settled.final_receipt) !== canonicalJson(request.disposition) ||
            (request.evidence !== undefined && request.evidence !== settled.release_evidence)) return this.heldStopped(record, "settled");
        replayProof = settled;
      }
      if (!await this.restrictionsAllowCapturedC(record)) return this.unmet("restrictions", kept());
      if (!await this.refusalSealAllows(record)) return this.unmet("refusal_seal", kept());
      // issue #4481: the seal awaits git I/O, so a latch that landed meanwhile is re-checked synchronously here.
      if (residueQuarantine() !== undefined) { this.operatorRefuse("worker_quarantined"); return { ...quarantinedOutcome(record.captureId), held: "kept" }; }
      // issue #4158: synchronous custody pre-check before the point of no return (a refusal is the catch arm's).
      // Issue #5162: a held unjournaled selection keeps the held request pending; rechecked here, after the awaited proofs.
      if (!replay && this.selectionVetoes(record.runId, record.generation!)) return this.unmet("unjournaled_selection_held", kept("unjournaled_selection_held"));
      this.checkCustody(record.runId, record.generation);
      // The operator's last client checkpoint and point of no return; nothing is awaited before the POST.
      if (replay) this.operatorBeforePost(replay);
      const guard = replay ? undefined : this.selectionDispatchGuard(record.runId, record.generation!);
      const release = () => replayProof
        ? this.client.releaseRecoveryCustody(record.runId, record.generation, request.evidence, request.disposition, MaintenanceBudget.current()?.signal, replayProof)
        : (MaintenanceBudget.current() ? this.client.releaseRecoveryCustody(record.runId, record.generation, request.evidence, request.disposition, MaintenanceBudget.current()!.signal) : this.client.releaseRecoveryCustody(record.runId, record.generation, request.evidence, request.disposition));
      const ack = await this.recoveryRPC(() => guard ? withReleaseDispatchGuard(guard, release) : release());
      if (!ack || typeof ack !== "object") { this.operatorRefuse("replay_ack_mismatch"); return kept("held_publication_unreadable_answer"); }
      if (ack.retained === true) {
        const reason: HeldFinalRetainedReason | undefined = typeof ack.reason === "string" &&
          (HELD_FINAL_RETAINED_REASONS as readonly string[]).includes(ack.reason)
          ? ack.reason as HeldFinalRetainedReason : undefined;
        if (ack.run_id !== record.runId || ack.generation !== record.generation || ack.released !== false ||
            ack.holds_released !== 0 || reason === undefined) { this.operatorRefuse("replay_ack_mismatch"); return kept("held_publication_unreadable_answer"); }
        if (HELD_FINAL_FALLBACK_REASONS.has(reason)) return await clearHeld(reason);
        this.log.warn("recovery: held publication final retained by the api; exact request kept", {
          run_id: record.runId, generation: record.generation, reason });
        this.operatorRefuse("replay_ack_mismatch");
        return kept(reason);
      }
      if (ack.run_id !== record.runId || ack.generation !== record.generation || ack.released !== true || ack.holds_released !== 1) {
        this.operatorRefuse("replay_ack_mismatch");
        return kept("held_publication_unreadable_answer");
      }
      if (residueQuarantine() !== undefined) {
        this.log.warn("recovery: held final release returned while the worker is quarantined; local evidence kept unacknowledged",
          { run_id: record.runId, generation: record.generation });
        this.operatorRefuse("worker_quarantined");
        return { ...quarantinedOutcome(record.captureId), held: "kept" };
      }
      const acknowledged = await this.writeRestrictionCheckedRecord(record, cur =>
        canonicalJson(cur.finalRequest) === canonicalJson(request)
          ? { ...cur, finalAcknowledged: true } : undefined);
      if (!acknowledged.finalAcknowledged) { this.operatorRefuse("replay_ack_not_persisted"); return kept(); }
      MaintenanceBudget.current()?.check();
      this.onAuthoritativeGenerationReleased?.(record.runId, record.generation!);
      // The operator resolution runs the cleanup itself, under its own expectation.
      if (!replay) await this.forgetGenerationWithinCycle(record.runId, record.generation!);
      return { state: record.state, captureId: record.captureId, held: "acked" };
    } catch (err) { MaintenanceBudget.current()?.check();
      // issue #4158: a definite custody refusal sent no POST: keep the held request and the open hold,
      // with no retainFinal write, no clearHeld/downgrade and no attempt charge. Above the operator
      // pre-POST rethrow and the 400 arm on purpose.
      if (err instanceof CustodyFenceRefusal) return this.custodyFence(kept("custody_fence"));
      // Issue #5162: a selection veto sent no POST; keep the held request, no retainFinal and no attempt charge.
      if (err instanceof UnjournaledSelectionVeto) return this.unmet("unjournaled_selection_held", kept("unjournaled_selection_held"));
      // Before the POST an operator replay writes and clears nothing: the error is the caller's.
      if (replay && !replay.posted) throw err;
      // 400 is the strict-decode refusal of an api that rolled back past this kind. Everything else
      // (transport, timeout, 5xx, the typed client-side feature absence) proves nothing: keep.
      if (err instanceof RequestError && err.status === 400) return await clearHeld("held_publication_downgrade_400");
      const cls = await classifyUploadFailure(err, record);
      const retainedReason = cls.kind === "credential" ? "credential_rejected" :
        err instanceof RequestError && [403, 409].includes(err.status) ? "final_retry_refused" : "final_retry_unknown";
      await this.retainFinal(record, retainedReason, err,
        cls.kind === "credential" || (err instanceof RequestError && [403, 409].includes(err.status)));
      if (cls.kind === "credential") this.credentialBlockedAt = this.now();
      this.operatorRefuse("replay_failed:" + retainedReason);
      return kept(cls.kind === "transient" ? cls.reason ?? "upload_transient" : cls.reason);
    }
  }

  /**
   * Issue #2545: journal and (when the run has stopped executing) send a held_publication FINAL for
   * the frozen record whose `publicationId` the api created on the forge (step A answered `created`).
   *
   * The FINAL is MINTED here, under the exact open guarded hold, on the caller's local quiescence
   * proof (the same proof `freezeInventory` accepts with `locallyQuiescent`): the record then carries
   * the identity for a crash or a lost ACK to replay verbatim. It is SENT here only when this
   * coordinator no longer sees the run executing; in a live flight the runner's source boundary
   * would refuse the proof, so the journaled request is left for the live re-drive after execute().
   *  - `acked`: the api released the hold against the forge ref; local cleanup ran.
   *  - `kept`: the journaled held request and the open hold stay (pending, non-definitive).
   *  - `fallback`: nothing held is journaled (it could not be minted, or the api definitively refused
   *    and the request was cleared); the caller captures an archive on the SAME record.
   * Never throws.
   */
  async releaseHeldPublication(record: RecoveryRecord, publicationId: string): Promise<"acked" | "kept" | "fallback" | "settled"> {
    if (!this.enabled || !HELD_PUBLICATION_ID_RE.test(publicationId)) return "fallback";
    if (residueQuarantine() !== undefined) return "kept";
    try {
      return await this.withCancellationAttempt(record, () => this.inAuthority(async () =>
        runCaptureCycle(await this.cycleKey(record), "wait", async () => {
          const released = await this.releaseHeldWithinCycle(record, publicationId);
          return released === "fallback_unattested" ? "fallback" : released;
        })));
    } catch (err) { MaintenanceBudget.current()?.check();
      this.log.warn("recovery: held publication final not completed; custody retained", {
        run_id: record.runId, generation: record.generation, error: errText(err) });
      return "kept";
    }
  }

  /** `fallback_unattested` is a cleared held FINAL whose cause the server did not state (see RecoveryOutcome.heldUnattested). */
  private async releaseHeldWithinCycle(record: RecoveryRecord, publicationId: string): Promise<"acked" | "kept" | "fallback" | "fallback_unattested" | "settled"> {
    let latest = await this.readLatest(record);
    if (latest.kind !== "ok") return "kept" as const;
    let cur = latest.record;
    if (cur.finalAcknowledged) return "acked" as const;
    if (!cur.finalRequest) {
      const hold = await this.heldOperationState(cur);
      if (hold !== "open") return hold === "settled" ? "settled" as const : "kept" as const;
    }
    if (!cur.inventoryGuarded || !cur.coverageDigest || cur.captureId !== record.captureId ||
        typeof cur.generation !== "number" || !this.client.hasFeature?.("recovery_inventory_v1")) return "fallback" as const;
    if (cur.finalRequest && cur.finalRequest.disposition.kind !== "held_publication") return "kept" as const;
    if (!cur.finalRequest) {
      if (!(await this.openInventoryHold(cur)) || residueQuarantine() !== undefined) return "kept" as const;
      if (!this.newProductionAllowed(cur)) return "kept" as const;
      cur = await this.writeRestrictionCheckedRecord(cur, c => c.finalRequest || c.finalAcknowledged ? undefined : ({
        ...c, finalRequest: { disposition: { kind: "held_publication", publication_id: publicationId,
          source_sha: c.sourceSha, coverage_digest: c.coverageDigest! } },
      }));
      if (cur.finalRequest?.disposition.kind !== "held_publication") return "kept" as const;
    }
    // The replayed identity wins over a differing caller id: it is what the api may already hold.
    if (this.isExecuting(cur.runId)) return "kept" as const;
    const outcome = await this.finalizeInventory(cur, false, "deny");
    if (outcome?.held) return outcome.held === "fallback" && outcome.heldUnattested ? "fallback_unattested" : outcome.held;
    latest = await this.readLatest(cur);
    if (latest.kind !== "ok") return "kept" as const;
    if (latest.record.finalAcknowledged) return "acked" as const;
    return latest.record.finalRequest?.disposition.kind === "held_publication" ? "kept" as const : "fallback" as const;
  }

  /** Persist `finalAcknowledged` for an accepted reconcile answer already proven equal to the saved FINAL.
   *  Shared by reconcileInventory's accepted branch and the pre-gate recovery. Returns whether it acknowledged. */
  private async acknowledgeAcceptedArchive(record: RecoveryRecord, saved: NonNullable<RecoveryRecord["finalRequest"]>,
    prove: () => Promise<boolean>): Promise<boolean> {
    if (!await prove() || !await this.inactiveInventory(record) || residueQuarantine() !== undefined) return false;
    const current = await this.writeRestrictionCheckedRecord(record, cur =>
      residueQuarantine() === undefined && canonicalJson(cur.finalRequest) === canonicalJson(saved) &&
      cur.generation === record.generation && cur.serverCaptureId === record.serverCaptureId && !cur.finalAcknowledged
        ? { ...cur, finalAcknowledged: true } : undefined);
    MaintenanceBudget.current()?.check();
    if (!current.finalAcknowledged) return false;
    this.onAuthoritativeGenerationReleased?.(record.runId, record.generation!);
    return true;
  }

  /**
   * issue #4481: a saved FINAL the api may already have accepted must still be recoverable when the refusal
   * gate is ineligible, because its release is committed and only the local ACK is missing. Acts ONLY on
   * proof that the exact saved request was accepted; never POSTs a release, never writes a retained reason,
   * reopens a hold or rewrites the record otherwise. The operator replay (which never writes) is not served.
   *  - archive: the accepted-only half of reconcileInventory (same request, same validation).
   *  - settled / held_publication: the observed closed hold must carry the exact saved receipt.
   */
  private async recoverAcceptedFinalBeforeGate(record: RecoveryRecord, prove: () => Promise<boolean>): Promise<RecoveryOutcome | "acked" | undefined> {
    const saved = record.finalRequest;
    if (!saved || this.operatorReplay.getStore()) return undefined;
    try {
      if (saved.disposition.kind === "archive") {
        if (!record.serverCaptureId || !record.coverageDigest || !record.generation ||
            !hasJournaledBundle(record) || !this.client.hasFeature?.("recovery_inventory_v1") ||
            !this.client.reconcileRecoveryCapture) return undefined;
        if (!await prove() || !await this.inactiveInventory(record) || residueQuarantine() !== undefined) return undefined;
        const response = await this.recoveryRPC(() => this.client.reconcileRecoveryCapture!(record.runId, record.serverCaptureId!, {
          generation: record.generation!, source_sha: record.sourceSha, coverage_digest: record.coverageDigest!,
          checksum: record.checksum!, byte_size: record.byteSize!,
        }, ...this.passSignalArgs()));
        if (residueQuarantine() !== undefined) return quarantinedOutcome(record.captureId);
        if (!await this.restrictionsAllowCapturedC(record)) return undefined;
        if (!response || typeof response !== "object" || Array.isArray(response) ||
            response.run_id !== record.runId || response.generation !== record.generation ||
            response.capture_id !== record.serverCaptureId! || response.outcome !== "accepted" ||
            !acceptedReceiptMatchesSaved(response, saved)) return undefined;
        return await this.acknowledgeAcceptedArchive(record, saved, prove) ? "acked" : undefined;
      }
      // settled and held_publication: observe the hold (this records a closed hold's settlement) and ACK only
      // on the exact saved receipt.
      if (await this.heldOperationState(record) !== "settled") return undefined;
      if (!await prove() || !await this.inactiveInventory(record) || residueQuarantine() !== undefined) return undefined;
      const acknowledged = await this.writeRestrictionCheckedRecord(record, cur =>
        residueQuarantine() === undefined && !cur.finalAcknowledged &&
        canonicalJson(cur.finalRequest) === canonicalJson(saved) &&
        cur.holdSettlement !== undefined && receiptMatches(cur.holdSettlement, saved)
          ? { ...cur, finalAcknowledged: true } : undefined);
      MaintenanceBudget.current()?.check();
      if (!acknowledged.finalAcknowledged) return undefined;
      this.onAuthoritativeGenerationReleased?.(record.runId, record.generation!);
      return "acked";
    } catch (err) {
      MaintenanceBudget.current()?.check();
      this.rethrowPredecessorAuthority(err);
      return undefined;
    }
  }

  /** One atomic reconciliation attempt; failures keep custody and every saved identity. */
  private async reconcileInventory(record: RecoveryRecord, prove: () => Promise<boolean>, status?: RecoveryCaptureStatusResponse): Promise<RecoveryOutcome | void> {
    if (!record.serverCaptureId || !record.coverageDigest || !record.generation ||
        !hasJournaledBundle(record) || !this.client.hasFeature?.("recovery_inventory_v1")) return;
    const unknown = (): RecoveryOutcome | void => record.finalRequest
      ? { state: record.state, captureId: record.captureId, reason: "final_retry_unknown" } : undefined;
    try {
      if (!await prove() || !await this.inactiveInventory(record) || residueQuarantine() !== undefined) return;
      if (!this.client.reconcileRecoveryCapture) return unknown();
      const response = await this.recoveryRPC(() => this.client.reconcileRecoveryCapture!(record.runId, record.serverCaptureId!, {
        generation: record.generation!, source_sha: record.sourceSha, coverage_digest: record.coverageDigest!,
        checksum: record.checksum!, byte_size: record.byteSize!,
      }, ...this.passSignalArgs()));
      if (residueQuarantine() !== undefined) return quarantinedOutcome(record.captureId);
      if (!await this.restrictionsAllowCapturedC(record)) return;
      if (!response || typeof response !== "object" || Array.isArray(response) ||
          response.run_id !== record.runId || response.generation !== record.generation ||
          response.capture_id !== record.serverCaptureId!) return unknown();
      if (response.outcome === "accepted") {
        const saved = record.finalRequest;
        if (!saved || !acceptedReceiptMatchesSaved(response, saved)) return unknown();
        await this.acknowledgeAcceptedArchive(record, saved, prove);
        return;
      }
      if (response.outcome === "retained") {
        // api/internal/recovery/reconcile.go emits only these bounded protocol reasons.
        if (response.final_receipt !== undefined || response.release_evidence !== undefined ||
            typeof response.reason !== "string" || (!INVENTORY_RECONCILE_ATTENTION_REASONS.has(response.reason) &&
              response.reason !== "capture_available" && response.reason !== "generation_not_ended")) return unknown();
        const reason = response.reason;
        if (reason === "capture_available" || reason === "generation_not_ended") return unknown();
        const current = await this.writeExistingRecord(record, cur =>
          residueQuarantine() === undefined && !cur.finalAcknowledged &&
          cur.reason !== reason && canonicalJson(cur) === canonicalJson(record) ? { ...cur, reason } : undefined);
        if (current.reason !== reason) return;
        if (record.reason !== reason) this.log.warn("recovery: inventory requires owner attention", {
          run_id: current.runId, generation: current.generation, reason,
        });
        return { state: current.state, captureId: current.captureId, reason };
      }
      if (response.final_receipt !== undefined || response.release_evidence !== undefined ||
          response.outcome !== "replaceable" || response.reason !== undefined) return unknown();
      // Saved thin FINALs send without a capture-status lookup. Only a validated
      // replaceable response needs that additional proof; accepted/retained wins first.
      if (!status && record.selfContained === false && record.finalRequest?.disposition.kind === "archive") {
        status = await this.recoveryRPC(() => this.client.getRecoveryCaptureStatus(record.runId, record.serverCaptureId!));
        if (residueQuarantine() !== undefined) return quarantinedOutcome(record.captureId);
      }
      if (!status || !replaceableInventoryStatus(status, record, this.now())) return unknown();
      // A predecessor never discards a saved FINAL request: its release may already have been committed behind a lost
      // ACK, and a replacement identity could not replay it. The request, capture id and bundle stay exactly as saved.
      if (record.finalRequest && this.predecessorScope.getStore()) {
        await this.retainFinal(record, "final_retry_unknown");
        return unknown();
      }
      if (!await this.openInventoryHold(record)) return;
      if (!this.newProductionAllowed(record)) return { state: record.state, captureId: record.captureId, held: "kept" };
      if (!await prove() || !await this.inactiveInventory(record) || residueQuarantine() !== undefined) return;
      await this.writeRestrictionCheckedRecord(record, cur => {
        if (residueQuarantine() !== undefined || cur.finalAcknowledged ||
            !cur.inventoryGuarded || cur.generation !== record.generation ||
            canonicalJson(cur.coverageContext) !== canonicalJson(record.coverageContext) ||
            canonicalJson(cur.originalRoots) !== canonicalJson(record.originalRoots) ||
            cur.state !== record.state || cur.serverCaptureId !== record.serverCaptureId ||
            cur.sourceSha !== record.sourceSha || cur.coverageDigest !== record.coverageDigest ||
            cur.checksum !== record.checksum || cur.byteSize !== record.byteSize ||
            cur.reserveIdempotencyKey !== record.reserveIdempotencyKey ||
            canonicalJson(cur.finalRequest) !== canonicalJson(record.finalRequest)) return;
        const next = { ...cur, state: "bundled" as const, reserveIdempotencyKey: randomUUID() };
        delete next.serverCaptureId;
        delete next.finalRequest;
        delete next.finalAcknowledged;
        delete next.reason;
        return next;
      });
    } catch (err) { MaintenanceBudget.current()?.check();
      this.rethrowPredecessorAuthority(err);
      if (record.finalRequest) await this.retainFinal(record, "final_retry_unknown", err);
      else this.log.warn("recovery: capture reconciliation pending; custody retained", { run_id: record.runId, error: errText(err) });
      return unknown();
    }
  }

  /** One probe per entry, before queueing. Unknown custody grants no new authority.
   * Nested work keeps even an expired ambient object; only its creator disposes it. */
  private async withCancellationAttempt<T>(record: RecoveryRecord, action: () => Promise<T>, attempts?: Map<string, MaintenanceBudget>, onCancellationObserved?: () => MaintenanceBudget): Promise<T> {
    if (!this.bindinglessObservations.getStore()) {
      return this.bindinglessObservations.run(new Map(), () =>
        this.withCancellationAttempt(record, action, attempts, onCancellationObserved));
    }
    const key = `${record.runId}:${record.generation}`;
    if (MaintenanceBudget.isAttempt(key)) {
      MaintenanceBudget.current()?.check();
      return action();
    }
    let owned: MaintenanceBudget | undefined;
    const factory = () => {
      const cached = attempts?.get(key);
      if (cached) return cached;
      const budget = onCancellationObserved?.() ?? this.testHooks?.maintenanceBudget?.() ?? new MaintenanceBudget();
      attempts?.set(key, budget);
      if (!attempts && !onCancellationObserved) owned = budget;
      return budget;
    };
    try {
      return await MaintenanceBudget.runAttempt(key, factory, async () => {
        // An expired object from this pass must stop before journal reads or the entry probe.
        if (attempts?.has(key)) MaintenanceBudget.observeCancellation();
        MaintenanceBudget.current()?.check();
        let trusted = record;
        if (record.captureId && !MaintenanceBudget.current()) {
          try { trusted = await this.requireRecord(record); }
          catch (error) { if (error instanceof RecordGoneError) return action(); throw error; }
        }
        if (!MaintenanceBudget.current()) {
          try {
            if (settledRefusesWork(trusted)) {
              // Refusal-only work, including no-FINAL records, needs no entry probe.
            } else if (trusted.holdSettlement?.run_status === "cancelled" &&
                trusted.holdSettlement.current_claim_generation >= trusted.generation!) {
              MaintenanceBudget.observeCancellation();
            } else if (trusted.captureId && trusted.inventoryGuarded && !trusted.exactHoldBinding &&
                !trusted.finalAcknowledged && !trusted.completionReceipt && this.client.getBindinglessRecoveryHold) {
              if (!this.bindinglessObservations.getStore()!.has(canonicalJson([trusted.runId, trusted.generation]))) {
                const state = await this.heldOperationState(trusted, undefined, true);
                if (state !== "settled" && !MaintenanceBudget.current()) {
                  const own = await this.recoveryRPC(() => this.client.getRunOwnership?.(trusted.runId, ...this.passSignalArgs()));
                  if (own?.status === "cancelled" && own.inventory_guarded === true &&
                      Number.isSafeInteger(own.claim_generation) && own.claim_generation! >= trusted.generation!)
                    MaintenanceBudget.observeCancellation();
                }
              }
            } else if (trusted.finalRequest && trusted.exactHoldBinding && !trusted.holdSettlement) {
              await this.heldOperationState(trusted);
            } else if (trusted.exactHoldBinding) {
              const binding = trusted.exactHoldBinding;
              const exact = await this.recoveryRPC(() => this.client.getExactRecoveryHold?.(trusted.runId, trusted.generation!, binding, ...this.passSignalArgs()));
              if (exact && exact.run_id === trusted.runId && exact.generation === trusted.generation &&
                  exact.hold_id === binding.holdId && exact.repo_id === binding.repoId &&
                  exact.inventory_guarded === true && ["open", "released", "discarded"].includes(exact.state) &&
                  exact.run_status === "cancelled" && Number.isSafeInteger(exact.current_claim_generation) &&
                  exact.current_claim_generation >= trusted.generation!) MaintenanceBudget.observeCancellation();
            } else {
              const own = await this.recoveryRPC(() => this.client.getRunOwnership?.(trusted.runId, ...this.passSignalArgs()));
              if (own && own.status === "cancelled" && Number.isSafeInteger(own.claim_generation) &&
                  typeof trusted.generation === "number" && own.claim_generation! >= trusted.generation &&
                  (!trusted.inventoryGuarded || own.inventory_guarded === true)) MaintenanceBudget.observeCancellation();
            }
          } catch { MaintenanceBudget.current()?.check(); /* Missing status grants no maintenance authority. */ }
        }
        const run = async () => {
          MaintenanceBudget.current()?.check();
          const result = await action();
          MaintenanceBudget.current()?.check();
          return result;
        };
        const budget = MaintenanceBudget.current();
        const passSignal = this.passSignal.getStore();
        const signal = passSignal ? maintenanceSignal(passSignal) : budget?.signal;
        return signal && this.git.withRecoveryOperation
          ? this.git.withRecoveryOperation(signal, Infinity, run) : run();
      });
    } finally { owned?.dispose(); }
  }

  /** Shared foreground/boot/live ordering, serialized once per frozen generation. */
  async operateFrozenInventory(input: CaptureInput, options: FrozenOperationOptions = {}): Promise<RecoveryOutcome> {
    if (!this.enabled || residueQuarantine() !== undefined) return quarantinedOutcome(input.record.captureId);
    const run = () => this.withCancellationAttempt(input.record, () => this.inAuthority(async () =>
      runCaptureCycle(await this.cycleKey(input.record), "wait",
        () => this.frozenOperationCycle(input, options))), undefined, input.onCancellationObserved);
    if (!options.predecessor) return run();
    // A predecessor scope is entered only for a lower generation than the executing claim and never inside an
    // operator replay; anything else is refused before any read, capture or write.
    const predecessor = options.predecessor;
    const generation = input.record.generation;
    if (this.operatorReplay.getStore() || typeof generation !== "number" || !Number.isSafeInteger(generation) ||
        !Number.isSafeInteger(predecessor.claimGeneration) || generation >= predecessor.claimGeneration) {
      return { state: input.record.state, captureId: input.record.captureId, reason: "predecessor_observation_refused", held: "kept" };
    }
    const scope: PredecessorScope = {
      runId: input.record.runId, generation, captureId: input.record.captureId,
      claimGeneration: predecessor.claimGeneration, repoId: predecessor.repoId, boundary: predecessor.boundary,
      live: predecessor.live, allowance: predecessor.uploadAllowance, measurements: predecessor.measurements, ended: false,
    };
    try {
      const outcome = await this.predecessorScope.run(scope, run);
      return scope.integrityFailure === undefined ? outcome : { ...outcome, predecessor: { integrityFailure: scope.integrityFailure } };
    } finally {
      scope.ended = true;
      if (scope.integrityFailure !== undefined && predecessor.integrity) predecessor.integrity.failure ??= scope.integrityFailure;
    }
  }

  private async frozenOperationCycle(input: CaptureInput, options: FrozenOperationOptions = {}): Promise<RecoveryOutcome> {
    let record = await this.requireRecord(input.record);
    const outcome = (held: NonNullable<RecoveryOutcome["held"]>): RecoveryOutcome =>
      ({ state: record.state, captureId: record.captureId, held });
    const predecessor = this.predecessorScope.getStore();
    if (predecessor) return this.predecessorCycle(input, record, predecessor);
    if (record.finalAcknowledged) return outcome("acked");
    // Immutable FINAL and valid self-contained archives always precede new held work.
    const selfContainedArchive = record.state === "uploaded" && record.selfContained === true &&
      record.prerequisiteShas?.length === 0;
    const replayedHeld = record.finalRequest?.disposition.kind === "held_publication";
    if (record.finalRequest || selfContainedArchive) {
      // Saved-request replay (and a self-contained archive) mints no thin FINAL: explicit deny.
      const final = await this.finalizeInventory(record, true, "deny");
      const latest = await this.readLatest(record);
      if (latest.kind === "gone") return final ?? outcome("acked");
      if (latest.kind !== "ok") return outcome("kept");
      record = latest.record;
      // Reconciliation may have invalidated the old capture and moved this same
      // record back to bundled. Judge the fresh state before deciding to stop.
      const stillArchived = record.state === "uploaded" && record.selfContained === true &&
        record.prerequisiteShas?.length === 0;
      if (record.finalRequest || record.finalAcknowledged || stillArchived) return final ?? outcome("kept");
      if (replayedHeld) {
        const hold = await this.heldOperationState(record, input.signal);
        if (hold !== "open") return this.heldStopped(record, hold);
        // Grant 3: the replayed held FINAL definitively fell back in this pass.
        return this.captureCycle({ ...input, record }, final?.held === "fallback" && !final.heldUnattested ? "grant" : "deny");
      }
    }
    let hold = await this.heldOperationState(record, input.signal);
    if (hold !== "open") return this.heldStopped(record, hold);
    let unattestedFallback = false;
    if (record.heldCreateUncertain) {
      if (!this.client.publishHeld || input.signal?.aborted || residueQuarantine() !== undefined) return outcome("kept");
      try {
        // HeldPublishGate reconciles an existing invocation before reading the body.
        // Without a marker, the empty invalid pack fails pre-verification before heldInvoke.
        // Known invocations remain read-back-only. An empty-pack refusal can also
        // mean the first request never arrived; a full retry still uses the same server marker.
        const response = await this.recoveryRPC(() => this.client.publishHeld!(record.runId, record.generation!, record.sourceSha,
          record.coverageDigest!, Buffer.alloc(0), maintenanceSignal(input.signal)));
        // #5338: `excluded_origin` means no create was sent, so it ends the uncertainty like
        // create_refused and the work is archived. The api marks a create only under the run lock, on a
        // finished run that passed the same origin exclusions, and a finished run never gains an
        // excluded origin or a proceeded plan afterwards. A lost first answer would otherwise leave this
        // work on the worker for good. Only the server's own refusal statuses count; every other
        // refusal stays kept.
        const excludedOrigin = !response.ok && response.reason === "excluded_origin" &&
          response.httpStatus !== undefined && HELD_REFUSAL_STATUSES.has(response.httpStatus);
        if (excludedOrigin) {
          record = await this.writeExistingRecord(record, cur => ({ ...cur, heldCreateUncertain: false }));
          hold = await this.heldOperationState(record, input.signal);
          if (hold !== "open") return this.heldStopped(record, hold);
          return this.captureCycle({ ...input, record }, "grant");
        }
        if (!response.ok && response.reason !== "pack_invalid") return outcome("kept");
        if (response.ok) {
          const body = response.body;
          if (body.tip !== record.sourceSha || body.ref !== `refs/uzi-held/${record.runId}/${record.generation}` ||
              !HELD_PUBLICATION_ID_RE.test(body.publication_id)) return outcome("kept");
          if (body.state === "created") {
            record = await this.writeRestrictionCheckedRecord(record, cur => ({ ...cur, heldCreateUncertain: false,
              finalRequest: { disposition: { kind: "held_publication", publication_id: body.publication_id,
                source_sha: cur.sourceSha, coverage_digest: cur.coverageDigest! } } }));
            const released = await this.releaseHeldWithinCycle(record, body.publication_id);
            if (released !== "fallback" && released !== "fallback_unattested") return outcome(released);
            unattestedFallback = released === "fallback_unattested";
          } else if (body.state === "refused" && body.reason === "create_refused") {
            record = await this.writeExistingRecord(record, cur => ({ ...cur, heldCreateUncertain: false }));
          } else return outcome("kept");
          hold = await this.heldOperationState(record, input.signal);
          if (hold !== "open") return this.heldStopped(record, hold);
          // Grant 3: only the two held fallbacks above (create_refused, or a created ref that fell back) reach here.
          return this.captureCycle({ ...input, record }, unattestedFallback ? "deny" : "grant");
        }
        // An empty probe can fail before any invocation exists. It is not proof
        // of absence: retry the same frozen pack through the API's existing
        // locked at-most-once invocation marker, never a second remote create.
      } catch { MaintenanceBudget.current()?.check(); return outcome("kept"); }
    }
    if (!this.newProductionAllowed(record)) {
      return hasJournaledBundle(record) ? this.captureCycle({ ...input, record }, "deny") : outcome("kept");
    }
    const uncertainCreate = record.heldCreateUncertain === true;
    const v2 = this.client.hasHeldPublicationV2?.() === true;
    // Missing new held metadata cannot grant publication authority, but it must
    // preserve the pre-existing guarded archive path for boot and legacy journals.
    // Grant 1: the held refusal is unchanged; only a non-uncertain create may archive-mint a thin FINAL.
    if (v2 && (!record.exactHoldBinding || !record.heldPolicy)) return uncertainCreate ? outcome("kept") : this.captureCycle({ ...input, record }, "grant");
    // Grant 4 reads one feature snapshot, taken once for this cycle.
    const featureGrant = !v2 && this.closureOnlyFeatureSnapshot();
    let ineligibleObserved = false;
    let terminal = options.terminal;
    if (v2) {
      terminal = undefined;
      try {
        const exact = record.exactHoldBinding && await this.recoveryRPC(() => this.client.getExactRecoveryHold?.(
          record.runId, record.generation!, record.exactHoldBinding!, maintenanceSignal(input.signal)));
        if (exact && exact.run_id === record.runId && exact.generation === record.generation &&
            exact.hold_id === record.exactHoldBinding!.holdId && exact.repo_id === record.exactHoldBinding!.repoId &&
            exact.inventory_guarded === true && exact.state === "open" &&
            Number.isSafeInteger(exact.current_claim_generation) && exact.current_claim_generation >= record.generation!) {
          if (["failed", "cancelled", "completed"].includes(exact.run_status)) {
            terminal = { status: exact.run_status as "failed" | "cancelled" | "completed",
              fail_origin: options.terminal?.fail_origin };
            if (exact.run_status === "cancelled") MaintenanceBudget.observeCancellation();
          } else if (KNOWN_RUN_STATUSES.has(exact.run_status)) {
            // Grant 2 evidence: a new, successful, exactly matching open guarded observation of a non-terminal run.
            ineligibleObserved = true;
          }
        }
      } catch { MaintenanceBudget.current()?.check(); /* Unknown terminal eligibility retains the archive policy. */ }
    } else if (!options.foreground) {
      try {
        const own = await this.recoveryRPC(() => this.client.getRunOwnership?.(record.runId, ...this.passSignalArgs()));
        if (own?.status === "cancelled" && own.inventory_guarded === true && Number.isSafeInteger(own.claim_generation) && own.claim_generation! >= record.generation!) MaintenanceBudget.observeCancellation();
        terminal = own && Number.isSafeInteger(own.claim_generation) &&
          own.claim_generation! >= record.generation! &&
          ["failed", "cancelled", "completed"].includes(own.status)
          ? { status: own.status as "failed" | "cancelled" | "completed" } : undefined;
      } catch { MaintenanceBudget.current()?.check(); terminal = undefined; }
    }
    const eligible = isCodePublishingKind(record.kind) && terminal && (v2 || (options.foreground && terminal.status === "failed" &&
      this.client.hasFeature?.("recovery_held_publication_v1"))) &&
      terminal.fail_origin !== "push_secret_blocked" && terminal.fail_origin !== "worker_residue_blocked";
    if (uncertainCreate && !eligible) return outcome("kept");
    // Grant 2: proven ineligibility only. A held-eligible completed run's archive first-attempt is denied,
    // so it cannot pre-empt held; unknown eligibility never grants.
    const provenIneligible = !isCodePublishingKind(record.kind) ||
      options.terminal?.fail_origin === "push_secret_blocked" || options.terminal?.fail_origin === "worker_residue_blocked" ||
      ineligibleObserved;
    // Completed runs attempt the archive first, on precisely this identity.
    let archived: RecoveryOutcome | undefined;
    if (!eligible || (terminal?.status === "completed" && !uncertainCreate)) {
      archived = await this.captureCycle({ ...input, record }, !eligible && (provenIneligible || featureGrant) ? "grant" : "deny");
      const latest = await this.readLatest(record);
      if (latest.kind === "gone") return archived;
      if (latest.kind !== "ok") return outcome("kept");
      record = latest.record;
      if (!eligible || record.finalRequest || record.finalAcknowledged) return archived;
      const thin = record.selfContained === false && Array.isArray(record.prerequisiteShas) &&
        record.prerequisiteShas.length > 0 && hasJournaledBundle(record);
      if (!thin && !record.archiveRefusal) return archived;
    }
    if (residueQuarantine() !== undefined) return archived ?? outcome("kept");
    if (!record.heldPolicy || !this.client.publishHeld) return uncertainCreate ? outcome("kept") : archived ?? this.captureCycle({ ...input, record }, "deny");
    let publicationId: string | undefined;
    let result: "fallback" | "kept" | "settled" = uncertainCreate ? "kept" : "fallback";
    // Grant 3 needs a fallback attested in this pass (a server refusal or a deterministic local refusal).
    // A thrown, timed-out, malformed or otherwise unknown held result is a fallback without attestation.
    let attested = false;
    const publish = async (prove: () => Promise<boolean>) => {
      if (!await prove() || !await this.frozenCoverageProven(record)) { result = "kept"; return; }
      // A frozen policy may predate durable excluded-root knowledge. This denial
      // gates overrides too; it never attests a held refusal or grants closure.
      if (!await this.restrictionsAllowCapturedC(record)) { result = "fallback"; attested = false; return; }
      const git = this.git;
      const prepare = async () => options.prepare ? options.prepare(record) :
        git.resolveCheckpointRange && git.secretScanCheckpointRange && git.ancestry &&
        git.rangeTouchesWorkflows && git.changedFilesNoRenames && git.checkpointPack
          ? await prepareFrozenHeld({ git: git as HeldGit, barePath: input.barePath,
            branch: record.branch, sourceSha: record.sourceSha, policy: record.heldPolicy!, deadlineMs: 30_000,
            // PRD 4416 M2: the held range is searched for the run's secret variable values, or not packed at all.
            ...await this.packNeedles(record.runId, input.signal),
            // No claim here, so no key forms: a provider-bound policy (providerKeyScan) fails closed.
            literals: [],
            remediationHold: async () => !await this.restrictionsAllowCapturedC(record) })
          : { reason: "preparation_unavailable" };
      const prepared = await prepare().catch(() => ({ reason: "preparation_failed" }));
      if (!("pack" in prepared)) {
        // A fresh finding remains a remediation hold after restart even if a later
        // scanner changes its verdict on these same immutable bytes.
        if (["secret_found", "workflow_change", "ci_config_guard"].includes(prepared.reason)) attested = true;
        if (prepared.reason === "secret_found") {
          record = await this.writeExistingRecord(record, cur => ({ ...cur,
            heldPolicy: { ...cur.heldPolicy!, blocked: true } }));
        }
        if (!await prove() || !await this.frozenCoverageProven(record)) result = "kept";
        return;
      }
      if (!await prove() || !await this.frozenCoverageProven(record)) { result = "kept"; return; }
      hold = await this.heldOperationState(record, input.signal);
      if (hold !== "open") { result = hold === "settled" ? "settled" : "kept"; return; }
      if (input.signal?.aborted || residueQuarantine() !== undefined) { result = "kept"; return; }
      // #4007 slice B M6-V: with the gate on, the work is preserved before any held FINAL can be minted this pass.
      // Only branch-source kinds enter it; every other kind keeps the shipped held flow, as with the gate off.
      if (this.terminalPreservationEnabled() &&
          classifyTerminalOutput({ kind: record.kind, adoptedSource: true }) === "branch_source") {
        if (!await this.restrictionsAllowCapturedC(record)) { result = "kept"; return; }
        const tp = await this.runGuardedTerminalPreservation(record, input, { failOrigin: terminal?.fail_origin, prove });
        if (tp.outcome === "kept" && (tp.reason === "secret_found" || tp.reason === "secret_found_unlatched")) {
          record = await this.writeExistingRecord(record, cur => ({ ...cur, heldPolicy: { ...cur.heldPolicy!, blocked: true } }));
        }
        if (tp.outcome !== "published" && tp.outcome !== "recorded") { result = "kept"; return; }
      }
      // issue #4481: the publish closure re-proves the refusal gate immediately before the create.
      if (!await this.refusalGateAllows(record)) { result = "kept"; return; }
      // V2 reconciles lost create answers before any retry. V1 retains its legacy
      // archive fallback, whose FINAL supplies the generation settlement authority.
      if (v2) record = await this.writeExistingRecord(record, cur => ({ ...cur, heldCreateUncertain: true }));
      if (!await this.restrictionsAllowCapturedC(record)) {
        // This invocation has not sent a create. Preserve older uncertainty, but
        // do not turn a refused proof into a fictitious lost create response.
        if (v2 && !uncertainCreate)
          record = await this.writeExistingRecord(record, cur => ({ ...cur, heldCreateUncertain: false }));
        result = uncertainCreate ? "kept" : "fallback"; attested = false; return;
      }
      result = v2 || uncertainCreate ? "kept" : "fallback";
      const response = await this.recoveryRPC(() => this.client.publishHeld!(record.runId, record.generation!, record.sourceSha,
        record.coverageDigest!, prepared.pack, maintenanceSignal(input.signal)));
      if (!response.ok) {
        if (uncertainCreate) return; // Refusal alone cannot erase an earlier invocation's uncertainty.
        if (v2 && (response.reason === "malformed_response" ||
            (response.httpStatus !== undefined && (response.httpStatus < 400 || response.httpStatus >= 500)))) return;
        if (v2) record = await this.writeExistingRecord(record, cur => ({ ...cur, heldCreateUncertain: false }));
        result = "fallback";
        // Only a bounded, non-transient HeldRefusal reason the server stated on its refusal statuses
        // attests. busy (429), upload timeout (408), body read (400), auth (401), not-owned (404)
        // and forge_unavailable (503) are transient or say nothing about held for this capture.
        attested = response.httpStatus !== undefined && HELD_REFUSAL_STATUSES.has(response.httpStatus) &&
          HELD_REFUSAL_REASONS.has(response.reason);
        return;
      }
      const body = response.body;
      if (body.tip !== record.sourceSha ||
          body.ref !== `refs/uzi-held/${record.runId}/${record.generation}` ||
          !HELD_PUBLICATION_ID_RE.test(body.publication_id)) return;
      if (body.state === "refused" && body.reason === "create_refused") {
        if (v2) record = await this.writeExistingRecord(record, cur => ({ ...cur, heldCreateUncertain: false }));
        result = "fallback";
        attested = true;
        return;
      }
      if (body.state !== "created") return;
      publicationId = body.publication_id;
      // Save FINAL before leaving the source boundary, without recursively acquiring the cycle.
      record = await this.writeRestrictionCheckedRecord(record, cur => ({ ...cur, heldCreateUncertain: false,
        finalRequest: { disposition: { kind: "held_publication", publication_id: publicationId!,
          source_sha: cur.sourceSha, coverage_digest: cur.coverageDigest! } } }));
    };
    try {
      if (options.foreground) await publish(async () => true);
      else if (record.coverageContext && record.generation) {
        const boundary = await this.inventorySourceBoundary({ ...record.coverageContext!, generation: record.generation }, publish);
        if (boundary !== "passed") result = "kept";
      } else result = "kept";
    } catch {
      MaintenanceBudget.current()?.check();
      result = v2 || uncertainCreate ? "kept" : "fallback";
      attested = false; // A refusal followed by a failed proof or journal write is no longer attested.
    }
    if (publicationId) {
      const released = await this.releaseHeldWithinCycle(record, publicationId);
      if (released !== "fallback" && released !== "fallback_unattested") return outcome(released);
      result = "fallback";
      attested = released === "fallback";
    }
    if (result !== "fallback") return outcome(result);
    // Every fallback observes current authoritative settlement again.
    hold = await this.heldOperationState(record, input.signal);
    if (hold !== "open") return this.heldStopped(record, hold);
    // Grant 3: only an attested fallback grants. An unknown held result keeps the pre-closure behaviour.
    if (!attested) return archived ?? this.captureCycle({ ...input, record }, "deny");
    // Re-run with the grant only when the earlier pass merely stopped short of the mint (no capture yet,
    // or an uploaded thin capture without a FINAL); an already-failed archive step is never repeated.
    const fresh = await this.requireRecord(record);
    if (archived && !(fresh.state === "uploaded" && !fresh.finalRequest)) return archived;
    return this.captureCycle({ ...input, record: fresh }, "grant");
  }

  /**
   * The predecessor branch of {@link frozenOperationCycle}: settle a LOWER generation's guarded hold while a later
   * claim generation of the same run executes. It never reaches the ordinary grants 1, 3 or 4 nor any held path,
   * never freezes (the journaled identity is the only identity), and refuses before any capture, bundle install,
   * reserve, upload, record write or FINAL POST unless a fresh exact observation proves the hold is still the open
   * guarded hold of a non-terminal run whose current claim generation is strictly above it.
   *
   * Two paths need no observation because they rest on immutable local evidence alone: replaying a saved archive
   * FINAL request, and the FINAL of an already uploaded self-contained zero-prerequisite archive.
   */
  private async predecessorCycle(input: CaptureInput, record: RecoveryRecord, scope: PredecessorScope): Promise<RecoveryOutcome> {
    const outcome = (held: NonNullable<RecoveryOutcome["held"]>): RecoveryOutcome =>
      ({ state: record.state, captureId: record.captureId, held });
    if (!record.inventoryGuarded || classifyRecoveryOrigin(record.captureId) !== "ordinary" || record.runId !== scope.runId ||
        record.generation !== scope.generation || record.captureId !== scope.captureId) return outcome("kept");
    if (record.finalAcknowledged) return outcome("acked");
    if (record.heldCreateUncertain === true) return outcome("kept");
    if (record.finalRequest && record.finalRequest.disposition.kind !== "archive") return outcome("kept");
    const savedArchive = record.finalRequest?.disposition.kind === "archive";
    // A journaled closed hold is settled work: no capture, no new FINAL, no POST. Its ACK replay belongs to the
    // ordinary pass after the flight.
    if (record.holdSettlement) return outcome("settled");
    const selfContainedArchive = !record.finalRequest && record.state === "uploaded" && record.selfContained === true &&
      Array.isArray(record.prerequisiteShas) && record.prerequisiteShas.length === 0;
    if (savedArchive || selfContainedArchive) {
      this.assertPredecessorAuthority();
      const final = await this.finalizeInventory(record, true, "deny");
      const latest = await this.readLatest(record);
      // A vanished record is never an ACK: nothing was journaled, so report no ACK and latch the integrity channel.
      if (latest.kind === "gone") { this.predecessorNote("record_removed"); return final ?? outcome("kept"); }
      if (latest.kind !== "ok") { this.predecessorNote("record_unauthenticated"); return outcome("kept"); }
      record = latest.record;
      return record.finalAcknowledged ? { ...final, state: record.state, captureId: record.captureId, held: "acked" }
        : final ?? outcome("kept");
    }
    if (!await this.observePredecessorHold(record, scope, input.signal)) {
      return { state: record.state, captureId: record.captureId, reason: "predecessor_observation_refused", held: "kept" };
    }
    this.assertPredecessorAuthority();
    const result = await this.captureCycle({ ...input, record }, "grant");
    // The FINAL path reports its ACK only through the journal; name it for the caller.
    const latest = await this.readLatest(record);
    return latest.kind === "ok" && latest.record.finalAcknowledged === true && !result.held ? { ...result, held: "acked" } : result;
  }

  /** Grant-2 evidence for a predecessor, read fresh and strictly: any deviation or failure is "not observed". */
  private async observePredecessorHold(record: RecoveryRecord, scope: PredecessorScope, signal?: AbortSignal): Promise<boolean> {
    try {
      if (!this.predecessorLive(scope) || this.client.hasHeldPublicationV2?.() !== true || !this.client.getExactRecoveryHold ||
          typeof scope.repoId !== "string" || !HELD_PUBLICATION_ID_RE.test(scope.repoId)) return false;
      const generation = record.generation!;
      const listed = await this.recoveryRPC(() => this.client.listRecoveryHolds(record.runId, ...this.passSignalArgs()));
      if (!listed || listed.run_id !== record.runId || !Array.isArray(listed.holds)) return false;
      const guarded = listed.holds.filter(h => h.generation === generation && h.inventory_guarded === true);
      if (guarded.length !== 1) return false;
      const holdId = guarded[0]!.hold_id;
      if (typeof holdId !== "string" || !HELD_PUBLICATION_ID_RE.test(holdId)) return false;
      const bound = record.exactHoldBinding;
      if (bound && (bound.holdId !== holdId || bound.repoId !== scope.repoId)) return false;
      const exact = await this.recoveryRPC(() => this.client.getExactRecoveryHold!(record.runId, generation,
        { holdId, repoId: scope.repoId }, maintenanceSignal(signal)));
      return !!exact && exact.run_id === record.runId && exact.generation === generation && exact.hold_id === holdId &&
        exact.repo_id === scope.repoId && exact.inventory_guarded === true && exact.state === "open" &&
        KNOWN_RUN_STATUSES.has(exact.run_status) && !OPERATOR_TERMINAL_STATUSES.has(exact.run_status) &&
        Number.isSafeInteger(exact.current_claim_generation) && exact.current_claim_generation > generation;
    } catch (err) { MaintenanceBudget.current()?.check(); this.rethrowPredecessorAuthority(err); return false; }
  }

  private async resumeInventory(record: RecoveryRecord, signal?: AbortSignal, isExecuting = this.isExecuting,
    path: RedrivePath = "live"): Promise<RecoveryOutcome | void> {
    if (record.holdSettlement && !record.finalRequest && !record.finalAcknowledged && !record.completionReceipt) return this.heldStopped(record, "settled");
    if (record.completionReceipt) {
      const outcome = await this.forgetCompletedGeneration(record.runId, record.generation!, isExecuting, signal, true);
      this.noteRedriveExit(path, record, "completion_retirement", undefined, false,
        { outcome: outcome.kind, ...("why" in outcome ? { why: outcome.why } : {}) });
      return;
    }
    if (record.finalAcknowledged) {
      let cleanupPendingReason: CleanupPendingReason | undefined;
      const outcome = await this.forgetGenerationWithinCycle(record.runId, record.generation!, isExecuting, signal, undefined,
        reason => { cleanupPendingReason = reason; });
      this.noteRedriveExit(path, record, "case_a_retirement", undefined, false,
        { outcome, ...(outcome === "cleanup_pending" && cleanupPendingReason ? { cleanupPendingReason } : {}) });
      return;
    }
    if (settledRefusesWork(record)) return this.heldStopped(record, "settled");
    const exit = (reason: string, field?: string): void => this.noteRedriveExit(path, record, reason, field);
    if (this.isExecuting(record.runId)) return exit("executing");
    if (!isLiveCandidate(record)) return exit("not_live_candidate");
    if (!record.coverageDigest) return exit("no_coverage_digest");
    if (record.finalAcknowledged) return exit("not_live_candidate");
    if (!this.finalRetryReady(record)) return exit("final_retry_backoff");
    if (record.finalRequest && record.holdSettlement && !await this.finalHoldAllowsReplay(record, "settled")) {
      return this.heldStopped(record, "settled");
    }
    // A saved FINAL replays before resolving inputs needed only for a new capture.
    // In particular, a verified empty inventory has no bundle or bare to rebuild.
    let archiveFallback = false;
    if (record.finalRequest) {
      this.clearRedriveExit(record);
      const outcome = await this.finalizeInventory(record, true, "deny");
      await this.paceFinalRetry(record, outcome);
      const latest = await this.readLatest(record);
      if (latest.kind !== "ok" || latest.record.finalRequest || latest.record.finalAcknowledged) return outcome;
      archiveFallback = outcome?.held === "fallback";
      record = latest.record;
    }
    const disqualifier = await this.inactiveInventoryDisqualifier(record);
    if (disqualifier !== undefined) return this.noteRedriveExit(path, record, "inventory_not_inactive", disqualifier);
    const barePath = record.bareDir && await ownedRecoveryIO(() => this.git.resolveRecoveryBareDir?.(record.bareDir!));
    if (!barePath) return this.noteRedriveExit(path, record, record.bareDir ? "bare_unresolved" : "bare_dir_missing");
    const input = { record, barePath, defaultBranch: record.defaultBranch ?? "main", signal };
    if (archiveFallback) {
      const hold = await this.heldOperationState(record, signal);
      if (hold !== "open") return this.heldStopped(record, hold);
      this.clearRedriveExit(record);
      return this.captureCycle(input, "deny");
    }
    this.clearRedriveExit(record);
    return this.frozenOperationCycle(input);
  }

  /** Credential-free discovery precedes the journal snapshot; authentication is required
   * before materializing anything. A failure blocks discovery, never implies empty work. */
  async snapshotOwedInventory(): Promise<void> {
    if (!this.git.discoverOwedCandidates) throw new Error("inventory discovery unavailable");
    // A hint only avoids unnecessary provenance reads for runs without closed records.
    // Every positive skip below still requires a fresh complete verified journal view.
    const closedRuns = new Set((await this.snapshotBootRecords()).filter(settledRefusesWork).map(r => r.runId));
    const skip = (context: OwedCandidateContext | HistoricalOwedContext) =>
      closedRuns.has(context.runId) ? this.settledInventoryContext(context) : Promise.resolve(false);
    const discovered = await ownedRecoveryIO(() => this.git.discoverOwedCandidates!(skip));
    const fresh = new Map<string, (typeof discovered)[number]>();
    for (const entry of discovered) {
      if (!await skip(entry.context)) fresh.set(canonicalJson(entry.context), entry);
    }
    // A successful discovery is authoritative: a context it no longer returns has no pins left,
    // so it leaves the queue instead of costing a hold RPC per pass forever. Survivors keep their
    // queue position (materializeBootInventory rotates the queue to avoid starving later entries).
    const entries = new Map<string, (typeof discovered)[number]>();
    for (const entry of this.bootOwed) {
      const key = canonicalJson(entry.context);
      const current = fresh.get(key);
      if (current) entries.set(key, current);
    }
    for (const [key, entry] of fresh) if (!entries.has(key)) entries.set(key, entry);
    this.bootOwed = [...entries.values()];
  }

  private async settledInventoryContext(context: OwedCandidateContext | HistoricalOwedContext,
    records?: RecoveryRecord[]): Promise<boolean> {
    if (context.generation === null) return false;
    const verified = records ?? await this.newReconstructionRecords(context.runId, context.generation);
    if (!verified) return false;
    const siblings = verified.filter(r => r.generation === context.generation || r.generation === undefined);
    return siblings.some(r => canonicalJson(r.coverageContext) === canonicalJson(context)) &&
      siblings.every(r => r.inventoryGuarded && settledRefusesWork(r));
  }

  /** A local scheduling hint only; every effect still re-derives its authority. */
  private isInventoryPriorityContext(context: OwedCandidateContext | HistoricalOwedContext,
    records: readonly RecoveryRecord[], isExecuting: (runId: string) => boolean): boolean {
    if (context.generation === null || this.isExecuting(context.runId) || isExecuting(context.runId)) return false;
    const generation = records.filter(r => r.generation === context.generation);
    if (generation.some(r => r.finalRequest || r.finalAcknowledged || r.completionReceipt)) return false;
    const frozen = generation.filter(r => r.inventoryGuarded && r.coverageDigest);
    return frozen.length > 0 && frozen.every(isReplaceableInventoryRecord) &&
      frozen.some(r => canonicalJson(r.coverageContext) === canonicalJson(context));
  }

  private async inventoryPriorityContexts(isExecuting: (runId: string) => boolean, signal?: AbortSignal): Promise<ReadonlySet<string>> {
    const views = new Map<string, RecoveryRecord[] | undefined>();
    const priority = new Set<string>();
    for (const { context } of this.bootOwed) {
      signal?.throwIfAborted();
      if (context.generation === null) continue;
      if (!views.has(context.runId)) views.set(context.runId, await this.newReconstructionRecords(context.runId));
      const records = views.get(context.runId);
      if (records && this.isInventoryPriorityContext(context, records, isExecuting)) priority.add(canonicalJson(context));
    }
    signal?.throwIfAborted();
    return priority;
  }

  async materializeBootInventory(signal?: AbortSignal, isExecuting = this.isExecuting, attempts?: Map<string, MaintenanceBudget>,
    priority?: ReadonlySet<string>): Promise<RecoveryRecord[]> {
    return this.inventoryDiagnosticPath.run(this.inventoryDiagnosticPath.getStore() ?? "boot",
      () => this.materializeInventory(signal, isExecuting, attempts, priority));
  }

  private async materializeInventory(signal: AbortSignal | undefined, isExecuting: (runId: string) => boolean,
    attempts?: Map<string, MaintenanceBudget>, priority?: ReadonlySet<string>): Promise<RecoveryRecord[]> {
    const records: RecoveryRecord[] = [];
    // Reserve one opportunity, preserving FIFO progress and the full queue for
    // preferred-context derivation. Boot/cap-one calls keep their original order.
    const index = this.liveMaxPerPass >= 2 && priority?.size
      ? this.bootOwed.findIndex(entry => priority.has(canonicalJson(entry.context))) : -1;
    const priorityEntry = index >= 0 ? this.bootOwed.splice(index, 1)[0] : undefined;
    const batch = this.bootOwed.splice(0, this.liveMaxPerPass - (priorityEntry ? 1 : 0));
    if (priorityEntry) batch.unshift(priorityEntry);
    for (const owed of batch) this.bootOwed.push(owed); // rotate retained discoveries behind siblings; no internal retries
    for (const entry of batch) {
      if (signal?.aborted) break;
      const ctx = entry.context;
      const identity = { runId: ctx.runId, generation: ctx.generation ?? undefined, captureId: "" };
      const note = (reason: string): void => this.noteInventoryDiagnostic(identity, reason);
      if (ctx.generation === null) { note("generation"); continue; }
      if (!("kind" in ctx) || ctx.kind === null) { note("kind"); continue; }
      if (this.isExecuting(ctx.runId) || isExecuting(ctx.runId)) { note("executing"); continue; }
      if (!this.client.hasFeature?.("recovery_inventory_v1")) { note("inventory_feature"); continue; }
      try {
        const existing = await this.newReconstructionRecords(ctx.runId, ctx.generation);
        if (!existing) { note("provenance_unavailable"); continue; }
        if (await this.settledInventoryContext(ctx, existing)) { note("inventory_hold_settled"); continue; }
        const hold = (await this.recoveryRPC(() => this.client.listRecoveryHolds(ctx.runId, ...this.passSignalArgs()))).holds.find(h =>
          h.generation === ctx.generation && h.inventory_guarded === true);
        if (!hold) { note("hold_unavailable"); continue; } // closed/discarded never reopened
        if (!this.client.getRunOwnership) { note("ownership_unsupported"); continue; }
        // A stale hint has already consumed its reserved opportunity and rotated;
        // leave the cap-1 FIFO entries to progress without granting new authority.
        if (entry === priorityEntry && !this.isInventoryPriorityContext(ctx, existing, isExecuting)) continue;
        identity.captureId = existing.find(r => r.generation === ctx.generation && r.coverageDigest)?.captureId ??
          existing.find(r => r.generation === ctx.generation)?.captureId ?? "";
        const probe = existing.find(r => r.generation === ctx.generation && r.exactHoldBinding) ??
          { runId: ctx.runId, generation: ctx.generation, inventoryGuarded: true } as RecoveryRecord;
        const materialize = async (): Promise<void> => {
        if (!(await this.inactiveInventory(probe))) { note("inventory_not_inactive"); return; }
        // Issue #2545: a generation with a journaled held_publication FINAL has its identity fixed by
        // that request. A second snapshot (it would differ in its original source) would only mint a
        // redundant archive beside the held release, so the pending request is replayed instead.
        if (existing.some(r => r.generation === ctx.generation && r.inventoryGuarded && !r.finalAcknowledged &&
            r.finalRequest?.disposition.kind === "held_publication")) { note("pending_held_final"); return; }
        const original = existing.find(r => r.generation === ctx.generation && !r.coverageDigest);
        const frozenContext = existing.find(r => r.generation === ctx.generation && r.coverageContext)?.coverageContext;
        // A generation has one stable snapshot authority even when its original roots
        // carry several branch contexts. A changed source still gets a new immutable key.
        const preferred = frozenContext ?? this.bootOwed
          .filter(e => e.context.runId === ctx.runId && e.context.generation === ctx.generation)
          .map(e => e.context)
          .sort((a, b) => Number(b.branch === original?.branch) - Number(a.branch === original?.branch) ||
            canonicalJson(a).localeCompare(canonicalJson(b)))[0];
        if (!preferred || canonicalJson(preferred) !== canonicalJson(ctx)) { note("nonpreferred_context"); return; }
        const originalSourceSha = original?.sourceSha;
        let currentSha = originalSourceSha ?? entry.candidates[0]?.sha;
        const owned = await ownedRecoveryIO(() => this.git.committedTrackingOwnership?.(ctx.barePath, ctx.branch, ctx.runId, undefined, ctx.generation));
        if (owned?.kind === "owned" && canonicalJson(owned.context) === canonicalJson(ctx)) currentSha = owned.sha;
        if (!currentSha) { note("current_source_missing"); return; } // No positive source is not an empty snapshot.
        // freezeInventory alone compares the complete source/tree/context fingerprint.
        // Equal pin lists cannot justify reusing an archive of an earlier disposition source.
        const diagnostics = this.inventorySourceDiagnostics({ ...ctx, generation: ctx.generation }, original?.captureId);
        // No A around the source boundary: freezeInventory below reaches only assertBareClear, a read.
        const boundary = await this.inventorySourceBoundary(diagnostics.context, async prove => {
          if (!await this.inactiveInventory(probe)) { note("inventory_not_inactive"); return; }
          if (!await prove()) { note("source_proof_unavailable"); return; }
          const record = await this.freezeInventory({
            context: ctx as PositiveOwedCandidateContext, currentSha, originalSourceSha,
            defaultBranch: ctx.defaultIdentity!.ref.replace(/^refs\/remotes\/origin\//, ""),
          });
          if (record) records.push(record);
        });
        if (boundary === "retained") { note("source_boundary_retained"); diagnostics.retained(); }
        if (boundary === "retained" && original) {
          await this.writeExistingRecord(original, cur => ({ ...cur, state: "needs_action", reason: diagnostics.reason() }));
        }
        };
        await this.withCancellationAttempt(probe, materialize, attempts);
      } catch (err) { MaintenanceBudget.current()?.check();
        this.log.warn("recovery: boot inventory retained; reconstruction failed", { run_id: ctx.runId, generation: ctx.generation, error: errText(err) });
      }
    }
    return records;
  }

  // ── D3/D5: produce + verify + journal-before-manifest + upload ──────────────────

  /** Positive local capture proof for claim-local adoption, independent of upload/final ACK.
   * This proof grants no cleanup or custody-release authority. */
  async verifiedLocalCapture(record: RecoveryRecord, signal?: AbortSignal): Promise<RecoveryRecord | undefined> {
    const latest = await this.readLatest(record);
    if (latest.kind !== "ok") return undefined;
    const local = latest.record;
    if (!hasJournaledBundle(local) || !await verifyJournaledBytes(local, signal)) return undefined;
    const header = await readRecoveryBundleHeader(local.bundlePath, local.sourceSha);
    if (header.selfContained !== local.selfContained ||
        canonicalJson(header.prerequisiteShas) !== canonicalJson(local.prerequisiteShas)) return undefined;
    return local;
  }

  /**
   * The model-free capture on a finalization failure: (1) produce and verify an
   * independently-usable bundle (resolving the prerequisite against a FRESH forge tip),
   * (2) journal the verified bundle FILE before binding its manifest (D5), then
   * (3) reserve → bind manifest → stream upload. On any failure the source stays pinned and
   * the record becomes needs_action; the caller reports the run's execution honestly.
   *
   * issue #1995: the whole cycle runs under the per-capture lock (a concurrent foreground
   * capture, boot-sweep step or live pass on the same record waits or skips), starts from the
   * authenticated LATEST journaled record rather than the caller's copy, and never re-produces
   * bytes a record already journaled.
   */
  async captureAndUpload(input: CaptureInput): Promise<RecoveryOutcome> {
    if (!this.enabled) return { state: "pinned", captureId: input.record.captureId };
    // issue #2213: a latched worker captures and uploads nothing; the record and pin stay as they are.
    if (residueQuarantine() !== undefined) return quarantinedOutcome(input.record.captureId);
    return this.withCancellationAttempt(input.record, () => this.inAuthority(async () =>
      runCaptureCycle(await this.cycleKey(input.record), "wait", async () =>
        this.captureCycle(input, input.closureMint === "retained_claim" ? await this.retainedClaimMint(input) : "deny"))),
      undefined, input.onCancellationObserved);
  }

  /** The capture cycle; the caller holds the record's capture-cycle lock. */
  private async captureCycle(input: CaptureInput, closureMint: ClosureMint): Promise<RecoveryOutcome> {
    let record = input.record;
    // The bundle bytes are dropped only when the record's file is CONFIRMED absent and no predecessor scope is
    // active; a record that is present but unreadable keeps them (they may be the only copy), nothing is written.
    const removed = async (err: RecordGoneError): Promise<RecoveryOutcome> => {
      if (!err.absent) {
        this.predecessorNote("record_unauthenticated");
        return { state: "needs_action", captureId: record.captureId, reason: "record_unauthenticated" };
      }
      this.predecessorNote("record_removed");
      // A predecessor keeps the orphan bundle: it may be the only local copy and the channel says STOP.
      if (!this.predecessorScope.getStore()) await this.dropBundleFiles(record);
      return { state: "needs_action", captureId: record.captureId, reason: "record_removed" };
    };
    try {
      // The authoritative state is the journal's, never the caller's (possibly stale) copy.
      const latest = await this.readLatest(record);
      if (latest.kind === "gone") {
        this.predecessorNote("record_removed");
        return { state: "needs_action", captureId: record.captureId, reason: "record_removed" };
      }
      if (latest.kind === "unauthenticated") {
        this.predecessorNote("record_unauthenticated");
        return { state: "needs_action", captureId: record.captureId, reason: "record_unauthenticated" };
      }
      record = latest.record;
      if (record.inventoryGuarded && !record.finalAcknowledged && !record.finalRequest) {
        const hold = await this.heldOperationState(record, input.signal);
        if (hold !== "open") return this.heldStopped(record, hold);
      }
      if (record.inventoryGuarded && (!record.coverageDigest || !this.client.hasFeature?.("recovery_inventory_v1"))) {
        return { state: "needs_action", captureId: record.captureId, reason: "inventory_not_frozen_or_feature_unavailable" };
      }
      if (record.inventoryGuarded && !record.finalRequest && !(await this.openInventoryHold(record))) {
        return { state: "needs_action", captureId: record.captureId, reason: "inventory_hold_closed" };
      }
      if (record.finalRequest || record.state === "uploaded") {
        const wasHeld = record.finalRequest?.disposition.kind === "held_publication";
        const finalOutcome = record.inventoryGuarded ? await this.finalizeInventory(record, true, closureMint) : undefined;
        record = await this.requireRecord(record);
        // Issue #2545: a held FINAL the api definitively refused is cleared by the replay above; the
        // record then has no request and no bundle yet, and falls through to the archive capture
        // below on this very pass.
        const heldCleared = wasHeld && !record.finalRequest && !record.finalAcknowledged;
        if (!heldCleared && (record.state !== "bundled" || record.finalRequest || record.finalAcknowledged)) {
          return finalOutcome ?? { state: record.state, captureId: record.captureId };
        }
      }
      if (record.inventoryGuarded && !record.finalRequest && !record.finalAcknowledged) {
        const hold = await this.heldOperationState(record, input.signal);
        if (hold !== "open") return this.heldStopped(record, hold);
      }
      if (record.state === "needs_action" && record.reason && PERMANENT_UPLOAD_REASONS.has(record.reason)) {
        return { state: "needs_action", captureId: record.captureId, reason: record.reason };
      }
      if (!hasJournaledBundle(record) && !this.newProductionAllowed(record)) {
        return { state: record.state, captureId: record.captureId, held: "kept" };
      }
      // issue #4481: no bundle production or upload while the durable refusal gate proves nothing.
      if (!await this.refusalGateAllows(record)) {
        return { state: record.state, captureId: record.captureId, reason: "frozen_coverage", held: "kept" };
      }
      if (input.attemptedHeadSha && !record.attemptedHeadSha && this.newProductionAllowed(record)) {
        const attempted = input.attemptedHeadSha;
        record = await this.writeExistingRecord(record, (cur) =>
          cur.attemptedHeadSha ? undefined : { ...cur, attemptedHeadSha: attempted },
        );
      }
      if (!hasJournaledBundle(record)) {
        const produced = await this.produceBundle(record, input);
        if (produced.kind === "already_published") {
          // H is already on the fresh forge tip — verified no-unpublished-output (D2/D3).
          // Release THIS generation's exact hold and drop the local journal; nothing to archive.
          // PRD #1392 M1/M2 (fact 9): a proven fresh-forge no-output release stamps forge_no_output.
          // issue #2213: a latch that landed during the fetch must not report "uploaded" (the caller
          // then deletes the pin) while release() is a no-op.
          if (residueQuarantine() !== undefined) return quarantinedOutcome(record.captureId);
          // #3031 F1: no custody release from inside a producer slot; the ordinary pass decides.
          if (await this.deferProducerFinalization(record))
            return { state: record.state, captureId: record.captureId, reason: "already_published" };
          await this.release(record.runId, record.generation, "forge_no_output");
          return { state: "uploaded", captureId: record.captureId, reason: "already_published" };
        }
        if (produced.kind !== "bundled") {
          return { state: "needs_action", captureId: record.captureId, reason: produced.reason };
        }
        record = produced.record;
      } else if (this.predecessorScope.getStore()?.measurements) {
        this.predecessorScope.getStore()!.measurements!.reusedBytes += record.byteSize ?? 0;
      }
      const outcome = await this.uploadJournaledBundle(record, input.signal, "capture");
      if (record.inventoryGuarded && outcome.state === "uploaded") {
        record = await this.requireRecord(record);
        input.onArchiveAccepted?.(record);
        const finalOutcome = await this.finalizeInventory(record, false, closureMint);
        if (finalOutcome) return finalOutcome;
      }
      return outcome;
    } catch (err) { MaintenanceBudget.current()?.check();
      this.rethrowPredecessorAuthority(err);
      if (err instanceof RecordGoneError) return removed(err);
      // Under a predecessor scope the shared decoded-closure budget is an ordinary bound: a clean skip that nothing
      // journals and nothing latches (the runner then starts no further candidate, the budget being shared).
      if (err instanceof RecoveryClosureLimitError && this.predecessorScope.getStore()) {
        this.log.warn("recovery: predecessor decoded-closure budget exhausted; retaining source", {
          run_id: record.runId, capture_id: record.captureId, limit: err.limit,
        });
        return { state: "needs_action", captureId: record.captureId, reason: "predecessor_decoded_budget" };
      }
      // An unexpected exception inside a predecessor capture is never read as an ordinary skip, unless the
      // operation's own abort caused it (a cap stop is a clean skip for the caller to classify).
      this.predecessorNoteUnlessAborted("capture_exception", input.signal);
      this.log.warn("recovery: capture/upload failed; retaining source (needs_action)", {
        run_id: record.runId,
        capture_id: record.captureId,
        error: errText(err),
      });
      try {
        return await this.markFailure(record, "capture_error", true);
      } catch (markErr) { MaintenanceBudget.current()?.check();
        if (markErr instanceof RecordGoneError) return removed(markErr);
        throw markErr;
      }
    }
  }

  /** Produce + verify the bundle into a private temp and install it atomically (issue #1995),
   *  journaling the FILE before any manifest binding (D5). Returns the bundled record, an
   *  already-published signal, a needs_action reason, or `source_advanced` when the record's
   *  pinned source moved while the bytes were produced (the bytes are discarded, nothing is
   *  written). The caller holds the record's capture-cycle lock and has just read `record`. */
  private async produceBundle(
    record: RecoveryRecord,
    input: CaptureInput,
  ): Promise<
    | { kind: "bundled"; record: RecoveryRecord }
    | { kind: "already_published" }
    | { kind: "needs_action"; reason: string }
  > {
    record = await this.requireRecord(record);
    if (!this.newProductionAllowed(record)) return { kind: "needs_action", reason: "maintenance_admission_required" };
    // Resolve a FRESH, verified forge tip (D5) inside the reap-before-credentialed-git
    // boundary (the agent is already reaped at finalization). Best-effort: a fetch failure
    // falls back to a self-contained bundle rather than blocking capture. The runner clone's
    // private origin/main and any checkpoint wrapper are NEVER consulted here.
    let forgeTip: string | undefined;
    try {
      if (!record.inventoryGuarded) forgeTip = await ownedRecoveryIO(() => this.git.fetchDefaultTip!(
        input.barePath,
        input.defaultBranch,
        input.forgePat,
        input.cloneUrl,
        input.forgeUsername,
      ));
    } catch (err) { MaintenanceBudget.current()?.check();
      this.log.warn("recovery: could not fetch a fresh forge tip; producing a self-contained bundle", {
        run_id: record.runId,
        error: errText(err),
      });
    }
    const tmpPath = this.bundleTmpPath(record);
    await ownedRecoveryIO(() => fs.mkdir(path.dirname(tmpPath), { recursive: true, mode: 0o700 }));
    let result: RecoveryBundleResult;
    try {
      result = await ownedRecoveryIO(() => this.git.produceRecoveryBundle!(input.barePath, {
        sourceSha: record.sourceSha,
        outPath: tmpPath,
        ...(record.inventoryGuarded ? { guardedDefaultBranch: input.defaultBranch } : { forgeTip }),
      }, maintenanceSignal(input.signal)));
    } catch (err) { MaintenanceBudget.current()?.check();
      await ownedRecoveryIO(() => fs.rm(tmpPath, { force: true })).catch(() => undefined);
      if (err instanceof RecoveryBundleTooLargeError) {
        this.log.warn("recovery: bundle exceeds the size limit; retaining source (needs_action)", {
          run_id: record.runId,
          byte_size: err.byteSize,
          max_bytes: err.maxBytes,
        });
        await this.writeExistingRecord(record, cur => ({ ...cur, archiveRefusal: "oversize" }));
        await this.markFailure(record, "oversized", true);
        return { kind: "needs_action", reason: "oversized" };
      }
      this.log.warn("recovery: bundle production failed; retaining source (needs_action)", {
        run_id: record.runId,
        error: errText(err),
      });
      this.rethrowPredecessorAuthority(err);
      // The pass's shared decoded-byte budget ran out: a bound, not a bundle fault. captureCycle maps it.
      if (err instanceof RecoveryClosureLimitError && this.predecessorScope.getStore()) throw err;
      this.predecessorNoteUnlessAborted("bundle_failed", input.signal);
      await this.markFailure(record, "bundle_failed", true);
      return { kind: "needs_action", reason: "bundle_failed" };
    }
    if (result.alreadyPublished && record.inventoryGuarded) throw new Error("aggregate cannot use already-published shortcut");
    if (result.alreadyPublished) {
      await ownedRecoveryIO(() => fs.rm(tmpPath, { force: true })).catch(() => undefined);
      return { kind: "already_published" };
    }
    const installed = await this.installBundle(record, result, tmpPath, path.basename(input.barePath));
    if (installed.kind === "source_advanced") {
      this.predecessorNote("source_advanced");
      this.log.warn("recovery: pinned source advanced while the bundle was produced; bytes discarded", {
        run_id: record.runId,
        capture_id: record.captureId,
      });
      return { kind: "needs_action", reason: "source_advanced" };
    }
    this.log.info("recovery: journaled verified bundle before upload", {
      run_id: record.runId,
      capture_id: record.captureId,
      byte_size: installed.record.byteSize,
      self_contained: installed.record.selfContained,
    });
    return { kind: "bundled", record: installed.record };
  }

  /**
   * Install freshly produced bytes (issue #1995): under the per-run journal lock re-read the
   * record, and only if it still names the source `snapshot` was produced from rename the private
   * temp to the final `<captureId>.bundle` and journal the `bundled` record, built from the
   * CURRENT record. A record that is gone or unauthenticated throws {@link RecordGoneError}; a
   * pin that advanced the source discards the bytes (`source_advanced`, nothing written); a bundle
   * journaled meanwhile wins and its facts are returned. The temp never outlives this call.
   */
  private async installBundle(
    snapshot: RecoveryRecord,
    result: RecoveryBundleResult,
    tmpPath: string,
    recoveryPinBareDir?: string,
  ): Promise<{ kind: "bundled"; record: RecoveryRecord } | { kind: "source_advanced" }> {
    const finalPath = this.bundlePath(snapshot);
    try {
      return await this.withJournalLock(snapshot.runId, async () => {
        const cur = await this.requireRecord(snapshot);
        if (pinFactsDiffer(snapshot, cur)) return { kind: "source_advanced" as const };
        if (hasJournaledBundle(cur)) return { kind: "bundled" as const, record: cur };
        if (!this.newProductionAllowed(cur)) return { kind: "source_advanced" as const };
        const header = cur.inventoryGuarded ? await readRecoveryBundleHeader(tmpPath, cur.sourceSha) : undefined;
        // Before the bundle becomes journaled evidence: a predecessor that lost its authority installs nothing.
        this.assertPredecessorAuthority();
        await ownedRecoveryIO(() => fs.rename(tmpPath, finalPath));
        const bundled: RecoveryRecord = {
          ...cur,
          state: "bundled",
          bundlePath: finalPath,
          ...(recoveryPinBareDir !== undefined ? { recoveryPinBareDir } : {}),
          byteSize: result.byteSize,
          checksum: result.checksum,
          chunkCount: result.chunkCount,
          prerequisiteShas: header?.prerequisiteShas ?? result.prerequisiteShas,
          selfContained: header?.selfContained ?? result.selfContained,
          reason: undefined,
        };
        try {
          await this.writeRecordUnlocked(bundled);
        } catch (err) { MaintenanceBudget.current()?.check();
          // A predecessor keeps even an unjournaled bundle; nothing it installed is deleted.
          if (!this.predecessorScope.getStore()) await ownedRecoveryIO(() => fs.rm(finalPath, { force: true })).catch(() => undefined);
          throw err;
        }
        return { kind: "bundled" as const, record: bundled };
      });
    } finally {
      await ownedRecoveryIO(() => fs.rm(tmpPath, { force: true })).catch(() => undefined);
    }
  }

  /**
   * Reserve → bind manifest → stream the JOURNALED bundle bytes. Restart-safe: reads the
   * bundle from disk (never re-derives it, never touches a forge PAT). An incomplete local
   * input (missing bundle file / manifest facts) → needs_action, never a fresh forge fetch.
   * Never silently swaps a rebuilt bundle's checksum under a bound capture id — the journaled
   * checksum is the one bound and streamed.
   *
   * issue #1995: every journal write is guarded (a removed record is never recreated, a newer
   * state is never overwritten), the record's existence is re-checked before the reserve and
   * right before the stream opens, and an RPC failure is classified ({@link classifyUploadFailure}):
   * permanent and credential dispositions are journaled as such. A transient failure preserves
   * its typed quota reason when present, otherwise using the mode's retry reason
   * (`capture_error`, `restart_upload_failed`, `upload_transient`). The caller holds the record's
   * capture-cycle lock.
   */
  private async uploadJournaledBundle(
    record: RecoveryRecord,
    signal: AbortSignal | undefined,
    mode: UploadMode,
  ): Promise<RecoveryOutcome> {
    const swallow = mode === "capture";
    // issue #2213: refuse before any journal write too (markFailure below), not just before the client call.
    if (residueQuarantine() !== undefined) return quarantinedOutcome(record.captureId);
    if (!hasJournaledBundle(record)) {
      this.predecessorNote("incomplete_local_inputs");
      return this.markFailure(record, "incomplete_local_inputs", swallow);
    }
    if (!(await fileExists(record.bundlePath))) {
      // The verified bundle is gone and we may not reproduce it without a forge PAT (D5).
      this.predecessorNote("bundle_file_missing");
      return this.markFailure(record, "bundle_file_missing", swallow);
    }
    let current: RecoveryRecord = record;
    await this.requirePresent(current);
    // PRD 4416 M2: nothing leaves the worker (not even a reserve) until the bundle's objects were searched for
    // the run's secret variable values and the verdict bound to the journaled checksum that is then streamed.
    // A hit or an unscannable byte keeps the record, the bundle and the custody exactly as they are.
    const scanned = await this.bundleScanVerdict(record, signal);
    if (scanned !== "clean") {
      return this.markFailure(record, scanned === "hit" ? "publish_scan_secret_found" : "publish_scan_withheld", swallow);
    }
    // issue #2213: synchronous check immediately before the first client call (the awaits above have
    // returned). Nothing is journaled: the record, its bundle and the pin stay exactly as they are.
    if (residueQuarantine() !== undefined) return quarantinedOutcome(current.captureId);
    // A predecessor spends only its own upload allowance. An upload that cannot fit is refused before the reserve, so
    // nothing is written, reserved or sent; the journaled bundle stays as local evidence.
    const predecessor = this.predecessorScope.getStore();
    const overAllowance = (): RecoveryOutcome | undefined => {
      if (!predecessor || current.byteSize! <= predecessor.allowance.remaining) return undefined;
      retainUnuploaded(predecessor.measurements, current);
      return { state: current.state, captureId: current.captureId, reason: "predecessor_upload_budget" };
    };
    const refusedByAllowance = overAllowance();
    if (refusedByAllowance) return refusedByAllowance;
    if (!current.serverCaptureId) {
      // The authenticated reservation key survives lost ACKs; legacy journals use captureId.
      let reserved: RecoveryReserveResponse;
      try {
        if (current.inventoryGuarded) {
          if (!this.client.hasFeature?.("recovery_inventory_v1")) throw new Error("inventory feature unavailable");
          const hold = await this.heldOperationState(current, signal);
          if (hold !== "open") return this.heldStopped(current, hold);
          // issue #2213: a latch that landed during the hold read stops the reserve.
          if (residueQuarantine() !== undefined) return quarantinedOutcome(current.captureId);
        }
        reserved = await this.recoveryRPC(() => this.client.reserveRecoveryCapture(current.runId, {
          run_id: current.runId,
          idempotency_key: current.reserveIdempotencyKey ?? current.captureId,
          source_sha: current.sourceSha,
          ...(current.inventoryGuarded ? { coverage_digest: current.coverageDigest } : {}),
          ...(current.attemptedHeadSha ? { attempted_head_sha: current.attemptedHeadSha } : {}),
          // Bind the reserve to the EXACT generation's hold (PRD #1349 M2, D1); a v1 record with
          // no generation omits it and the server falls back to the newest-hold reserve.
          ...(current.generation !== undefined ? { generation: current.generation } : {}),
        }, ...maintenanceSignalArgs()));
      } catch (err) { MaintenanceBudget.current()?.check();
        this.rethrowPredecessorAuthority(err);
        return this.failUpload(current, err, signal, mode);
      }
      current = await this.writeExistingRecord(current, (cur) => ({ ...cur, serverCaptureId: reserved.capture_id }));
    }
    const manifest: RecoveryUploadManifest = {
      byte_size: current.byteSize!,
      checksum: current.checksum!,
      chunk_count: current.chunkCount!,
      ...(current.prerequisiteShas && current.prerequisiteShas.length > 0
        ? { prerequisite_shas: current.prerequisiteShas }
        : {}),
    };
    // Last custody check before the stream opens: a record removed while the reserve ran is not uploaded.
    await this.requirePresent(current);
    // issue #2213: a latch that landed during the reserve or the check above stops the stream.
    if (residueQuarantine() !== undefined) return quarantinedOutcome(current.captureId);
    if (current.inventoryGuarded) {
      const hold = await this.heldOperationState(current, signal);
      if (hold !== "open") return this.heldStopped(current, hold);
    }
    if (residueQuarantine() !== undefined) return quarantinedOutcome(current.captureId);
    if (predecessor) {
      // Charged synchronously with the dispatch decision and never refunded: a lost answer still spent the bytes.
      this.assertPredecessorAuthority();
      // Re-check and charge with no await between them: concurrent operations sharing one allowance cannot both pass.
      const late = overAllowance();
      if (late) return late;
      predecessor.allowance.remaining -= current.byteSize!;
      if (predecessor.measurements) predecessor.measurements.chargedBytes += current.byteSize!;
    }
    let status: RecoveryCaptureStatusResponse;
    try {
      status = await this.recoveryRPC(() => this.client.uploadRecoveryBundle(
        current.runId,
        current.serverCaptureId!,
        manifest,
        createReadStream(current.bundlePath!, { signal: maintenanceSignal(signal) }),
        maintenanceSignal(signal),
      ));
    } catch (err) { MaintenanceBudget.current()?.check();
      this.rethrowPredecessorAuthority(err);
      retainUnuploaded(predecessor?.measurements, current);
      return this.failUpload(current, err, signal, mode);
    }
    if (predecessor?.measurements) {
      releaseUnuploaded(predecessor.measurements, current);
      predecessor.measurements.uploadedBytes += current.byteSize!;
      predecessor.measurements.uploadCount++;
    }
    // A stream already in flight when cleanup ran cannot be recalled; this guarded write then
    // throws RecordGoneError instead of recreating the removed record.
    const uploaded = await this.writeExistingRecord(current, (cur) => ({ ...cur, state: "uploaded", reason: undefined }));
    if (!uploaded.inventoryGuarded) {
      // In capture mode a runner-driven settle is still executing, so this usually retains `executing`; the live pass
      // or boot deletes the pin once the run is no longer executing.
      await this.cleanupUploadedRecoveryPin(uploaded, { mode, signal });
    }
    // Bytes are durable on the server; free the local copy. The small journal record stays
    // (state=uploaded) so a restart sweep skips it.
    if (!uploaded.inventoryGuarded) await ownedRecoveryIO(() => fs.rm(current.bundlePath!, { force: true })).catch(() => undefined);
    this.log.info("recovery: bundle uploaded (durable capture)", {
      run_id: current.runId,
      capture_id: current.captureId,
      server_capture_id: current.serverCaptureId,
      server_state: status.state,
    });
    return { state: "uploaded", captureId: current.captureId };
  }

  /** The needles of a run's secret variables for a pack this coordinator is about to publish. With no wiring
   *  or an unresolvable answer the pack is marked unscannable (fail closed). */
  private async packNeedles(runId: string, signal?: AbortSignal): Promise<{ needles: readonly ScanNeedle[] } | { needlesUnavailable: true }> {
    if (!this.scanNeedlesFor) return { needlesUnavailable: true };
    try {
      const res = await this.scanNeedlesFor(runId, signal);
      return res.kind === "needles" ? { needles: res.needles } : { needlesUnavailable: true };
    } catch { MaintenanceBudget.current()?.check();
      return { needlesUnavailable: true };
    }
  }

  /**
   * PRD 4416 M2: the exact-value scan gate of a bundle upload. The bundle FILE is hashed against the journaled
   * checksum (the one the upload manifest names and the server verifies), unpacked and searched, and hashed
   * again, so the scanned bytes are the streamed bytes. `hit` and `withheld` both stop the upload; every
   * failure (no resolver answer, a changed or unreadable file, a git error, a deadline) is `withheld`.
   */
  private async bundleScanVerdict(record: JournaledBundleRecord, signal?: AbortSignal): Promise<"clean" | "hit" | "withheld"> {
    const pack = await this.packNeedles(record.runId, signal);
    if ("needlesUnavailable" in pack) return "withheld";
    if (pack.needles.length === 0) return "clean";
    const scan = this.git.scanBundleForRunEnv;
    if (!scan) return "withheld";
    try {
      if (!await verifyJournaledBytes(record, signal)) return "withheld";
      const res = await scan.call(this.git, record.bundlePath, record.sourceSha, pack.needles, { deadlineMs: 120_000 });
      if (!res.trusted) return "withheld";
      if (res.findings.length > 0) return "hit";
      return await verifyJournaledBytes(record, signal) ? "clean" : "withheld";
    } catch { MaintenanceBudget.current()?.check();
      return "withheld";
    }
  }

  /**
   * Delete the transient recovery pin of an archived (`uploaded`) record, once. Journal lock first
   * (held across the authenticated re-read and the destructive call), then the primitive's own
   * attribution and bare locks. Writes nothing to the journal: a retry is idempotent
   * (`already_absent`). Never throws; every refusal is a bounded `retained` reason.
   */
  private async cleanupUploadedRecoveryPin(
    record: RecoveryRecord,
    opts: { mode: UploadedPinCleanupMode; signal?: AbortSignal; deadline?: number },
  ): Promise<UploadedPinCleanupResult> {
    const cleanup = this.git.cleanupArchivedRecoveryPin;
    if (!cleanup) return { state: "retained", reason: "unsupported" };
    const { runId, captureId } = record;
    const controller = new AbortController();
    const deadline = Math.min(Date.now() + PIN_CLEANUP_RECORD_MS, opts.deadline ?? Infinity);
    const timer = setTimeout(() => controller.abort(), Math.max(0, deadline - Date.now()));
    timer.unref?.();
    const signal = opts.signal ? AbortSignal.any([opts.signal, controller.signal]) : controller.signal;
    let generation = record.generation ?? 0;
    let result: UploadedPinCleanupResult;
    try {
      result = await this.withJournalLock(runId, async (): Promise<UploadedPinCleanupResult> => {
        const retained = (reason: string): UploadedPinCleanupResult => ({ state: "retained", reason });
        let records: RecoveryRecord[];
        try { records = await this.checkedRecords(runId, { signal, deadline }); }
        catch { MaintenanceBudget.current()?.check(); return retained("unverified_journal"); }
        const cur = records.find((r) => r.captureId === captureId);
        if (!cur) return retained("record_gone");
        generation = cur.generation ?? 0;
        if (!archiveProvesPin(cur)) return retained("archive_unproven");
        if (records.some((r) => r.inventoryGuarded)) return retained("inventory_guarded");
        if (records.some((r) => r.captureId !== captureId && (r.generation ?? 0) === generation && r.state !== "uploaded")) {
          return retained("sibling_pending");
        }
        if (residueQuarantine() !== undefined) return retained("quarantined");
        if (this.isExecuting(runId)) return retained("executing");
        // Forward each authenticated directory independently: the primitive refuses a disagreement.
        MaintenanceBudget.current()?.check();
        const out = await cleanup.call(this.git, {
          runId,
          generation,
          sourceSha: cur.sourceSha,
          ...(cur.recoveryPinBareDir ? { recoveryPinBareDir: cur.recoveryPinBareDir } : {}),
          ...(cur.bareDir ? { bareDir: cur.bareDir } : {}),
          signal,
          deadline,
          isEligible: () => residueQuarantine() === undefined && !this.isExecuting(runId) && !signal.aborted,
        });
        MaintenanceBudget.current()?.check();
        return out.state === "retained" ? retained(out.reason) : out;
      }, signal);
    } catch { MaintenanceBudget.current()?.check();
      // Includes lock-wait aborts and any primitive failure; raw error text never leaves here.
      result = { state: "retained", reason: signal.aborted ? "deadline" : "cleanup_failed" };
    } finally {
      clearTimeout(timer);
    }
    if (result.state === "retained") {
      // `executing` is the expected answer while the run is still running: info, not a warning.
      const level = result.reason === "executing" ? "info" : "warn";
      this.log[level]("recovery: uploaded record pin retained", { run_id: runId, generation, reason: result.reason, mode: opts.mode });
    } else {
      this.log.info("recovery: uploaded record pin cleanup", { run_id: runId, generation, state: result.state, mode: opts.mode });
    }
    return result;
  }

  /** Classify a reserve/upload RPC failure and journal its disposition on the CURRENT record. */
  private async failUpload(
    record: RecoveryRecord,
    err: unknown,
    signal: AbortSignal | undefined,
    mode: UploadMode,
  ): Promise<RecoveryOutcome> {
    // The worker's own abort stops a live pass; it says nothing about the capture or the api.
    if (mode === "live" && signal?.aborted) {
      return { state: record.state, captureId: record.captureId, reason: "aborted" };
    }
    const cls = await classifyUploadFailure(err, record);
    if (cls.kind === "permanent" && cls.reason === "local_bundle_mismatch") this.predecessorNote("local_bundle_mismatch");
    this.log.warn(
      mode === "sweep"
        ? "recovery: restart re-upload failed; retaining source (needs_action)"
        : "recovery: capture/upload failed; retaining source (needs_action)",
      { run_id: record.runId, capture_id: record.captureId, disposition: cls.kind, error: errText(err) },
    );
    if (cls.kind === "credential") this.credentialBlockedAt = this.now();
    const reason = cls.kind === "transient" ? cls.reason ?? TRANSIENT_UPLOAD_REASON[mode] : cls.reason;
    if (cls.kind !== "credential" && cls.archiveRefusal) {
      const archiveRefusal = cls.archiveRefusal;
      record = await this.writeExistingRecord(record, cur => ({ ...cur, archiveRefusal }));
    }
    return this.markFailure(record, reason, mode === "capture");
  }

  /** Throw {@link RecordGoneError} unless the record still exists and authenticates. */
  private async requirePresent(record: RecoveryRecord): Promise<void> {
    await this.requireRecord(record);
  }

  /** The authenticated latest journaled version of `record`, telling a removed record from one
   *  that fails authentication (both read as null). Never falls back to the caller's copy. */
  private async readLatest(
    record: RecoveryRecord,
  ): Promise<{ kind: "ok"; record: RecoveryRecord } | { kind: "gone" } | { kind: "unauthenticated" }> {
    const res = await this.readRecordResult(this.recordPath(record));
    if (res.kind === "ok") return res;
    return res.kind === "absent" ? { kind: "gone" } : { kind: "unauthenticated" };
  }

  /** Drop the bundle file(s) a removed record named (and its canonical path). */
  private async dropBundleFiles(record: RecoveryRecord): Promise<void> {
    await ownedRecoveryIO(() => fs.rm(this.bundlePath(record), { force: true })).catch(() => undefined);
    if (record.bundlePath && record.bundlePath !== this.bundlePath(record)) {
      await ownedRecoveryIO(() => fs.rm(record.bundlePath!, { force: true })).catch(() => undefined);
    }
  }

  // ── D3: release custody on successful full publication ──────────────────────────

  /**
   * Release the run's custody after verified no-unpublished-output for the EXACT generation
   * (a full publication, or a fresh-forge already-published proof). A v2 caller passes the
   * generation so the server settles only the hold taken at that claim generation (PRD #1349
   * M2, D1/D2); an omitted generation is the v1 settle-by-run+worker fallback.
   *
   * Best-effort and idempotent: a failed release is NOT a precondition for reporting completion
   * (a reconciler settles it later, D3), so this never throws to the caller. The local journal
   * is removed ONLY when the server actually released the hold — a server that RETAINED it
   * (v1/ambiguous, `retained`) leaves the source protected, so the record stays for owner
   * attention rather than deleting the only local pointer to it.
   *
   * PRD #1349 M2 (D1) — the local cleanup is GENERATION-SCOPED. M2 stores ONE record per
   * generation (each with its own `<captureId>.json` + `<captureId>.bundle`), and on a same-worker
   * affinity resume a retained sibling generation's record + bundle (possibly the last local copy of
   * that generation's unpublished committed work) coexists with this generation's record in the
   * SAME run dir. So a real release that names an exact generation removes ONLY that generation's
   * record(s) + their bundle files while an authenticated sibling generation remains — wiping the
   * dir would take a sibling generation's work with it. When NO authenticated sibling remains this
   * is the completed-run boundary, so the whole run dir is removed RECURSIVELY, which also sweeps
   * MAC-mismatch/tampered `.json` records, orphan `<captureId>.bundle` files and `*.tmp` leftovers
   * (they would otherwise leak worker disk forever). The v1 fallback (generation omitted, at most
   * one record) removes the whole run dir. Both recursive sweeps are suppressed when physical
   * terminal protection is present or its callback fails; only an empty-dir rmdir is attempted.
   *
   * issue #2213: a latched worker releases no custody (the hold, record and pin stay), with ONE
   * exception: `opts.completedRun`, passed only by the runner's completed-run arm
   * (driveRecoveryTerminal) for every completed code-publishing run, including no-code completions
   * (report_only, not_code, scope-capped-empty) where nothing was published. It is the completed
   * run's custody release, the same one the unlatched flow sends at completion; it is an in-process
   * api call, not a credentialed child, and refusing it would leave the server hold open forever
   * and turn into a false early_pin_only_after_restart needs_action after the restart. The run's
   * clone is kept by executeClaim's finally while latched. Every other caller stays gated.
   */
  async release(
    runId: string,
    generation?: number,
    releaseEvidence?: string,
    opts: { completedRun?: boolean } = {},
  ): Promise<void> {
    if (!this.enabled) return;
    if ((await this.listRecords(runId)).some(r => (generation === undefined || r.generation === generation) && r.inventoryGuarded)) {
      this.log.warn("recovery: guarded inventory requires final disposition; custody retained", { run_id: runId, generation });
      return;
    }
    if (residueQuarantine() !== undefined && opts.completedRun !== true) return;
    try {
      const res = await this.recoveryRPC(() => (MaintenanceBudget.current() ? this.client.releaseRecoveryCustody(runId, generation, releaseEvidence, undefined, MaintenanceBudget.current()!.signal) : this.client.releaseRecoveryCustody(runId, generation, releaseEvidence)));
      this.log.info("recovery: released custody after verified no-unpublished-output", {
        run_id: runId,
        generation,
        release_evidence: releaseEvidence,
        released: res.released,
        holds_released: res.holds_released,
        ...(res.retained ? { retained: res.retained, reason: res.reason } : {}),
      });
      if (!res.retained) {
        if (generation !== undefined) {
          await this.removeGenerationRecords(runId, generation, "sweep_if_last");
        } else {
          await this.withJournalLock(runId, () => this.removeRunDir(runId));
        }
      }
      // Metadata locks have unwound. This is only a hint; the scheduler must GET authority.
      if (res.run_id === runId && res.released === true && !res.retained &&
          generation !== undefined && Number.isSafeInteger(generation) && generation >= 0 &&
          res.generation === generation && this.client.hasFeature?.("recovery_release_exact_echo") === true) {
        MaintenanceBudget.current()?.check();
        this.onAuthoritativeGenerationReleased?.(runId, generation);
      }
    } catch (err) { MaintenanceBudget.current()?.check();
      this.log.warn("recovery: custody release failed (a reconciler will retry; completion is unaffected)", {
        run_id: runId,
        error: errText(err),
      });
    }
  }

  // ── D3: post-clone generation-exact prior-hold inventory ─────────────────────────

  /**
   * PRD #1349 M2 (D3): the post-clone, pre-model inventory of THIS run's own open custody
   * holds — exact hold ids + generations, plus each hold's capture state. Purely
   * observational: it NEVER computes `current - 1`, and NEVER releases or transfers a hold by
   * itself. Ancestry settlement of any predecessor generation is deferred to disposition time
   * against the final durable head; same-worker identity is never proof of source continuity.
   * Best-effort: returns [] when recovery is disabled or on any transport failure, so it can
   * never disturb the run's start.
   */
  async inventoryHolds(runId: string): Promise<RecoveryHold[]> {
    if (!this.enabled) return [];
    try {
      const res = await this.recoveryRPC(() => this.client.listRecoveryHolds(runId, ...this.passSignalArgs()));
      return res.holds ?? [];
    } catch (err) { MaintenanceBudget.current()?.check();
      this.log.warn("recovery: prior-hold inventory failed (custody unchanged)", {
        run_id: runId,
        error: errText(err),
      });
      return [];
    }
  }

  // ── D3/D5: restart-safe sweep ───────────────────────────────────────────────────

  /**
   * issue #1742 D4(a) — snapshot the records the PREVIOUS process left behind. Taken by the worker
   * BEFORE register, so it provably excludes any record a live flight of this process writes
   * later; {@link resumePending} then processes only this snapshot. Authenticated records only
   * (a tampered record is never trusted), legacy uploads omitted; guarded ACKs retry local cleanup.
   * Non-guarded `uploaded` records are included so {@link resumePending} can retry their archived
   * recovery-pin cleanup (the upload phase still skips them, and {@link isLiveCandidate} is false).
   */
  async snapshotBootRecords(): Promise<RecoveryRecord[]> {
    if (!this.enabled) return [];
    let runDirs: string[];
    try {
      runDirs = await fs.readdir(this.recoveryRoot);
    } catch { MaintenanceBudget.current()?.check();
      return [];
    }
    const out: RecoveryRecord[] = [];
    for (const runId of runDirs) {
      for (const record of await this.listRecords(runId)) {
        out.push(record);
      }
    }
    return out;
  }

  /**
   * On worker restart, dispose of the previous process's journaled records (`snapshot`, from
   * {@link snapshotBootRecords}; taken now when omitted). A record created after the snapshot is
   * never touched. Each record's MAC is verified again on re-read: a tampered/invalid record is
   * refused (left alone), never trusted. Every journal write here first re-checks the record still
   * exists ({@link writeExistingRecord}); a record the live flight's cleanup removed meanwhile is
   * dropped from the sweep, along with any bundle file this sweep produced for it.
   *   - `bundled`, or `needs_action` WITH a journaled bundle: re-upload the bundle BYTE-IDENTICALLY
   *     with NO forge PAT (D5), exactly as before.
   *   - `needs_action` WITHOUT a bundle (a reason a previous sweep or capture recorded, e.g.
   *     `early_pin_only_after_restart`, `source_not_verifiable_after_restart`, `oversized`): never
   *     sent to the upload path (that would rewrite the reason to `incomplete_local_inputs`). Only a
   *     finalization-pinned `source_not_verifiable_after_restart` (transient) is re-evaluated like
   *     `pinned`; any other keeps its reason unchanged (no retry on every boot).
   *   - `pinned` + `finalizationPin` (the committed head H, issue #1742 D4a): resolve the bare from
   *     the journaled basename; a missing bare/commit is `source_not_verifiable_after_restart`; H
   *     already on the default branch is `no_unpublished_work_after_restart` (held untouched, no
   *     bundle); otherwise produce a PAT-less, self-contained bundle of H (no forge tip fetch,
   *     size-capped while it is written), journal it, and upload it at the record's exact
   *     generation.
   *   - `pinned` without the flag: the early start-tip pin, a shutdown / pause / restore-point pin
   *     that moved the source off the finalization head, or an older record that cannot say. All map
   *     to `early_pin_only_after_restart` (the reason name is part of the ADR/spec vocabulary): never
   *     bundled and never read as "no unpublished work".
   * One `recovery restart sweep` log line is written per processed record (ids and outcome only).
   */
  resumePending(signal?: AbortSignal, snapshot?: RecoveryRecord[], discover = false): Promise<void> {
    if (!this.enabled || this.passShutdown.signal.aborted || signal?.aborted) return Promise.resolve();
    signal = signal ? AbortSignal.any([signal, this.passShutdown.signal]) : this.passShutdown.signal;
    // issue #1995: installed SYNCHRONOUSLY (before the first await) so a heartbeat-driven
    // resumeLive can never overlap the boot sweep: it returns at once while any pass is in flight.
    return this.trackPass(signal, () => this.inventoryDiagnosticPath.run("boot", () => this.resumePendingPass(signal, snapshot, discover)));
  }

  /** Register before the runner releases its exact local tail. The observation selects
   * saved evidence only; every replay retains its own locks and fresh source proofs. */
  resumeTerminalSource(runId: string, tail: Promise<ClosedSourceObservation | void>, generation: number,
    signal?: AbortSignal): Promise<void> {
    if (!this.enabled || this.passShutdown.signal.aborted || signal?.aborted ||
        residueQuarantine() !== undefined) return Promise.resolve();
    const passSignal = signal ? AbortSignal.any([signal, this.passShutdown.signal]) : this.passShutdown.signal;
    return this.trackPass(passSignal, async () => {
      // Join actual settlement even if shutdown arrives while the execution still owns work.
      const observation = await tail;
      if (passSignal.aborted || residueQuarantine() !== undefined || !observation ||
          !/^[a-zA-Z0-9_-]{1,128}(?![\s\S])/.test(runId) || observation.genesis.runId !== runId ||
          !Number.isSafeInteger(observation.genesis.generation) || observation.genesis.generation <= 0 || observation.genesis.generation > generation ||
          (observation.terminal !== "normal_failed" && observation.terminal !== "normal_blocked")) return;
      const family = observation.family;
      if (!family || family.observedExecution.runId !== runId || family.observedExecution.generation !== generation ||
          !Number.isSafeInteger(family.observedExecution.generation) || family.observedExecution.generation <= 0 ||
          (observation.terminal === "normal_failed" &&
            family.observedExecution.generation !== observation.genesis.generation) ||
          family.originals.length === 0 || family.originals.length > 128 || !family.metadata ||
          !family.originals.every(source => source.runId === runId &&
            Number.isSafeInteger(source.generation) && source.generation > 0 && source.generation <= generation && !!source.identity) ||
          !family.originals.some(source => source.generation === observation.genesis.generation &&
            source.clonePath === observation.genesis.clonePath && source.attemptId === observation.genesis.attemptId)) return;
      await this.replayTerminalEvidence(runId, passSignal);
      // Replay gets the first opportunity. A separate COMPLETE view below decides
      // whether a new origin is admissible; the advisory saved snapshot never does.
      if (!this.terminalOriginAdmissionEnabled()) return;
      if (observation.originalContext) await M1MaintenanceResources.runDiscoveryPass(
        () => this.admitTerminalOrigin(observation, passSignal), { signal: passSignal });
    });
  }

  /** Saved evidence only: no source observation conveys producer eligibility here. */
  resumeTerminalEvidence(runId: string, tail: Promise<ClosedSourceObservation | void>, generation: number,
    signal?: AbortSignal): Promise<void> {
    if (!this.enabled || this.passShutdown.signal.aborted || signal?.aborted ||
        residueQuarantine() !== undefined) return Promise.resolve();
    const passSignal = signal ? AbortSignal.any([signal, this.passShutdown.signal]) : this.passShutdown.signal;
    return this.trackPass(passSignal, async () => {
      await tail;
      if (passSignal.aborted || residueQuarantine() !== undefined ||
          !/^[a-zA-Z0-9_-]{1,128}(?![\s\S])/.test(runId) ||
          !Number.isSafeInteger(generation) || generation <= 0) return;
      await this.replayTerminalEvidence(runId, passSignal);
    });
  }

  private async replayTerminalEvidence(runId: string, passSignal: AbortSignal): Promise<void> {
    const attempts = new Map<string, MaintenanceBudget>();
    try {
      await this.savedEvidenceOnly.run({ signal: passSignal, entries: 0, bytes: 0, exhausted: false }, async () => {
        const records = await this.savedSourceCandidates(runId, passSignal);
        // One bounded candidate snapshot, one attempt per record. Unreadable siblings
        // may be skipped; shared exhaustion denies the rest of this pass.
        // Discovery ends before fresh replay proofs.
        for (const snap of records) {
          if (this.savedEvidenceOnly.getStore()!.exhausted || passSignal.aborted ||
              residueQuarantine() !== undefined || this.isExecuting(runId)) break;
          if (!this.finalRetryReady(snap)) continue;
          try {
            await this.withCancellationAttempt(snap, () => this.inAuthority(async () =>
              runCaptureCycle(await this.cycleKey(snap), "wait", async () => {
                if (passSignal.aborted || residueQuarantine() !== undefined || this.isExecuting(runId)) return;
                const current = await this.readRecord(this.recordPath(snap));
                if (!current || !this.savedSourceCandidate(current) || !this.finalRetryReady(current)) return;
                await this.pendingStep(current, passSignal, "terminal_source");
              })), attempts);
          } catch {
            this.log.warn("recovery: terminal saved evidence retained");
          }
        }
      });
    } finally { for (const budget of attempts.values()) budget.dispose(); }
  }

  /** Production always reads the fixed guard; only tests substitute this method to exercise the
   * dormant admission path end to end. */
  private terminalOriginAdmissionEnabled(): boolean {
    return TERMINAL_ORIGIN_ADMISSION_ENABLED;
  }

  /** Charged WIP capture and verified objects-only tip transfer/no-op after durable
   * origin publication; no tracking/owed publication, bundle production or remote
   * preservation permit. An imported tip can remain unindexed after a crash. */
  private async admitTerminalOrigin(observation: ClosedSourceObservation, signal: AbortSignal): Promise<void> {
    const original = observation.originalContext, family = observation.family;
    const ledger = this.maintenance, boundary = this.withTerminalSourceBoundary, exclusion = this.writerExclusion,
      settledBoundary = this.terminalSettlementConfirmed;
    const observe = this.client.observeTerminalMaintenanceHold?.bind(this.client);
    const current = this.client.isCurrentTerminalMaintenanceHold?.bind(this.client);
    const transfer = this.git.importMaintenanceTip?.bind(this.git);
    const scan = this.git.matchMaintenanceSourceFamily?.bind(this.git);
    const originDigest = this.git.maintenanceOriginDigest?.bind(this.git);
    const head = this.git.worktreeHead?.bind(this.git);
    const genesis = observation.genesis;
    type Reason = "invalid_context" | "source_protected_or_ambiguous" | "origin_mismatch" |
      "local_binding_mismatch" | "exact_hold_refused" | "boundary_closed" | "metadata_incomplete" |
      "source_unverified" | "history_refused" | "publication_unverified" | ExclusionRefusal |
      "maintenance_source_layout_unsupported" | "maintenance_source_alias_refused" |
      "maintenance_transfer_boundary_missing";
    let stage: Reason = "invalid_context", reported = false;
    let knownHold: string | undefined;
    let chargedSignal: AbortSignal | undefined;
    const safeId = (id: unknown) => typeof id === "string" && /^[A-Za-z0-9_-]{1,128}(?![\s\S])/.test(id) ? id : "redacted";
    const report = (reason: Reason | import("./recovery-maintenance.js").MaintenanceDenial) => {
      if (reported) return;
      reported = true;
      const cause: unknown = (chargedSignal ?? M1MaintenanceResources.signalIfActive())?.reason;
      // A helper can return an unverified proof after a quota abort. Preserve only
      // these fixed counter reasons, including after the live resource scope exits.
      if (cause instanceof Error && (cause.message === "maintenance_resource_exhausted" ||
          cause.message === "maintenance_clock_invalid")) reason = cause.message;
      this.log.warn("recovery: terminal origin refused", { reason, run_id: safeId(genesis.runId),
        generation: Number.isSafeInteger(genesis.generation) && genesis.generation > 0 ? genesis.generation : undefined,
        hold_id: knownHold });
    };
    const refused = (reason: Reason | import("./recovery-maintenance.js").MaintenanceDenial): never => {
      report(reason);
      throw new Error("terminal origin refused");
    };
    if (!original || !family || !ledger || !boundary || !exclusion || !settledBoundary || !observe || !current || !transfer || !scan || !originDigest || !head ||
        !validInventoryContext(original.context, genesis.runId, original.barePath) ||
        "legacy" in original.context || "origin" in original.context ||
        original.context.generation !== genesis.generation || original.context.branch !== original.branch ||
        original.context.kind !== original.kind || !isCodePublishingKind(original.kind) ||
        !original.key || !original.defaultBranch ||
        original.context.defaultIdentity.ref !== `refs/remotes/origin/${original.defaultBranch}` ||
        !/^[a-f0-9]{40}$/.test(original.baseCommit) ||
        signal.aborted || this.isExecuting(genesis.runId)) { report("invalid_context"); return; }
    const hash = (value: unknown) => createHash("sha256").update(canonicalJson(value)).digest("hex");
    const records = () => this.checkedRecords(genesis.runId, {
      signal, deadline: Date.now() + Math.min(10_000, M1MaintenanceResources.remainingMsIfActive()),
    }, true);
    const freshFamily = async () => {
      const fresh = await scan(original.barePath, original.branch, original.key, genesis.runId,
        family.originals, { signal });
      return fresh?.metadata === family.metadata;
    };
    const localBindingsMatch = (existing: RecoveryRecord[], binding: { holdId: string; repoId: string }) =>
      existing.every(r => (!r.exactHoldBinding || (r.exactHoldBinding.repoId === binding.repoId &&
        (r.generation !== genesis.generation || r.exactHoldBinding.holdId === binding.holdId))) &&
        (r.generation !== genesis.generation || (
          (!r.bareDir || r.bareDir === path.basename(original.barePath)) &&
          r.branch === original.branch && r.kind === original.kind &&
          (!r.coverageContext || canonicalJson(r.coverageContext) === canonicalJson(original.context)))));
    try {
      stage = "metadata_incomplete";
      const discovered = await M1MaintenanceResources.runDiscovery(async () => {
        const existing = await records();
        // Every pre-existing producer is immutable. This unit does not resume a
        // partial producer, mint another ID, or infer continuity from its name.
        if (existing.some(r => classifyRecoveryOrigin(r.captureId) !== "ordinary" ||
            this.savedSourceCandidate(r))) return refused("source_protected_or_ambiguous");
        stage = "source_protected_or_ambiguous";
        if (!await freshFamily()) return refused(stage);
        stage = "origin_mismatch";
        const origin = await originDigest(original.barePath, original.cloneUrl);
        if (!origin) return refused(stage);
        stage = "exact_hold_refused";
        const held = await observe(genesis.runId, genesis.generation, undefined, signal);
        if (!held.ok || !["failed", "cancelled", "completed"].includes(held.hold.run_status ?? "") || !current(held.token)) return refused(stage);
        if (held.hold.repo_id !== original.repoId) return refused("local_binding_mismatch");
        knownHold = safeId(held.hold.hold_id);
        if (!localBindingsMatch(existing, { holdId: held.hold.hold_id, repoId: held.hold.repo_id }))
          return refused("local_binding_mismatch");
        return { origin, held };
      }, { signal });
      if (!discovered) return refused(stage);
      const { origin, held } = discovered;
      const binding = { holdId: held.hold.hold_id, repoId: held.hold.repo_id };
      // Explicit stable projections: no dev/ino, raw config, later generation,
      // timestamp, changed tip, producer ID or human worker label in ledger identity.
      const originalSource = hash([genesis.runId, genesis.generation, genesis.clonePath, genesis.attemptId,
        original.baseCommit]);
      const admission: MaintenanceAdmission = {
        identity: { run: genesis.runId, generation: genesis.generation, hold: binding.holdId,
          repo: binding.repoId, custodian: held.hold.original_worker_id,
          bareBasename: path.basename(original.barePath), origin, originalSource,
          sourceConfig: hash([original.branch, original.key, original.kind, original.defaultBranch,
            original.context.defaultIdentity]) },
        config: RecoveryMaintenance.configuration(this.git.recoveryDecodedLimitBytes),
        source: originalSource, exactCustody: true, terminalNonStopped: true,
      };
      stage = "boundary_closed";
      // Uncharged refusals (gate, in-flight claims, idle, one-pass proof, Docker) come first. The
      // exclusion then spans the runner's whole boundary, including its joins, and reopens claims
      // only after the runner confirms its children settled (ADR-1197, #3031 C4/A3).
      let writer: MaintenanceExclusion | undefined;
      const excluded = await exclusion.run(async exclusive => {
        writer = exclusive;
        return boundary(genesis.runId, family.originals.map(s => s.clonePath), async ctx => {
        const check = () => {
          signal.throwIfAborted();
          M1MaintenanceResources.checkIfActive();
          MaintenanceBudget.current()?.check();
          if (!ctx.open() || (writer !== undefined && !writer.open()) || residueQuarantine() !== undefined || !current(held.token) ||
              family.originals.some(s => ctx.isLivePath(s.clonePath))) refused("boundary_closed");
        };
        if (typeof ctx.captureWip !== "function" || typeof ctx.withMaintenanceTransfer !== "function")
          return refused("boundary_closed");
        const captureWip = ctx.captureWip;
        const withMaintenanceTransfer = ctx.withMaintenanceTransfer;
          // Renew exact custody under discovery counters, outside discovery at charge.
          stage = "exact_hold_refused";
          const chargedHold = await M1MaintenanceResources.runDiscovery(async () => {
            check();
            if (!await freshFamily()) return refused("source_protected_or_ambiguous");
            const exact = await observe(genesis.runId, genesis.generation, binding, signal);
            check();
            if (!exact.ok || !["failed", "cancelled", "completed"].includes(exact.hold.run_status ?? "") ||
                !current(exact.token)) return refused("exact_hold_refused");
            stage = "metadata_incomplete";
            const beforeCharge = await records();
            if (!localBindingsMatch(beforeCharge, binding)) return refused("local_binding_mismatch");
            if (beforeCharge.some(r => classifyRecoveryOrigin(r.captureId) !== "ordinary" || this.savedSourceCandidate(r)))
              return refused("source_protected_or_ambiguous");
            check();
            return exact;
          }, { signal });
          if (!chargedHold) return refused("exact_hold_refused");
          check();
          if (!current(chargedHold.token)) return refused("exact_hold_refused");
          stage = "history_refused";
          M1MaintenanceResources.checkDiscoveryPass();
          const admitted = await ledger.admit(admission, { signal, newOrigin: true });
          if (!admitted.ok) return refused(admitted.reason);
          const slot = admitted.value;
          // The permit dies with this slot: an escaped continuation keeps the ALS value but not its authority.
          let permitLive = true;
          const permit = { captureIds: new Set<string>(), live: () => {
            if (!permitLive) return false;
            try { M1MaintenanceResources.check(); } catch { return false; }
            return writer!.open() && current(chargedHold.token);
          } };
          try {
            await this.producerPermit.run(permit, () => M1MaintenanceResources.run(slot, () => MaintenanceBudget.runProducer(async () => {
              chargedSignal = M1MaintenanceResources.signalIfActive();
              // The authoritative in-slot proof, before any producer effect.
              stage = "maintenance_writer_exclusion_unproven";
              await writer!.prove();
              stage = "source_unverified";
              check();
              if (!await freshFamily() || await originDigest(original.barePath, original.cloneUrl) !== origin) return refused(stage);
              const sourceSha = await head(genesis.clonePath);
              if (!sourceSha || !/^[a-f0-9]{40}$/.test(sourceSha)) return refused(stage);
              check();
              const localFresh = async (expectedHead?: string) => {
                check();
                if (!current(chargedHold.token)) refused("exact_hold_refused");
                if (!await freshFamily() || await originDigest(original.barePath, original.cloneUrl) !== origin ||
                    (expectedHead !== undefined && await head(genesis.clonePath) !== expectedHead)) refused("source_unverified");
                check();
                if (!current(chargedHold.token)) refused("exact_hold_refused");
              };
              const fresh = async (expectedHead?: string) => {
                await localFresh(expectedHead);
                const exact = await observe(genesis.runId, genesis.generation, binding, signal);
                check();
                if (!exact.ok || !["failed", "cancelled", "completed"].includes(exact.hold.run_status ?? "") || !current(exact.token) ||
                    exact.hold.original_worker_id !== admission.identity.custodian ||
                    !current(chargedHold.token)) refused("exact_hold_refused");
              };
              let published = false;
              const revalidate = async () => {
                stage = "history_refused";
                const validation = await ledger.revalidate(slot, { ...admission, quiescent: true, sourceOutputContinuity: true });
                if (!validation.ok) return refused(validation.reason);
                check();
                if (!current(chargedHold.token)) refused("exact_hold_refused");
              };
              const result = await captureWip(genesis.clonePath, sourceSha, {
                beforeStep: async (step, phase) => {
                  // Unknown or omitted phases cannot select the read-only observation path.
                  if ((phase !== "prepare" && phase !== "dispatch") ||
                      (step !== "status" && step !== "add" && step !== "commit")) return refused("source_unverified");
                  if (published) {
                    // Only add/commit dispatch mutates the source. Each gets a new
                    // strict list/exact observation after its bounded preparation.
                    if (phase === "dispatch" && step !== "status") await fresh(sourceSha);
                    else await localFresh(sourceSha);
                    await revalidate();
                    return;
                  }
                  // The bridge has positively joined the family before this first callback.
                  // Publish once, before the primitive enumerates or hashes any raw source.
                  if (step !== "status" || phase !== "prepare") return refused("source_unverified");
                  await this.withJournalLock(genesis.runId, async () => {
                    // A single bounded second view closes replay/publication races.
                    stage = "metadata_incomplete";
                    const existing = await records();
                    if (!localBindingsMatch(existing, binding)) return refused("local_binding_mismatch");
                    if (existing.some(r => classifyRecoveryOrigin(r.captureId) !== "ordinary" || this.savedSourceCandidate(r)))
                      return refused("source_protected_or_ambiguous");
                    stage = "source_unverified";
                    await fresh(sourceSha);
                    await revalidate();
                    const captureId = "maintenance-v1-" + randomUUID();
                    if (captureId.length !== 51 || classifyRecoveryOrigin(captureId) !== "producer") return refused("invalid_context");
                    check();
                    const mutation = await ledger.beforeMutation(slot, [hash(captureId)]);
                    if (!mutation.ok) return refused(mutation.reason);
                    check();
                    stage = "publication_unverified";
                    await this.writeProducerOriginUnlocked({
                      version: JOURNAL_VERSION, runId: genesis.runId, generation: genesis.generation,
                      captureId, sourceSha, kind: original.kind, branch: original.branch,
                      createdAt: this.now(), state: "pinned", inventoryGuarded: true,
                      bareDir: path.basename(original.barePath), defaultBranch: original.defaultBranch,
                      exactHoldBinding: binding,
                    }, check, () => fresh(sourceSha));
                    permit.captureIds.add(captureId);
                  }, signal);
                  published = true;
                },
                afterRunnerGit: async step => {
                  // Commit has changed HEAD; the primitive verifies its exact parent/result.
                  await localFresh(step === "commit" ? undefined : sourceSha);
                  await revalidate();
                },
              });
              if (!published || !result || typeof result.head !== "string" || !/^[a-f0-9]{40}$/.test(result.head) ||
                  (result.kind !== "clean" && result.kind !== "committed") ||
                  (result.kind === "clean" ? result.head !== sourceSha || result.parent !== null :
                    result.head === sourceSha || result.parent !== sourceSha)) return refused("source_unverified");
              // captureWip has joined and disposed its owner. Continue only under a fresh
              // child owner of this same reservation; a WIP result alone is not settlement.
              await withMaintenanceTransfer(async transferCheck => {
                // Preparation is deny-only: no metadata Git, RPC or ledger work.
                const prepare = async () => { transferCheck(); check(); };
                const beforeSemantic = async () => {
                  await prepare();
                  const exact = await observe(genesis.runId, genesis.generation, binding, signal);
                  await prepare();
                  if (!exact.ok || !["failed", "cancelled", "completed"].includes(exact.hold.run_status ?? "") ||
                      !current(exact.token) || exact.hold.original_worker_id !== admission.identity.custodian)
                    refused("exact_hold_refused");
                };
                try {
                  const member = family.originals.find(s => s.clonePath === genesis.clonePath &&
                    s.runId === genesis.runId && s.attemptId === genesis.attemptId);
                  if (!member) return refused("source_unverified");
                  const transferred = await transfer({
                    source: { clonePath: genesis.clonePath, identity: member.identity,
                      runId: genesis.runId, attemptId: genesis.attemptId },
                    original, record: { bareDir: path.basename(original.barePath), sourceSha },
                    tip: result.head, defaultBranch: original.defaultBranch, branch: original.branch,
                    key: original.key, family: family.originals,
                    outDir: path.join(this.recoveryRoot, genesis.runId, ".maintenance-transfer-" + randomUUID()),
                    prepare, beforeSemantic,
                    validateFamily: async snapshot => {
                      await prepare();
                      if (snapshot.metadata !== family.metadata || snapshot.origin !== origin)
                        refused("source_unverified");
                      await revalidate();
                      await prepare();
                    },
                  });
                  if (transferred.sourceSha !== result.head ||
                      (transferred.kind !== "imported" && transferred.kind !== "already_present"))
                    refused("source_unverified");
                  await prepare();
                } catch (error) {
                  // Project only producer-owned fixed diagnostics before the runner's
                  // generic error collapse. Source prose and stderr grant no reason.
                  if (error instanceof Error) {
                    switch (error.message) {
                      case "maintenance_source_layout_unsupported":
                      case "maintenance_source_alias_refused":
                      case "maintenance_transfer_boundary_missing":
                        report(error.message);
                    }
                  }
                  throw error;
                }
              });
              // The transfer callback's return precedes its child join and final family proof.
              // Accept lineage only after the owner returns, with a fresh semantic observation.
              await fresh(result.head);
              await revalidate();
              check();
              const indexed = await ledger.beforeMutation(slot, [hash(["maintenance-wip-v1", admission.identity, result.head])]);
              if (!indexed.ok) return refused(indexed.reason);
              check();
            }, { signal, durationMs: Math.min(slot.deadline - Date.now(), M1MaintenanceResources.remainingMsIfActive()) })));
          } finally {
            permitLive = false;
            // Publication ambiguity keeps the precharged fence even on readback failure.
            // All filesystem, quiescence and RPC work above has actually joined.
            const finished = await ledger.finish(slot, "transient");
            if (!finished.ok) report(finished.reason);
          }
        }, signal);
      }, () => settledBoundary(genesis.runId));
      if (!excluded.entered) return refused(excluded.reason);
      if (!excluded.value.entered) report("boundary_closed");
    } catch {
      report(stage);
    }
  }

  private passSignalArgs(): [] | [AbortSignal] {
    const signal = this.passSignal.getStore();
    return signal ? [maintenanceSignal(signal)!] : [];
  }

  /** RPCs can finish remotely after cancellation; their late answers grant no local authority.
   * An exhausted saved metadata view cannot dispatch another RPC even through a catch/fallback. */
  private async recoveryRPC<T>(action: () => T | Promise<T>): Promise<T> {
    this.checkSavedMetadata();
    const budget = MaintenanceBudget.current();
    const passSignal = this.passSignal.getStore();
    const signal = passSignal ? maintenanceSignal(passSignal) : undefined;
    signal?.throwIfAborted();
    // A predecessor scope dispatches only while live, and awaits its RPC to settlement: raceIO would let a late answer
    // outlive the scope's held boundary. runResponseRPC still joins the response with the owning maintenance run.
    const predecessor = this.predecessorScope.getStore();
    if (predecessor) this.assertPredecessorAuthority();
    return MaintenanceBudget.runResponseRPC(async () => {
      const value = await (budget && !passSignal && !predecessor ? budget.raceIO(async () => action()) : action());
      signal?.throwIfAborted();
      MaintenanceBudget.current()?.check();
      this.checkSavedMetadata();
      return value;
    });
  }

  /** Issue #3031: the one async scope in which a producer-origin record may be advanced. Exactly the
   *  captureIds this charged slot indexed, while the slot, writer exclusion and custody stay live. */
  private readonly producerPermit = new AsyncLocalStorage<{ captureIds: Set<string>; live: () => boolean }>();

  private readonly savedEvidenceOnly = new AsyncLocalStorage<{
    signal: AbortSignal; entries: number; bytes: number; exhausted: boolean;
  }>();

  /** Operator replay (case A2) scope; see {@link OperatorReplayScope}. Unset for every other caller. */
  private readonly operatorReplay = new AsyncLocalStorage<OperatorReplayScope>();

  /** In an operator replay scope: records the first named refusal. Always returns `value` (default undefined),
   * so `return this.unmet("check")` is the unchanged silent return everywhere else. */
  private unmet<T = void>(check: string, value?: T): T {
    const scope = this.operatorReplay.getStore();
    if (scope) scope.refusal ??= "replay_precondition_unmet:" + check;
    this.predecessorNote(check);
    return value as T;
  }

  /** The ambient predecessor scope (see {@link PredecessorOperation}); entered only by operateFrozenInventory. */
  private readonly predecessorScope = new AsyncLocalStorage<PredecessorScope>();

  /** Records `code` into the ambient predecessor scope's sticky integrity channel (first integrity code wins).
   *  Ordinary codes and calls outside a scope change nothing. */
  private predecessorNote(code: string): void {
    const scope = this.predecessorScope.getStore();
    if (scope && scope.integrityFailure === undefined && classifyPredecessorRefusal(code) === "integrity") scope.integrityFailure = code;
  }

  /** {@link predecessorNote} for a failure the operation's own abort (its signal, the ambient maintenance signals) caused. */
  private predecessorNoteUnlessAborted(code: string, signal?: AbortSignal): void {
    const aborted = signal?.aborted === true || MaintenanceBudget.signal()?.aborted === true ||
      MaintenanceBudget.ownedSignal()?.aborted === true || MaintenanceBudget.current()?.signal.aborted === true;
    if (!aborted) this.predecessorNote(code);
  }

  private predecessorLive(scope: PredecessorScope): boolean {
    if (scope.ended) return false;
    try { return scope.live() === true; } catch { return false; }
  }

  /** Synchronous authority checkpoint: a no-op outside a predecessor scope, otherwise throws
   *  {@link PredecessorAuthorityLost} once the scope is no longer live. Nothing is awaited here. */
  private assertPredecessorAuthority(): void {
    const scope = this.predecessorScope.getStore();
    if (scope && !this.predecessorLive(scope)) throw new PredecessorAuthorityLost();
  }

  /** The single exemption of the "executing" disqualifier: the scope names exactly this record, the record's
   *  generation is strictly below the executing claim generation, and the scope is still live. */
  private predecessorExecutionExempt(record: RecoveryRecord): boolean {
    const scope = this.predecessorScope.getStore();
    return !!scope && !this.operatorReplay.getStore() && scope.runId === record.runId &&
      scope.generation === record.generation && scope.captureId === record.captureId &&
      typeof record.generation === "number" && record.generation < scope.claimGeneration && this.predecessorLive(scope);
  }

  /** An error that must stop the whole predecessor pass can never be reclassified by a best-effort catch. */
  private rethrowPredecessorAuthority(err: unknown): void {
    if (err instanceof PredecessorAuthorityLost) throw err;
  }

  /** In an operator replay scope: records a specific named refusal (first one wins). */
  private operatorRefuse(reason: string): void {
    const scope = this.operatorReplay.getStore();
    if (scope) scope.refusal ??= reason;
  }

  /** issue #4158: the synchronous custody pre-check for a release of `generation`; throws CustodyFenceRefusal. */
  private checkCustody(runId: string, generation: number | undefined): void {
    this.client.custody?.()?.check({ runId, targetGeneration: generation });
  }

  /** issue #4158: the FINAL arms' answer to a CustodyFenceRefusal. In an operator replay that already
   *  crossed its checkpoint (the refusal came from the in-closure dispatch check) the scope refusal is
   *  the plain `custody_fence`; before it, the ordinary unmet-precondition form. Returns `value`. */
  private custodyFence<T = void>(value?: T): T {
    const scope = this.operatorReplay.getStore();
    if (scope?.posted) { scope.refusal ??= "custody_fence"; scope.custodyRefused = true; }
    return this.unmet("custody_fence", value);
  }

  /** Immediately before the one release POST: the client's last checkpoint, then the point of no return. */
  private operatorBeforePost(scope: OperatorReplayScope): void {
    scope.beforeFirstMutation();
    scope.posted = true;
  }

  /** Volatile, deny-only accounting shared by discovery and every nested journal reopen.
   * It adds no deadline; existing discovery, caller and cancellation clocks still apply. */
  private checkSavedMetadata(resource?: "entries" | "bytes", amount = 0): void {
    this.passSignal.getStore()?.throwIfAborted();
    M1MaintenanceResources.checkIfActive();
    const pass = this.savedEvidenceOnly.getStore();
    if (!pass) return;
    MaintenanceBudget.current()?.check();
    pass.signal.throwIfAborted();
    if (resource) {
      const limit = resource === "entries" ? 4096 : 32 * 1024 ** 2;
      if (amount > limit - pass[resource]) pass.exhausted = true;
      else pass[resource] += amount;
    }
    if (pass.exhausted) throw new Error("terminal journal metadata exhausted");
  }

  /** Check existing journal scopes only; no new clock or authority is introduced. */
  private checkJournalMetadata(budget?: { signal: AbortSignal; deadline: number }): void {
    this.checkSavedMetadata();
    if (budget) {
      MaintenanceBudget.current()?.check();
      budget.signal.throwIfAborted();
      if (Date.now() >= budget.deadline) throw new Error("report journal deadline");
    }
  }

  /** Stream raw names before any filtering. Each listing shares the saved pass counters;
   * the existing explicit proof budget and discovery limits may only tighten them.
   * One failed read stops this listing; the caller cannot use a partial lock/proof view. */
  private async *journalNames(dir: string, budget?: { signal: AbortSignal; deadline: number },
    completeOrigin = false): AsyncGenerator<string> {
    this.checkJournalMetadata(budget);
    const directory = await fs.opendir(dir);
    let entries = 0;
    try {
      for (;;) {
        this.checkJournalMetadata(budget);
        if (completeOrigin) M1MaintenanceResources.checkIfActive();
        // Reserve the read before dispatch, including an eventual EOF visit. A
        // completed listing cannot refund work to a later nested listing.
        this.checkSavedMetadata("entries", 1);
        M1MaintenanceResources.consumeIfActive("adminEntries", 1);
        const entry = await directory.read();
        this.checkJournalMetadata(budget);
        if (!entry) break;
        M1MaintenanceResources.consumeIfActive("metadataBytes", Buffer.byteLength(entry.name));
        this.checkSavedMetadata("bytes", Buffer.byteLength(entry.name));
        if (!completeOrigin && budget && ++entries > 256) throw new Error("report journal entry budget");
        yield entry.name;
      }
    } finally { await directory.close(); }
    this.checkJournalMetadata(budget);
  }

  private savedSourceCandidate(record: RecoveryRecord): boolean {
    return !!(record.finalRequest || record.finalAcknowledged || record.completionReceipt ||
      record.heldCreateUncertain || hasJournaledBundle(record));
  }

  /** Advisory per-run metadata enumeration. Partial results never prove completeness,
   * emptiness or permission to bootstrap. Discovery ends before expensive replay proofs. */
  private async savedSourceCandidates(runId: string, signal: AbortSignal): Promise<RecoveryRecord[]> {
    const records: RecoveryRecord[] = [];
    try {
      await M1MaintenanceResources.runDiscovery(async () => {
        const dir = await this.checkedRecordDirectory(runId);
        if (!dir) return;
        const budget = { signal, deadline: Date.now() + Math.min(10_000, M1MaintenanceResources.remainingMsIfActive()) };
        for await (const name of this.journalNames(dir, budget, true)) {
          if (!name.endsWith(".json")) continue;
          const result = await this.readRecordResult(path.join(dir, name), true, budget, true);
          if (result.kind === "ok" && result.record.runId === runId && this.savedSourceCandidate(result.record)) {
            records.push(result.record);
          }
        }
      }, { signal });
    } catch { this.log.warn("recovery: terminal saved evidence discovery incomplete"); }
    // Ordinary saved originals lead; authenticated immutable producer evidence remains eligible.
    return records.sort((a, b) => Number(classifyRecoveryOrigin(a.captureId) !== "ordinary") -
      Number(classifyRecoveryOrigin(b.captureId) !== "ordinary"));
  }

  /** Close admission synchronously, abort owned passes, and join their actual settlement.
   * No new pass can extend this finite snapshot; a failed pass does not skip its siblings. */
  async shutdown(): Promise<void> {
    this.passShutdown.abort();
    await Promise.allSettled(this.passes);
  }

  /** Install ownership synchronously before dispatch, including reentrant shutdown from hooks. */
  private trackPass(callerSignal: AbortSignal | undefined, fn: () => Promise<void>): Promise<void> {
    // PRD #4208: every pass writes capture records or bundles on the data volume and can outlive the
    // run that spawned it, so it is a registered hibernation writer. Entered synchronously, before any
    // await, and counted so the hibernation settle waits for a pass already in flight. A pass refused
    // while the writer latch is held does nothing: its records stay journaled for the next boot pass
    // or heartbeat re-drive. No equivalence between the live re-drive and the terminal pass is claimed.
    const releaseWriter = hibernationWriters.enter("recovery_pass");
    if (!releaseWriter) return Promise.resolve();
    const signal = AbortSignal.any([this.passShutdown.signal, ...(callerSignal ? [callerSignal] : [])]);
    const pass = Promise.resolve().then(async () => {
      if (signal.aborted) return;
      try {
        await this.passSignal.run(signal, () => {
          // Adopt a Git-inherited caller budget before owned cancellation is installed,
          // so runOwned isolates it even when the budget scope is not yet active.
          const run = () => this.bindinglessObservations.run(new Map(), () => MaintenanceBudget.runOwned(signal, fn));
          return this.git.withRecoveryOperation ? this.git.withRecoveryOperation(signal, Infinity, run) : run();
        });
      } catch (error) {
        if (!signal.aborted) throw error;
      }
    });
    this.passes.add(pass);
    return pass.finally(() => {
      this.passes.delete(pass);
      releaseWriter();
    });
  }

  private async resumePendingPass(signal?: AbortSignal, snapshot?: RecoveryRecord[], discover = false): Promise<void> {
    const attempts = new Map<string, MaintenanceBudget>();
    // #4007 slice B: gated, non-sending, non-mutating rediscovery of terminal-preservation records on the boot
    // pass (capturing/captured -> incomplete). It never fails the pass; a resumable record sends only later,
    // through the held V2 publish closure. With the gate off nothing runs.
    if (this.terminalPreservationEnabled()) {
      await this.resumeTerminalOperations(signal).catch((err: unknown) => {
        this.log.warn("recovery: terminal preservation rediscovery failed", { error: errText(err) });
      });
    }
    try {
      const records = [...(snapshot ?? await this.snapshotBootRecords())];
      if (discover) {
        try {
          const materialized = await this.materializeBootInventory(signal, this.isExecuting, attempts);
          for (const record of materialized) records.push(record);
        }
        catch (err) {
          MaintenanceBudget.current()?.check();
          this.log.warn("recovery: boot materialization failed; independent journals still retried", { error: errText(err) });
        }
      }
      if (!snapshot) this.pruneFinalRetries(records);
      const cleanups: RecoveryRecord[] = [];
      let failure: unknown;
      // Visit each snapshot once; a failed generation retains custody while siblings continue.
      for (const snap of records) {
        if (signal?.aborted) break;
        if (!this.finalRetryReady(snap)) {
          if (snap.inventoryGuarded) this.noteRedriveExit("boot", snap, "final_retry_backoff");
          continue;
        }
        if (snap.state === "uploaded" && !snap.inventoryGuarded) { if (archiveProvesPin(snap)) cleanups.push(snap); continue; }
        try {
          await this.withCancellationAttempt(snap, () => this.inAuthority(async () =>
            runCaptureCycle(await this.cycleKey(snap), "wait", () => this.pendingStep(snap, signal))), attempts);
        } catch (err) { MaintenanceBudget.current()?.check(); failure ??= err; }
      }
      await this.bootPinCleanups(cleanups, signal);
      if (failure) throw failure;
    } finally { for (const budget of attempts.values()) budget.dispose(); }
  }

  /** Boot-time archived-pin cleanups: least recently attempted first, at most `liveMaxPerPass`,
   *  all inside one shared budget; the rest is left for the live pass. */
  private async bootPinCleanups(cleanups: RecoveryRecord[], signal?: AbortSignal): Promise<void> {
    if (cleanups.length === 0 || !this.git.cleanupArchivedRecoveryPin) return;
    const deadline = Date.now() + PIN_CLEANUP_BOOT_MS;
    // Deterministic at boot, when no attempt stamps exist yet: oldest record first.
    const ordered = [...cleanups].sort((a, b) =>
      (this.lastAttemptAt.get(a.captureId) ?? 0) - (this.lastAttemptAt.get(b.captureId) ?? 0) ||
      a.createdAt - b.createdAt || (a.captureId < b.captureId ? -1 : a.captureId > b.captureId ? 1 : 0));
    let handled = 0;
    for (const snap of ordered.slice(0, this.liveMaxPerPass)) {
      if (signal?.aborted || Date.now() >= deadline) break;
      handled++;
      this.lastAttemptAt.set(snap.captureId, this.now());
      try {
        await this.inAuthority(async () => runCaptureCycle(await this.cycleKey(snap), "wait", async () => {
          const record = await this.readRecord(this.recordPath(snap));
          if (!record || record.state !== "uploaded" || record.inventoryGuarded) return;
          const res = await this.cleanupUploadedRecoveryPin(record, { mode: "boot", signal, deadline });
          this.log.info("recovery restart sweep", {
            run_id: record.runId,
            generation: record.generation,
            outcome: "pin_cleanup",
            reason: res.state === "retained" ? res.reason : res.state,
          });
        }));
      } catch (err) { MaintenanceBudget.current()?.check();
        this.log.warn("recovery: uploaded pin cleanup step failed; continuing", { run_id: snap.runId, error: errText(err).slice(0, 512) });
      }
    }
    const deferred = ordered.length - handled;
    if (deferred > 0 && !signal?.aborted) this.log.info("recovery: uploaded pin cleanup deferred", { count: deferred });
  }

  /** One boot-sweep record step; the caller holds the record's capture-cycle lock. */
  private async pendingStep(snap: RecoveryRecord, signal?: AbortSignal, path: RedrivePath = "boot"): Promise<void> {
    // Re-read the current, authenticated state of exactly this snapshotted record.
    const record = await this.readRecord(this.recordPath(snap));
    if (!record) {
      if (snap.inventoryGuarded) this.noteRedriveExit(path, snap, "record_unavailable");
      return;
    }
    if (!this.finalRetryReady(record)) {
      if (record.inventoryGuarded) this.noteRedriveExit(path, record, "final_retry_backoff");
      return;
    }

    const done = (outcome: string, reason?: string): void => {
      this.log.info("recovery restart sweep", {
        run_id: record.runId,
        generation: record.generation,
        outcome,
        ...(reason ? { reason } : {}),
      });
    };
    try {
      if (record.inventoryGuarded) {
        const out = await this.resumeInventory(record, signal, this.isExecuting, path);
        if (out) done(out.state, out.reason);
        return;
      }
      if (record.state === "uploaded") return;
      if (record.state === "needs_action" && record.reason && PERMANENT_UPLOAD_REASONS.has(record.reason)) {
        // A disposition the api or the local bytes made final: never retried (issue #1995).
        done("needs_action", record.reason);
        return;
      }
      await this.sweepRecord(record, done, signal);
    } catch (err) { MaintenanceBudget.current()?.check();
      if (!(err instanceof RecordGoneError)) {
        // One record's failure (e.g. a journal write error) must not abort the rest of the sweep.
        this.log.warn("recovery: restart sweep failed for a record; continuing", {
          run_id: record.runId,
          generation: record.generation,
          error: errText(err),
        });
        return;
      }
      // The record vanished or became unreadable while the sweep worked on it: stop. Only a
      // confirmed-absent record (the live flight's cleanup) drops the bundle bytes; an unreadable
      // one keeps them, since they may be the only copy.
      if (!err.absent) {
        done("needs_action", "record_unauthenticated");
        return;
      }
      await ownedRecoveryIO(() => fs.rm(this.bundlePath(record), { force: true })).catch(() => undefined);
      done("record_removed");
    }
  }

  private async sweepRecord(
    record: RecoveryRecord,
    done: (outcome: string, reason?: string) => void,
    signal?: AbortSignal,
  ): Promise<void> {
    if (
      !hasJournaledBundle(record) &&
      (record.state === "pinned" || (record.state === "needs_action" && !record.bundlePath))
    ) {
      // Only the transient `source_not_verifiable_after_restart` is re-evaluated on a later boot;
      // every other bundle-less needs_action reason (oversized, bundle_failed, capture_error,
      // no_unpublished_work_after_restart, ...) is final, so a boot does not retry it forever.
      if (
        record.state === "needs_action" &&
        !(record.finalizationPin && record.reason === "source_not_verifiable_after_restart")
      ) {
        done("needs_action", record.reason); // keep the recorded reason; no rewrite
        return;
      }
      await this.resumePinned(record, done, signal);
      return;
    }
    // A journaled bundle in ANY state is uploaded as journaled, never re-produced (issue #1995).
    try {
      const out = await this.uploadJournaledBundle(record, signal, "sweep");
      done(out.state, out.reason);
    } catch (err) { MaintenanceBudget.current()?.check();
      if (err instanceof RecordGoneError) throw err;
      this.log.warn("recovery: restart re-upload failed; retaining source (needs_action)", {
        run_id: record.runId,
        capture_id: record.captureId,
        error: errText(err),
      });
      const out = await this.markFailure(record, "restart_upload_failed");
      done(out.state, out.reason);
    }
  }

  /** Mark a needs_action reason in the sweep; a record that already carries it is left untouched. */
  private async sweepMark(
    record: RecoveryRecord,
    reason: string,
    done: (outcome: string, reason?: string) => void,
  ): Promise<void> {
    if (record.state === "needs_action" && record.reason === reason && !(await this.recordGone(record))) {
      done("needs_action", reason);
      return;
    }
    const out = await this.markFailure(record, reason);
    done(out.state, out.state === "uploaded" ? undefined : reason);
  }

  private async recordGone(record: RecoveryRecord): Promise<boolean> {
    return (await this.readRecord(this.recordPath(record))) === null;
  }

  /** The `pinned` (and bundle-less finalization `needs_action`) arm of {@link resumePending}. */
  private async resumePinned(
    record: RecoveryRecord,
    done: (outcome: string, reason?: string) => void,
    signal?: AbortSignal,
  ): Promise<void> {
    record = await this.requireRecord(record);
    if (!this.newProductionAllowed(record)) { done(record.state); return; }
    if (!record.finalizationPin) {
      await this.sweepMark(record, "early_pin_only_after_restart", done);
      return;
    }
    let resolved: Awaited<ReturnType<NonNullable<RecoveryBundleProducer["resolveRestartSource"]>>> | undefined;
    if (record.bareDir && record.defaultBranch && this.git.resolveRestartSource) {
      try {
        resolved = await ownedRecoveryIO(() => this.git.resolveRestartSource!(record.bareDir!, record.sourceSha, record.defaultBranch!));
      } catch (err) { MaintenanceBudget.current()?.check();
        this.log.warn("recovery: restart source resolution failed", { run_id: record.runId, error: errText(err) });
      }
    }
    if (!resolved || resolved.status === "missing_bare" || resolved.status === "missing_sha" || !resolved.barePath) {
      await this.sweepMark(record, "source_not_verifiable_after_restart", done);
      return;
    }
    if (resolved.status === "on_default") {
      await this.sweepMark(record, "no_unpublished_work_after_restart", done);
      return;
    }
    // Never write a bundle for a record the live flight's cleanup already removed.
    await this.requirePresent(record);
    try {
      // PAT-less and forge-free by design: no fetchDefaultTip, so the bundle is self-contained.
      // Written to a private temp and installed atomically only if the record still names the same
      // source (issue #1995).
      const tmpPath = this.bundleTmpPath(record);
      await ownedRecoveryIO(() => fs.mkdir(path.dirname(tmpPath), { recursive: true, mode: 0o700 }));
      let result: RecoveryBundleResult;
      try {
        result = await ownedRecoveryIO(() => this.git.produceRecoveryBundle!(resolved.barePath!, {
          sourceSha: record.sourceSha,
          outPath: tmpPath,
          forgeTip: undefined,
        }, maintenanceSignal(signal)));
      } catch (err) { MaintenanceBudget.current()?.check();
        await ownedRecoveryIO(() => fs.rm(tmpPath, { force: true })).catch(() => undefined);
        const reason = err instanceof RecoveryBundleTooLargeError ? "oversized" : "bundle_failed";
        await this.sweepMark(record, reason, done);
        return;
      }
      const installed = await this.installBundle(record, result, tmpPath, record.bareDir);
      if (installed.kind === "source_advanced") {
        done("needs_action", "source_advanced");
        return;
      }
      const out = await this.uploadJournaledBundle(installed.record, signal, "sweep");
      done(out.state, out.reason);
    } catch (err) { MaintenanceBudget.current()?.check();
      if (err instanceof RecordGoneError) throw err;
      this.log.warn("recovery: restart capture failed; retaining source (needs_action)", {
        run_id: record.runId,
        capture_id: record.captureId,
        error: errText(err),
      });
      // markFailure marks the CURRENT journaled record (the bundle facts and any reserved server
      // capture id included), so the next boot re-uploads the bundle instead of finding a
      // bundle-less record.
      const out = await this.markFailure(record, "restart_upload_failed");
      done(out.state, out.reason);
    }
  }

  // ── issue #1995: live re-drive of a failed upload (no restart) ──────────────────

  /**
   * Re-drive journaled bundles whose upload failed while the worker stayed alive. Called by the
   * worker after each successful heartbeat (`authenticatedAtMs` is that heartbeat's SEND time).
   * Bounded and cheap to call: it returns at once while any pass (this or the boot sweep) is in
   * flight or before `nextPassAt`; rejected credentials exclude uploads but permit local ACK cleanup.
   * A pass touches at most `liveMaxPerPass` records, least recently attempted first, and backs off
   * exponentially (capped) after a pass with a transient failure. Guarded records with a FINAL
   * ACK retry local cleanup, including uploaded records. Other guarded candidates follow
   * inventory retry eligibility; legacy candidates need a journaled bundle in `bundled` or
   * transient/credential-rejected `needs_action`. Uploads use journaled bytes without a forge
   * PAT and never reproduce the bundle. A run that is executing is skipped, and each step takes the
   * capture-cycle lock in skip mode, so it never waits behind a foreground capture or sweep step
   * on the same record.
   */
  async resumeLive(opts: ResumeLiveOptions): Promise<void> {
    if (!this.enabled || this.passShutdown.signal.aborted || opts.signal?.aborted || this.passes.size > 0) return;
    opts = { ...opts, signal: opts.signal ? AbortSignal.any([opts.signal, this.passShutdown.signal]) : this.passShutdown.signal };
    // issue #2213: a quarantined worker re-uploads and releases nothing (an unattributable runner-uid
    // process may read credentials); journaled bundles stay put until the worker restarts.
    if (residueQuarantine() !== undefined) {
      if (!this.loggedQuarantineSkip) {
        this.loggedQuarantineSkip = true;
        this.log.warn("recovery: live re-drive skipped; the worker is quarantined");
      }
      return;
    }
    if (this.now() < this.nextPassAt) return;
    await this.trackPass(opts.signal, () => this.inventoryDiagnosticPath.run("live", () => this.livePass(opts)));
  }

  private async livePass(opts: ResumeLiveOptions): Promise<void> {
    const attempts = new Map<string, MaintenanceBudget>();
    let transient = false;
    // A credential-blocked pass whose only work is archived-pin cleanup must not move the upload schedule.
    let pinOnlyBlocked = false;
    try {
      const credentialsBlocked = this.credentialBlockedAt !== undefined && opts.authenticatedAtMs <= this.credentialBlockedAt;
      // Discovery may materialize uploads; blocked passes only retry persisted local ACKs.
      // One discovery per spaced pass. Failed discovery retains earlier entries.
      if (!credentialsBlocked && this.git.discoverOwedCandidates && this.client.hasFeature?.("recovery_inventory_v1")) {
        try { await this.snapshotOwedInventory(); }
        catch (err) { MaintenanceBudget.current()?.check();
          transient = true;
          this.log.warn("recovery: live inventory discovery failed; retained", { error: errText(err) });
        }
        let priority: ReadonlySet<string> | undefined;
        if (this.liveMaxPerPass >= 2) {
          try { priority = await this.inventoryPriorityContexts(opts.isExecuting, opts.signal); }
          catch (err) {
            MaintenanceBudget.current()?.check();
            if (opts.signal?.aborted) throw err;
            this.log.warn("recovery: inventory priority hint unavailable; FIFO", { error: errText(err) });
          }
        }
        await this.materializeBootInventory(opts.signal, opts.isExecuting, attempts, priority);
      }
      const all = await this.snapshotBootRecords();
      this.pruneFinalRetries(all);
      // Forget the attempt stamps of captures no longer in the journal listing (bounded map).
      const seen = new Set(all.map((r) => r.captureId));
      for (const id of this.lastAttemptAt.keys()) if (!seen.has(id)) this.lastAttemptAt.delete(id);
      for (const id of this.pinCleanupBackoff.keys()) if (!seen.has(id)) this.pinCleanupBackoff.delete(id);
      for (const id of this.pendingReportLogged) if (!seen.has(id)) this.pendingReportLogged.delete(id);
      for (const [key, entry] of this.redriveExitLogged) if (!seen.has(entry.captureId)) this.redriveExitLogged.delete(key);
      for (const [key, entry] of this.inventoryDiagnosticLogged) if (entry.captureId && !seen.has(entry.captureId)) this.inventoryDiagnosticLogged.delete(key);
      // Executing runs and ACKs whose reports still need them are filtered BEFORE
      // the cap. Deferred local cleanup must not displace a fresh upload or FINAL.
      const eligible = all
        .filter((r) => {
          const why = this.liveFilterDisqualifier(r, opts, credentialsBlocked);
          if (why !== undefined && r.inventoryGuarded) this.noteRedriveExit("live", r, why);
          return why === undefined;
        })
        .sort((a, b) => (this.lastAttemptAt.get(a.captureId) ?? 0) - (this.lastAttemptAt.get(b.captureId) ?? 0));
      const candidates = eligible.slice(0, this.liveMaxPerPass);
      for (const dropped of eligible.slice(this.liveMaxPerPass)) if (dropped.inventoryGuarded) this.noteRedriveExit("live", dropped, "live_pass_cap");
      // Archived-pin cleanups are local (no credential), so they run while credentials are blocked.
      // They take only the slots the upload candidates leave, and back off per record.
      const cleanupCandidates = !this.git.cleanupArchivedRecoveryPin ? [] : all
        .filter((r) => r.state === "uploaded" && !r.inventoryGuarded && archiveProvesPin(r) && !opts.isExecuting(r.runId) &&
          (this.pinCleanupBackoff.get(r.captureId)?.nextAt ?? 0) <= this.now())
        .sort((a, b) => (this.lastAttemptAt.get(a.captureId) ?? 0) - (this.lastAttemptAt.get(b.captureId) ?? 0))
        .slice(0, Math.max(0, this.liveMaxPerPass - candidates.length));
      // A blocked pass with no local work must not delay a newer authenticated heartbeat.
      if (credentialsBlocked && candidates.length === 0 && cleanupCandidates.length === 0) return;
      pinOnlyBlocked = credentialsBlocked && candidates.length === 0;
      let uploadsStopped = credentialsBlocked;
      for (const snap of candidates) {
        if (uploadsStopped && !(snap.inventoryGuarded && (snap.finalAcknowledged || snap.completionReceipt))) {
          if (snap.inventoryGuarded) this.noteRedriveExit("live", snap, "credentials_blocked");
          continue;
        }
        if (opts.signal?.aborted) break;
        let res;
        try {
          res = await this.withCancellationAttempt(snap, () => this.inAuthority(async () =>
            runCaptureCycle(await this.cycleKey(snap), "skip", () => this.liveStep(snap, opts))), attempts);
        } catch (err) {
          MaintenanceBudget.current()?.check();
          transient = true;
          this.log.warn("recovery: live generation retained", { run_id: snap.runId, error: errText(err) });
          continue;
        }
        if (!res.ran) {
          // Cycle busy (a foreground capture or sweep step owns it): rotate it behind its peers so it
          // does not hold a per-pass slot forever.
          this.lastAttemptAt.set(snap.captureId, this.now());
          if (snap.inventoryGuarded) this.noteRedriveExit("live", snap, "cycle_busy");
          continue;
        }
        if (res.value === "transient") transient = true;
        // A credential failure blocks further uploads in this pass even if its heartbeat
        // timestamp is newer than the local clock. Local ACK siblings still run.
        if (res.value === "credential") uploadsStopped = true;
      }
      for (const snap of cleanupCandidates) {
        if (opts.signal?.aborted) break;
        const res = await this.inAuthority(async () =>
          runCaptureCycle(await this.cycleKey(snap), "skip", () => this.livePinCleanupStep(snap, opts)));
        if (!res.ran) this.lastAttemptAt.set(snap.captureId, this.now());
      }
    } catch (err) { MaintenanceBudget.current()?.check();
      this.log.warn("recovery: live re-drive pass failed", { error: errText(err) });
      transient = true;
    } finally { for (const budget of attempts.values()) budget.dispose(); }
    if (pinOnlyBlocked) return;
    if (transient) {
      this.transientPasses++;
      this.nextPassAt = this.now() + Math.min(this.liveBackoffBaseMs * 2 ** this.transientPasses, this.liveBackoffCapMs);
    } else {
      this.transientPasses = 0;
      this.nextPassAt = this.now() + this.liveBackoffBaseMs;
    }
  }

  /** One live archived-pin cleanup; the caller holds the record's capture-cycle lock. */
  private async livePinCleanupStep(snap: RecoveryRecord, opts: ResumeLiveOptions): Promise<void> {
    this.lastAttemptAt.set(snap.captureId, this.now());
    const record = await this.readRecord(this.recordPath(snap));
    if (!record || record.state !== "uploaded" || record.inventoryGuarded || opts.isExecuting(record.runId)) return;
    const res = await this.cleanupUploadedRecoveryPin(record, { mode: "live", signal: opts.signal });
    // A settled record is re-checked in-process only after the long settle interval (no durable marker);
    // a restart still re-checks it once at boot.
    if (res.state === "deleted" || res.state === "already_absent") {
      this.pinCleanupBackoff.set(record.captureId, { failures: 0, nextAt: this.now() + this.livePinSettleMs });
      return;
    }
    const failures = (this.pinCleanupBackoff.get(record.captureId)?.failures ?? 0) + 1;
    this.pinCleanupBackoff.set(record.captureId, {
      failures,
      nextAt: this.now() + Math.min(this.liveBackoffBaseMs * 2 ** failures, this.liveBackoffCapMs),
    });
  }

  /** One live record step; the caller holds the record's capture-cycle lock. */
  private async liveStep(snap: RecoveryRecord, opts: ResumeLiveOptions): Promise<"ok" | "transient" | "credential"> {
    const log = (outcome: string, reason?: string): void => {
      this.log.info("recovery live re-drive", {
        run_id: snap.runId,
        generation: snap.generation,
        outcome,
        ...(reason ? { reason } : {}),
      });
    };
    const res = await this.readRecordResult(this.recordPath(snap));
    if (res.kind !== "ok") {
      // Nothing is deleted here: a removed record's bytes are already gone with its cleanup, and an
      // unreadable one is retried by a later pass (rotated behind its peers).
      this.lastAttemptAt.set(snap.captureId, this.now());
      log(res.kind === "absent" ? "record_removed" : "record_unauthenticated");
      return "ok";
    }
    const record = res.record;
    // Re-checked inside the lock: the record may have moved on, or the run started executing.
    const recheck = !isLiveCandidate(record) ? "not_live_candidate"
      : !this.finalRetryReady(record) ? "final_retry_backoff"
      : opts.isExecuting(record.runId) ? "executing"
      // Issue #5162: the held selection is rechecked inside the lock, after the awaited record read.
      : (record.inventoryGuarded && typeof record.generation === "number" && this.selectionVetoes(record.runId, record.generation)) ? "pending_generation_report"
      : (!(record.inventoryGuarded && (record.finalAcknowledged || record.completionReceipt)) && this.credentialBlockedAt !== undefined &&
         opts.authenticatedAtMs <= this.credentialBlockedAt) ? "credentials_blocked"
      : undefined;
    if (recheck !== undefined) {
      // Closure learned at this admitted attempt still consumes its original live slot.
      if (settledRefusesWork(record)) this.lastAttemptAt.set(record.captureId, this.now());
      if (record.inventoryGuarded) this.noteRedriveExit("live", record, recheck);
      return "ok";
    }
    this.lastAttemptAt.set(record.captureId, this.now());
    try {
      const out = record.inventoryGuarded
        ? await this.resumeInventory(record, opts.signal, opts.isExecuting)
        : await this.uploadJournaledBundle(record, opts.signal, "live");
      if (!out) return "ok";
      log(out.state, out.reason);
      if (out.reason === "credential_rejected") return "credential";
      if (out.reason && LIVE_RETRY_REASONS.has(out.reason) &&
          !["final_retry_refused", "final_retry_unknown", "inventory_hold_settled"].includes(out.reason)) return "transient";
      return "ok";
    } catch (err) { MaintenanceBudget.current()?.check();
      if (err instanceof RecordGoneError) {
        // Drop the bytes only for a confirmed-absent record; an unreadable one stays eligible.
        if (err.absent) await this.dropBundleFiles(record);
        log(err.absent ? "record_removed" : "record_unauthenticated");
        return "ok";
      }
      this.log.warn("recovery: live re-upload failed; retaining source (needs_action)", {
        run_id: record.runId,
        capture_id: record.captureId,
        error: errText(err),
      });
      if (!record.finalAcknowledged && !record.completionReceipt) await this.markFailure(record, "upload_transient").catch(() => undefined);
      log("needs_action", "upload_transient");
      return "transient";
    }
  }

  /**
   * issue #1582 M2 — drop the local journal record(s) + bundle files of ONE predecessor
   * generation whose custody hold the api RELEASED by ancestry settlement. Generation-scoped
   * like a real exact-generation {@link release}: every sibling generation's record stays. Unlike
   * release() it NEVER removes the run dir recursively (issue #1751 M2): it can run while the
   * successor generation is live and writing its own record/bundle/`*.tmp` into the same dir, so it
   * removes only the named generation's files and then attempts a non-recursive rmdir, which leaves
   * any non-empty dir in place. Unauthenticated/orphan leftovers are swept later by the
   * completed-run release(). Guarded cleanup additionally requires a covering authenticated FINAL
   * ACK; a server release or owner discard alone grants no source-deletion authority.
   */
  async forgetGeneration(runId: string, generation: number, authority?: ExactCleanupAuthority): Promise<void> {
    if (!this.enabled) return;
    await this.inAuthority(async () => runCaptureCycle(await this.cycleKey({ runId, captureId: "", generation, inventoryGuarded: true }), "wait",
      () => this.forgetGenerationWithinCycle(runId, generation, this.isExecuting, undefined, undefined, undefined, authority)));
  }

  /**
   * issue #3645: retire a terminal owner's COMPLETED source through the certified chain on behalf of a successor
   * claimant, or classify it without touching anything. Narrow by construction: the caller names the owner run, the
   * clone path and attempt of the source its bare journal fences, and that fence. Nothing is synthesized; the receipt
   * only SELECTS a generation, and every certificate, cohort, epoch, source, fence, artifact and pending-operation
   * check is redone by {@link forgetCompletedGeneration} (`retire`) or {@link verifyDurableRetirement} (`classify`).
   *
   * Actual lock order: A -> J (selection only, released) -> C (tried in `skip` mode: a busy cycle is
   * `pending`/`cycle_busy`, never queued behind) -> J (inside the cycle) -> B (inside the boundary); order-safe. It is
   * entered holding NONE of them: A is acquired here with the caller's `wait` (the claimant passes
   * `authorityWait(flight, CLONE_AUTHORITY_WAIT_MS)`, so the A-queue or flock wait is bounded by that timeout and
   * ended by the claimant's lifecycle abort).
   * An acquisition of A that runs out its wait (a typed {@link AuthorityLockBusy}) is `pending`/`authority_busy`; an
   * AuthorityLockBusy raised once A is held propagates, as does any AuthorityRefusal, a lifecycle abort
   * (`wait.signal`, an AbortError) and a spent maintenance budget. Any other throw once A is held (selection, the
   * cycle, the retirement preparation) is `uncertain`: a failed journal read in selection is `unreadable_record`,
   * the rest `preparation_error`, so no raw I/O error text reaches the caller. The background sweep is unchanged.
   * There is no sleep, retry or owner-tail wait here. In `classify` mode a coordinator that is disabled or has no
   * authority scope answers `uncertain`/`classify_unavailable`; `retire` mode answers `not_completion`.
   *
   * Selection is by FENCE first: any record of the owner whose V2 source carries exactly this fence. A match whose
   * path or attempt differs, or that spans several generations, is `invalid`. No match is `not_completion` (V1, a
   * different epoch, or nothing published), except in `classify` mode, which also looks the authority slot up by clone
   * path: a slot present with no record naming the fence is `uncertain`. `classify` never enters the boundary and
   * deletes nothing; a source that verifies is `pending`/`episode_bearing` because the certified chain does not
   * retire an episode-bearing journal, so the caller must treat ANY found source as retained. Its only side effect is
   * the settlement drain every outer A acquisition already runs.
   */
  async retireCompletedSourceForHandoff(input: HandoffRetirementInput): Promise<HandoffRetirement> {
    const mode = input.mode ?? "retire";
    if (!this.enabled || !this.authority) {
      // `classify` guards a retained journal that may be fenced (only an authority-required cache reports one): an
      // unavailable coordinator cannot rule that out, so it must not read as the positive "no completion" that lets
      // the caller detach. `retire` keeps `not_completion`: the caller refuses outward and nothing is touched.
      return mode === "classify" ? { kind: "uncertain", why: "classify_unavailable" } : { kind: "not_completion" };
    }
    let entered = false;
    try {
      return await this.authority.withTransaction(async (): Promise<HandoffRetirement> => {
        entered = true;
        try {
          const selection = await this.selectHandoffGeneration(input, mode);
          if (selection.kind !== "selected") return selection;
          const generation = selection.generation;
          await this.testHooks?.afterHandoffSelect?.();
          await this.testHooks?.beforeHandoffCycle?.();
          const key = await this.cycleKey({ runId: input.runId, captureId: "", generation, inventoryGuarded: true });
          const cycle = await runCaptureCycle(key, "skip", () => mode === "classify"
            ? this.classifyHandoffGeneration(input.runId, generation)
            : this.forgetCompletedGeneration(input.runId, generation, this.isExecuting));
          return cycle.ran ? cycle.value : { kind: "pending", why: "cycle_busy" };
        } catch (err) {
          // A preparation I/O error is "not proven", never a raw throw carrying a path into a public failure reason.
          // Any AuthorityRefusal, lifecycle abort and a spent maintenance budget keep propagating.
          if (err instanceof AuthorityRefusal || input.wait.signal?.aborted ||
              (err instanceof Error && err.name === "AbortError")) throw err;
          MaintenanceBudget.current()?.check();
          return { kind: "uncertain", why: "preparation_error" };
        }
      }, input.wait);
    } catch (err) {
      // Only the acquisition of A is a busy signal; a timeout raised once the transaction ran is not.
      if (!entered && err instanceof AuthorityLockBusy) return { kind: "pending", why: "authority_busy" };
      throw err;
    }
  }

  private async selectHandoffGeneration(input: HandoffRetirementInput, mode: "retire" | "classify"):
    Promise<HandoffRetirement | { kind: "selected"; generation: number }> {
    const wanted = serializeSourceFence(input.fence);
    let records: RecoveryRecord[];
    try { records = await this.withJournalLock(input.runId, () => this.checkedRecords(input.runId)); }
    catch { MaintenanceBudget.current()?.check(); return { kind: "uncertain", why: "unreadable_record" }; }
    const matches: Array<{ record: RecoveryRecord; v2: CompletionSourceV2 }> = [];
    for (const record of records) {
      const stored = record.completionSource;
      if (!stored || !("version" in stored) || stored.version !== 2) continue;
      let fence: string;
      try { fence = serializeSourceFence(sourceFenceOf(stored)); }
      catch { return { kind: "uncertain", why: "unreadable_record" }; }
      if (fence === wanted) matches.push({ record, v2: stored });
    }
    if (matches.length === 0) {
      if (mode !== "classify") return { kind: "not_completion" };
      const slotExists = this.authority!.retirement?.slotExists;
      if (!slotExists) return { kind: "uncertain", why: "classify_unavailable" };
      return await slotExists.call(this.authority!.retirement, input.clonePath)
        ? { kind: "uncertain", why: "slot_present" } : { kind: "not_completion" };
    }
    const generations = new Set(matches.map(m => m.record.generation));
    if (generations.size > 1) return { kind: "invalid", why: "multiple_generations" };
    const clonePath = path.resolve(input.clonePath);
    if (matches.some(m => path.resolve(m.v2.clonePath) !== clonePath || m.v2.attemptId !== input.attemptId)) {
      return { kind: "invalid", why: "path_mismatch" };
    }
    const generation = matches[0]!.record.generation;
    if (generation === undefined) return { kind: "invalid", why: "mismatch" };
    if (!records.some(r => r.generation === generation && r.completionReceipt && r.completionSource)) {
      return input.ownerCompleted ? { kind: "pending", why: "no_receipt" } : { kind: "invalid", why: "no_receipt" };
    }
    return { kind: "selected", generation };
  }

  /** The `classify` half: the same authority checks as the retirement, none of its effects. Runs inside the cycle. */
  private classifyHandoffGeneration(runId: string, generation: number): Promise<CompletedRetirement> {
    return this.withJournalLock(runId, async (): Promise<CompletedRetirement> => {
      const records = await this.checkedRecords(runId);
      const selected = records.filter(r => r.generation === generation);
      const authority = selected.find(r => r.completionReceipt && r.completionSource);
      if (!authority) return { kind: "invalid", why: "no_authority_record" };
      const source = legacyCompletionCore(authority.completionSource!);
      const ctx = source.context;
      if (selected.some(r => !r.inventoryGuarded || r.branch !== ctx.branch || r.kind !== ctx.kind ||
          (r.completionReceipt && canonicalJson(r.completionReceipt) !== canonicalJson(authority.completionReceipt)))) {
        return { kind: "invalid", why: "mismatch" };
      }
      const verdict = await this.verifyDurableRetirement(runId, generation, authority, records, selected, source);
      return verdict.kind === "plan" ? { kind: "pending", why: "episode_bearing" } : this.verdictOutcome(verdict.kind);
    });
  }

  /** Receipt cleanup visits only this authenticated generation. No archive ancestry or capture RPC
   * gates it: the issue #2625 redundancy claims are built under the journal lock from the records
   * read there, but submitted only after the lock is released, bounded by one deadline, and their
   * answers are logged and otherwise ignored, so no refusal, error or timeout changes the cleanup.
   * One attempt per existing sweep; any failed proof stops this generation and retains authority.
   *
   * issue #3404 M2 U5: with an authority scope (every production worker) the release rests on DURABLE
   * authority, checked first and before any source inspection or source-dependent preflight, under the
   * outer authority transaction A the cycle already holds: the published (or retiring) slot, a physical
   * run directory whose generation members are exactly the slot's cohort and all carry the identical
   * certified V2 source, and the completing bare journal's fence. Legacy V1, mixed, partial, corrupt or
   * unknown records retain. The in-memory binding of the runner stays a veto (never the authority): a
   * restarted process has none and proceeds only on the durable proof. Destruction is a retiring
   * transaction (see {@link retiringManifest}).
   *
   * One narrow exception to "an unknown or unproven source never reaches the redundancy claims": with
   * `claimOnLegacyRetained` (set only by the receipt re-drive in resumeInventory: boot sweep, terminal-source pass
   * and live re-drive; never the handoff caller) a cohort whose every record carries an unversioned
   * legacy source and whose verdict is `invalid` still builds claims from the owned bare, at most one
   * dispatch per capture per hour. It inspects no clone, runs no preflight and enters no boundary, the
   * outcome stays `invalid`, and the api re-proves each claim. */
  private async forgetCompletedGeneration(runId: string, generation: number, isExecuting: (runId: string) => boolean,
    signal?: AbortSignal, claimOnLegacyRetained = false): Promise<CompletedRetirement> {
    if (!this.withCompletionSourceBoundary) return { kind: "unsupported", why: "no_boundary" };
    if (isExecuting(runId) || this.isExecuting(runId)) return { kind: "pending", why: "executing" };
    let claims: PendingRedundancyClaim[] = [];
    const budget = this.startRedundancyBudget(signal);
    let outcome: CompletedRetirement;
    try { outcome = await this.withJournalLock(runId, async (): Promise<CompletedRetirement> => {
      const records = await this.checkedRecords(runId);
      const selected = records.filter(r => r.generation === generation);
      const authority = selected.find(r => r.completionReceipt && r.completionSource);
      if (!authority) return { kind: "invalid", why: "no_authority_record" };
      if (!this.git.cleanupRecoveryGeneration) return { kind: "unsupported", why: "no_cleanup" };
      if (residueQuarantine() !== undefined) return { kind: "pending", why: "quarantine" };
      const source = legacyCompletionCore(authority.completionSource!);
      const ctx = source.context;
      if (selected.some(r => !r.inventoryGuarded || r.branch !== ctx.branch || r.kind !== ctx.kind ||
          (r.completionReceipt && canonicalJson(r.completionReceipt) !== canonicalJson(authority.completionReceipt)))) {
        return { kind: "invalid", why: "mismatch" };
      }
      // The durable authority comes BEFORE the bare resolution, the redundancy claims, the bundle checks and the
      // completion-check preflight: an unknown or unproven source never reaches any of them. The one narrow exception
      // is below: on the resumeInventory re-drive, a cohort that is entirely legacy (unversioned) may still read claim evidence from the
      // owned bare, with no clone inspection, no preflight and no boundary; the api re-proves the claim.
      const verdict = this.authority ? await this.verifyDurableRetirement(runId, generation, authority, records, selected, source) : undefined;
      if (verdict && verdict.kind !== "plan") {
        if (claimOnLegacyRetained && verdict.kind === "invalid" &&
            selected.every(r => r.completionSource !== undefined && !("version" in r.completionSource))) {
          claims = await this.buildRetainedLegacyClaims(selected, generation, ctx.barePath, budget, authority.completionReceipt!.final_head);
        }
        return this.verdictOutcome(verdict.kind);
      }
      const plan = verdict?.plan;
      // Without an authority scope nothing can verify a V2 source, and reading it as its legacy core would turn
      // an unverified certificate into release authority: a coordinator that cannot check it retains.
      if (!this.authority && selected.some(r => r.completionSource !== undefined && "version" in r.completionSource)) {
        return { kind: "invalid", why: "mismatch" };
      }
      const bare = await ownedRecoveryIO(() => this.git.resolveRecoveryBareDir?.(path.basename(ctx.barePath)));
      if (bare !== ctx.barePath) return { kind: "invalid", why: "mismatch" };
      claims = await this.buildRedundancyClaims(selected, generation, bare, budget, authority.completionReceipt!.final_head);
      const bundles = new Set<string>();
      const presentBundles = new Set<string>();
      for (const record of selected) {
        if ((record.bareDir && record.bareDir !== path.basename(bare)) ||
            (record.recoveryPinBareDir && record.recoveryPinBareDir !== path.basename(bare)) ||
            (record.coverageContext && record.coverageContext!.barePath !== bare) ||
            (record.completionSource && canonicalJson(legacyCompletionCore(record.completionSource)) !== canonicalJson(source))) {
          return { kind: "invalid", why: "mismatch" };
        }
        const canonical = path.resolve(this.bundlePath(record));
        if (record.bundlePath && path.resolve(record.bundlePath) !== canonical) return { kind: "invalid", why: "mismatch" };
        if (path.dirname(canonical) !== path.resolve(this.runDir(runId))) return { kind: "invalid", why: "mismatch" };
        try {
          const stat = await fs.lstat(canonical);
          if (!stat.isFile() || stat.isSymbolicLink()) return { kind: "invalid", why: "mismatch" };
          presentBundles.add(canonical);
        } catch (err) { MaintenanceBudget.current()?.check();
          if ((err as NodeJS.ErrnoException).code !== "ENOENT") throw err;
        }
        bundles.add(canonical);
      }
      const pins = selected.filter(r => r.coverageDigest).map(r => ({ fingerprint: r.coverageDigest!, sha: r.sourceSha }));
      const recoverySources = [...new Set(selected.flatMap(r =>
        [r.sourceSha, r.originalSourceSha, r.inventoryCurrentSha].filter((sha): sha is string => !!sha)))];
      // Refuse malformed/unknown attribution before moving the physical completing source.
      const preflight = await ownedRecoveryIO(() => this.git.cleanupRecoveryGeneration!(bare, ctx, source.roots, pins,
        recoverySources, authority.completionReceipt!.final_head,
        () => residueQuarantine() === undefined && !isExecuting(runId) && !this.isExecuting(runId), "completion-check"));
      // `preflight` reports transient and permanent refusals alike, so the outcome is only "not now".
      if (preflight !== "verified") return { kind: "pending", why: "preflight" };
      // The retiring manifest: every artifact this retirement destroys, in deletion order. Only a fresh
      // retirement uses it; a resume is bound to the retiring record's own.
      const authorityRecord = this.recordPath(authority);
      let items: string[] = [];
      if (plan && plan.view.phase === "published") {
        const skills = path.join(path.dirname(plan.v2.clonePath), `.uzi-skills-${path.basename(plan.v2.clonePath)}`);
        const skillsPresent = await ownedRecoveryIO(() => fs.lstat(skills)).then(() => true, (err: NodeJS.ErrnoException) => {
          if (err.code === "ENOENT") return false;
          throw err;
        });
        items = retiringManifest({
          clonePath: plan.v2.clonePath, skillsPath: skillsPresent ? skills : undefined, fence: plan.fence,
          bundles: [...presentBundles], records: selected.map(r => this.recordPath(r)), authorityRecord,
        });
      }
      let handle: RetirementHandle | undefined;
      const expected = plan?.expected;
      let retainedWhy: RetainedBoundaryReason | undefined;
      const durable: DurableCompletionRetirement | undefined = plan ? {
        expectedFence: plan.fence, resumed: plan.view.phase === "retiring",
        enter: async () => { handle ??= await this.authority!.retirement!.enter(plan.view, items); },
        noteRetained: (reason) => { retainedWhy ??= reason; },
      } : undefined;
      let forgotten = false;
      // A throw inside the action is rethrown unchanged for the boundary to retain; this flag only lets the
      // classification below tell it from a throw of the boundary's own checks.
      let actionThrew = false;
      const boundary = await this.withCompletionSourceBoundary!(source, async (canDelete, quiesceSkills) => { try {
        // Idempotent: normally the clone move already entered it; a source that is already gone enters here,
        // before the first ref, bundle or record is destroyed.
        await durable?.enter();
        let recorded = handle?.deleted ?? 0;
        const present = async (item: string): Promise<boolean> => {
          if (item.startsWith(FENCE_ITEM)) return await ownedRecoveryIO(() => this.git.readCompletionSourceFence!(ctx.barePath, ctx.branch, expected!)) !== undefined;
          const file = item.startsWith(BUNDLE_ITEM) ? item.slice(BUNDLE_ITEM.length) : item.startsWith(RECORD_ITEM) ? item.slice(RECORD_ITEM.length) : item;
          return ownedRecoveryIO(() => fs.lstat(file)).then(() => true, (err: NodeJS.ErrnoException) => {
            if (err.code === "ENOENT") return false;
            throw err;
          });
        };
        // Progress is recorded from what is CONFIRMED gone: the leading absent prefix of the manifest.
        const progress = async (): Promise<void> => {
          if (!handle) return;
          let leading = 0;
          for (const item of handle.manifest) { if (await present(item)) break; leading++; }
          if (leading > recorded) { await handle.advance(leading); recorded = leading; }
        };
        if (handle) {
          const skills = handle.manifest.find(item => path.basename(item).startsWith(".uzi-skills-") && !item.startsWith(RECORD_ITEM) && !item.startsWith(BUNDLE_ITEM));
          if (skills !== undefined) {
            const removeSkills = this.git.removeCompletionSkillsDir;
            if (!removeSkills || !canDelete()) throw new Error("completion skills directory cannot be removed");
            // The clone's quiescence was proven before the clone moved, but the skills dir is a separate footprint and
            // on a resume the clone is already gone: its writers (and, Docker-wired, its mounts) are proven gone here,
            // exactly as the operator discard does. A refusal throws: the retiring record stays for a later retry.
            if (!quiesceSkills || !await quiesceSkills([skills]) || !canDelete()) throw new Error("completion skills directory not proven quiescent");
            const gone = await ownedRecoveryIO(() => removeSkills.call(this.git, bare, plan!.v2.clonePath, canDelete));
            if (!gone) throw new Error("completion skills directory retained");
            await progress();
          }
        }
        const result = await ownedRecoveryIO(() => this.git.cleanupRecoveryGeneration!(bare, ctx, source.roots, pins,
          recoverySources, authority.completionReceipt!.final_head, canDelete, "completion"));
        if (result !== "removed") return;
        const unlink = async (file: string): Promise<void> => {
          if (!canDelete()) throw new Error("completion cleanup protection changed");
          try { await ownedRecoveryIO(() => fs.unlink(file)); }
          catch (err) { MaintenanceBudget.current()?.check(); if ((err as NodeJS.ErrnoException).code !== "ENOENT") throw err; }
        };
        // The last record removed: the manifest's own final item when retiring, else the receipt-bearing record.
        let finalRecord = authorityRecord;
        if (handle) {
          // The retiring contract: delete in the authenticated manifest's order (first attempt and retry alike), so
          // whatever a partial failure leaves is a suffix residueExplained accepts. Enumeration order is not sorted.
          const recordItems = handle.manifest.filter(item => item.startsWith(RECORD_ITEM)).map(item => item.slice(RECORD_ITEM.length));
          finalRecord = recordItems.pop() ?? authorityRecord;
          for (const item of handle.manifest) if (item.startsWith(BUNDLE_ITEM)) await unlink(item.slice(BUNDLE_ITEM.length));
          await progress();
          for (const record of recordItems) await unlink(record);
          await progress();
        } else {
          for (const bundle of bundles) await unlink(bundle);
          await progress();
          for (const record of selected) if (record.captureId !== authority.captureId) await unlink(this.recordPath(record));
          await progress();
        }
        await unlink(finalRecord);
        if (handle) await this.syncRunDirectory(runId);
        await ownedRecoveryIO(() => fs.rmdir(this.runDir(runId))).catch(() => undefined);
        if (handle) {
          await progress();
          if (this.completionBinderPending?.(source)) throw new Error("a completion source binder is pending; the retired tombstone waits");
          await handle.finish();
        }
        forgotten = true;
      } catch (err) { actionThrew = true; throw err; } }, durable);
      // A pass whose action returned early, or any partial failure, keeps provenance.
      if (boundary === "passed" && forgotten) {
        this.onCompletionSourceForgotten?.(source);
        return { kind: "retired" };
      }
      if (boundary === "passed") return { kind: "pending", why: "not_removed" };
      const why = retainedWhy as RetainedBoundaryReason | undefined;
      if (actionThrew && (why === undefined || why === "error")) return { kind: "pending", why: "action_failed" };
      switch (why) {
        case "vetoed": return { kind: "pending", why: "vetoed" };
        case "not_quiescent": return { kind: "pending", why: "not_quiescent" };
        case "identity_changed": return { kind: "invalid", why: "identity_changed" };
        case "unsupported_platform": return { kind: "unsupported", why: "platform" };
        default: return { kind: "uncertain", why: "boundary_error" };
      }
    }); } catch (err) {
      // submitRedundancyClaims is the sole disposer on the normal path; a throw out of the lock never reaches it.
      budget.dispose();
      throw err;
    }
    await this.submitRedundancyClaims(claims, budget);
    return outcome;
  }

  /** The retained all-legacy claim build (see {@link forgetCompletedGeneration}), called under the journal lock.
   *  Never throws except for an authority refusal, an abort or an exhausted maintenance budget, which the
   *  caller's cycle must see. */
  private async buildRetainedLegacyClaims(selected: RecoveryRecord[], generation: number, barePath: string,
    budget: RedundancyBudget, witnessHead: string): Promise<PendingRedundancyClaim[]> {
    if (budget.signal.aborted) return [];
    const at = this.testHooks?.now?.() ?? Date.now();
    const due = selected.filter(r => {
      if (r.serverCaptureId === undefined || r.state !== "uploaded" || this.redundancySettled.has(r.serverCaptureId)) return false;
      const last = this.redundancyRetainedDispatchAt.get(r.serverCaptureId);
      return last === undefined || at - last >= RETAINED_CLAIM_THROTTLE_MS;
    });
    if (!due.length) return [];
    try {
      const bare = await ownedRecoveryIO(() => this.git.resolveRecoveryBareDir?.(path.basename(barePath)));
      if (budget.signal.aborted) return [];
      if (bare !== barePath) return [];
      const built = await this.buildRedundancyClaims(due, generation, bare, budget, witnessHead);
      return built.map(c => ({ ...c, throttled: true as const }));
    } catch (err) {
      MaintenanceBudget.current()?.check();
      if (err instanceof AuthorityRefusal || (err as Error)?.name === "AbortError") throw err;
      this.log.debug("recovery: archive redundancy claims not built", { generation, error: errText(err) });
      return [];
    }
  }

  private verdictOutcome(kind: "invalid" | "pending" | "uncertain" | "unsupported"): CompletedRetirement {
    switch (kind) {
      case "unsupported": return { kind: "unsupported", why: "no_retirement_scope" };
      case "invalid": return { kind: "invalid", why: "unverified" };
      case "pending": return { kind: "pending", why: "unresolved_operation" };
      case "uncertain": return { kind: "uncertain", why: "verify_error" };
    }
  }

  /**
   * issue #3404 M2 U5 - the durable authority for retiring a completed generation, read under A and J.
   * Returns the verified plan (source, slot view, the journal fence it must see), or a retain verdict that says
   * why: `invalid` for a positive fact (an unauthenticated or V1 source, a certificate, slot or retiring-slot
   * refusal, a content mismatch), `pending` for an unresolved operation on the retiring source, `uncertain` for
   * anything else that threw (I/O, fsync, readback). Nothing here inspects the source clone. FIRST retirement
   * (slot published): the physical run directory's generation members are exactly the slot's cohort, every
   * member carries the identical certified V2 source, and the completing bare journal carries exactly the
   * source's fence. RESUME (slot retiring): the retiring record alone authorizes the residue cleanup, see
   * {@link residueExplained}.
   */
  private async verifyDurableRetirement(runId: string, generation: number, authority: RecoveryRecord, records: RecoveryRecord[],
    selected: RecoveryRecord[], legacy: CompletionSource): Promise<DurableRetirementVerdict> {
    const invalid = { kind: "invalid" } as const;
    const scope = this.authority?.retirement;
    if (!scope || !this.git.readCompletionSourceFence) return { kind: "unsupported" };
    try {
      const stored = authority.completionSource;
      if (!stored || !("version" in stored) || stored.version !== 2) return invalid;
      const view = await scope.inspect(stored);
      const v2 = view.source;
      const ctx = v2.context;
      if (canonicalJson(legacyCompletionCore(v2)) !== canonicalJson(legacy) || ctx.runId !== runId || ctx.generation !== generation ||
          view.cohort.runId !== runId || view.cohort.generation !== generation) return invalid;
      const wanted = canonicalJson(v2);
      const expected = { runId, clonePath: v2.clonePath, ...(v2.attemptId === undefined ? {} : { attemptId: v2.attemptId }) };
      const fence = sourceFenceOf(v2);
      const journalFence = await ownedRecoveryIO(() => this.git.readCompletionSourceFence!(ctx.barePath, ctx.branch, expected));
      if (view.phase === "published") {
        const physical = await this.physicalGeneration(runId, generation);
        if (physical.captureIds.join("\n") !== view.cohort.captureIds.join("\n") ||
            physical.selected.some(r => canonicalJson(r.completionSource) !== wanted)) return invalid;
        if (journalFence === undefined || serializeSourceFence(journalFence) !== serializeSourceFence(fence)) return invalid;
      } else if (!await this.residueExplained(runId, view, v2, wanted, journalFence, records, selected)) return invalid;
      return { kind: "plan", plan: { view, v2, fence, expected } };
    } catch (err) {
      MaintenanceBudget.current()?.check();
      if (err instanceof AuthorityRefusal) {
        if (err.kind === "operation_unresolved") return { kind: "pending" };
        if (err.kind !== undefined) return invalid;
      }
      return { kind: "uncertain" };
    }
  }

  /**
   * The residue retry's validation: the authenticated retiring record is the ONLY authority, because the original
   * fence or a manifest member was intentionally removed by the retirement itself. It refuses additions (a record
   * or bundle of the run that the manifest does not name, a member whose source is not the retiring one, a stray
   * directory entry), changes (a journal fence other than the manifest's) and unexplained absence. Deletion
   * order is the manifest order (see {@link retiringManifest}), so what remains must be a SUFFIX of it: the
   * leading absent items are explained by the deletions the retirement made (confirmed or not yet recorded), but
   * an item absent behind a present one is not, and an item the record counts as deleted must not be present.
   * Git refs and recovery pins are not manifest items: the retry's ref/pin deletions are derived from the
   * generation's records, and every record present must be a named manifest member carrying the retiring source
   * (checked first below), which is what binds them. Caller holds J.
   */
  private async residueExplained(runId: string, view: RetirementView, v2: CompletionSourceV2, wanted: string,
    journalFence: CompletionSourceFence | undefined, records: RecoveryRecord[], selected: RecoveryRecord[]): Promise<boolean> {
    const retiring = view.retiring;
    if (!retiring || retiring.manifest[0] !== v2.clonePath) return false;
    const skills = path.join(path.dirname(v2.clonePath), `.uzi-skills-${path.basename(v2.clonePath)}`);
    const manifest = new Set(retiring.manifest);
    for (const item of retiring.manifest.slice(1)) {
      if (item === skills || item.startsWith(FENCE_ITEM) || item.startsWith(BUNDLE_ITEM) || item.startsWith(RECORD_ITEM)) continue;
      return false;
    }
    // Additions: every record of this generation still present is a named member carrying the retiring source.
    for (const record of selected) {
      if (!manifest.has(RECORD_ITEM + this.recordPath(record)) || canonicalJson(record.completionSource) !== wanted) return false;
    }
    const runDir = path.resolve(this.runDir(runId));
    const known = new Set(records.map(r => r.captureId));
    const names = await ownedRecoveryIO(() => fs.readdir(runDir)).catch((err: NodeJS.ErrnoException) => {
      if (err.code === "ENOENT") return [] as string[];
      throw err;
    });
    for (const name of names) {
      // A bundle of a member of THIS generation that the manifest never named is an addition. (A bundle whose
      // record is gone, and the coordinator's own crash-era temps, are tolerated exactly as publication does:
      // they carry no authority and the retirement does not own them.)
      if (name.endsWith(".bundle") && selected.some(r => r.captureId === name.slice(0, -".bundle".length)) &&
          !manifest.has(BUNDLE_ITEM + path.join(runDir, name))) return false;
      if (ordinaryTempEntry(name)) continue;
      // A bundle the manifest names is residue the suffix check below accounts for; a bundle of another known
      // record of this run is a sibling the retirement does not own (physicalGeneration's name rule; unlike it,
      // no regular-file check here: the retirement never deletes a sibling).
      if (name.endsWith(".bundle") && (manifest.has(BUNDLE_ITEM + path.join(runDir, name)) ||
          known.has(name.slice(0, -".bundle".length)))) continue;
      const stem = name.endsWith(".json") ? name.slice(0, -".json".length) : undefined;
      if (stem === undefined || !known.has(stem)) return false;
    }
    // Absence: the present items must form a suffix, and none the record counts as deleted may be present.
    let firstPresent = -1;
    for (const [index, item] of retiring.manifest.entries()) {
      let present: boolean;
      if (item.startsWith(FENCE_ITEM)) {
        present = journalFence !== undefined;
        if (present && FENCE_ITEM + serializeSourceFence(journalFence!) !== item) return false;
      } else {
        const file = item.startsWith(BUNDLE_ITEM) || item.startsWith(RECORD_ITEM) ? item.slice(item.indexOf(":") + 1) : item;
        present = await ownedRecoveryIO(() => fs.lstat(file)).then(() => true, (err: NodeJS.ErrnoException) => {
          if (err.code === "ENOENT") return false;
          throw err;
        });
      }
      if (present && firstPresent < 0) firstPresent = index;
      if (!present && firstPresent >= 0) return false;
    }
    const remaining = firstPresent < 0 ? retiring.manifest.length : firstPresent;
    return remaining >= retiring.deleted;
  }

  /** Caller owns the generation cycle. The journal lock spans selection and every destructive
   * step, excluding delayed journal writers. One pass, no internal retries; failure keeps the
   * covering ACK and the bounded boot/live passes retry it independently of upload eligibility. */
  private async forgetGenerationWithinCycle(runId: string, generation: number, isExecuting = this.isExecuting,
    signal?: AbortSignal, operator?: OperatorForget, diagnostic?: (reason: CleanupPendingReason) => void,
    authority?: ExactCleanupAuthority): Promise<ForgetOutcome> {
    // Issue #2625: claims are built under the journal lock and submitted after it, as in forgetCompletedGeneration.
    let claims: PendingRedundancyClaim[] = [];
    const budget = this.startRedundancyBudget(signal);
    let crossed = false;
    // The operator's destructive-boundary callback fires once, immediately before the first actual
    // mutation (cleanupRecoveryGeneration reports it from inside; the unlinks below cover the case
    // where no ref or metadata file was removed). Without an operator it is a no-op.
    const boundary = (): void => {
      if (!operator || crossed) return;
      operator.beforeFirstMutation();
      crossed = true;
    };
    const outcome = await this.withJournalLock(runId, async (): Promise<ForgetOutcome> => {
      let records: RecoveryRecord[];
      if (operator) {
        // One bounded, authenticated read under this J; listRecords/guardedGeneration are never used.
        await this.onForgetJournalLockedForTest?.();
        const journal = await this.operatorJournal(runId, operator.budget);
        const refusal = await operator.expect(journal);
        if (refusal !== undefined || journal.kind !== "ok") return "operator_refused";
        records = journal.records;
        if (!records.some(r => r.generation === generation && r.inventoryGuarded === true)) return "not_guarded";
      } else {
        // Keep legacy exact-release cleanup (including opaque sibling retention) unchanged.
        // Classify under the journal lock and generation cycle so a new guarded writer cannot
        // slip between classification and removal. Guarded cleanup checks the complete inventory.
        if (!(await this.guardedGeneration({ runId, generation }))) {
          await this.removeGenerationRecordsUnlocked(runId, generation, "rmdir_if_empty");
          return "legacy_removed";
        }
        records = await this.checkedRecords(runId);
      }
      const selected = records.filter(r => r.generation === generation);
      if (!selected.length) return "no_records";
      const detail = await this.cleanupDetailOf(records, generation);
      const state = detail.state;
      if (state === "legacy") {
        await this.removeGenerationRecordsUnlocked(runId, generation, "rmdir_if_empty");
        return "legacy_removed";
      }
      if (detail.state === "pending") {
        try { diagnostic?.(detail.cleanupPendingReason); } catch { /* diagnostics only */ }
        return "cleanup_pending";
      }
      if (!this.git.cleanupRecoveryGeneration) return "cleanup_unavailable";
      const ack = selected.find(r => r.inventoryGuarded && r.finalAcknowledged && r.finalRequest && r.coverageDigest)!;
      const open = (): boolean => residueQuarantine() === undefined && !this.isExecuting(runId) && !isExecuting(runId);
      if (!open()) return "source_protected";
      if (!ack.coverageContext || !ack.bareDir) return "ack_incomplete";
      const bare = await ownedRecoveryIO(() => this.git.resolveRecoveryBareDir?.(ack.bareDir!));
      if (bare !== ack.coverageContext.barePath) return "bare_mismatch";
      const bundles = new Set<string>();
      // Positive ownership is the canonical capture filename, not an arbitrary MAC-covered path.
      // Validate every path before changing refs; an unknown journal path retains all authority.
      for (const record of selected) {
        if ((record.bareDir && record.bareDir !== ack.bareDir) ||
            (record.recoveryPinBareDir && record.recoveryPinBareDir !== ack.bareDir) ||
            (record.coverageContext && record.coverageContext!.barePath !== bare)) return "bare_mismatch";
        const canonical = path.resolve(this.bundlePath(record));
        if (record.bundlePath && path.resolve(record.bundlePath) !== canonical) return "bundle_path_unknown";
        if (path.dirname(canonical) !== path.resolve(this.runDir(runId))) return "bundle_path_unknown";
        try {
          const st = await fs.lstat(canonical);
          if (!st.isFile() || st.isSymbolicLink()) return "bundle_path_unknown";
        } catch (err) { MaintenanceBudget.current()?.check();
          if ((err as NodeJS.ErrnoException).code !== "ENOENT") throw err;
        }
        bundles.add(canonical);
      }
      if (!open()) return "source_protected";
      // The uploaded byte identity is already authenticated. Retirement needs the ACK
      // journal and pinned Git objects for ancestry, but never reads the local bundle.
      // Release those bytes on FINAL's existing schedule even if the report cannot retire.
      if (this.pendingGenerationReport?.(runId, generation) || this.selectionVetoes(runId, generation, authority)) {
        if (!this.pendingReportLogged.has(ack.captureId)) {
          this.pendingReportLogged.add(ack.captureId);
          this.log.debug("recovery cleanup deferred: pending report", { run_id: runId, generation });
        }
        for (const bundle of bundles) {
          if (!open()) return "source_protected";
          boundary();
          try { await ownedRecoveryIO(() => fs.unlink(bundle)); }
          catch (err) { MaintenanceBudget.current()?.check(); if ((err as NodeJS.ErrnoException).code !== "ENOENT") throw err; }
        }
        return "pending_generation_report";
      }
      const cleanupOpen = (): boolean => open() && !this.pendingGenerationReport?.(runId, generation) &&
        !this.selectionVetoes(runId, generation, authority);
      this.pendingReportLogged.delete(ack.captureId);
      claims = await this.buildRedundancyClaims(selected, generation, bare, budget);
      const coveragePins = selected.filter(r => r.coverageDigest).map(r => ({
        fingerprint: r.coverageDigest!, sha: r.sourceSha,
        coveredHeads: [...new Set([r.originalSourceSha!, r.inventoryCurrentSha!, ...(r.originalRoots ?? []).map(root => root.sha)])],
      }));
      const sources = [...new Set(selected.flatMap(r => [r.sourceSha, r.originalSourceSha].filter((s): s is string => !!s)))];
      // Existing callers keep the exact original argument list; only the operator names the boundary.
      const result = await ownedRecoveryIO(() => operator
        ? this.git.cleanupRecoveryGeneration!(bare, ack.coverageContext!, ack.originalRoots ?? [], coveragePins, sources,
          ack.sourceSha, cleanupOpen, "archive", boundary)
        : this.git.cleanupRecoveryGeneration!(bare, ack.coverageContext!, ack.originalRoots ?? [], coveragePins, sources,
          ack.sourceSha, cleanupOpen));
      if (result !== "removed") return "cleanup_retained";
      const unlink = async (file: string): Promise<void> => {
        if (!cleanupOpen()) throw new Error("recovery cleanup source protection changed");
        boundary();
        try { await ownedRecoveryIO(() => fs.unlink(file)); }
        catch (err) { MaintenanceBudget.current()?.check(); if ((err as NodeJS.ErrnoException).code !== "ENOENT") throw err; }
      };
      for (const bundle of bundles) await unlink(bundle);
      // All other journals (including other ACKs) go first. The ACK chosen by cleanupStateOf
      // remains a covering authority at every intermediate state and is removed last.
      for (const record of selected.filter(r => r.captureId !== ack.captureId)
        .sort((a, b) => Number(!!a.finalAcknowledged) - Number(!!b.finalAcknowledged))) await unlink(this.recordPath(record));
      await unlink(this.recordPath(ack));
      await ownedRecoveryIO(() => fs.rmdir(this.runDir(runId))).catch(() => undefined);
      const witness = this.completionCleanupWitnesses.get(`${runId}:${generation}`);
      if (witness) witness.fullyForgotten = true;
      this.onCompletionGenerationForgotten?.(runId, generation);
      return "forgotten";
    });
    await this.submitRedundancyClaims(claims, budget);
    return outcome;
  }

  // ── operator: inspection and resolution of guarded local records (issue #3885) ──────────────────────

  /** One ambient MaintenanceBudget per operator request, linked ONLY to the request's wall-clock deadline
   * and the worker shutdown signal. The client's requestSignal is deliberately never a parent of it (or of
   * any signal that survives the destructive boundary): a disconnect is honoured by explicit checkpoints
   * before the boundary and is invisible afterwards. */
  private async withOperatorBudget<T>(sig: OperatorRequestSignals, fn: (io: OperatorIO) => Promise<T>): Promise<T> {
    const budget = new MaintenanceBudget(Math.max(0, sig.deadlineAt - Date.now()));
    try {
      return await MaintenanceBudget.runOwned(sig.shutdownSignal, () => MaintenanceBudget.run(budget, () => fn({
        requestSignal: sig.requestSignal, shutdownSignal: sig.shutdownSignal, deadlineAt: sig.deadlineAt, budget,
        // Wall-clock journal budget, computed once: checkJournalMetadata compares Date.now().
        journal: { signal: budget.signal, deadline: Date.now() + budget.remainingMs() },
      })));
    } finally { budget.dispose(); }
  }

  /** Pre-destruction checkpoint: deadline/shutdown (the budget) and then the client. */
  private operatorCheckpoint(io: OperatorIO): void {
    io.budget.check();
    if (io.requestSignal.aborted) throw new OperatorCancelledBeforeMutation();
  }

  /** One pre-destruction RPC under its own signal: the client, shutdown and a per-call timeout. */
  private async operatorRpc<T>(io: OperatorIO, call: (signal: AbortSignal) => Promise<T>): Promise<T> {
    this.operatorCheckpoint(io);
    const perCall = AbortSignal.any([io.requestSignal, io.shutdownSignal,
      AbortSignal.timeout(Math.max(1, Math.ceil(Math.min(OPERATOR_RPC_MS, io.budget.remainingMs()))))]);
    try { return await io.budget.raceIO(call, undefined, perCall); }
    catch (err) {
      if (io.requestSignal.aborted && !io.shutdownSignal.aborted && !io.budget.signal.aborted) throw new OperatorCancelledBeforeMutation();
      throw err;
    }
  }

  private operatorLiveGate(runId: string): string | undefined {
    if (residueQuarantine() !== undefined) return "worker_quarantined";
    if (this.isExecuting(runId)) return "executing";
    return undefined;
  }

  /** One bounded, authenticated pass over the run's recovery directory. The caller holds this run's journal
   * lock. More than {@link OPERATOR_MAX_JSON} records or {@link OPERATOR_MAX_NAMES} entries, a record above
   * 1 MiB, a changed directory or an interrupted read is `inventory_incomplete`; a record that fails its MAC
   * (for example one written under another worker token) is `record_unverified`. Non-record entries that are
   * not a known record's canonical bundle are reported as `unbound`, never trusted. */
  private async operatorJournal(runId: string, budget: { signal: AbortSignal; deadline: number }): Promise<OperatorJournal> {
    try {
      this.checkJournalMetadata(budget);
      const dir = await this.checkedRecordDirectory(runId, budget);
      if (!dir) return { kind: "ok", records: [], names: [], unbound: [] };
      const before = await fs.lstat(dir);
      const names: string[] = [];
      let json = 0;
      for await (const name of this.journalNames(dir, budget, true)) {
        if (names.length >= OPERATOR_MAX_NAMES || (name.endsWith(".json") && ++json > OPERATOR_MAX_JSON)) {
          return { kind: "inventory_incomplete" };
        }
        names.push(name);
      }
      names.sort();
      const records: RecoveryRecord[] = [];
      for (const name of names) {
        if (!name.endsWith(".json")) continue;
        this.checkJournalMetadata(budget);
        const file = path.join(dir, name);
        const st = await fs.lstat(file);
        if (!st.isFile()) return { kind: "record_unverified" };
        if (st.size > OPERATOR_RECORD_MAX_BYTES) return { kind: "inventory_incomplete" };
        const result = await this.readRecordResult(file, true, budget, true);
        this.checkJournalMetadata(budget);
        if (result.kind === "absent") return { kind: "inventory_incomplete" };
        if (result.kind !== "ok" || result.record.runId !== runId || name !== result.record.captureId + ".json") {
          return { kind: "record_unverified" };
        }
        records.push(result.record);
      }
      const known = new Set(records.map(record => record.captureId));
      const unbound = names.filter(name => !name.endsWith(".json") &&
        !(name.endsWith(".bundle") && known.has(name.slice(0, -".bundle".length))))
        .map(name => name.replace(/[^A-Za-z0-9._-]/g, "_").slice(0, 96));
      this.checkJournalMetadata(budget);
      const after = await fs.lstat(dir);
      this.checkJournalMetadata(budget);
      if (before.dev !== after.dev || before.ino !== after.ino || before.mtimeMs !== after.mtimeMs ||
          before.ctimeMs !== after.ctimeMs) return { kind: "inventory_incomplete" };
      return { kind: "ok", records, names, unbound };
    } catch (err) {
      // A spent deadline or shutdown is the caller's to classify; any other failed read proves nothing.
      if (budget.signal.aborted) throw err;
      return { kind: "inventory_incomplete" };
    }
  }

  /** Entry names of `recovery-settlement/<run>`, bounded. Any entry is the settlement-root evidence the
   * operator path does not resolve. */
  private async operatorSettlementNames(runId: string, io: OperatorIO): Promise<string[]> {
    const dir = path.join(path.dirname(this.recoveryRoot), "recovery-settlement", runId);
    let handle: Awaited<ReturnType<typeof fs.opendir>>;
    try { handle = await ownedRecoveryIO(() => fs.opendir(dir)); }
    catch (err) {
      if ((err as NodeJS.ErrnoException).code === "ENOENT") return [];
      throw err;
    }
    const names: string[] = [];
    try {
      for (;;) {
        this.checkJournalMetadata(io.journal);
        const entry = await handle.read();
        if (!entry) break;
        names.push(entry.name);
        if (names.length > OPERATOR_MAX_NAMES) break;
      }
    } finally { await handle.close(); }
    return names.sort();
  }

  /** Everything the classification reads outside the journal: settlement-root entries, terminal protection and
   * ONE strict hold inventory for the run. */
  private async operatorObserve(io: OperatorIO, runId: string): Promise<OperatorObserved> {
    this.operatorCheckpoint(io);
    const settlementNames = await this.operatorSettlementNames(runId, io);
    this.operatorCheckpoint(io);
    const terminal = this.terminalRecordProtection ? await ownedRecoveryIO(() => this.terminalRecordProtection!(runId)) : false;
    let holds: OperatorObserved["holds"] = "unknown";
    let runOpenHolds: number | undefined;
    try {
      if (this.client.hasFeature?.("recovery_inventory_v1")) {
        const response = await this.operatorRpc(io, signal => this.client.listRecoveryHolds(runId, signal));
        if (response?.run_id === runId && Array.isArray(response.holds) &&
            response.holds.every(h => typeof h === "object" && h !== null && Number.isSafeInteger(h.generation))) {
          holds = new Set(response.holds.map(h => h.generation));
          const wide = response.run_open_holds;
          if (wide?.run_id === runId && Number.isSafeInteger(wide.count) && wide.count >= 0) runOpenHolds = wide.count;
        }
      }
    } catch (err) {
      if (err instanceof OperatorCancelledBeforeMutation || io.shutdownSignal.aborted || io.budget.signal.aborted) throw err;
      holds = "unknown";
    }
    return { settlementNames, terminal, holds, ...(runOpenHolds === undefined ? {} : { runOpenHolds }) };
  }

  /** The ONE classification shared by describe and resolve (so a digest described is the digest accepted).
   * First failing check wins; a resolvable generation carries its digest. */
  private async operatorAssess(io: OperatorIO, runId: string, generation: number,
    journal: Extract<OperatorJournal, { kind: "ok" }>, observed: OperatorObserved,
    /** After the replay's own ACK: classify as acknowledged but digest as the replay that was confirmed. */
    replayed = false): Promise<OperatorVerdict> {
    const no = (classification: string, cleanupPendingReason?: CleanupPendingReason): OperatorVerdict =>
      ({ ok: false, classification, ...(cleanupPendingReason ? { cleanupPendingReason } : {}) });
    const selected = journal.records.filter(r => r.generation === generation);
    if (!selected.length) return no("not_found");
    if (journal.unbound.length) return no("unbound_artifact:" + journal.unbound[0]);
    if (observed.settlementNames.length) return no("settlement_record_unsupported");
    if (observed.terminal) return no("terminal_protection");
    const guarded = selected.filter(r => r.inventoryGuarded === true);
    if (!guarded.length) return no("not_guarded");
    if (selected.some(r => classifyRecoveryOrigin(r.captureId) !== "ordinary")) return no("non_ordinary_origin");
    if (selected.some(r => r.completionReceipt !== undefined || r.completionSource !== undefined)) return no("completion_receipt_generation");
    const detail = await this.cleanupDetailOf(journal.records, generation);
    const state = detail.state;
    const ackRecord = guarded.find(r => r.finalAcknowledged === true && r.finalRequest && r.coverageDigest);
    // a1: the FINAL ACK is persisted. a2: one saved FINAL, no ACK, whose closed hold may carry the matching receipt
    // (replay) and otherwise becomes Case B. b: Case B already by the record evidence.
    let track: "a1" | "a2" | "b";
    let anchor: RecoveryRecord;
    if (replayed && state !== "acknowledged") return no("final_ack_unknown");
    if (state === "acknowledged") {
      track = "a1";
      anchor = ackRecord!;
    } else if (!ackRecord && guarded.some(r => r.finalAcknowledged === true)) {
      return no("final_ack_unknown");
    } else if (ackRecord) {
      return no("cleanup_pending", detail.state === "pending" ? detail.cleanupPendingReason : undefined);
    } else {
      const saved = guarded.filter(r => r.finalRequest && r.coverageDigest);
      if (saved.length > 1) return no("cleanup_pending", "multiple_saved_finals");
      if (saved.length === 1) {
        anchor = saved[0]!;
        const settled = anchor.holdSettlement;
        if (settled !== undefined && !receiptMatches(settled, anchor.finalRequest!)) track = "b";
        else if (anchor.reason === "final_retry_refused" || anchor.reason === "credential_rejected") return no("replay_refused_persisted");
        else track = "a2";
      } else {
        // No saved FINAL: exactly one guarded frozen aggregate is the anchor. A producer-origin record never is
        // (the origin check above refuses the generation).
        if (guarded.some(r => r.finalRequest)) return no("cleanup_pending", "unpaired_final_evidence");
        const frozen = guarded.filter(r => r.coverageDigest);
        if (frozen.length !== 1) return no("cleanup_pending", frozen.length ? "multiple_frozen_anchors" : "missing_frozen_anchor");
        anchor = frozen[0]!;
        track = "b";
      }
    }
    const binding = anchor.exactHoldBinding;
    const request = anchor.finalRequest;
    if (!binding || (request?.disposition.kind === "archive" &&
        (!anchor.serverCaptureId || request.disposition.capture_id !== anchor.serverCaptureId))) return no("binding_missing");
    if (selected.some(r => r.exactHoldBinding && canonicalJson(r.exactHoldBinding) !== canonicalJson(binding))) return no("binding_inconsistent");
    const context = anchor.coverageContext;
    if (!context || context.runId !== runId || context.generation !== generation || !anchor.bareDir) return no("bare_mismatch");
    const bare = await ownedRecoveryIO(() => this.git.resolveRecoveryBareDir?.(anchor.bareDir!));
    if (!bare || bare !== context.barePath) return no("bare_mismatch");
    if (observed.holds === "unknown") return no("holds_unknown");
    // Case B: no open hold of the run at ANY generation. Case A keeps its own-generation check.
    // The api omits the run-wide count when it is unknown: absent is never zero, so Case B refuses it as unknown holds.
    const runHolds = (): string | undefined => observed.holds === "unknown" || observed.holds.size > 0 || (observed.runOpenHolds ?? 0) > 0
      ? "run_hold_open" : observed.runOpenHolds === undefined ? "holds_unknown" : undefined;
    if (track === "b") { const refusal = runHolds(); if (refusal) return no(refusal); }
    else if (observed.holds.has(generation)) return no("hold_open");
    // Finalize and terminal-pending evidence refuse here. A held unjournaled selection (issue #5162) is deliberately
    // NOT read here: the verdict stays read-only and, once the exact hold checks below pass, a verified closed hold is
    // exactly the authority that sets the selection aside (see ExactCleanupAuthority); describeLocalRecords never
    // constructs it, so the live pass keeps vetoing the generation.
    if (this.pendingGenerationReport?.(runId, generation)) return no("pending_generation_report");
    if (!this.client.getExactRecoveryHold) return no("exact_evidence_unavailable");
    if (io.budget.signal.aborted || io.budget.remainingMs() <= 0) return no("evidence_deadline");
    let exact: RecoveryExactHold | undefined;
    try { exact = await this.operatorRpc(io, signal => this.client.getExactRecoveryHold!(runId, generation, binding, signal)); }
    catch (err) {
      if (err instanceof OperatorCancelledBeforeMutation || io.shutdownSignal.aborted) throw err;
      return no(io.budget.signal.aborted ? "evidence_deadline" : "exact_evidence_unavailable");
    }
    if (!exact || exact.run_id !== runId || exact.generation !== generation || exact.hold_id !== binding.holdId ||
        exact.repo_id !== binding.repoId || exact.inventory_guarded !== true) return no("exact_evidence_unavailable");
    if (exact.state === "open") return no("hold_open");
    if (exact.state !== "released" && exact.state !== "discarded") return no("exact_evidence_unavailable");
    if (!OPERATOR_TERMINAL_STATUSES.has(exact.run_status)) return no("run_state_not_terminal");
    const matching = request !== undefined && receiptMatches(exact, request);
    if (track === "a1" && !matching) return no("ack_evidence_inconsistent");
    if (track === "a2" && !matching) {
      // The saved FINAL's hold is discarded, or released without its receipt: not a replay.
      track = "b";
      const refusal = runHolds();
      if (refusal) return no(refusal);
    }
    let caseB: "case_b_owner_discard" | "case_b_released_mismatch" | undefined;
    let sourceEvidence: { expectedClones: string; descriptor: unknown } | undefined;
    if (track === "b") {
      // Every persisted settlement of the generation must agree with the fresh read on what a closed hold cannot change.
      const fresh = canonicalJson(immutableExact(exact));
      if (selected.some(r => r.holdSettlement !== undefined && canonicalJson(immutableExact(r.holdSettlement)) !== fresh)) {
        return no("settlement_evidence_inconsistent");
      }
      if (exact.state === "discarded") {
        if (exact.release_evidence === "merged_predecessor_discard") return no("policy_discard_retained");
        if (exact.release_evidence !== "owner_discard") return no("case_b_discard_evidence_unsupported");
        caseB = "case_b_owner_discard";
      } else caseB = "case_b_released_mismatch";
      const source = await this.operatorSourceDescriptor(io, runId, bare);
      if ("classification" in source) return no(source.classification);
      sourceEvidence = source;
    }
    if (!this.git.recoveryRefSnapshot) return no("source_identity_unavailable");
    let snapshot: { devIno: string; refs: string[] };
    try { snapshot = await ownedRecoveryIO(() => this.git.recoveryRefSnapshot!(bare, runId, generation)); }
    catch { io.budget.check(); return no("source_identity_unavailable"); }
    if (caseB !== undefined) {
      // Every authenticated record of the run, not only this generation's: a later generation's cleanup depends on them.
      const all = journal.records.slice().sort((a, b) => a.captureId < b.captureId ? -1 : a.captureId > b.captureId ? 1 : 0)
        .map(r => createHash("sha256").update(canonicalJson(r)).digest("hex"));
      const later = await this.operatorLaterCleanup(journal.records, generation);
      const digest = createHash("sha256").update(canonicalJson([
        "retained-local-record-case-b-v1", runId, generation, caseB, binding.holdId, binding.repoId, anchor.captureId,
        anchor.serverCaptureId ?? null,
        { hold_id: exact.hold_id, repo_id: exact.repo_id, generation: exact.generation, state: exact.state,
          release_evidence: exact.release_evidence ?? null, final_receipt: exact.final_receipt ?? null, run_status: exact.run_status,
          completed_publication_receipt: exact.completed_publication_receipt ?? null, inventory_guarded: exact.inventory_guarded,
          original_worker_id: exact.original_worker_id, original_worker_identity: exact.original_worker_identity },
        snapshot.devIno, bare, snapshot.refs, journal.names, observed.settlementNames, all, sourceEvidence!.descriptor, later,
      ])).digest("hex");
      return { ok: true, case: caseB, digest, anchor, bare, holdId: binding.holdId, repoId: binding.repoId,
        captureIds: selected.map(r => r.captureId).sort(), exact, expectedClones: sourceEvidence!.expectedClones, laterCleanup: later };
    }
    const kind: "case_a_ack" | "case_a_replay" = track === "a1" ? "case_a_ack" : "case_a_replay";
    // For the replay case the ACK the resolution itself will persist is normalised away, so the digest
    // described before the replay equals the one re-checked after it.
    const digestKind = replayed ? "case_a_replay" : kind;
    const contents = selected.slice().sort((a, b) => a.captureId < b.captureId ? -1 : a.captureId > b.captureId ? 1 : 0)
      .map(r => {
        const { finalAcknowledged: _ack, ...unacknowledged } = r;
        return createHash("sha256").update(canonicalJson(digestKind === "case_a_replay" && r === anchor ? unacknowledged : r)).digest("hex");
      });
    const digest = createHash("sha256").update(canonicalJson([
      // An archive-free FINAL binds the absence explicitly. Its own disposition/receipt identity is
      // covered below and in the authenticated record content; no archive id is manufactured.
      "retained-local-record-v1", runId, generation, digestKind, binding.holdId, binding.repoId, anchor.serverCaptureId ?? null,
      { hold_id: exact.hold_id, repo_id: exact.repo_id, state: exact.state, release_evidence: exact.release_evidence ?? null,
        final_receipt: exact.final_receipt ?? null, run_status: exact.run_status },
      snapshot.devIno, bare, snapshot.refs, journal.names, observed.settlementNames, contents,
    ])).digest("hex");
    return { ok: true, case: kind, digest, anchor, bare, holdId: binding.holdId, repoId: binding.repoId,
      captureIds: selected.map(r => r.captureId).sort(), exact };
  }

  /** Each later guarded generation M whose cleanup state differs between the full journal and the journal without
   *  this generation's records: what retiring this generation would change for it. A NEW array, so its memo is distinct. */
  private async operatorLaterCleanup(records: RecoveryRecord[], generation: number):
    Promise<Array<{ generation: number; before: string; after: string }>> {
    const later = [...new Set(records.filter(r => r.inventoryGuarded === true && Number.isSafeInteger(r.generation) && r.generation! > generation)
      .map(r => r.generation!))].sort((a, b) => a - b);
    if (!later.length) return [];
    const without = records.filter(r => r.generation !== generation);
    const out: Array<{ generation: number; before: string; after: string }> = [];
    for (const m of later) {
      const before = await this.cleanupStateOf(records, m);
      const after = await this.cleanupStateOf(without, m);
      if (before !== after) out.push({ generation: m, before, after });
    }
    return out;
  }

  /**
   * The Case B source evidence: E1 (the clone inventory with per-clone identity) and E2 (the worker-wide retained-source
   * inspection, filtered to this run and bare). Every shape question refuses; `partialCauses` is diagnostic only and is
   * never consulted for eligibility or the descriptor. The descriptor is bound into the Case B digest.
   */
  private async operatorSourceDescriptor(io: OperatorIO, runId: string, bare: string):
    Promise<{ classification: string } | { expectedClones: string; descriptor: unknown }> {
    const read = this.operatorSourceEvidence;
    if (!read) return { classification: "source_evidence_unavailable" };
    this.operatorCheckpoint(io);
    let evidence: OperatorSourceEvidence;
    try { evidence = await this.operatorRpc(io, signal => read(runId, bare, signal)); }
    catch (err) {
      if (err instanceof OperatorCancelledBeforeMutation || io.shutdownSignal.aborted) throw err;
      return { classification: io.budget.signal.aborted ? "evidence_deadline" : "source_evidence_unavailable" };
    }
    this.operatorCheckpoint(io);
    const incomplete = { classification: "source_evidence_incomplete" };
    const isText = (v: unknown): v is string => typeof v === "string";
    const e1 = evidence?.e1, e2 = evidence?.e2;
    if (!e1 || e1.kind !== "verified" || !Array.isArray(e1.clones)) return incomplete;
    for (const c of e1.clones) {
      if (!c || !isText(c.clonePath) || !isText(c.branch) || !isText(c.head) || !isText(c.identity)) return incomplete;
    }
    // Completeness is exactly `partial === false` and `unreadable === 0`; anything missing or malformed is incomplete.
    if (!e2 || !Array.isArray(e2.sources) || e2.partial !== false || typeof e2.unreadable !== "number" ||
        !Number.isSafeInteger(e2.unreadable) || e2.unreadable < 0) return incomplete;
    if (e2.unreadable !== 0) return incomplete;
    const mine: RetainedSourceEvidence[] = [];
    for (const source of e2.sources) {
      if (!source || !isText(source.runId) || !isText(source.barePath)) return incomplete;
      if (source.runId === runId && source.barePath === bare) mine.push(source);
    }
    for (const source of mine) {
      if (!Array.isArray(source.sources) || source.sources.length === 0 ||
          !Array.isArray(source.consumers) || !source.consumers.every(isText) ||
          !isText(source.descriptor) || !isText(source.kind) || !isText(source.key) || !isText(source.attempt) ||
          !isText(source.journalState) || !isText(source.markerState) ||
          !source.sources.every(p => p && isText(p.clonePath) && isText(p.presence))) return incomplete;
    }
    if (mine.some(s => s.presence !== "present" || s.sources.some(p => p.presence !== "present"))) return { classification: "source_missing" };
    const unique = (values: string[]): string[] => [...new Set(values)].sort();
    const inventoried = unique(e1.clones.map(c => c.clonePath));
    const inspected = unique(mine.flatMap(s => s.sources.map(p => p.clonePath)));
    if (!inventoried.length || !inspected.length) return { classification: "source_evidence_empty" };
    if (JSON.stringify(inventoried) !== JSON.stringify(inspected)) return { classification: "source_enumeration_mismatch" };
    // The aggregate view reports the run's own local records in `localRecords`, never as a blocker: any blocker refuses.
    const blockers = unique(mine.flatMap(s => s.consumers.filter(c => c.startsWith("blocker:"))));
    if (blockers.length) return { classification: "source_not_exclusive:" + blockers[0]!.slice("blocker:".length).replace(/[^A-Za-z0-9._:+-]/g, "_").slice(0, 96) };
    const expectedClones = inventoryCloneKey(e1.clones);
    if (expectedClones === undefined) return incomplete;
    const retained = mine.map(s => ({
      descriptor: s.descriptor, kind: s.kind, key: s.key, generation: s.generation, attempt: s.attempt, presence: s.presence,
      journalState: s.journalState, markerState: s.markerState,
      parts: s.sources.map(p => [p.clonePath, p.presence]).sort((a, b) => a[0]! < b[0]! ? -1 : a[0]! > b[0]! ? 1 : 0),
      consumers: s.consumers.slice().sort(), disposition: s.disposition?.kind ?? null,
    })).sort((a, b) => a.descriptor < b.descriptor ? -1 : a.descriptor > b.descriptor ? 1 : 0);
    return { expectedClones, descriptor: { clones: JSON.parse(expectedClones) as unknown, foreignOwners: unique(e1.foreignOwners ?? []), retained } };
  }

  /** Read-only: classify every local record generation of one run. One bounded journal read under J (then
   * released), one strict holds read and at most one exact read per candidate generation outside J. */
  async describeLocalRecords(runId: string, sig: OperatorRequestSignals): Promise<DescribeLocalRecordsResult> {
    if (!this.enabled) return { kind: "refused", reason: "recovery_disabled" };
    if (!OPERATOR_RUN_ID.test(runId)) return { kind: "refused", reason: "invalid_request" };
    try {
      return await this.withOperatorBudget(sig, async (io): Promise<DescribeLocalRecordsResult> => {
        this.operatorCheckpoint(io);
        const journal = await this.withJournalLock(runId, () => this.operatorJournal(runId, io.journal));
        if (journal.kind !== "ok") return { kind: "described", runId, generations: [], blockers: [journal.kind] };
        const blockers: string[] = [];
        if (journal.records.some(r => !Number.isSafeInteger(r.generation))) blockers.push("generation_missing");
        const generations = [...new Set(journal.records.map(r => r.generation).filter((g): g is number => Number.isSafeInteger(g)))]
          .sort((a, b) => a - b);
        const views: LocalRecordGeneration[] = [];
        // Retained artifacts are visible at run level even when no record generation exists to classify.
        if (journal.unbound.length) blockers.push("unbound_artifact:" + journal.unbound[0]);
        if (!generations.length) {
          this.operatorCheckpoint(io);
          if ((await this.operatorSettlementNames(runId, io)).length) blockers.push("settlement_record_unsupported");
          this.operatorCheckpoint(io);
          if (this.terminalRecordProtection && await ownedRecoveryIO(() => this.terminalRecordProtection!(runId))) {
            blockers.push("terminal_protection");
          }
          return { kind: "described", runId, generations: views, blockers };
        }
        const observed = await this.operatorObserve(io, runId);
        for (const generation of generations) {
          // Cooperative stop: the client leaving or shutdown ends the loop; a spent budget marks the rest.
          if (io.requestSignal.aborted) throw new OperatorCancelledBeforeMutation();
          io.shutdownSignal.throwIfAborted();
          const captureIds = journal.records.filter(r => r.generation === generation).map(r => r.captureId).sort();
          if (io.budget.signal.aborted || io.budget.remainingMs() <= 0) {
            views.push({ generation, classification: "evidence_deadline", captureIds });
            continue;
          }
          const verdict = await this.operatorAssess(io, runId, generation, journal, observed);
          views.push(verdict.ok
            ? { generation, classification: verdict.case, digest: verdict.digest, holdId: verdict.holdId, repoId: verdict.repoId,
              captureIds: verdict.captureIds,
              ...(verdict.laterCleanup === undefined ? {} : { action: "case_b" as const, laterCleanup: verdict.laterCleanup }) }
            : { generation, classification: verdict.classification, captureIds,
              ...(verdict.cleanupPendingReason ? { cleanupPendingReason: verdict.cleanupPendingReason } : {}) });
        }
        return { kind: "described", runId, generations: views, blockers };
      });
    } catch (err) {
      return this.operatorFailure(err, sig) ?? { kind: "refused", reason: "operator_failed" };
    }
  }

  /** Map an escaped error to a named refusal by the signals, never by message text. */
  private operatorFailure(err: unknown, sig: OperatorRequestSignals): { kind: "refused"; reason: string } | undefined {
    if (err instanceof OperatorCancelledBeforeMutation) return { kind: "refused", reason: "client_disconnected" };
    if (sig.shutdownSignal.aborted) return { kind: "refused", reason: "shutting_down" };
    if (Date.now() >= sig.deadlineAt) return { kind: "refused", reason: "deadline_exhausted" };
    if (sig.requestSignal.aborted) return { kind: "refused", reason: "client_disconnected" };
    this.log.warn("recovery: operator local-record request failed", { error: errText(err) });
    return undefined;
  }

  /**
   * Operator resolution of ONE guarded local record generation. Bound by `confirm`, the digest
   * {@link describeLocalRecords} printed. Case A1: the FINAL acknowledgement is already persisted, and the
   * existing forgetGenerationWithinCycle boundary retires it under the evidence that must hold first. Case A2:
   * the saved FINAL's closed hold carries a matching receipt but the local ACK never landed; the existing
   * finalizer replays it (one release POST), and the ACK it persists makes the generation case A1.
   *
   * Lock order, A1: A (bounded wait) -> C (`skip`) -> J (inside forget) -> B (inside cleanup).
   * A2: A -> C -> J pre-check (released) -> inventory source boundary -> finalizer J/B -> release POST -> ACK
   * -> forget J, B. The client's requestSignal is checked before each pre-destruction step and, just before the
   * first mutation (A1: the cleanup; A2: the release POST), by the `beforeFirstMutation` callback (an aborted
   * client there ends the request with nothing touched). After it, only the deadline and shutdown can
   * interrupt, and they end the request `partial`.
   */
  async resolveLocalRecord(input: OperatorRequestSignals & { runId: string; generation: number; confirm: string; action?: "case_b" }):
    Promise<ResolveLocalRecordResult> {
    const refused = (reason: string): ResolveLocalRecordResult => ({ kind: "refused", reason });
    if (!this.enabled) return refused("recovery_disabled");
    const { runId, generation, confirm, action } = input;
    if (!OPERATOR_RUN_ID.test(runId) || !Number.isSafeInteger(generation) || generation <= 0 ||
        typeof confirm !== "string" || !/^[0-9a-f]{64}$/.test(confirm) ||
        (action !== undefined && action !== "case_b")) return refused("invalid_request");
    let crossed = false;
    try {
      return await this.withOperatorBudget(input, async (io): Promise<ResolveLocalRecordResult> => {
        this.operatorCheckpoint(io);
        let entered = false;
        const body = async (): Promise<ResolveLocalRecordResult> => {
          entered = true;
          // The cycle key of a guarded generation, computed without any journal listing.
          const cycle = await runCaptureCycle(path.resolve(this.runDir(runId), `generation-${generation}`), "skip",
            () => this.operatorResolveInCycle(io, runId, generation, confirm, action, () => { crossed = true; }));
          return cycle.ran ? cycle.value : refused("cycle_busy");
        };
        if (!this.authority) return body();
        try {
          return await this.authority.withTransaction(body, {
            signal: AbortSignal.any([io.requestSignal, io.shutdownSignal]),
            timeoutMs: Math.max(1, Math.ceil(Math.min(OPERATOR_AUTHORITY_WAIT_MS, io.budget.remainingMs()))),
          });
        } catch (err) {
          // Only the acquisition of A is a busy signal; a failure once the transaction ran is not.
          if (!entered) {
            if (err instanceof AuthorityLockBusy) return refused("authority_busy");
            if (io.shutdownSignal.aborted) return refused("shutting_down");
            if (io.requestSignal.aborted) return refused("client_disconnected");
          }
          throw err;
        }
      });
    } catch (err) {
      const named = this.operatorFailure(err, input);
      if (crossed) return { kind: "partial", reason: named && named.reason !== "client_disconnected" ? named.reason : "cleanup_failed" };
      return named ?? refused("cleanup_failed");
    }
  }

  private async operatorResolveInCycle(io: OperatorIO, runId: string, generation: number, confirm: string,
    action: "case_b" | undefined, markCrossed: () => void): Promise<ResolveLocalRecordResult> {
    const refused = (reason: string): ResolveLocalRecordResult => ({ kind: "refused", reason });
    // Pre-checks outside J, each preceded by an explicit client checkpoint.
    this.operatorCheckpoint(io);
    const live = this.operatorLiveGate(runId);
    if (live) return refused(live);
    this.operatorCheckpoint(io);
    const journal = await this.withJournalLock(runId, () => this.operatorJournal(runId, io.journal));
    if (journal.kind !== "ok") return refused(journal.kind);
    this.operatorCheckpoint(io);
    const observed = await this.operatorObserve(io, runId);
    this.operatorCheckpoint(io);
    const verdict = await this.operatorAssess(io, runId, generation, journal, observed);
    if (!verdict.ok) return refused(verdict.classification);
    if (verdict.digest !== confirm) return refused("descriptor_changed");
    // Case B discards records of a generation whose archive was never settled: it needs its own explicit action.
    const caseB = verdict.case === "case_b_owner_discard" || verdict.case === "case_b_released_mismatch";
    if (caseB && action !== "case_b") return refused("case_b_disposition_required");
    if (!caseB && action === "case_b") return refused("case_b_action_mismatch");
    // Issue #5162: the accepted verdict (digest, case, exact hold, receipt consistency) is the exact closed hold's
    // authority, built only here and passed down as an argument, immediately before the mutation.
    const authority: ExactCleanupAuthority = { runId, generation, holdId: verdict.exact.hold_id };
    if (caseB) return this.operatorDisposeInCycle(io, runId, generation, confirm, verdict, markCrossed, authority);
    if (verdict.case === "case_a_replay") return this.operatorReplayInCycle(io, runId, generation, confirm, verdict, markCrossed, authority);
    this.operatorCheckpoint(io);
    let refusal: string | undefined;
    const expect = this.operatorExpectation(io, runId, generation, confirm, false, reason => { refusal = reason; });
    let crossed = false;
    const outcome = await this.forgetGenerationWithinCycle(runId, generation, this.isExecuting, undefined, {
      budget: io.journal, expect,
      beforeFirstMutation: () => {
        // The last client checkpoint: after this returns requestSignal is never consulted again.
        if (io.requestSignal.aborted) throw new OperatorCancelledBeforeMutation();
        crossed = true;
        markCrossed();
      },
    }, undefined, authority);
    if (outcome === "operator_refused") return refused(refusal ?? "operator_refused");
    if (outcome === "forgotten") return { kind: "retired", generation, remaining: await this.operatorRemaining(runId) };
    return crossed ? { kind: "partial", reason: outcome } : refused(outcome);
  }

  /**
   * Case B disposition (issue #3885): the generation's archive was never settled (its hold is discarded, or closed
   * without the saved FINAL's receipt, or the FINAL was never saved), so there is no ACK to retire it under. The
   * operator drops the generation's LOCAL RECORDS and bundles only: no refs, pins, clones or archive are touched,
   * nothing is reported to the api, and no cleanup, redundancy or completion-witness path runs.
   *
   * Lock order: A -> C (`skip`) -> [J pre-check, released] -> S (inventory source boundary, recordDisposition) -> J
   * (fresh read, full re-assessment incl. the source evidence, `prove()`) -> deletions under J and S. The first bundle
   * unlink is the first mutation. Bundle paths are validated with the canonical rule of forgetGenerationWithinCycle
   * before anything is removed; then bundles, records without a binding, the other binding carriers and the anchor
   * last (so a binding stays on disk until the end), then the run directory if it is empty.
   */
  private async operatorDisposeInCycle(io: OperatorIO, runId: string, generation: number, confirm: string,
    verdict: Extract<OperatorVerdict, { ok: true }>, markCrossed: () => void, authority: ExactCleanupAuthority): Promise<ResolveLocalRecordResult> {
    const refused = (reason: string): ResolveLocalRecordResult => ({ kind: "refused", reason });
    const partial = (reason: string): ResolveLocalRecordResult => ({ kind: "partial", reason });
    if (verdict.expectedClones === undefined) return refused("source_evidence_incomplete");
    const confirmedExact = canonicalJson(immutableExact(verdict.exact));
    const diagnostics = this.inventorySourceDiagnostics({ runId, generation, barePath: verdict.bare,
      recordDisposition: { expectedClones: verdict.expectedClones } }, verdict.anchor.captureId);
    let crossed = false;
    let entered = false;
    let outcome: ResolveLocalRecordResult | undefined;
    // An error the runner's source boundary swallows (it answers "retained") keeps its cause here.
    let failure: { error: unknown } | undefined;
    const fail = (err: unknown): ResolveLocalRecordResult => {
      failure ??= { error: err };
      if (err instanceof OperatorDisposeRefusal) return crossed ? partial(err.reason) : refused(err.reason);
      const named = this.operatorFailure(err, io);
      if (crossed) return partial(named && named.reason !== "client_disconnected" ? named.reason : "dispose_failed");
      return named ?? refused("dispose_failed_before_mutation");
    };
    const step = async (kind: "bundle" | "record" | "anchor" | "rmdir", file: string, phase: "before" | "after"): Promise<void> => {
      await this.onOperatorDisposeStepForTest?.({ kind, path: file, phase });
    };
    // The protection that must hold before EVERY unlink and the rmdir, re-read each time.
    const openRefusal = async (): Promise<string | undefined> => {
      const live = this.operatorLiveGate(runId);
      if (live) return live;
      if (this.pendingGenerationReport?.(runId, generation) || this.selectionVetoes(runId, generation, authority)) return "pending_generation_report";
      if (this.terminalRecordProtection && await ownedRecoveryIO(() => this.terminalRecordProtection!(runId))) return "terminal_protection";
      return undefined;
    };
    const unlink = async (kind: "bundle" | "record" | "anchor", file: string): Promise<void> => {
      const reason = await openRefusal();
      if (reason) throw new OperatorDisposeRefusal(reason);
      io.budget.check();
      if (!crossed) {
        // The last client checkpoint: after this returns requestSignal is never consulted again.
        if (io.requestSignal.aborted) throw new OperatorCancelledBeforeMutation();
        crossed = true;
        markCrossed();
      }
      await step(kind, file, "before");
      try { await ownedRecoveryIO(() => fs.unlink(file)); }
      catch (err) { MaintenanceBudget.current()?.check(); if ((err as NodeJS.ErrnoException).code !== "ENOENT") throw err; }
      await step(kind, file, "after");
    };
    const action = async (prove: () => Promise<boolean>): Promise<void> => {
      entered = true;
      try {
        outcome = await this.withJournalLock(runId, async (): Promise<ResolveLocalRecordResult> => {
          this.operatorCheckpoint(io);
          const journal = await this.operatorJournal(runId, io.journal);
          if (journal.kind !== "ok") return refused(journal.kind);
          this.operatorCheckpoint(io);
          const live = this.operatorLiveGate(runId);
          if (live) return refused(live);
          const observed = await this.operatorObserve(io, runId);
          this.operatorCheckpoint(io);
          const again = await this.operatorAssess(io, runId, generation, journal, observed);
          if (!again.ok) return refused(again.classification);
          if (again.case !== verdict.case || again.digest !== confirm ||
              canonicalJson(immutableExact(again.exact)) !== confirmedExact) return refused("descriptor_changed");
          this.operatorCheckpoint(io);
          if (!await prove()) { diagnostics.retained(); return refused(diagnostics.reason()); }
          this.operatorCheckpoint(io);
          const selected = journal.records.filter(r => r.generation === generation);
          const runDir = path.resolve(this.runDir(runId));
          const bundles = new Set<string>();
          // Positive ownership is the canonical capture filename, as in forgetGenerationWithinCycle.
          for (const record of selected) {
            const canonical = path.resolve(this.bundlePath(record));
            if (record.bundlePath && path.resolve(record.bundlePath) !== canonical) return refused("bundle_path_unknown");
            if (path.dirname(canonical) !== runDir) return refused("bundle_path_unknown");
            try {
              const st = await fs.lstat(canonical);
              if (!st.isFile() || st.isSymbolicLink()) return refused("bundle_path_unknown");
            } catch (err) { MaintenanceBudget.current()?.check();
              if ((err as NodeJS.ErrnoException).code !== "ENOENT") throw err;
            }
            bundles.add(canonical);
          }
          const anchor = again.anchor;
          const others = selected.filter(r => r.captureId !== anchor.captureId);
          for (const bundle of bundles) await unlink("bundle", bundle);
          for (const record of others.filter(r => !r.exactHoldBinding)) await unlink("record", this.recordPath(record));
          for (const record of others.filter(r => r.exactHoldBinding)) await unlink("record", this.recordPath(record));
          await unlink("anchor", this.recordPath(anchor));
          const reason = await openRefusal();
          if (reason) throw new OperatorDisposeRefusal(reason);
          io.budget.check();
          await step("rmdir", runDir, "before");
          try { await ownedRecoveryIO(() => fs.rmdir(runDir)); }
          catch (err) {
            MaintenanceBudget.current()?.check();
            const code = (err as NodeJS.ErrnoException).code;
            if (code !== "ENOENT" && code !== "ENOTEMPTY" && code !== "EEXIST") return partial("rmdir_failed");
          }
          await step("rmdir", runDir, "after");
          let remaining: number;
          try { remaining = (await ownedRecoveryIO(() => fs.readdir(runDir))).filter(name => name.endsWith(".json")).length; }
          catch (err) {
            MaintenanceBudget.current()?.check();
            if ((err as NodeJS.ErrnoException).code !== "ENOENT") return partial("remaining_unreadable");
            remaining = 0;
          }
          return { kind: "retired", generation, remaining };
        });
      } catch (err) { outcome = fail(err); }
    };
    let boundary: "passed" | "retained" | undefined;
    try { boundary = await this.inventorySourceBoundary(diagnostics.context, action); }
    catch (err) { outcome ??= fail(err); }
    if (outcome) return outcome;
    if (!entered || boundary === "retained") diagnostics.retained();
    if (failure) return fail(failure.error);
    return crossed ? partial("source_boundary_retained") : refused(diagnostics.reason());
  }

  /** The expectation forget awaits under J with its one bounded read: everything again, freshly observed, and
   * the confirmed digest. `replayed` (case A2, after the replay's own ACK) digests the acknowledged record as
   * the replay that was confirmed. `io` decides whether the client is still consulted. */
  private operatorExpectation(io: OperatorIO, runId: string, generation: number, confirm: string, replayed: boolean,
    note: (reason: string | undefined) => void): (fresh: OperatorJournal) => Promise<string | undefined> {
    return async (fresh: OperatorJournal): Promise<string | undefined> => {
      const reason = await (async (): Promise<string | undefined> => {
        if (fresh.kind !== "ok") return fresh.kind;
        this.operatorCheckpoint(io);
        const stillLive = this.operatorLiveGate(runId);
        if (stillLive) return stillLive;
        const again = await this.operatorObserve(io, runId);
        this.operatorCheckpoint(io);
        const second = await this.operatorAssess(io, runId, generation, fresh, again, replayed);
        if (!second.ok) return second.classification;
        if (second.case !== "case_a_ack") return "descriptor_changed";
        if (second.digest !== confirm) return "descriptor_changed";
        if (!this.git.assertRecoveryBareClear) return "source_identity_unavailable";
        this.operatorCheckpoint(io);
        try { await ownedRecoveryIO(() => this.git.assertRecoveryBareClear!(second.bare)); }
        catch { io.budget.check(); return "bare_mutation_unresolved"; }
        this.operatorCheckpoint(io);
        return undefined;
      })();
      note(reason);
      return reason;
    };
  }

  /**
   * Case A2: the saved FINAL whose closed hold carries a matching receipt but whose local ACK never landed.
   * The existing finalizer replays it inside the {@link OperatorReplayScope} (read-only until the single
   * release POST), the ACK it persists makes the generation case A1, and the existing forget boundary then
   * retires it under an expectation that digests the acknowledged anchor as the replay that was confirmed.
   * The client is consulted before the POST only.
   */
  private async operatorReplayInCycle(io: OperatorIO, runId: string, generation: number, confirm: string,
    verdict: Extract<OperatorVerdict, { ok: true }>, markCrossed: () => void, authority: ExactCleanupAuthority): Promise<ResolveLocalRecordResult> {
    const refused = (reason: string): ResolveLocalRecordResult => ({ kind: "refused", reason });
    const partial = (reason: string): ResolveLocalRecordResult => ({ kind: "partial", reason });
    // issue #4158: while the run's custody is protected the operator replay is refused at entry (it would
    // release a generation the runner has not yet proven it may release); nothing is read or written.
    if (this.client.custody?.()?.isProtected(runId) === true) return refused("custody_fence");
    // Under J: classification, binding, a second exact read equal to the first, and the confirmed digest.
    this.operatorCheckpoint(io);
    const pre = await this.withJournalLock(runId, async (): Promise<{ reason: string } | { anchor: RecoveryRecord }> => {
      const journal = await this.operatorJournal(runId, io.journal);
      if (journal.kind !== "ok") return { reason: journal.kind };
      this.operatorCheckpoint(io);
      const stillLive = this.operatorLiveGate(runId);
      if (stillLive) return { reason: stillLive };
      const observed = await this.operatorObserve(io, runId);
      this.operatorCheckpoint(io);
      const again = await this.operatorAssess(io, runId, generation, journal, observed);
      if (!again.ok) return { reason: again.classification };
      if (again.case !== "case_a_replay" || again.digest !== confirm ||
          canonicalJson(again.exact) !== canonicalJson(verdict.exact)) return { reason: "descriptor_changed" };
      return { anchor: again.anchor };
    });
    if ("reason" in pre) return refused(pre.reason);
    const scope: OperatorReplayScope = {
      io, verified: verdict.exact, posted: false,
      beforeFirstMutation: () => {
        // The last client checkpoint: after this returns requestSignal is never consulted again.
        if (io.requestSignal.aborted) throw new OperatorCancelledBeforeMutation();
        markCrossed();
      },
    };
    this.operatorCheckpoint(io);
    try {
      await this.operatorReplay.run(scope, () => this.finalizeInventory(pre.anchor, false, "deny"));
    } catch (err) {
      if (!scope.posted) {
        // Nothing was written: a departed client, shutdown and a spent deadline have their names.
        const named = this.operatorFailure(err, io);
        return named ? refused(named.reason) : refused("replay_failed_before_post");
      }
      const named = this.operatorFailure(err, io);
      return partial(named && named.reason !== "client_disconnected" ? named.reason : "replay_failed");
    }
    // An error a source-boundary wrapper swallowed still ends the request.
    if (scope.failure && !scope.posted) {
      const named = this.operatorFailure(scope.failure.error, io);
      return named ? refused(named.reason) : refused("replay_failed_before_post");
    }
    // The durable ACK, not the finalizer's return value, decides whether the generation is now case A1.
    const latest = await this.readLatest(pre.anchor);
    if (latest.kind !== "ok" || latest.record.finalAcknowledged !== true) {
      // issue #4158: a custody refusal is certain-no-POST, so it is a refusal even though `posted` is set.
      if (scope.custodyRefused) return refused("custody_fence");
      const reason = scope.refusal ?? (residueQuarantine() !== undefined ? "worker_quarantined" : "replay_precondition_unmet:unspecified");
      return scope.posted ? partial(reason) : refused(reason);
    }
    // From here the client is never consulted: the POST is out and the ACK is durable.
    const post: OperatorIO = { ...io, requestSignal: new AbortController().signal };
    let refusal: string | undefined;
    const outcome = await this.forgetGenerationWithinCycle(runId, generation, this.isExecuting, undefined, {
      budget: io.journal, beforeFirstMutation: () => undefined,
      expect: this.operatorExpectation(post, runId, generation, confirm, true, reason => { refusal = reason; }),
    }, undefined, authority);
    if (outcome === "forgotten") return { kind: "retired", generation, remaining: await this.operatorRemaining(runId) };
    return partial("acknowledged_cleanup_refused:" + (outcome === "operator_refused" ? refusal ?? outcome : outcome));
  }

  /** Best effort: how many record files the run directory still holds. */
  private async operatorRemaining(runId: string): Promise<number> {
    try { return (await fs.readdir(this.runDir(runId))).filter(name => name.endsWith(".json")).length; }
    catch { return 0; }
  }

  /**
   * Issue #2625: one claim per uploaded, non-settled guarded record of `generation`, read from the
   * local bare repo. The caller holds the journal lock and passes the records it read there. A
   * failure for one record drops only that claim; nothing here can change a cleanup decision.
   * `witnessHead` is the completed run's delivered head (receipt path only).
   */
  private async buildRedundancyClaims(selected: RecoveryRecord[], generation: number, bare: string,
    budget: RedundancyBudget, witnessHead?: string): Promise<PendingRedundancyClaim[]> {
    const out: PendingRedundancyClaim[] = [];
    try {
      if (!this.client.hasFeature?.("recovery_archive_redundancy_v1") || !this.client.proveRecoveryArchiveRedundancy ||
          !this.git.readRecoveryCoverageClaim) return out;
      for (const r of selected) {
        if (!r.inventoryGuarded || r.generation !== generation || r.state !== "uploaded" || !r.serverCaptureId ||
            !r.coverageDigest || r.coverageDigest === EMPTY_INVENTORY_DIGEST || !r.inventoryCurrentSha ||
            !r.originalSourceSha || !r.coverageContext || r.finalRequest?.disposition.kind === "settled" ||
            this.redundancySettled.has(r.serverCaptureId)) continue;
        try {
          const roots = [...new Set([...(r.originalRoots ?? []).map(x => x.sha), r.originalSourceSha])].sort();
          if (budget.signal.aborted) break;
          // The reads run under the journal lock: bound them (git children and the repo-lock wait)
          // by the same deadline as submission, and race them so even a hung reader gives up.
          const opts = {
            sourceSha: r.sourceSha, fingerprint: r.coverageDigest, roots, currentSha: r.inventoryCurrentSha,
            ...(witnessHead === undefined ? {} : { witnessHead }),
          };
          const read = () => this.git.readRecoveryCoverageClaim!(bare, opts);
          const claim = await withinBudget(budget.signal, () =>
            this.git.withRecoveryOperation ? this.git.withRecoveryOperation!(budget.signal, budget.deadline, read) : read());
          if (!claim) continue;
          out.push({ runId: r.runId, generation, captureId: r.serverCaptureId, request: {
            generation, coverage_digest: claim.coverageDigest, roots: claim.roots, current_sha: claim.currentSha,
            tree: claim.tree, aggregate_objects: claim.aggregateObjects, current_object: claim.currentObject,
            ...(claim.witnessObject === undefined ? {} : { wip: { witness_object: claim.witnessObject } }),
          } });
        } catch (err) { MaintenanceBudget.current()?.check();
          this.log.debug("recovery: archive redundancy claim not built", { run_id: r.runId, generation, error: errText(err) });
        }
      }
    } catch (err) { MaintenanceBudget.current()?.check();
      this.log.debug("recovery: archive redundancy claims not built", { generation, error: errText(err) });
    }
    return out;
  }

  /** Starts the one cleanup deadline (30 s, plus any caller abort). The timer is unref'd and
   *  cleared by {@link submitRedundancyClaims}, which every path reaching the lock body calls. */
  private startRedundancyBudget(signal?: AbortSignal): RedundancyBudget {
    const ms = REDUNDANCY_DEADLINE_MS;
    const controller = new AbortController();
    let dispose: () => void;
    if (this.testHooks?.redundancyTimer) {
      dispose = this.testHooks.redundancyTimer(() => controller.abort(), ms);
    } else {
      const timer = setTimeout(() => controller.abort(), ms);
      timer.unref?.();
      dispose = () => clearTimeout(timer);
    }
    return {
      signal: signal ? AbortSignal.any([signal, controller.signal]) : controller.signal,
      deadline: Date.now() + ms,
      dispose,
    };
  }

  /** Sequential, best effort, never throws, and returns by the one deadline even when a request
   *  hangs. Answers are logged; only final ones are remembered. */
  private async submitRedundancyClaims(claims: PendingRedundancyClaim[], budget: RedundancyBudget): Promise<void> {
    try {
      if (!claims.length || !this.client.proveRecoveryArchiveRedundancy) return;
      for (const claim of claims) {
        if (budget.signal.aborted) break;
        try {
          // The throttle stamp is taken inside the action, after recoveryRPC's saved-metadata, pass-signal and
          // budget checks and maintenanceSignal have passed: a dispatch refused before the client is invoked
          // must not suppress the next sweep's claim.
          const res = await withinBudget(budget.signal, () =>
            this.recoveryRPC(() => {
              const sig = maintenanceSignal(budget.signal);
              if (claim.throttled) {
                const at = this.testHooks?.now?.() ?? Date.now();
                for (const [id, stamped] of this.redundancyRetainedDispatchAt) {
                  if (at - stamped >= RETAINED_CLAIM_THROTTLE_MS) this.redundancyRetainedDispatchAt.delete(id);
                }
                this.redundancyRetainedDispatchAt.set(claim.captureId, at);
              }
              return this.client.proveRecoveryArchiveRedundancy!(claim.runId, claim.captureId, claim.request, sig);
            }));
          if (!res) break;
          this.log.info("recovery: archive redundancy claim answered", {
            run_id: claim.runId, generation: claim.generation, capture_id: claim.captureId,
            outcome: res.outcome, ...(res.reason === undefined ? {} : { reason: res.reason }),
          });
          if (res.outcome === "expired" || (res.outcome === "retained" && !TRANSIENT_REDUNDANCY_REASONS.has(res.reason ?? ""))) {
            this.redundancySettled.add(claim.captureId);
          }
        } catch (err) { MaintenanceBudget.current()?.check();
          this.log.info("recovery: archive redundancy claim failed", {
            run_id: claim.runId, generation: claim.generation, capture_id: claim.captureId, error: errText(err),
          });
        }
      }
    } finally {
      budget.dispose();
    }
  }

  /** All AUTHENTICATED records for a run (a tampered/unreadable record is omitted, never
   *  returned as trusted). Used by the restart sweep and by owner/status surfaces. */
  async inspect(runId: string): Promise<RecoveryRecord[]> {
    if (!this.enabled) return [];
    return this.listRecords(runId);
  }

  /**
   * issue #3644 m4b: run `fn` under this run's journal lock J. The independent restore's authoritative pass takes it inside the
   * runner's authority transaction A and holds it across the seed, so a competing recovery cycle (pin, settle, forget: all
   * J then the bare lock B) serializes with the seed instead of interleaving: order A -> J -> B. Nothing run under `fn` may
   * take J again (the lock is not reentrant); use {@link restoreRecordsUnderJournalLock} for reads.
   */
  withRestoreJournalLock<T>(runId: string, fn: () => Promise<T>, signal?: AbortSignal): Promise<T> {
    return this.withJournalLock(runId, fn, signal);
  }

  /**
   * issue #3644 m4b: every AUTHENTICATED record of the run, for a caller that ALREADY holds J through
   * {@link withRestoreJournalLock}. It never takes J, writes nothing and omits a tampered or unreadable record, so a pin that was
   * advanced, removed, corrupted or settled since the caller's first read is reported as the difference it is.
   */
  restoreRecordsUnderJournalLock(runId: string): Promise<RecoveryRecord[]> {
    return this.inspect(runId);
  }

  /**
   * issue #2969: the guarded, ordinary-origin records of generations strictly below `claimGeneration` whose FINAL is
   * not yet acknowledged, oldest generation first. A pure authenticated read (it never freezes, writes or contacts the
   * api), so the retained-claim runner can decide whether a predecessor pass has anything to do before it enters one.
   */
  async predecessorRecords(runId: string, claimGeneration: number): Promise<RecoveryRecord[]> {
    if (!this.enabled || !Number.isSafeInteger(claimGeneration) || claimGeneration < 2) return [];
    return (await this.listRecords(runId))
      .filter(r => r.runId === runId && r.inventoryGuarded === true && r.finalAcknowledged !== true &&
        classifyRecoveryOrigin(r.captureId) === "ordinary" && typeof r.generation === "number" &&
        Number.isSafeInteger(r.generation) && r.generation >= 1 && r.generation < claimGeneration)
      .sort((a, b) => a.generation! - b.generation!);
  }

  // Only active runner binders retain this evidence; idle generations leave no tombstone.
  private readonly completionCleanupWitnesses = new Map<string, { fullyForgotten: boolean; active: number }>();

  registerCompletionCleanupWitness(runId: string, generation: number): {
    fullyForgotten(): boolean; release(): void;
  } {
    const key = `${runId}:${generation}`;
    let group = this.completionCleanupWitnesses.get(key);
    if (!group) {
      group = { fullyForgotten: false, active: 0 };
      this.completionCleanupWitnesses.set(key, group);
    }
    group.active++;
    const shared = group;
    let released = false;
    return {
      fullyForgotten: () => !released && shared.fullyForgotten,
      release: () => {
        if (released) return;
        released = true;
        if (--shared.active === 0) this.completionCleanupWitnesses.delete(key);
      },
    };
  }

  private invalidateCompletionCleanupWitness(record: RecoveryRecord): void {
    const group = this.completionCleanupWitnesses.get(`${record.runId}:${record.generation}`);
    if (group) group.fullyForgotten = false;
  }

  async bindCompletionSource(source: CompletionSource): Promise<boolean> {
    if (!this.enabled || !this.key || !validCompletionSource(source)) return false;
    const ctx = source.context;
    try {
      return await this.withJournalLock(ctx.runId, async () => {
        const records = await this.checkedRecords(ctx.runId);
        if (records.some(r => r.generation === undefined)) return false;
        const selected = records.filter(r => r.generation === ctx.generation);
        if (!selected.length) return false;
        // Only HEAD and roots may advance for the same completing attempt before a receipt.
        // Validate the entire cohort before writing so foreign attribution is never replaced.
        const bareDir = path.basename(ctx.barePath);
        if (selected.some(r => !r.inventoryGuarded || r.runId !== ctx.runId ||
            r.branch !== ctx.branch || r.kind !== ctx.kind || r.completionReceipt ||
            (r.bareDir && r.bareDir !== bareDir) ||
            (r.recoveryPinBareDir && r.recoveryPinBareDir !== bareDir) ||
            (r.coverageContext && canonicalJson(r.coverageContext) !== canonicalJson(ctx)) ||
            (r.bundlePath && path.resolve(r.bundlePath) !== path.resolve(this.bundlePath(r))) ||
            (r.completionSource && (canonicalJson(r.completionSource.context) !== canonicalJson(ctx) ||
              r.completionSource.clonePath !== source.clonePath ||
              r.completionSource.attemptId !== source.attemptId)))) return false;
        // One pass bounded by the existing cohort; a failed write/readback stops siblings.
        for (const record of selected) {
          await this.writeRecordUnlocked({ ...record, completionSource: source });
        }
        for (const record of selected) {
          const readback = await this.requireRecord(record);
          if (canonicalJson(readback.completionSource) !== canonicalJson(source)) return false;
        }
        return true;
      });
    } catch { MaintenanceBudget.current()?.check(); return false; }
  }

  /**
   * issue #3404 M2 U4 - the separate terminal-publication path. It attaches ONLY the certified V2 form of the
   * already-bound completing source to the N exact-generation records. Every cohort record must already carry
   * a source whose legacy core equals `bound` exactly (or, for an idempotent retry, `certified` itself), so a
   * changed HEAD, roots, identity or cohort throws. A record that also carries a completion receipt is
   * rewritten like any other member: its receipt and every other field are kept, only `completionSource`
   * changes, and only to the certificate over the SAME core, so the receipt-era source identity (HEAD, roots,
   * context, clone path, attempt) is never altered.
   *
   * The caller holds the outer authority transaction A; inside the journal lock J this
   *  1. enumerates the PHYSICAL run directory (every entry, not only the authenticated records): a
   *     malformed, unreadable, unknown or unattributable entry refuses, and the exact sorted capture-id
   *     membership is taken from the authenticated generation records;
   *  2. runs `installFence` (the bare journal fence; it takes the bare lock B beneath J);
   *  3. rewrites each record (MAC, write, file sync, rename), syncs the run directory, and reads each back;
   *  4. re-enumerates the directory and requires the same entries, then
   *  5. runs `commit(captureIds)`, which publishes the slot's eligibility LAST.
   * Any throw leaves the slot unpublished: certified records never confer eligibility without the matching
   * published slot. Durability is awaited (async fs only); the exercised path costs N record file syncs plus
   * one directory sync here, beside the fence's two and the slot write's own.
   */
  async publishCompletionSource(input: {
    bound: CompletionSource;
    certified: CompletionSourceV2;
    installFence: () => Promise<unknown>;
    commit: (captureIds: string[]) => Promise<void>;
  }): Promise<void> {
    const { bound, certified } = input;
    if (!this.enabled || !this.key) throw new CompletionPublicationError("recovery journal unavailable");
    if (!validCompletionSource(bound) || canonicalJson(legacyCompletionCore(certified)) !== canonicalJson(bound) ||
        certified.certificate === undefined) {
      throw new CompletionPublicationError("certified source does not carry the bound core");
    }
    const ctx = bound.context;
    await this.withJournalLock(ctx.runId, async () => {
      const first = await this.physicalGeneration(ctx.runId, ctx.generation);
      const bareDir = path.basename(ctx.barePath);
      const wanted = canonicalJson(bound), certifiedJson = canonicalJson(certified);
      for (const r of first.selected) {
        const source = r.completionSource;
        if (!r.inventoryGuarded || r.runId !== ctx.runId || r.branch !== ctx.branch || r.kind !== ctx.kind ||
            (r.bareDir && r.bareDir !== bareDir) || (r.recoveryPinBareDir && r.recoveryPinBareDir !== bareDir) ||
            (r.coverageContext && canonicalJson(r.coverageContext) !== canonicalJson(ctx)) ||
            (r.bundlePath && path.resolve(r.bundlePath) !== path.resolve(this.bundlePath(r))) ||
            !source || canonicalJson(legacyCompletionCore(source)) !== wanted ||
            ("version" in source && canonicalJson(source) !== certifiedJson)) {
          throw new CompletionPublicationError("cohort record is not the bound completing source");
        }
      }
      await input.installFence();
      for (const record of first.selected) await this.writeRecordDurableUnlocked({ ...record, completionSource: certified });
      await this.syncRunDirectory(ctx.runId);
      for (const record of first.selected) {
        const readback = await this.requireRecord(record);
        if (!readback.completionSource || canonicalJson(readback.completionSource) !== certifiedJson) {
          throw new CompletionPublicationError("published record did not read back");
        }
      }
      const second = await this.physicalGeneration(ctx.runId, ctx.generation);
      if (second.names !== first.names || second.captureIds.join() !== first.captureIds.join()) {
        throw new CompletionPublicationError("cohort changed during publication");
      }
      await input.commit(first.captureIds);
    });
  }

  /**
   * Every physical entry of the run directory, authenticated: a `.json` entry must be a verified record of
   * this run, a `.bundle` entry must belong to one, and anything else (an incomplete write, a stray file, a
   * non-regular entry) refuses. Returns the exact sorted capture ids of `generation`. Caller holds J.
   */
  private async physicalGeneration(runId: string, generation: number): Promise<{
    names: string; captureIds: string[]; selected: RecoveryRecord[];
  }> {
    let records: RecoveryRecord[];
    let names: string[];
    try {
      records = await this.checkedRecords(runId);
      names = await ownedRecoveryIO(() => fs.readdir(this.runDir(runId)));
    } catch { throw new CompletionPublicationError("recovery journal is not fully readable"); }
    if (records.some(r => r.generation === undefined)) throw new CompletionPublicationError("legacy record in the journal");
    const known = new Set(records.map(r => r.captureId));
    // The coordinator's own crash-era temps (exactly the names ordinaryTempEntry accepts, as checkedRecords
    // tolerates them) carry no authority and are not part of the cohort. Each must still be a regular file;
    // any other name, including a `.json`/`.bundle` impostor, falls through to the refusal below.
    const temps = names.filter(ordinaryTempEntry);
    for (const name of temps) {
      const stat = await ownedRecoveryIO(() => fs.lstat(path.join(this.runDir(runId), name)));
      if (!stat.isFile()) throw new CompletionPublicationError("unknown recovery journal entry");
    }
    names = names.filter(name => !ordinaryTempEntry(name));
    for (const name of names) {
      const stem = name.endsWith(".json") ? name.slice(0, -".json".length) : name.endsWith(".bundle") ? name.slice(0, -".bundle".length) : undefined;
      if (stem === undefined || !known.has(stem)) throw new CompletionPublicationError("unknown recovery journal entry");
      const stat = await ownedRecoveryIO(() => fs.lstat(path.join(this.runDir(runId), name)));
      if (!stat.isFile()) throw new CompletionPublicationError("unknown recovery journal entry");
    }
    if (records.some(r => !names.includes(r.captureId + ".json"))) throw new CompletionPublicationError("recovery journal changed");
    const selected = records.filter(r => r.generation === generation)
      .sort((a, b) => (a.captureId < b.captureId ? -1 : a.captureId > b.captureId ? 1 : 0));
    if (selected.length === 0) throw new CompletionPublicationError("no cohort for this generation");
    return { names: [...names].sort().join("\n"), captureIds: selected.map(r => r.captureId), selected };
  }

  /** MAC, write, file sync, rename: the durable variant of writeRecordUnlocked. The directory sync is the caller's. */
  private async writeRecordDurableUnlocked(record: RecoveryRecord): Promise<void> {
    this.invalidateCompletionCleanupWitness(record);
    const mac = this.computeMac(record);
    const dst = this.recordPath(record);
    const tmp = `${dst}.${randomUUID()}.tmp`;
    try {
      await ownedRecoveryIO(async () => {
        const handle = await fs.open(tmp, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | constants.O_NOFOLLOW, 0o600);
        try {
          await handle.writeFile(JSON.stringify({ ...record, mac }));
          await this.publicationOps.syncFile(handle);
        } finally { await handle.close(); }
        await this.publicationOps.rename(tmp, dst);
      });
    } catch (error) {
      // A leftover temp would make every later publication of this run refuse as an unknown entry.
      await fs.unlink(tmp).catch(() => undefined);
      throw error;
    }
  }

  private async syncRunDirectory(runId: string): Promise<void> {
    await ownedRecoveryIO(async () => {
      const handle = await fs.open(this.runDir(runId), constants.O_RDONLY | constants.O_DIRECTORY | constants.O_NOFOLLOW);
      try { await this.publicationOps.syncDir(handle); } finally { await handle.close(); }
    });
  }

  /** One bounded authenticated write/readback, only to an existing exact-generation record.
   * Failure retains sources and terminal evidence; no record is created after release. */
  async persistCompletionReceipt(receipt: CompletedPublicationReceipt): Promise<boolean> {
    if (!this.enabled || !this.key || !validCompletionReceipt(receipt)) return false;
    try {
      return await this.withJournalLock(receipt.run_id, async () => {
        const records = await this.checkedRecords(receipt.run_id);
        const eligible = records.filter(r => r.inventoryGuarded && r.generation === receipt.generation &&
          r.branch === receipt.branch && ["issue", "mr_rework", "self_improve"].includes(r.kind));
        const existing = eligible.find(r => r.completionReceipt) ?? eligible.find(r => r.completionSource) ?? eligible[0];
        if (!existing) return false;
        if (existing.completionReceipt && canonicalJson(existing.completionReceipt) !== canonicalJson(receipt)) return false;
        await this.writeRecordUnlocked({ ...existing, completionReceipt: receipt });
        const readback = await this.requireRecord(existing);
        return canonicalJson(readback.completionReceipt) === canonicalJson(receipt);
      });
    } catch (err) { MaintenanceBudget.current()?.check();
      this.log.warn("recovery: completion receipt not persisted; source and terminal evidence retained", {
        run_id: receipt.run_id, error: errText(err),
      });
      return false;
    }
  }

  async hasPersistedCompletionReceipt(runId: string, generation: number): Promise<boolean> {
    try {
      return (await this.checkedRecords(runId)).some(r => r.generation === generation && !!r.completionReceipt);
    } catch { MaintenanceBudget.current()?.check(); return false; }
  }

  /** Cleanup authority requires a complete authenticated physical journal, unlike inspect. */
  async inventoryCleanupState(runId: string, generation: number): Promise<"absent" | "legacy" | "pending" | "acknowledged"> {
    const records = await this.checkedRecords(runId);
    if (!records.some(r => r.generation === generation || r.generation === undefined)) return "absent";
    return this.cleanupStateOf(records, generation);
  }

  /** Earlier generations whose own covering FINAL is acknowledged (cleanupStateOf says so): their
   *  heads are archived durably, so a later generation's archive and cleanup need not cover their
   *  source journals. The one decision shared by finalization and cleanup, so they cannot drift. */
  private async settledEarlierGenerations(records: RecoveryRecord[], generation: number): Promise<Set<number>> {
    const settled = new Set<number>();
    const earlier = new Set(records.filter(r => r.inventoryGuarded === true && typeof r.generation === "number" &&
      r.generation < generation).map(r => r.generation!));
    for (const g of earlier) if (await this.cleanupStateOf(records, g) === "acknowledged") settled.add(g);
    return settled;
  }

  /** The one settlement rule, shared by cleanup authority and owed-context pruning. */
  private async cleanupStateOf(records: RecoveryRecord[], generation: number): Promise<"legacy" | "pending" | "acknowledged"> {
    return (await this.cleanupDetailOf(records, generation)).state;
  }

  private cleanupDetailOf(records: RecoveryRecord[], generation: number): Promise<CleanupDetail> {
    // One evaluation per generation per journal snapshot: the memo is keyed by the snapshot array
    // itself (weakly), so it never outlives or crosses a snapshot. Without it every generation
    // re-evaluates all earlier ones through settledEarlierGenerations, which is exponential.
    let memo = this.cleanupMemo.get(records);
    if (!memo) { memo = new Map(); this.cleanupMemo.set(records, memo); }
    let state = memo.get(generation);
    if (!state) { state = this.evaluateCleanupState(records, generation); memo.set(generation, state); }
    return state;
  }

  private readonly cleanupMemo = new WeakMap<RecoveryRecord[], Map<number, Promise<CleanupDetail>>>();

  private async evaluateCleanupState(records: RecoveryRecord[], generation: number): Promise<CleanupDetail> {
    const pending = (cleanupPendingReason: CleanupPendingReason): CleanupDetail => ({ state: "pending", cleanupPendingReason });
    const relevant = records.filter(r => r.generation === generation);
    const guarded = relevant.filter(r => r.inventoryGuarded === true);
    if (guarded.length === 0) return { state: "legacy" };
    const ack = guarded.find(r => r.finalAcknowledged === true && r.finalRequest && r.coverageDigest);
    if (!ack) return pending("missing_ack");
    if (ack.reason === "inventory_quiescence_breach") return pending("ack_quiescence_breach");
    if (ack.reason === "inventory_snapshot_changed") return pending("ack_snapshot_changed");
    // FINAL authenticated its frozen metadata. Later source records still require coverage;
    // no ACK can short-circuit an unreadable sibling or an unattributed source.
    const settledEarlier = await this.settledEarlierGenerations(records, generation);
    for (const source of records) {
      if (source.generation !== undefined && source.generation > generation) continue;
      if (source.generation !== undefined && settledEarlier.has(source.generation)) continue;
      if (source.captureId === ack.captureId) continue;
      if (source.finalRequest && !source.finalAcknowledged) return pending("unacknowledged_sibling_final");
      // Earlier recovery-only aggregates are not adopted original heads. Check their
      // original roots and current source, without requiring synthetic commits as parents.
      if (source.coverageDigest && (!source.originalSourceSha || !source.inventoryCurrentSha)) return pending("missing_frozen_source_heads");
      const heads = source.coverageDigest
        ? [...new Set([source.originalSourceSha!, source.inventoryCurrentSha!, ...(source.originalRoots ?? []).map(r => r.sha)])]
        : [source.sourceSha];
      for (const head of heads) {
        if (head === ack.sourceSha) continue;
        const bare = ack.bareDir && await ownedRecoveryIO(() => this.git.resolveRecoveryBareDir?.(ack.bareDir!));
        if (!bare) return pending("source_coverage_bare_unavailable");
        if (bare !== ack.coverageContext?.barePath) return pending("source_coverage_bare_mismatch");
        if (!this.git.ancestry) return pending("source_coverage_proof_unavailable");
        if (await ownedRecoveryIO(() => this.git.ancestry!(bare, head, ack.sourceSha)) !== "ancestor") return pending("source_coverage_unverified");
      }
    }
    return { state: "acknowledged" };
  }

  /** True only for a new finalization of this live slot's own producer record (#3031 F1). */
  private async deferProducerFinalization(snapshot: RecoveryRecord): Promise<boolean> {
    const permit = this.producerPermit.getStore();
    if (!permit?.captureIds.has(snapshot.captureId) || !permit.live()) return false;
    const latest = await this.requireRecord(snapshot);
    return !latest.finalRequest && !latest.finalAcknowledged;
  }

  /** Producer records advance only inside their own live charged permit; otherwise deny-only.
   * Callers pass only records authenticated by readLatest/requireRecord/listRecords. */
  private newProductionAllowed(record: RecoveryRecord): boolean {
    if (this.savedEvidenceOnly.getStore()) return false;
    const origin = classifyRecoveryOrigin(record.captureId);
    if (origin === "ordinary") return true;
    const permit = this.producerPermit.getStore();
    if (origin === "producer" && permit?.captureIds.has(record.captureId) && permit.live()) return true;
    const display = (id: string | undefined): string =>
      id && id.length <= 80 && /^[a-zA-Z0-9_-]+(?![\s\S])/.test(id) ? id : "[redacted]";
    this.log.warn("recovery: new production denied; source retained", {
      origin, reason: origin === "producer" ? "maintenance_admission_required" : "maintenance_origin_invalid",
      run_id: display(record.runId),
      generation: Number.isSafeInteger(record.generation) && record.generation! > 0 ? record.generation : undefined,
      hold_id: display(record.exactHoldBinding?.holdId),
    });
    return false;
  }

  /** One metadata-only pass, no retries. Inside an active maintenance scope it shares that
   * scope's counters and clock, plus a ten-second cap. Ordinary callers are not producer-charged:
   * the producer-only cap never refuses their write, though their own MaintenanceBudget and every
   * origin-proof failure still do. Failure blocks new reconstruction only. Immutable replay
   * and frozenCoverageProven retain their existing proof, including every authenticated source record. */
  private async newReconstructionRecords(runId: string, generation?: number): Promise<RecoveryRecord[] | undefined> {
    if (this.savedEvidenceOnly.getStore()) return undefined;
    const producer = M1MaintenanceResources.active();
    const read = async (): Promise<RecoveryRecord[] | undefined> => {
      const records = await this.checkedRecords(runId, {
        signal: MaintenanceBudget.signal() ?? new AbortController().signal,
        deadline: Date.now() + Math.min(producer ? 10_000 : Infinity, MaintenanceBudget.current()?.remainingMs() ?? Infinity,
          M1MaintenanceResources.remainingMsIfActive()),
      }, true, !producer);
      for (const record of records) {
        // Unknown generations cannot exclude a producer from the target source proof.
        if ((generation === undefined || record.generation === undefined || record.generation === generation) &&
            !this.newProductionAllowed(record)) return undefined;
      }
      return records;
    };
    try {
      return await read();
    } catch {
      MaintenanceBudget.current()?.check();
      this.log.warn("recovery: reconstruction provenance incomplete; source retained");
      return undefined;
    }
  }

  /** Shared directory containment checks; no filename or record grants authority. */
  private async checkedRecordDirectory(runId: string, budget?: { signal: AbortSignal; deadline: number }): Promise<string | undefined> {
    this.checkJournalMetadata(budget);
    if (!/^[a-zA-Z0-9_-]{1,128}(?![\s\S])/.test(runId)) throw new Error("unsafe recovery run id");
    const root = path.resolve(this.recoveryRoot);
    const dir = this.runDir(runId);
    for (const directory of [root, dir]) {
      let stat;
      this.checkJournalMetadata(budget);
      try { stat = await fs.lstat(directory); }
      catch (err) { MaintenanceBudget.current()?.check();
        this.checkJournalMetadata(budget);
        if ((err as NodeJS.ErrnoException).code === "ENOENT") return undefined;
        throw err;
      }
      this.checkJournalMetadata(budget);
      if (!stat.isDirectory() || stat.isSymbolicLink()) throw new Error("unsafe recovery directory");
    }
    // The lstat checks above reject a symlinked recovery root or run directory. A symlinked
    // ANCESTOR of the root (a symlinked data dir) is a legitimate layout every other journal
    // read already tolerates, so containment compares against the canonical root, not the lexical one.
    this.checkJournalMetadata(budget);
    const realRoot = await fs.realpath(root);
    this.checkJournalMetadata(budget);
    const realDir = await fs.realpath(dir);
    this.checkJournalMetadata(budget);
    if (realDir !== path.join(realRoot, path.basename(dir))) {
      throw new Error("symlink recovery directory");
    }
    this.checkJournalMetadata(budget);
    return dir;
  }

  /** One bounded pass over physical JSON files; any failed read blocks authority.
   * Paths must resolve inside this coordinator's root, with no symlink file reads. */
  private async checkedRecords(runId: string, budget?: { signal: AbortSignal; deadline: number }, completeOrigin = false,
    ordinaryTemps = false): Promise<RecoveryRecord[]> {
    this.checkJournalMetadata(budget);
    const dir = await this.checkedRecordDirectory(runId, budget);
    this.checkJournalMetadata(budget);
    if (!dir) return [];
    let names: string[];
    // Disappearance after a positive directory check is unknown, not empty proof.
    const before = await fs.lstat(dir);
    this.checkJournalMetadata(budget);
    if (budget || this.savedEvidenceOnly.getStore() || M1MaintenanceResources.active()) {
      names = [];
      for await (const name of this.journalNames(dir, budget, completeOrigin)) names.push(name);
    } else names = await fs.readdir(dir);
    this.checkJournalMetadata(budget);
    const records: RecoveryRecord[] = [];
    for (const name of names) {
      if (!name.endsWith(".json")) continue;
      this.checkJournalMetadata(budget);
      const result = await this.readRecordResult(path.join(dir, name), true, budget, completeOrigin);
      this.checkJournalMetadata(budget);
      if (result.kind !== "ok" || result.record.runId !== runId ||
          name !== result.record.captureId + ".json") throw new Error("unverified recovery journal");
      records.push(result.record);
    }
    if (completeOrigin) {
      const bundles = new Set(records.map(record => record.captureId + ".bundle"));
      for (const name of names) {
        budget!.signal.throwIfAborted();
        if (Date.now() >= budget!.deadline) throw new Error("origin journal deadline");
        if (name.endsWith(".json")) continue;
        // Unknown entries, including truncated namespace filenames and incomplete writes,
        // cannot prove an empty or ordinary-only inventory. Names grant no origin authority.
        this.checkJournalMetadata(budget);
        // Ordinary callers tolerate this coordinator's own interrupted temp writes and orphaned bundles
        // of an ordinary capture (a crash between write and rename, or between record and bundle
        // removal); they grant no authority. Producer scopes and producer-capture names stay strict.
        if (!bundles.has(name) && !(ordinaryTemps && ordinaryTempEntry(name)))
          throw new Error("unknown recovery journal entry");
        const stat = await fs.lstat(path.join(dir, name));
        this.checkJournalMetadata(budget);
        if (!stat.isFile()) {
          throw new Error("unknown recovery journal entry");
        }
      }
    }
    this.checkJournalMetadata(budget);
    const after = await fs.lstat(dir);
    this.checkJournalMetadata(budget);
    if (completeOrigin && budget) {
      budget.signal.throwIfAborted();
      if (Date.now() >= budget.deadline) throw new Error("origin journal deadline");
    }
    this.checkJournalMetadata(budget);
    if ((budget || this.savedEvidenceOnly.getStore() || M1MaintenanceResources.active()) && (before.dev !== after.dev || before.ino !== after.ino || before.mtimeMs !== after.mtimeMs ||
        before.ctimeMs !== after.ctimeMs)) throw new Error("report journal directory changed");
    return records;
  }

  // ── journal IO + authentication ─────────────────────────────────────────────────

  private runDir(runId: string): string {
    return path.join(this.recoveryRoot, runId);
  }

  private recordPath(record: Pick<RecoveryRecord, "runId" | "captureId">): string {
    return path.join(this.runDir(record.runId), `${record.captureId}.json`);
  }

  private bundlePath(record: Pick<RecoveryRecord, "runId" | "captureId">): string {
    return path.join(this.runDir(record.runId), `${record.captureId}.bundle`);
  }

  /** A private, unique production target (never the final path): bytes are installed over the
   *  final `<captureId>.bundle` only by {@link installBundle}, after a source compare. */
  private bundleTmpPath(record: Pick<RecoveryRecord, "runId" | "captureId">): string {
    return path.join(this.runDir(record.runId), `${record.captureId}.${randomUUID()}.bundle.tmp`);
  }

  /** Guarded generations serialize original evidence; legacy captures retain pin invalidation. */
  private async cycleKey(record: Pick<RecoveryRecord, "runId" | "captureId" | "generation" | "inventoryGuarded">): Promise<string> {
    return (await this.guardedGeneration(record))
      ? path.resolve(this.runDir(record.runId), `generation-${record.generation ?? "legacy"}`)
      : this.recordPath(record);
  }

  private async guardedGeneration(record: Pick<RecoveryRecord, "runId" | "generation" | "inventoryGuarded">): Promise<boolean> {
    return record.inventoryGuarded === true || (await this.listRecords(record.runId))
      .some(r => r.generation === record.generation && r.inventoryGuarded === true);
  }

  private withJournalLock<T>(runId: string, fn: () => Promise<T>, signal?: AbortSignal): Promise<T> {
    MaintenanceBudget.current()?.check();
    return recoveryJournalLocks.withLock(path.resolve(this.runDir(runId)),
      () => ownedRecoveryIO(fn), maintenanceSignal(signal));
  }

  /** Atomic rename with a fresh MAC (0600 file, 0700 dir). The caller holds this run's journal lock. */
  private async writeRecordUnlocked(record: RecoveryRecord): Promise<void> {
    // The chokepoint of every journal write by a mutator: a lost predecessor scope writes nothing.
    this.assertPredecessorAuthority();
    this.invalidateCompletionCleanupWitness(record);
    if (!this.key) throw new Error("recovery: MAC key unavailable");
    const mac = this.computeMac(record);
    const dir = this.runDir(record.runId);
    await ownedRecoveryIO(() => fs.mkdir(dir, { recursive: true, mode: 0o700 }));
    const dst = this.recordPath(record);
    const tmp = `${dst}.${randomUUID()}.tmp`;
    await ownedRecoveryIO(() => fs.writeFile(tmp, JSON.stringify({ ...record, mac }), { mode: 0o600 }));
    // The scope can die during the awaited mkdir/write above: recheck immediately before publishing, and on loss
    // remove the unpublished temp file (best effort) so nothing becomes visible.
    try {
      await ownedRecoveryIO(async () => { this.assertPredecessorAuthority(); await fs.rename(tmp, dst); });
    } catch (error) {
      if (error instanceof PredecessorAuthorityLost) await fs.unlink(tmp).catch(() => undefined);
      throw error;
    }
  }

  /** Standard journal representation with producer-only durability. Failure preserves evidence.
   * The caller owns the journal lock and has durably indexed this immutable ID. */
  private async writeProducerOriginUnlocked(record: RecoveryRecord, check: () => void,
    fresh: () => Promise<void>): Promise<void> {
    this.invalidateCompletionCleanupWitness(record);
    const sync = async (dir: string) => {
      check();
      const handle = await fs.open(dir, constants.O_RDONLY | constants.O_DIRECTORY | constants.O_NOFOLLOW);
      try { check(); await handle.sync(); } finally { await handle.close(); }
    };
    const raw = JSON.stringify({ ...record, mac: this.computeMac(record) });
    // Reserve the complete authenticated representation before opening a temp file.
    M1MaintenanceResources.consumeIfActive("metadataBytes", Buffer.byteLength(raw));
    const dir = path.resolve(this.runDir(record.runId));
    let cursor = path.parse(dir).root;
    // One bounded ancestor walk, no recursive mkdir following symlinks. Each new
    // directory and its parent are synced before any journal file is dispatched.
    const components = dir.slice(cursor.length).split(path.sep).filter(Boolean);
    if (components.length > 128) throw new Error("terminal origin path depth");
    for (const part of components) {
      const parent = cursor;
      cursor = path.join(cursor, part);
      check();
      M1MaintenanceResources.consumeIfActive("adminEntries", 1);
      try {
        const stat = await fs.lstat(cursor);
        if (!stat.isDirectory() || stat.isSymbolicLink()) throw new Error("unsafe terminal origin parent");
      } catch (error) {
        if ((error as NodeJS.ErrnoException).code !== "ENOENT" ||
            (cursor !== path.resolve(this.recoveryRoot) && cursor !== dir)) throw error;
        await fresh(); check();
        await fs.mkdir(cursor, { mode: 0o700 });
        await sync(cursor); await sync(parent);
      }
    }
    await fresh(); check();
    const dst = this.recordPath(record), tmp = dst + "." + randomUUID() + ".tmp";
    const file = await fs.open(tmp, constants.O_WRONLY | constants.O_CREAT | constants.O_EXCL | constants.O_NOFOLLOW, 0o600);
    try {
      check();
      await file.writeFile(raw);
      check(); await file.sync();
    } finally { await file.close(); }
    await fresh(); check();
    await fs.rename(tmp, dst);
    await sync(dir);
    check();
    const result = await this.readRecordResult(dst, true, { signal: MaintenanceBudget.signal()!,
      deadline: Date.now() + M1MaintenanceResources.remainingMsIfActive() }, true);
    if (result.kind !== "ok" || canonicalJson(result.record) !== canonicalJson(record) ||
        this.recordPath(result.record) !== dst) throw new Error("terminal origin readback failed");
    check();
  }

  /** Read + AUTHENTICATE one record; null on a missing/tampered/unparseable/unreadable file. */
  private async readRecord(filePath: string): Promise<RecoveryRecord | null> {
    const res = await this.readRecordResult(filePath);
    return res.kind === "ok" ? res.record : null;
  }

  /**
   * Read + authenticate one record, telling a record that is ABSENT (ENOENT: the only outcome that
   * proves it was removed) from one that is present but could not be read or authenticated (EMFILE,
   * EIO, a MAC mismatch, a malformed file). Only `absent` may drive deletion of the bundle bytes the
   * record named: an unreadable record may still be the only pointer to the sole copy.
   */
  private async readRecordResult(
    filePath: string,
    noFollow = false,
    budget?: { signal: AbortSignal; deadline: number },
    quiet = false,
  ): Promise<{ kind: "ok"; record: RecoveryRecord } | { kind: "absent" } | { kind: "unreadable" }> {
    if (!this.key) return { kind: "unreadable" };
    const savedPass = this.savedEvidenceOnly.getStore();
    this.checkSavedMetadata();
    if (savedPass || M1MaintenanceResources.active()) {
      // Every nested journal reopen uses the same byte cap and no-follow proofs.
      // Infinity selects the bounded reader without creating or renewing a deadline.
      const signals = [savedPass?.signal, budget?.signal, MaintenanceBudget.signal(),
        M1MaintenanceResources.signalIfActive()].filter((s): s is AbortSignal => s !== undefined);
      budget = { signal: AbortSignal.any(signals), deadline: budget?.deadline ?? Infinity };
      noFollow = true;
      quiet = true;
    }
    let raw: string;
    try {
      this.checkJournalMetadata(budget);
      if (noFollow) {
        const file = await fs.open(filePath, constants.O_RDONLY | constants.O_NOFOLLOW | constants.O_NONBLOCK);
        try {
          this.checkJournalMetadata(budget);
          const before = await file.stat({ bigint: true });
          this.checkJournalMetadata(budget);
          if (!before.isFile()) return { kind: "unreadable" };
          if (budget) {
            if (before.size > BigInt(1024 * 1024)) return { kind: "unreadable" };
            if (savedPass && before.size > BigInt(32 * 1024 ** 2 - savedPass.bytes)) {
              savedPass.exhausted = true;
              this.checkSavedMetadata();
            }
            if (quiet) M1MaintenanceResources.checkIfActive();
            const precharged = M1MaintenanceResources.active();
            // Reserve the entire stat bound before allocating or reading; failed/short reads keep it charged.
            if (precharged) M1MaintenanceResources.consumeIfActive("metadataBytes", Number(before.size));
            const bytes = Buffer.alloc(precharged ? Number(before.size) : Math.min(1024 * 1024 + 1,
              savedPass ? 32 * 1024 ** 2 - savedPass.bytes + 1 : Infinity));
            let length = 0;
            while (length < bytes.length) {
              this.checkJournalMetadata(budget);
              const { bytesRead } = await file.read(bytes, length, bytes.length - length, null);
              this.checkSavedMetadata("bytes", bytesRead);
              this.checkJournalMetadata(budget);
              if (!bytesRead) break;
              length += bytesRead;
            }
            if (quiet) M1MaintenanceResources.checkIfActive();
            if (length > 1024 * 1024 || (precharged && BigInt(length) !== before.size)) return { kind: "unreadable" };
            this.checkJournalMetadata(budget);
            const after = await file.stat({ bigint: true });
            this.checkJournalMetadata(budget);
            const named = await fs.lstat(filePath, { bigint: true });
            this.checkJournalMetadata(budget);
            if (before.dev !== named.dev || before.ino !== named.ino || named.isSymbolicLink() ||
                before.size !== after.size || before.size !== named.size ||
                before.mtimeNs !== after.mtimeNs || before.ctimeNs !== after.ctimeNs ||
                before.mtimeNs !== named.mtimeNs || before.ctimeNs !== named.ctimeNs) return { kind: "unreadable" };
            this.checkJournalMetadata(budget);
            raw = bytes.subarray(0, length).toString("utf8");
          } else raw = await file.readFile("utf8");
        } finally { await file.close(); }
      } else {
        raw = await fs.readFile(filePath, "utf8");
      }
      this.checkJournalMetadata(budget);
    } catch (err) { MaintenanceBudget.current()?.check();
      this.checkSavedMetadata();
      return (err as NodeJS.ErrnoException)?.code === "ENOENT" ? { kind: "absent" } : { kind: "unreadable" };
    }
    if (quiet) M1MaintenanceResources.checkIfActive();
    let parsed: unknown;
    try {
      parsed = JSON.parse(raw);
    } catch { MaintenanceBudget.current()?.check();
      if (!quiet) this.log.warn("recovery: unparseable journal record; refusing (needs_action)", { file: filePath });
      return { kind: "unreadable" };
    }
    if (typeof parsed !== "object" || parsed === null) return { kind: "unreadable" };
    const obj = parsed as Record<string, unknown>;
    const mac = obj.mac;
    if (typeof mac !== "string") return { kind: "unreadable" };
    const rest = { ...obj };
    delete rest.mac;
    const record = coerceRecord(rest);
    if (!record) {
      if (!quiet) this.log.warn("recovery: malformed journal record; refusing (needs_action)", { file: filePath });
      return { kind: "unreadable" };
    }
    const expected = this.computeMac(record);
    if (!macEqual(mac, expected)) {
      if (!quiet) this.log.warn("recovery: journal MAC mismatch; refusing tampered record (needs_action)", {
        file: filePath,
        run_id: record.runId,
      });
      return { kind: "unreadable" };
    }
    // Identity consistency is checked only after the normal MAC authentication.
    if (path.basename(filePath) !== record.captureId + ".json" ||
        path.basename(path.dirname(filePath)) !== record.runId) return { kind: "unreadable" };
    this.checkSavedMetadata();
    return { kind: "ok", record };
  }

  /** The authenticated record at `record`'s path, or a {@link RecordGoneError} carrying whether the
   *  file is confirmed absent. */
  private async requireRecord(record: Pick<RecoveryRecord, "runId" | "captureId">): Promise<RecoveryRecord> {
    const res = await this.readRecordResult(this.recordPath(record));
    if (res.kind !== "ok") throw new RecordGoneError(record, res.kind === "absent");
    return res.record;
  }

  private computeMac(record: RecoveryRecord): string {
    // key is guaranteed non-undefined by the enabled/callers guard, but re-check for TS.
    if (!this.key) throw new Error("recovery: MAC key unavailable");
    return createHmac("sha256", this.key).update(canonicalJson(record)).digest("hex");
  }

  /** All authenticated records for a run (skips tampered/unreadable files). */
  private async listRecords(runId: string): Promise<RecoveryRecord[]> {
    if (this.savedEvidenceOnly.getStore() || M1MaintenanceResources.active()) {
      this.checkSavedMetadata();
      const dir = await this.checkedRecordDirectory(runId);
      this.checkSavedMetadata();
      if (!dir) return [];
      const before = await fs.lstat(dir);
      this.checkSavedMetadata();
      const out: RecoveryRecord[] = [];
      for await (const name of this.journalNames(dir)) {
        if (!name.endsWith(".json")) continue;
        const record = await this.readRecord(path.join(dir, name));
        if (record) out.push(record);
      }
      this.checkSavedMetadata();
      const after = await fs.lstat(dir);
      this.checkSavedMetadata();
      if (before.dev !== after.dev || before.ino !== after.ino || before.mtimeMs !== after.mtimeMs ||
          before.ctimeMs !== after.ctimeMs) throw new Error("terminal journal directory changed");
      this.checkSavedMetadata();
      return out;
    }
    let names: string[];
    try {
      names = await fs.readdir(this.runDir(runId));
    } catch { MaintenanceBudget.current()?.check();
      return [];
    }
    const out: RecoveryRecord[] = [];
    for (const name of names) {
      if (!name.endsWith(".json")) continue;
      const record = await this.readRecord(path.join(this.runDir(runId), name));
      if (record) out.push(record);
    }
    return out;
  }

  /**
   * issue #4007 M3 (read-only): this run's authenticated recovery records, or `unknown`. It is the strict
   * {@link checkedRecords} pass: every `.json` entry must authenticate as a record of this run and every other entry
   * must be a bundle of one of them (or this coordinator's own crash-era temp), so an unreadable, foreign or
   * unattributed entry is `unknown`, never an empty or partial list. A run with no directory has no records.
   */
  async readTerminalRecords(runId: string, budget: { signal: AbortSignal; deadline: number }):
    Promise<{ kind: "records"; records: RecoveryRecord[] } | { kind: "unknown" }> {
    try {
      return { kind: "records", records: await this.checkedRecords(runId, budget, true, true) };
    } catch {
      return { kind: "unknown" };
    }
  }

  private async findRecord(
    runId: string,
    predicate: (r: RecoveryRecord) => boolean,
  ): Promise<RecoveryRecord | undefined> {
    const records = await this.listRecords(runId);
    return records.find(predicate);
  }

  /**
   * The guarded post-pin journal write (issue #1995): under the per-run journal lock, re-read
   * the record by path, require it to still authenticate (else {@link RecordGoneError}), apply
   * `mutate` to the CURRENT record (never to an older in-memory copy), and write the result.
   * `mutate` returning undefined writes nothing. Check and rename share the in-process lock
   * cleanup ({@link forgetGeneration} / {@link release}) takes, so a write either lands before
   * the cleanup or refuses the missing record: a removed record is never resurrected, and a
   * newer state (a journaled bundle, `uploaded`) is never overwritten with a stale snapshot.
   * Generalises the restart sweep's #1742 write. Bundling and RPCs stay outside the lock.
   */
  private async writeExistingRecord(
    record: Pick<RecoveryRecord, "runId" | "captureId">,
    mutate: (current: RecoveryRecord) => RecoveryRecord | undefined,
  ): Promise<RecoveryRecord> {
    return this.withJournalLock(record.runId, async () => {
      const current = await this.requireRecord(record);
      const next = mutate(current);
      if (!next) return current;
      await this.writeRecordUnlocked(next);
      return next;
    });
  }

  /**
   * Mark `reason` on the CURRENT journaled record (keeping its bundle facts and server capture
   * id). A record that is gone or fails authentication writes nothing and throws
   * {@link RecordGoneError}; a record the latest journal read shows `uploaded` is never
   * downgraded and surfaces as `uploaded`. `swallow` (the foreground capture) tolerates a
   * journal IO error, as it always has; the record's removal still propagates.
   */
  private async markFailure(
    record: Pick<RecoveryRecord, "runId" | "captureId">,
    reason: string,
    swallow = false,
  ): Promise<RecoveryOutcome> {
    try {
      let alreadyUploaded = false;
      await this.writeExistingRecord(record, (cur) => {
        if (cur.state === "uploaded") {
          alreadyUploaded = true;
          return undefined;
        }
        return { ...cur, state: "needs_action", reason };
      });
      if (alreadyUploaded) return { state: "uploaded", captureId: record.captureId };
      return { state: "needs_action", captureId: record.captureId, reason };
    } catch (err) { MaintenanceBudget.current()?.check();
      this.rethrowPredecessorAuthority(err);
      if (err instanceof RecordGoneError || !swallow) throw err;
      return { state: "needs_action", captureId: record.captureId, reason };
    }
  }

  /** The caller holds this run's journal lock, including for legacy whole-run release. */
  private async removeRunDir(runId: string): Promise<void> {
    let protectedNow = true;
    try {
      protectedNow = await this.terminalRecordProtection?.(runId) ?? false;
    } catch { MaintenanceBudget.current()?.check();
      // An unavailable protection inventory retains unknown files.
    }
    if (protectedNow) {
      await ownedRecoveryIO(() => fs.rmdir(this.runDir(runId))).catch(() => undefined);
      return;
    }
    await ownedRecoveryIO(() => fs.rm(this.runDir(runId), { recursive: true, force: true })).catch(() => undefined);
  }

  /**
   * PRD #1349 M2 (D1) — remove ONLY the released generation's record(s) + their bundle files,
   * leaving every sibling generation's record (and its possibly-last-local-copy bundle) intact.
   * What happens to the run dir afterwards depends on the caller:
   *
   * - `sweep_if_last` (exact-generation {@link release}, the completed-run boundary): when no
   *   authenticated sibling generation remains, the whole run dir is removed RECURSIVELY, sweeping
   *   tampered `.json` records, orphan bundles and `*.tmp` leftovers along with it, unless physical
   *   terminal protection (including an inventory error) requires a non-recursive rmdir instead.
   * - `rmdir_if_empty` ({@link forgetGeneration}, issue #1751 M2 rework N5): runs while the
   *   successor generation is live and may be writing into the same dir concurrently, so the dir
   *   is never removed recursively from a count taken earlier; only a non-recursive rmdir is
   *   attempted, and a non-empty (or already gone) dir is left as is.
   */
  private async removeGenerationRecords(
    runId: string,
    generation: number,
    dirMode: "sweep_if_last" | "rmdir_if_empty",
  ): Promise<void> {
    await this.withJournalLock(runId, () => this.removeGenerationRecordsUnlocked(runId, generation, dirMode));
  }

  /** Generation selection and cleanup run under the same lock as every journal write. */
  private async removeGenerationRecordsUnlocked(
    runId: string,
    generation: number,
    dirMode: "sweep_if_last" | "rmdir_if_empty",
  ): Promise<void> {
    const records = await this.listRecords(runId);
    let remaining = 0;
    for (const record of records) {
      if (record.generation !== generation) {
        remaining++;
        continue;
      }
      await ownedRecoveryIO(() => fs.rm(this.recordPath(record), { force: true })).catch(() => undefined);
      // The bundle lives at the canonical <captureId>.bundle path; remove any distinct
      // journaled bundlePath too, so a released generation never leaks its bytes.
      await ownedRecoveryIO(() => fs.rm(this.bundlePath(record), { force: true })).catch(() => undefined);
      if (record.bundlePath && record.bundlePath !== this.bundlePath(record)) {
        await ownedRecoveryIO(() => fs.rm(record.bundlePath!, { force: true })).catch(() => undefined);
      }
    }
    if (dirMode === "sweep_if_last") {
      if (remaining === 0) await this.removeRunDir(runId);
      return;
    }
    // ENOTEMPTY / ENOENT (and any other failure) leave the dir: never a recursive removal here.
    await ownedRecoveryIO(() => fs.rmdir(this.runDir(runId))).catch(() => undefined);
  }
}

/** A capture, sweep or live step found its record gone (issue #1742) or unreadable (issue #1995).
 *  `absent` is true only when the record file is CONFIRMED missing; when false the file exists but
 *  could not be read or authenticated, and the bundle bytes it names must be kept. */
class RecordGoneError extends Error {
  constructor(
    record: Pick<RecoveryRecord, "runId" | "captureId">,
    readonly absent: boolean = true,
  ) {
    super(
      absent
        ? `recovery record ${record.captureId} of run ${record.runId} was removed`
        : `recovery record ${record.captureId} of run ${record.runId} could not be read or authenticated`,
    );
    this.name = "RecordGoneError";
  }
}

function errText(err: unknown): string {
  return err instanceof Error ? err.message : String(err);
}

async function fileExists(p: string): Promise<boolean> {
  try {
    await fs.access(p);
    return true;
  } catch { MaintenanceBudget.current()?.check();
    return false;
  }
}

/** Constant-time compare of two hex MACs of equal length. */
function macEqual(a: string, b: string): boolean {
  if (a.length !== b.length) return false;
  const ba = Buffer.from(a, "hex");
  const bb = Buffer.from(b, "hex");
  if (ba.length !== bb.length || ba.length === 0) return false;
  return timingSafeEqual(ba, bb);
}

/** A bare-dir name is a plain basename: non-empty, no path separator, not `.`/`..`, no NUL. The
 *  git cache re-checks this before joining it under its private repos root. */
function isSafeBareDirName(name: string): boolean {
  return (
    name.length > 0 &&
    name !== "." &&
    name !== ".." &&
    !name.includes("/") &&
    !name.includes("\\") &&
    !name.includes("\0")
  );
}

/** Order-insensitive snapshot identity; contexts describe original producers, never adoption. */
function snapshotRoots(candidates: OwedCandidate[]): NonNullable<RecoveryRecord["originalRoots"]> {
  return candidates.map(c => ({
    sha: c.sha,
    contexts: structuredClone(c.contexts).sort((a, b) => canonicalJson(a).localeCompare(canonicalJson(b))),
  })).sort((a, b) => a.sha.localeCompare(b.sha));
}

function validInventoryContext(value: unknown, runId: string, barePath?: string): boolean {
  if (!value || typeof value !== "object") return false;
  const c = value as Record<string, unknown>;
  if (c.runId !== runId || typeof c.branch !== "string" || !c.branch ||
      typeof c.barePath !== "string" || !path.isAbsolute(c.barePath) ||
      (barePath !== undefined && c.barePath !== barePath)) return false;
  if (c.origin === "historical") {
    return Object.keys(c).sort().join(",") === "barePath,branch,defaultIdentity,generation,kind,origin,producer,runId" &&
      c.generation === null && c.producer === "unknown" && c.kind === null && c.defaultIdentity === null;
  }
  const expected = c.generation === null
    ? "barePath,branch,defaultIdentity,generation,kind,legacy,runId"
    : "barePath,branch,defaultIdentity,generation,kind,runId";
  if (Object.keys(c).sort().join(",") !== expected ||
      (c.generation === null ? c.legacy !== true : !Number.isSafeInteger(c.generation) || (c.generation as number) <= 0) ||
      c.kind === "eval_holdout" || !RUN_KINDS.includes(c.kind as RunKind)) return false;
  const identity = c.defaultIdentity as Record<string, unknown> | undefined;
  return !!identity && Object.keys(identity).sort().join(",") === "ref,sha" &&
    typeof identity.ref === "string" && identity.ref.startsWith("refs/") &&
    typeof identity.sha === "string" && /^[0-9a-f]{40}$/.test(identity.sha);
}

/** Completion source shape is checked before authenticating the containing record. */
export function validCompletionSource(value: unknown): value is CompletionSource {
  if (!value || typeof value !== "object" || Array.isArray(value)) return false;
  const s = value as CompletionSource;
  const keys = Object.keys(s).sort().join(",");
  if (keys !== "clonePath,context,expectedHead,roots" && keys !== "attemptId,clonePath,context,expectedHead,roots") return false;
  const ctx = s.context;
  return !!ctx && validInventoryContext(ctx, ctx.runId, ctx.barePath) && !("legacy" in ctx) && !("origin" in ctx) &&
    ["issue", "mr_rework", "self_improve"].includes(ctx.kind) &&
    typeof s.clonePath === "string" && path.isAbsolute(s.clonePath) && path.resolve(s.clonePath) === s.clonePath &&
    typeof s.expectedHead === "string" && /^[0-9a-f]{40}$/.test(s.expectedHead) &&
    (s.attemptId === undefined || (typeof s.attemptId === "string" &&
      new RegExp("^[0-9]{8}T[0-9]{6}Z-g" + ctx.generation + "-[0-9a-f]{16}$").test(s.attemptId))) &&
    Array.isArray(s.roots) && s.roots.every(r => r && /^[0-9a-f]{40}$/.test(r.sha) &&
      Array.isArray(r.contexts) && r.contexts.length > 0 &&
      r.contexts.every(c => validInventoryContext(c, ctx.runId, ctx.barePath) &&
        !("legacy" in c) && !("origin" in c) && c.generation === ctx.generation &&
        c.branch === ctx.branch && c.kind === ctx.kind));
}

/**
 * A persisted completion source is either the legacy V1 core (exact V1 key set) or a published V2 source
 * (exact V2 key set, certificate kept verbatim). Anything else, including a V2-looking value that fails the
 * strict V2 decode, refuses the whole record. A parser that predates V2 refuses the record the same way.
 *
 * Rollback protection (issue #3404, pinned by test/fixtures/base-valid-completion-source.ts, a verbatim copy of the
 * pre-#3404 gate, and by the base journal parser fixture): a pre-#3404 coerceRecord returns null for a V2 source,
 * so its listRecords silently skips the record, and a release() that saw no guarded record would remove the run
 * directory. That worker cannot reach release() for such a run: publication installs the completionSourceFence in
 * the bare journal BEFORE rewriting any record, and the old parseRecoveryJournal rejects the fence key, so the old
 * worker's attach of the run's branch (runnerCloneForBranch) fails closed before its completed-run release. The
 * protection therefore rests on the fence staying in the journal for as long as any record is V2. Under
 * authorityRequired, GitCache keeps it there: retireRunnerClone without a matching completionSource.expectedFence
 * (orphan reclaim included), releaseAttemptInPlace, prepareRecoverySuccessor, markStoppedCanonical,
 * retainStoppedAttempt, the stopped-journal heal and the already-retired check all refuse or retain a fenced
 * journal before any effect. The only removals are the certified completion retirement (which verifies the
 * fence it clears), its crash-resume sibling GitCache.clearRetiredCompletionJournal (clone already gone, exact
 * run/path/attempt and the exact durable expected fence, under the bare lock), the guarded operator discard
 * (discardRetained*, which carries its own authority) and detachTerminalRetained. The last copies the journal,
 * fence included, into the protected `uzi-retained.<run>.journal` descriptor before it clears the active key;
 * the captured base parser rejects that descriptor's journal for the unknown fence key (pinned by
 * test/git-completion-fence.test.ts), so a worker built before the fence still refuses it. Detach refuses a
 * journal carrying an active remediation record (#4058). Every other journal
 * rewrite spreads the existing journal and so carries the fence along.
 *
 * Wider boundary (issue #3638): the cooperative memory-park record is a second strict journal key, `memoryPark`.
 * A worker built before it rejects that key the same way, so for a journal carrying one it fails closed on attach,
 * recover AND discard until a supporting worker handles it. That reaches further than the fence above, which only
 * guards a published source; it is an accepted operational consequence (resolve memory-parked runs before rolling
 * back, or accept owner-held retention), and no rollback path strips the field to make it succeed.
 */
function decodePersistedCompletionSource(value: unknown): CompletionSource | CompletionSourceV2 | undefined {
  if (value && typeof value === "object" && !Array.isArray(value) && (value as { version?: unknown }).version !== undefined) {
    try { return decodeCompletionSourceShape(value); } catch { return undefined; }
  }
  return validCompletionSource(value) ? value : undefined;
}

/** The V1 core of a stored source: exactly the legacy key set, whatever version the record carries. */
export function legacyCompletionCore(source: CompletionSource | CompletionSourceV2): CompletionSource {
  return { context: source.context, clonePath: source.clonePath, expectedHead: source.expectedHead, roots: source.roots,
    ...(source.attemptId === undefined ? {} : { attemptId: source.attemptId }) };
}

/** Strict persisted shape. Live identity validation belongs to WorkerClient; MAC binds it at rest. */
function validCompletionReceipt(value: unknown): value is CompletedPublicationReceipt {
  if (!value || typeof value !== "object" || Array.isArray(value)) return false;
  const r = value as Record<string, unknown>;
  const fields = ["hold_id", "run_id", "owner_id", "worker_id", "generation", "final_head", "repo_id",
    "connection_id", "project_id", "forge_type", "base_url", "branch", "mr_iid", "observed_branch_head"];
  if (Object.keys(r).sort().join(",") !== fields.sort().join(",")) return false;
  const uuid = /^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/;
  for (const key of ["hold_id", "run_id", "owner_id", "worker_id", "repo_id", "connection_id"])
    if (typeof r[key] !== "string" || !uuid.test(r[key])) return false;
  for (const key of ["final_head", "observed_branch_head"])
    if (typeof r[key] !== "string" || !/^[0-9a-f]{40}$/.test(r[key])) return false;
  for (const key of ["generation", "project_id", "mr_iid"])
    if (!Number.isSafeInteger(r[key]) || (r[key] as number) <= 0) return false;
  for (const key of ["base_url", "branch"])
    if (typeof r[key] !== "string" || !r[key] || Buffer.byteLength(r[key]) > 2048 || /[\p{Cc}\p{Cf}]/u.test(r[key])) return false;
  return ["gitlab", "forgejo", "github"].includes(r.forge_type as string);
}

/** Validate journal shape; the MAC remains the integrity gate. */
function coerceRecord(obj: Record<string, unknown>): RecoveryRecord | null {
  const str = (v: unknown): v is string => typeof v === "string";
  const num = (v: unknown): v is number => typeof v === "number";
  if (obj.version !== JOURNAL_VERSION) return null;
  if (!str(obj.runId) || !str(obj.captureId) || !str(obj.sourceSha) || !str(obj.kind) || obj.kind === "eval_holdout" || !str(obj.branch)) {
    return null;
  }
  if (!num(obj.createdAt) || !str(obj.state)) return null;
  const state = obj.state;
  if (state !== "pinned" && state !== "bundled" && state !== "uploaded" && state !== "needs_action") {
    return null;
  }
  const prereq = obj.prerequisiteShas;
  if (prereq !== undefined && (!Array.isArray(prereq) || !prereq.every(str))) return null;
  const record: RecoveryRecord = {
    version: JOURNAL_VERSION,
    runId: obj.runId,
    captureId: obj.captureId,
    sourceSha: obj.sourceSha,
    kind: obj.kind as RunKind,
    branch: obj.branch,
    createdAt: obj.createdAt,
    state,
  };
  if (str(obj.attemptedHeadSha)) record.attemptedHeadSha = obj.attemptedHeadSha;
  if (obj.attemptedHeadShas !== undefined) {
    const heads = obj.attemptedHeadShas;
    if (!Array.isArray(heads) || heads.length > MAX_ATTEMPTED_HEADS || !heads.every((h) => str(h) && /^[0-9a-f]{40}$/.test(h))) return null;
    record.attemptedHeadShas = heads as string[];
  }
  if (num(obj.generation)) record.generation = obj.generation;
  if (str(obj.bundlePath)) record.bundlePath = obj.bundlePath;
  if (num(obj.byteSize)) record.byteSize = obj.byteSize;
  if (str(obj.checksum)) record.checksum = obj.checksum;
  if (num(obj.chunkCount)) record.chunkCount = obj.chunkCount;
  if (prereq !== undefined) record.prerequisiteShas = prereq as string[];
  if (typeof obj.selfContained === "boolean") record.selfContained = obj.selfContained;
  if (obj.reserveIdempotencyKey !== undefined) {
    if (!str(obj.reserveIdempotencyKey) || !/^[0-9a-f]{8}-[0-9a-f]{4}-[1-5][0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(obj.reserveIdempotencyKey)) return null;
    record.reserveIdempotencyKey = obj.reserveIdempotencyKey;
  }
  if (str(obj.serverCaptureId)) record.serverCaptureId = obj.serverCaptureId;
  if (str(obj.reason)) record.reason = obj.reason;
  // issue #1742 D4(a): the restart-sweep facts. A wrongly-typed value refuses the record (like
  // any other shape error); an unsafe bareDir is refused HERE, before it can reach a path join.
  if (obj.recoveryPinBareDir !== undefined) {
    if (!str(obj.recoveryPinBareDir) || !isSafeBareDirName(obj.recoveryPinBareDir)) return null;
    record.recoveryPinBareDir = obj.recoveryPinBareDir;
  }
  if (obj.bareDir !== undefined) {
    if (!str(obj.bareDir) || !isSafeBareDirName(obj.bareDir)) return null;
    record.bareDir = obj.bareDir;
  }
  if (obj.defaultBranch !== undefined) {
    if (!str(obj.defaultBranch)) return null;
    record.defaultBranch = obj.defaultBranch;
  }
  if (obj.finalizationPin !== undefined) {
    if (typeof obj.finalizationPin !== "boolean") return null;
    record.finalizationPin = obj.finalizationPin;
  }
  if (obj.inventoryGuarded !== undefined) {
    if (typeof obj.inventoryGuarded !== "boolean" || (obj.inventoryGuarded &&
        (!Number.isSafeInteger(record.generation) || record.generation! <= 0))) return null;
    record.inventoryGuarded = obj.inventoryGuarded;
  }
  if (obj.originalSourceSha !== undefined) {
    if (!str(obj.originalSourceSha) || !/^[0-9a-f]{40}$/.test(obj.originalSourceSha)) return null;
    record.originalSourceSha = obj.originalSourceSha;
  }
  if (obj.inventoryCurrentSha !== undefined) {
    if (!str(obj.inventoryCurrentSha) || !/^[0-9a-f]{40}$/.test(obj.inventoryCurrentSha)) return null;
    record.inventoryCurrentSha = obj.inventoryCurrentSha;
  }
  if (obj.coverageDigest !== undefined) {
    if (!record.inventoryGuarded || !str(obj.coverageDigest) || !/^[0-9a-f]{64}$/.test(obj.coverageDigest)) return null;
    const roots = obj.originalRoots;
    const ctx = obj.coverageContext as PositiveOwedCandidateContext | undefined;
    if (!record.inventoryCurrentSha || !record.originalSourceSha ||
        !Array.isArray(roots) || !roots.every(r => r && typeof r === "object" &&
        typeof r.sha === "string" && /^[0-9a-f]{40}$/.test(r.sha) &&
        Array.isArray(r.contexts) && r.contexts.length > 0 &&
        r.contexts.every((c: unknown) => validInventoryContext(c, record.runId, ctx?.barePath)))) return null;
    if (!ctx || !validInventoryContext(ctx, record.runId) || ctx.runId !== record.runId || ctx.generation !== record.generation ||
        ctx.branch !== record.branch || ctx.kind !== record.kind || !ctx.defaultIdentity ||
        !/^[0-9a-f]{40}$/.test(ctx.defaultIdentity.sha) || typeof ctx.defaultIdentity.ref !== "string" ||
        typeof ctx.barePath !== "string" || !path.isAbsolute(ctx.barePath) ||
        path.basename(ctx.barePath) !== record.bareDir || "legacy" in ctx || "origin" in ctx) return null;
    record.originalRoots = roots;
    record.coverageContext = ctx;
    record.coverageDigest = obj.coverageDigest;

  }
  if (obj.heldCreateUncertain !== undefined) {
    if (typeof obj.heldCreateUncertain !== "boolean") return null;
    record.heldCreateUncertain = obj.heldCreateUncertain;
  }
  if (obj.heldPolicy !== undefined) {
    if (!record.inventoryGuarded || !validFrozenHeldPolicy(obj.heldPolicy, record)) return null;
    record.heldPolicy = obj.heldPolicy;
  }
  if (obj.exactHoldBinding !== undefined) {
    const binding = obj.exactHoldBinding as RecoveryRecord["exactHoldBinding"];
    if (!record.inventoryGuarded || !binding || !HELD_PUBLICATION_ID_RE.test(binding.holdId) ||
        !HELD_PUBLICATION_ID_RE.test(binding.repoId)) return null;
    record.exactHoldBinding = binding;
  }
  if (obj.holdSettlement !== undefined) {
    const settled = obj.holdSettlement as RecoveryExactHold;
    if (!record.exactHoldBinding || !settled ||
        settled.run_id !== record.runId || settled.generation !== record.generation ||
        settled.hold_id !== record.exactHoldBinding.holdId || settled.repo_id !== record.exactHoldBinding.repoId ||
        settled.inventory_guarded !== true || !["released", "discarded"].includes(settled.state)) return null;
    record.holdSettlement = settled;
  }
  if (obj.archiveRefusal !== undefined) {
    if (obj.archiveRefusal !== "oversize" && obj.archiveRefusal !== "quota") return null;
    record.archiveRefusal = obj.archiveRefusal;
  }
  if (obj.finalRequest !== undefined) {
    const req = obj.finalRequest as RecoveryRecord["finalRequest"];
    if (!record.coverageDigest || !req || !req.disposition ||
        req.disposition.coverage_digest !== record.coverageDigest ||
        !["archive", "settled", "held_publication"].includes(req.disposition.kind)) return null;
    // Issue #2545: a held FINAL names the forge publication and the frozen source; it never carries
    // an archive capture id and needs no bundle, so only these facts authenticate it.
    if (req.disposition.kind === "held_publication" &&
        (typeof req.disposition.publication_id !== "string" || !HELD_PUBLICATION_ID_RE.test(req.disposition.publication_id) ||
         req.disposition.source_sha !== record.sourceSha || req.disposition.capture_id !== undefined ||
         req.evidence !== undefined)) return null;
    if (req.disposition.kind === "archive" &&
        (req.disposition.capture_id !== record.serverCaptureId || req.disposition.source_sha !== record.sourceSha)) return null;
    if (req.disposition.kind === "settled" && (record.originalRoots?.length !== 0 ||
        record.coverageDigest !== "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" ||
        !["publication", "forge_no_output"].includes(req.evidence ?? "") ||
        req.disposition.capture_id !== undefined || req.disposition.source_sha !== undefined)) return null;
    record.finalRequest = req;
  }
  if (obj.completionSource !== undefined) {
    const source = decodePersistedCompletionSource(obj.completionSource);
    if (!source) return null;
    if (!record.inventoryGuarded || source.context.runId !== record.runId ||
        source.context.generation !== record.generation || source.context.branch !== record.branch ||
        source.context.kind !== record.kind) return null;
    record.completionSource = source;
  }
  if (obj.completionReceipt !== undefined) {
    if (!validCompletionReceipt(obj.completionReceipt)) return null;
    const receipt = obj.completionReceipt;
    if (!record.inventoryGuarded || receipt.run_id !== record.runId || receipt.generation !== record.generation ||
        receipt.branch !== record.branch || !["issue", "mr_rework", "self_improve"].includes(record.kind)) return null;
    record.completionReceipt = receipt;
  }
  if (obj.finalAcknowledged !== undefined) {
    if (typeof obj.finalAcknowledged !== "boolean" || !record.finalRequest) return null;
    record.finalAcknowledged = obj.finalAcknowledged;
  }
  return record;
}
