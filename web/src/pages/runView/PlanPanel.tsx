import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import { canonicalValue, changedMilestones } from "../../lib/milestoneReset";
import { MilestoneResetDetails } from "./MilestoneResetDetails";
import { SemanticPlan } from "./SemanticPlan";
import { isSemanticGate, type SemanticGateApproval } from "../../lib/semanticGate";
import { diffLines } from "diff";
import { LineDiff } from "../../components/LineDiff";
import {
  api,
  type AgentSelectionInput,
  type MilestoneResetOptions,
  type Repo,
  type Run,
  type RunMessage,
  type Worker,
} from "../../lib/api";
import { errorMessage } from "../../lib/apiError";
import { setTokenBody } from "../../lib/credentialOverride";
import { useSeededCredential } from "../../lib/useSeededCredential";
import { stripUnsafeChars } from "../../lib/safeText";
import { CapabilitySources } from "./CapabilitySources";
import { effectiveWorkerCaps } from "../../lib/workerCaps";
import { CAPABILITY_VOCABULARY } from "../../lib/capabilityVocabulary";
import { AgentPicker, gateDefaultSource, selectionLabel, type OwnTemplate } from "../../components/AgentPicker";
import { PlanCrossCheck } from "../../components/PlanCrossCheck";
import { Markdown } from "../../components/Markdown";
import { TokenPicker } from "../../components/TokenPicker";
import { Alert, Badge, Button, Field, Spinner, Textarea, cx } from "../../components/ui";

// The server enforces the real revision cap; 3 is only the display default for the
// "revision N of MAX" counter (PRD #41 Decision 9).
const MAX_REVISION_ROUNDS = 3;

// Issue #3391: the Docker-allowlist gap, worded for the viewer. Verbatim copies of
// reasonRepoNotDockerAllowedAdmin / reasonRepoNotDockerAllowedMember in
// api/internal/workersvc/health.go, so the gate and the queued-run health text agree. Display
// only: nothing here reads a run's health_reason, so no legacy wording is kept (issue #4423).
const DOCKER_ALLOWLIST_ADMIN =
  "this repo isn't on the Docker worker repo allowlist, so your Docker workers can't run it; add it under Admin → Workers → Docker worker repo allowlist";
const DOCKER_ALLOWLIST_MEMBER =
  "this repo isn't on the Docker worker repo allowlist, so your Docker workers can't run it; ask an admin to add it under Admin → Workers → Docker worker repo allowlist";

// PlanRevision is the panel's derived view of the revision history (PRD #41 Decision
// 9): all of it comes from the run's feed messages, never a separate fetch.
export interface PlanRevision {
  // versions = number of `plan` messages so far (v1, v2, …).
  versions: number;
  // rounds = number of human `plan_feedback` rounds — the "revision N of MAX" counter.
  rounds: number;
  // revising = the LATEST of {`plan`, `plan_revising`} by seq is a `plan_revising`
  // frame, i.e. the planner is reworking and the gate is parked (not open).
  revising: boolean;
  // latestFeedback = the newest human `plan_feedback` text (the user's bubble).
  latestFeedback: string | null;
  // priorPlans = the plan_md of every SUPERSEDED plan version (all but the latest),
  // oldest-first — the collapsed history accordion once a v2+ is re-gated.
  priorPlans: string[];
}

// derivePlanRevision folds the feed into the panel's revision state. Exported for a
// direct unit test of the derivation (the component test drives the UI on top of it).
export function derivePlanRevision(messages: RunMessage[]): PlanRevision {
  const plans = messages.filter((m) => m.kind === "plan");
  const feedbacks = messages.filter(
    (m) => m.kind === "plan_feedback" && (m.payload as { automatic?: unknown } | null)?.automatic !== true,
  );

  // The gate's live state is the latest of {plan, plan_revising} BY SEQ — a newer
  // `plan` (re-gated) beats an earlier `plan_revising`, and vice-versa.
  let latestGating: RunMessage | undefined;
  for (const m of messages) {
    if (m.kind !== "plan" && m.kind !== "plan_revising") continue;
    if (!latestGating || m.seq > latestGating.seq) latestGating = m;
  }

  let latestFeedback: string | null = null;
  let latestFeedbackSeq = -Infinity;
  for (const m of feedbacks) {
    const fb = (m.payload as { feedback?: string } | null)?.feedback;
    if (typeof fb === "string" && m.seq > latestFeedbackSeq) {
      latestFeedback = fb;
      latestFeedbackSeq = m.seq;
    }
  }

  const priorPlans = plans
    .slice(0, Math.max(0, plans.length - 1))
    .map((m) => (m.payload as { plan_md?: unknown } | null)?.plan_md ?? "")
    .filter((s): s is string => typeof s === "string" && s.trim() !== "");

  return {
    versions: plans.length,
    rounds: feedbacks.length,
    revising: latestGating?.kind === "plan_revising",
    latestFeedback,
    priorPlans,
  };
}

// Only the immediately preceding plan can be the base, with feedback strictly
// between it and the target. Invalid payloads never become empty comparisons.
export function derivePlanDiffBase(messages: RunMessage[], targetSeq?: number): {
  base: { text: string; seq: number; version: number };
  target: { text: string; seq: number; version: number };
} | null {
  const sorted = [...messages].sort((a, b) => a.seq - b.seq);
  const plans = sorted.filter((m) => m.kind === "plan");
  const index = targetSeq === undefined
    ? plans.length - 1
    : plans.findIndex((m) => m.seq === targetSeq);
  if (index < 1) return null;
  const target = plans[index];
  const base = plans[index - 1];
  const baseText = (base.payload as { plan_md?: unknown } | null)?.plan_md;
  const targetText = (target.payload as { plan_md?: unknown } | null)?.plan_md;
  if (typeof baseText !== "string" || typeof targetText !== "string") return null;
  if (!sorted.some((m) => m.kind === "plan_feedback" && base.seq < m.seq && m.seq < target.seq)) return null;
  return {
    base: { text: baseText, seq: base.seq, version: index },
    target: { text: targetText, seq: target.seq, version: index + 1 },
  };
}

function PlanChanges({ comparison }: {
  comparison: NonNullable<ReturnType<typeof derivePlanDiffBase>>;
}) {
  const [open, setOpen] = useState(false);
  const { base, target } = comparison;
  const tooLarge = new TextEncoder().encode(base.text).length > 200 * 1024 ||
    new TextEncoder().encode(target.text).length > 200 * 1024;
  const stripEnding = (s: string) => s.replace(/[\r\n]+$/, "");
  const identical = stripEnding(base.text) === stripEnding(target.text);
  const parts = useMemo(() => {
    if (tooLarge) return [];
    const normalize = (s: string) => {
      const text = s.replace(/[\r\n]+$/, "");
      return text === "" ? "" : text + "\n";
    };
    return diffLines(normalize(base.text), normalize(target.text));
  }, [base.text, target.text, tooLarge]);
  const added = parts.reduce((n, p) => n + (p.added ? p.count ?? 0 : 0), 0);
  const removed = parts.reduce((n, p) => n + (p.removed ? p.count ?? 0 : 0), 0);
  return (
    <div className="space-y-2">
      {identical && <p role="alert" className="text-warn">
        This revision is identical to v{base.version}. Your requested changes were not applied.
      </p>}
      {tooLarge ? <p>Plan too large to compare</p> : <>
        <Button variant="secondary" size="sm" aria-expanded={open} onClick={() => setOpen(!open)}>
          Show changes since v{base.version}
        </Button>
        {open && <div className="overflow-auto whitespace-pre-wrap font-mono text-xs">
          <p>+{added} / -{removed} lines</p>
          <LineDiff parts={parts} tone="revision" addedLabel="Added line" removedLabel="Removed line" />
        </div>}
      </>}
    </div>
  );
}

// VersionChip is the mono v1/v2 badge in the panel head. Info-toned in the revising
// (parked) state, warn-toned at an open gate — matching the panel's own tone.
function VersionChip({ label, parked }: { label: string; parked?: boolean }) {
  return (
    <span
      className={cx(
        "inline-flex items-center rounded-md border px-1.5 py-px font-mono text-[11px] font-semibold",
        parked ? "border-info/40 bg-info/[0.12] text-info" : "border-warn/40 bg-warn/[0.12] text-warn",
      )}
    >
      {label}
    </span>
  );
}

// RevisionThread renders the user's steering bubble (PRD #41). The feedback is
// UNTRUSTED, so it goes through the hardened <Markdown> — never a raw sink. `working`
// appends the info-toned "planner is reworking" spinner line (the parked state).
function RevisionThread({ feedback, working = false }: { feedback: string | null; working?: boolean }) {
  if (!feedback && !working) return null;
  return (
    <div className="space-y-2.5">
      <span className="text-[11px] font-semibold uppercase tracking-wider text-faint">Revision thread</span>
      {feedback && (
        <div className="ml-auto max-w-[85%] rounded-lg border border-brand/30 bg-brand/[0.12] px-3 py-2 text-sm">
          <span className="mb-1 block text-[11px] font-semibold text-brand">You requested</span>
          <Markdown content={feedback} />
        </div>
      )}
      {working && (
        <div className="flex items-center gap-2 text-sm italic text-muted">
          <Spinner /> planner is reworking the plan…
        </div>
      )}
    </div>
  );
}

// PLAN_EXPIRED_MESSAGE words a verdict refused with 409 plan_expired (issue #5068): the
// approval window ran out, the run was cancelled, and the decision changed nothing.
export const PLAN_EXPIRED_MESSAGE =
  "The plan approval expired and the run was cancelled; your decision was not applied.";

// GateMismatch is one 409 gate_revision_mismatch refusal (PRD #1795 D5): the run's revision
// when the server refused (`current`) and the revision the verdict named (`expected`, absent
// when none was sent).
export type GateMismatch = { current: number; expected?: number };

// gateMismatchMessage words a refusal from the numbers alone, claiming nothing they do not
// support. `atGate` is whether the run, as last read, is still awaiting approval (the panel's
// own notice) or has left the gate (RunView's page-level notice once the panel unmounts).
//   - left the gate: the read status says so; the decision was not applied.
//   - current == expected: the write lost a race at the same revision (re-presented, or left
//     and not yet visible). The run may still be at that gate, so: re-check and retry.
//   - current 0: the run shows no revisioned gate, so there is no revision to name.
//   - otherwise: the run now shows another revision, which is the one to review.
export function gateMismatchMessage(m: GateMismatch, atGate: boolean): string {
  if (!atGate) return "Your plan decision was not applied: the run is no longer waiting for plan approval.";
  if (m.current > 0 && m.current !== m.expected) {
    return `Your decision was not applied: the run now shows plan revision ${m.current}. Review it and decide again.`;
  }
  if (m.current > 0) {
    return `Your decision on plan revision ${m.current} was not applied because the gate changed while it was being sent. Check the plan and try again.`;
  }
  return "Your decision was not applied because the plan gate changed. Check the plan and try again.";
}

// PlanPanel: the run's one human decision point — visually the loudest thing on
// the page while it is pending. Grows the PRD #37 agent picker: the user chooses
// the subagent roster (repo agents when detected, else their templates) with the
// approve verdict; the choice is submitted as a structured selection on approve.
// PRD #41 adds the third gate action (Request changes → revise_plan), the revising
// parked state, the version chip, and the collapsed history of superseded plans.
export function PlanPanel({
  run,
  messages = [],
  workers = [],
  busy,
  canSteer = true,
  onApprove,
  onResetApprove,
  onReject,
  onRequestChanges,
  onCancel,
  revisionMismatch = null,
  repo,
  isAdmin = false,
  onRepoRequiredCapabilities,
}: {
  run: Run;
  // Issue #3391: the run's repo (list-endpoint DTO), so the readiness block can offer to
  // require an inferred capability on the repo and name a Docker-allowlist gap. Absent =
  // render exactly as before (repo not loaded yet, or a repo-less run).
  repo?: Repo;
  // The viewer's admin flag; picks the allowlist wording (an admin can fix it, a member asks one).
  isAdmin?: boolean;
  // Called after the repo's capability hint was saved, with the saved list, so the caller
  // can keep its copy of the repo current.
  onRepoRequiredCapabilities?: (repoId: string, caps: string[]) => void;
  // The run's feed, used to derive the version chip / round counter / revising state
  // (PRD #41 Decision 9). Optional so a caller/test that only exercises the base gate
  // can omit it — the derivation degrades to v1 / revision 0 of 3.
  messages?: RunMessage[];
  // PRD #84 M4 4d: the fleet, so the readiness summary can look up the run's assigned
  // worker (run.worker_id) and decide which required capabilities it satisfies. Optional
  // + defaulted to [] so a base-gate-only caller/test need not wire it — an empty list
  // simply renders every required capability as unmet (the honest fail-closed reading).
  workers?: Worker[];
  busy: boolean;
  // False for a NON-OWNER viewer. PRE-EXISTING and unrelated to PRD #88: POST /inputs is
  // user-scoped, so a non-owner admin — who can legitimately OPEN this owner-or-admin run
  // view — got an Approve button that 404s. useRunStream states the rule ("never a broken
  // Send that 404s") and SteerQueueCard already obeyed it; this panel never did. Fixed
  // alongside the question composer because fixing only the newer one would have left the
  // identical hole one panel over. Defaults true so an owner is never gated by an absent
  // prop, and it hides the ACTIONS only — the plan body stays readable, which is the whole
  // reason a non-owner admin opens this page.
  canSteer?: boolean;
  // PRD #84 M4 4d: onApprove takes an optional overrideCapabilities flag — the "run without
  // the capability" false-positive correction. The normal Approve button omits it (undefined
  // ≡ false); the readiness block's override button passes true.
  // PRD #1795 D5: every verdict callback also receives the plan-gate revision it is bound
  // to (expectedGateRevision) as its LAST argument, but only when the run carries one — a run
  // with no gate_revision keeps the exact pre-#1795 arg count (1 for approve/reject/revise, 2
  // for the capability override), so an ungated caller sees no change.
  onApprove: (
    selection: AgentSelectionInput,
    overrideCapabilities?: boolean,
    expectedGateRevision?: number,
    semanticApproval?: SemanticGateApproval,
  ) => void;
  onResetApprove?: (selection: AgentSelectionInput, overrideCapabilities: boolean,
    expectedGateRevision: number, reset: MilestoneResetOptions) => Promise<boolean>;
  onReject: (reason: string, expectedGateRevision?: number) => void;
  // Request-changes (PRD #41) and the revising-state Cancel-run affordance. Optional
  // with a no-op default so a base-gate-only caller need not wire them.
  // PRD #1795: a caller may return a promise resolving true once the revise was accepted;
  // the panel then closes and resets the composer (see the revision-start reset below).
  onRequestChanges?: (feedback: string, expectedGateRevision?: number) => void | Promise<boolean>;
  onCancel?: () => void;
  // PRD #1795 D5: set by the caller when a verdict was refused with 409
  // gate_revision_mismatch. `current` is the run's revision at refusal and `expected` the
  // revision the verdict named (absent when none was sent). A NEW object per refusal, so a
  // second refusal at the same revision still re-arms the panel. The panel shows the notice.
  // An open composer KEEPS the revision it was frozen on: `current` is never used as a
  // submission revision, because the caller's refetch may not have landed (it waits a bounded
  // time, then releases `busy`), and binding to a plan the owner has not seen is the failure
  // this guards against. The owner re-binds explicitly, to the plan on screen, from inside the
  // composer (or cancels and reopens it). With no composer open the freeze is released, so the
  // next action binds to the displayed run at its click.
  revisionMismatch?: GateMismatch | null;
}) {
  const [rejecting, setRejecting] = useState(false);
  const [requesting, setRequesting] = useState(false);
  const [reason, setReason] = useState("");
  const [feedback, setFeedback] = useState("");

  // PRD #1795 D5: the revision a verdict is bound to is read from the SAME run object whose
  // plan_md this panel renders, and frozen the moment an action starts: at the approve click
  // (before doApprove's credential await), and when the reject or request-changes composer
  // opens. A refetch that lands while the owner is still typing may re-present a newer plan;
  // the frozen value keeps the verdict bound to the plan the owner opened the composer on, so
  // the server refuses it (409) instead of applying it to a plan they have not read.
  // null = nothing frozen (bind to the displayed run at click time).
  const [frozenRevision, setFrozenRevision] = useState<{ rev: number | undefined } | null>(null);
  const freezeRevision = useCallback(() => setFrozenRevision({ rev: run.gate_revision }), [run.gate_revision]);
  const boundRevision = frozenRevision ? frozenRevision.rev : run.gate_revision;
  // A refusal leaves an OPEN composer frozen where it was: a retry still names the revision the
  // owner opened it on and is refused again, never re-pointed at the revision the server
  // reported (a plan the page may not be showing yet). Re-binding is the owner's explicit act,
  // via the "Decide on the displayed plan" button the composer shows once the displayed revision
  // differs from its frozen one (restartComposerRevision below). With no composer open the
  // freeze is released: the next action starts fresh from the displayed run. The composer-open
  // flag is read through a ref so only a NEW refusal fires this, not every open/close.
  const composerOpenRef = useRef(false);
  composerOpenRef.current = rejecting || requesting;
  useEffect(() => {
    if (!revisionMismatch) return;
    if (!composerOpenRef.current) setFrozenRevision(null);
  }, [revisionMismatch]);
  // The displayed revision an open composer can be re-bound to, when it differs from the one the
  // composer is frozen on; undefined when there is nothing to offer (no freeze, no revision on
  // either side, or they match). The button binds to the DISPLAYED run via freezeRevision, and
  // leaves the draft text alone.
  const restartComposerRevision =
    frozenRevision?.rev !== undefined && run.gate_revision !== undefined && frozenRevision.rev !== run.gate_revision
      ? run.gate_revision
      : undefined;
  const restartComposer =
    restartComposerRevision !== undefined ? (
      <div className="flex flex-wrap items-center gap-2">
        <span className="text-[11px] text-faint">
          This draft is for plan revision {frozenRevision?.rev}; the plan shown is revision {restartComposerRevision}.
          Sent as is, it will not be applied; switch it to the plan shown to decide on that one.
        </span>
        <Button variant="secondary" size="sm" disabled={busy} onClick={freezeRevision}>
          {`Decide on the displayed plan (revision ${restartComposerRevision})`}
        </Button>
      </div>
    ) : null;

  const rev = useMemo(() => derivePlanRevision(messages), [messages]);
  const diffBase = useMemo(() => derivePlanDiffBase(messages), [messages]);
  const displayedComparison = diffBase?.target.text === run.plan_md ? diffBase : null;

  // A revision round that has started ends the request-changes composer: the feedback was
  // accepted, the plan it was written against is gone, and the next plan is a new decision.
  // Without this the composer survived the revising state (the panel stays mounted while the
  // run stays awaiting_approval) and reopened on plan N+1 still frozen at N, so every second
  // round was refused. closeRequestComposer also runs on a send the caller reports accepted,
  // for a feed that never delivers the plan_revising frame.
  // The reset is the request-changes composer's alone: an open REJECT composer keeps the
  // revision it was opened on through a revising round (a revise from another surface), so a
  // rejection typed against plan N is refused (409) instead of applied to plan N+1. The
  // reject flag is read through a ref so opening or closing it does not fire this effect.
  const closeRequestComposer = useCallback(() => {
    setRequesting(false);
    setFeedback("");
    setFrozenRevision(null);
  }, []);
  const rejectingRef = useRef(false);
  rejectingRef.current = rejecting;
  useEffect(() => {
    if (rev.revising && !rejectingRef.current) closeRequestComposer();
  }, [rev.revising, closeRequestComposer]);
  const sendRevise = async () => {
    const accepted =
      boundRevision !== undefined ? onRequestChanges?.(feedback, boundRevision) : onRequestChanges?.(feedback);
    if ((await accepted) === true) closeRequestComposer();
  };

  const repoAgents = useMemo(() => run.repo_agents ?? [], [run.repo_agents]);
  const repoDetected = repoAgents.length > 0;

  // The "My agent templates" card is sourced from the run's own_agents — the
  // server's allocation-resolved roster (what the worker actually runs for
  // source="own"), with the lead already stripped. Reading it off the run (instead
  // of a separate listAgentTemplates fetch of the broader VISIBLE set) is the
  // M4-fix: a chip can never name a template the approve validator rejects, and the
  // count is exact for owners with a disabled/shadowed template. own_agents carries
  // no scope, so the "custom" badge is not shown here.
  const ownTemplates = useMemo<OwnTemplate[]>(
    () => (run.own_agents ?? []).map((a) => ({ name: a.name, description: a.description, custom: false })),
    [run.own_agents],
  );

  // The picker reports the live selection here; the approve button submits it. The
  // default (gateDefaultSource, no exclusions) is what the picker emits
  // on mount, so approving without touching anything sends the right thing.
  const [selection, setSelection] = useState<AgentSelectionInput>({
    source: gateDefaultSource(run.agent_source_requested, repoDetected),
    exclusions: [],
  });
  const onSelectionChange = useCallback((s: AgentSelectionInput) => setSelection(s), []);

  // PRD #1247 M7: the token the IMPLEMENTATION phase runs on, chosen at the gate. Seeded
  // from the run's stored override (a pinned label→id resolved once the token list loads,
  // touched-ref guarded) so the picker shows the run's CURRENT choice, not a misleading
  // "inherit". On approve, a TOUCHED picker always sends the switch-body contract via
  // api.setRunCredential BEFORE the approve submits — including an explicit Inherit, which
  // clears the run's override back to the worker binding (setTokenBody). An UNTOUCHED picker
  // sends nothing (a no-op that PRESERVES the create-time override). The credential call
  // stays HERE (not folded into onApprove's args) so the existing onApprove contract — and
  // its tests — are untouched.
  // Fix 2 (M4a review): a Codex run (D5) has no Anthropic token to seed/set — gate the
  // seed-and-fetch on the run's ACTUAL harness alongside canSteer, not canSteer alone.
  const changed = changedMilestones(run);
  // Only absence preserves the structural path; explicit null/undefined is malformed.
  const hasSemantic = Object.prototype.hasOwnProperty.call(run, "semantic_gate");
  const semantic = hasSemantic && isSemanticGate(run.semantic_gate) ? run.semantic_gate : null;
  const semanticBlocked = hasSemantic && (!semantic || changed ||
    !Number.isSafeInteger(run.gate_revision) || (run.gate_revision ?? 0) <= 0);
  const resetReady = Array.isArray(run.milestones_candidate) && typeof run.reset_state_digest === "string" && run.reset_state_digest.length > 0 &&
    Number.isSafeInteger(run.gate_revision) && (run.gate_revision ?? 0) > 0 &&
    (run.completion_revision === null || (Number.isSafeInteger(run.completion_revision) && (run.completion_revision ?? 0) > 0));
  // One snapshot binds definitions, effects, selection and authorization before any await.
  const binding = canonicalValue({
    id: run.id, status: run.status, gate: run.gate_revision, digest: run.reset_state_digest,
    semantic: run.semantic_gate,
    revision: run.completion_revision, plan: run.plan_md, frozen: run.milestones,
    proposed: run.milestones_candidate, completed: run.milestones_completed,
    progress: run.milestones_in_progress, agents: run.milestones_agents,
    scope: run.scope_ceiling, stop: run.stop_kind, stopReason: run.stop_reason,
    accepted: run.completion_accepted, deferred: run.completion_deferred,
    selection, canSteer, revising: rev.revising, agentSource: run.agent_source, exclusions: run.agent_exclusions,
  });
  const latestApprovalState = useRef({ id: run.id, changed, canSteer });
  latestApprovalState.current = { id: run.id, changed, canSteer };
  const latestBinding = useRef(binding);
  latestBinding.current = binding;
  const [resetDraft, setResetDraft] = useState<{
    binding: string; run: Run; selection: AgentSelectionInput; override: boolean;
  } | null>(null);
  const [resetReason, setResetReason] = useState("");
  const [resetAck, setResetAck] = useState(false);
  const [resetNotice, setResetNotice] = useState("");
  const clearReset = useCallback(() => {
    setResetDraft(null); setResetReason(""); setResetAck(false);
  }, []);
  useEffect(() => {
    if (resetDraft && resetDraft.binding !== binding) {
      clearReset();
      setResetNotice("The displayed plan or reset effects changed. Review them again before confirming.");
    }
  }, [binding, resetDraft, clearReset]);
  const gateTokenPickerVisible = canSteer && run.harness !== "codex";
  const {
    selection: credential,
    onSelectionChange: onCredentialChange,
    tokens: credentialTokens,
    touched: credentialTouched,
  } = useSeededCredential(run.credential_override, { enabled: gateTokenPickerVisible });
  const [credentialError, setCredentialError] = useState("");
  // A synchronous in-flight guard for the approve sequence. doApprove awaits
  // api.setRunCredential BEFORE onApprove, and RunView's `busy` only rises once
  // onApprove -> act runs, so without this guard a second click during that await
  // double-submits the credential set and the approval. The ref blocks re-entry
  // synchronously (before any re-render); `submitting` disables the approve buttons.
  const submittingRef = useRef(false);
  const [submitting, setSubmitting] = useState(false);
  const doApprove = useCallback(
    async (withOverride: boolean) => {
      if (!canSteer || busy || submittingRef.current || run.status !== "awaiting_approval" || semanticBlocked) return;
      if (changed) {
        clearReset();
        setResetNotice("");
        if (!resetReady || !onResetApprove) {
          setResetNotice("Reset metadata is unavailable. Refresh and review this plan before approving.");
          return;
        }
        setResetDraft({ binding, run: structuredClone(run), selection: structuredClone(selection), override: withOverride });
        return;
      }
      const ordinaryRunId = run.id;
      // The revision on screen at the click. This callback closes over the render the owner
      // clicked, so a refetch during the credential await below cannot change it; reading it
      // here, before the await, keeps that true should this ever move to a latest-run ref.
      const expectedRevision = run.gate_revision;
      const semanticApproval = semantic ? structuredClone(semantic.approval) : undefined;
      submittingRef.current = true;
      setSubmitting(true);
      setCredentialError("");
      try {
        // Only (re)set the token when the user CHANGED the gate picker: leaving the seeded
        // choice untouched keeps the run's create-time override (sending nothing is a no-op
        // that preserves it). A TOUCHED picker always sends the switch-body contract — even
        // an explicit Inherit, which clears the run's override back to the worker binding
        // (setTokenBody sends {mode:"inherit"} rather than omitting it, unlike a create body).
        if (credentialTouched) {
          try {
            await api.setRunCredential(run.id, setTokenBody(credential));
          } catch (e) {
            // Do not approve if setting the token failed — the run would otherwise
            // implement on the wrong credential. Surface the error at the gate.
            setCredentialError(errorMessage(e, "Could not set the token for this run"));
            return;
          }
        }
        // A credential operation started on an ordinary plan must never authorize a reset.
        if (latestApprovalState.current.id !== ordinaryRunId || latestApprovalState.current.changed || !latestApprovalState.current.canSteer) {
          setCredentialError("The displayed plan changed. Review it again before approving.");
          return;
        }
        // Preserve the exact onApprove arg-count contract (1 arg for the plain approve,
        // 2 for the capability override) so RunView's `act` wrapper and the panel tests
        // see no change.
        if (semanticApproval !== undefined) onApprove(selection, withOverride || undefined, expectedRevision, semanticApproval);
        else if (expectedRevision !== undefined) onApprove(selection, withOverride || undefined, expectedRevision);
        else if (withOverride) onApprove(selection, true);
        else onApprove(selection);
      } finally {
        // Clear the guard. On the happy path onApprove has already flipped RunView's
        // `busy` (batched with this update), so the buttons stay disabled; on the
        // credential-error return, re-enable them so the user can retry.
        submittingRef.current = false;
        setSubmitting(false);
      }
    },
    [credential, credentialTouched, run, onApprove, selection, canSteer, busy, changed, resetReady, onResetApprove, clearReset, binding, semantic, semanticBlocked],
  );

  const confirmReset = async () => {
    const draft = resetDraft;
    if (hasSemantic || !draft || draft.binding !== latestBinding.current || !canSteer || busy || submittingRef.current ||
      !resetAck || !resetReason.trim() || !onResetApprove) return;
    submittingRef.current = true;
    setSubmitting(true);
    try {
      const accepted = await onResetApprove(draft.selection, draft.override, draft.run.gate_revision!, {
        reconciliation: { mode: "reset", reason: resetReason.trim(), expected_completion_revision: draft.run.completion_revision! },
        expected_reset_state_digest: draft.run.reset_state_digest!,
      });
      if (latestBinding.current === draft.binding && !accepted) {
        setResetNotice("Reset was refused. Review the refreshed run and open a new confirmation; approval was not retried.");
      }
    } catch {
      if (latestBinding.current === draft.binding) setResetNotice("Reset was refused. Review the run and open a new confirmation.");
    } finally {
      clearReset();
      submittingRef.current = false;
      setSubmitting(false);
    }
  };

  const activeRoster = selection.source === "repo" ? repoAgents.map((a) => a.name) : ownTemplates.map((t) => t.name);
  const activeCount = activeRoster.length - selection.exclusions.length;
  const approveLabel =
    activeRoster.length > 0 ? `Approve plan · ${selectionLabel(selection.source, activeCount)}` : "Approve plan";

  // PRD #84 M4 4d: the pre-run readiness summary. Requirements are inferred/hinted
  // server-side and surfaced RAW on the run (run.required_*); "met" means the run's ASSIGNED
  // worker (run.worker_id) advertises the capability. required_tools never block (they are
  // provisioned at run time); size_class is advisory. An empty workers list (fetch not yet
  // in, or a non-owner with no read) renders every required cap as unmet — the honest
  // fail-closed reading, matching the 409 the approve gate would return.
  const requiredCaps = useMemo(() => run.required_capabilities ?? [], [run.required_capabilities]);
  const requiredTools = useMemo(() => run.required_tools ?? [], [run.required_tools]);
  const sizeClass = run.size_class ?? "";
  const workerCaps = useMemo(() => {
    const w = run.worker_id ? workers.find((x) => x.id === run.worker_id) : undefined;
    // Fold docker_enabled in exactly as the server does, via the shared effectiveWorkerCaps
    // (web mirror of fn_effective_worker_caps / capability.EffectiveWorkerCaps, single source
    // since #512 M5: capabilities ∪ {docker if docker_enabled}).
    return effectiveWorkerCaps(w?.capabilities, w?.docker === true);
  }, [run.worker_id, workers]);
  const unmetCaps = useMemo(() => requiredCaps.filter((c) => !workerCaps.has(c)), [requiredCaps, workerCaps]);
  // Issue #3391: capabilities the plan needs that the repo's static hint lacks. Only the
  // vocabulary is offered (the server filters anything else out). capsOverride holds the saved
  // list for the repo it was saved on, because the caller's repo copy may not refresh.
  const [capsOverride, setCapsOverride] = useState<{ repoId: string; caps: string[] } | null>(null);
  const [requiring, setRequiring] = useState(false);
  const [requireError, setRequireError] = useState<{ repoId: string; message: string } | null>(null);
  const repoCaps = repo ? (capsOverride?.repoId === repo.id ? capsOverride.caps : repo.required_capabilities ?? []) : [];
  const missingRepoCaps = repo
    ? requiredCaps.filter((c) => (CAPABILITY_VOCABULARY as readonly string[]).includes(c) && !repoCaps.includes(c))
    : [];
  // Adds to the repo hint only; never touches the run or the approval.
  const requireOnRepo = async () => {
    if (!repo) return;
    const id = repo.id;
    const next = [...repoCaps, ...missingRepoCaps];
    setRequiring(true);
    setRequireError(null);
    try {
      const { repo: updated } = await api.setRepoRequiredCapabilities(id, next);
      const caps = updated?.required_capabilities ?? next;
      setCapsOverride({ repoId: id, caps });
      onRepoRequiredCapabilities?.(id, caps);
    } catch (err) {
      setRequireError({ repoId: id, message: errorMessage(err, "Update failed") });
    } finally {
      setRequiring(false);
    }
  };
  // Whether to render the readiness panel at all. size_class is DELIBERATELY excluded: the
  // agent's detectToolchain always emits a non-empty size_class (s/m/l), so including it here
  // made the panel render for EVERY plan gate. size is advisory-only, so it never justifies the
  // panel on its own — it is shown as a minor detail INSIDE the panel when a capability or tool
  // already opened it, and simply not shown when nothing else was inferred. A block is a subset
  // of requiredCaps, so "a capability, a tool, or a block" reduces to caps-or-tools here.
  const hasRequirements = requiredCaps.length > 0 || requiredTools.length > 0 || (run.capability_provenance?.capabilities.length ?? 0) > 0;

  // The rounds counter is always shown at the head; MAX is the display default (the
  // server owns the real cap).
  const roundsLabel = `revision ${rev.rounds} of ${MAX_REVISION_ROUNDS}`;

  // Revising (parked) state: the planner is reworking after a request-changes. The
  // panel goes info-toned, swaps the gate for the revision thread + a Cancel-run
  // affordance, and shows a v(N)→v(N+1) chip (the next version has not landed yet).
  if (rev.revising) {
    return (
      <div className="overflow-hidden rounded-xl border border-info/40 bg-info/5">
        <div className="flex flex-wrap items-center justify-between gap-3 border-b border-info/25 bg-info/[0.08] px-4 py-3">
          <div>
            <h2 className="flex items-center gap-2 text-sm font-semibold text-info">
              Revising the plan
              <VersionChip parked label={`v${rev.versions} → v${rev.versions + 1}`} />
            </h2>
            <p className="text-xs text-muted">
              Your feedback was sent to the planning session. The updated plan will return here for approval.
            </p>
          </div>
          <div className="flex items-center gap-2">
            <span className="text-[11px] text-faint">{roundsLabel}</span>
            {canSteer && (
              <Button variant="danger" disabled={busy} onClick={() => onCancel?.()}>
                Cancel run
              </Button>
            )}
          </div>
        </div>
        <div className="p-4">
          <PlanCrossCheck run={run} presentation="inset" />
          <RevisionThread feedback={rev.latestFeedback} working />
        </div>
      </div>
    );
  }

  // Open gate. A v2+ re-gate reads "Updated plan…" and shows the superseded history.
  const revised = rev.versions > 1;
  const currentVersion = Math.max(rev.versions, 1);
  const disclosing = rejecting || requesting || !!resetDraft;

  return (
    <div className="overflow-hidden rounded-xl border border-warn/50 bg-warn/5">
      <div className="flex flex-wrap items-center justify-between gap-3 border-b border-warn/30 bg-warn/10 px-4 py-3">
        <div>
          <h2 className="flex items-center gap-2 text-sm font-semibold text-warn">
            {/* The HEADING is conditional on canSteer for the same reason the subtitle
                below is. Leaving it unconditional put "Plan awaiting your approval"
                directly above "Only they can approve or reject it" for a non-owner —
                a card contradicting itself on adjacent lines. QuestionPanel's non-owner
                branch changes both, and this is the older panel's half of that fix. */}
            {!canSteer
              ? revised
                ? "Updated plan awaiting the owner's approval"
                : "Plan awaiting the owner's approval"
              : revised
                ? "Updated plan awaiting your approval"
                : "Plan awaiting your approval"}
            <VersionChip label={`v${currentVersion}`} />
          </h2>
          <p className="text-xs text-muted">
            {!canSteer
              ? "The run is parked until its owner decides. Only they can approve or reject it."
              : requesting
                ? "Describe what should change; the other actions return if you cancel."
                : "The run is parked until you decide. Agent choice locks in on approval."}
          </p>
        </div>
        <div className="flex items-center gap-2">
          <span className="text-[11px] text-faint">{roundsLabel}</span>
          {canSteer && !disclosing && (
            <div className="flex flex-wrap gap-2">
              <Button disabled={busy || submitting || semanticBlocked} onClick={() => void doApprove(false)}>
                {approveLabel}
              </Button>
              <Button
                variant="secondary"
                disabled={busy}
                onClick={() => {
                  freezeRevision();
                  setRequesting(true);
                }}
              >
                Request changes
              </Button>
              <Button
                variant="danger"
                disabled={busy}
                onClick={() => {
                  freezeRevision();
                  setRejecting(true);
                }}
              >
                Reject
              </Button>
            </div>
          )}
        </div>
      </div>
      <div className="space-y-4 p-4">
        {hasSemantic && (semantic
          ? <SemanticPlan gate={semantic} />
          : <Alert message="Semantic plan data is unavailable or malformed. Approval is blocked. Refresh and review the candidate." />)}
        {hasSemantic && changed && <Alert message="Semantic plan reset is unsupported. Request a plan revision; ordinary reset cannot approve this candidate." />}
        {hasSemantic && semantic && !changed && semanticBlocked && <Alert message="The semantic gate revision is unavailable. Refresh before approving." />}
        <PlanCrossCheck run={run} presentation="inset" />
        {changed && !resetDraft && <MilestoneResetDetails run={run} />}
        {resetNotice && <Alert message={resetNotice} />}
        {canSteer && !hasSemantic && resetDraft && resetDraft.binding === binding && (
          <section role="region" aria-label="Confirm milestone reset" className="space-y-3 rounded-lg border border-warn p-3">
            <h3 className="font-semibold">Reset progress and approve plan</h3>
            <MilestoneResetDetails run={resetDraft.run} />
            {resetDraft.override && <p>This approval also overrides missing capabilities.</p>}
            <Field label="Reason for reset" htmlFor="reset-reason">
              <Textarea id="reset-reason" value={resetReason} disabled={busy || submitting}
                onChange={(e) => setResetReason(e.target.value)} />
            </Field>
            <label className="flex items-start gap-2 text-sm">
              <input type="checkbox" checked={resetAck} disabled={busy || submitting}
                onChange={(e) => setResetAck(e.target.checked)} />
              I acknowledge that reset clears progress and agents, scope ceiling and stop decisions,
              accepted and deferred criteria, and invalidates permits. Old decisions remain audited.
            </label>
            <div className="flex flex-wrap gap-2">
              <Button disabled={busy || submitting || !resetAck || !resetReason.trim()}
                onClick={() => void confirmReset()}>Reset progress and approve plan</Button>
              <Button variant="secondary" disabled={busy || submitting} onClick={clearReset}>Cancel reset</Button>
            </div>
          </section>
        )}
        {/* PRD #1795 D5: the verdict was refused (409 gate_revision_mismatch) and nothing
            was applied. The run is refetched by the caller; the notice says only what the
            reported revisions support. */}
        {revisionMismatch && <Alert tone="info" message={gateMismatchMessage(revisionMismatch, true)} />}

        {/* The picker exists to shape the approve verdict, so it is an action surface:
            shown only to someone who can approve. The locked-in roster is a separate,
            read-only card (AgentRosterSummary) once the run is past the gate. */}
        {canSteer && (
          <AgentPicker repoAgents={repoAgents} ownTemplates={ownTemplates} requested={run.agent_source_requested} onChange={onSelectionChange} />
        )}

        {/* PRD #1247 M7: the gate token picker — the natural sibling of the agent picker.
            Choose the Anthropic token the implementation phase runs on. Seeded from the
            run's stored override so it shows the CURRENT choice (a pinned label→id resolved
            once the list loads); a run with no override seeds to inherit. Owner-gated like
            the AgentPicker, and (Fix 2, M4a review) hidden for a Codex run — a Codex run has
            no Anthropic token to choose; the control would be noise and using it would 422. */}
        {gateTokenPickerVisible && (
          <Field label="Anthropic token" htmlFor="plan-gate-token">
            <TokenPicker
              id="plan-gate-token"
              label="Anthropic token for the implementation phase"
              className="h-9 max-w-xs text-sm"
              value={credential}
              onChange={onCredentialChange}
              tokens={credentialTokens}
              disabled={busy || submitting || changed}
            />
            <p className="mt-1 text-[11px] text-faint">
              {changed ? "Credential changes are separate from reset approval. Reset sends no credential changes." : run.credential_override
                ? "The implementation phase runs on this token. Leaving the current choice keeps this run’s override."
                : "The implementation phase runs on this token. Inherit keeps the worker’s current binding."}
            </p>
          </Field>
        )}
        {credentialError && <Alert message={credentialError} />}

        {/* PRD #122: the PRE-APPROVAL candidate milestones, shown ONLY at the plan gate,
            beside the plan body. Rendered as PLAIN JSX (never <Markdown>): a candidate
            title is agent/repo-authored untrusted text, and this is an approval dialog —
            the exact place an attacker-authored title must not become a clickable link
            (same rule as the repo-agent descriptions in the picker above). Nothing renders
            when the list is null/empty. */}
        {run.milestones_candidate && run.milestones_candidate.length > 0 && (
          <div className="rounded-lg border border-edge bg-surface/60 p-3">
            <p className="mb-2 text-[11px] font-semibold uppercase tracking-wider text-faint">Proposed milestones</p>
            <ol className="list-decimal space-y-1 pl-5 text-sm text-fg">
              {run.milestones_candidate.map((m) => (
                <li key={m.id} className="min-w-0">
                  {stripUnsafeChars(m.title)}
                </li>
              ))}
            </ol>
          </div>
        )}

        {/* PRD #84 M4 4d: the pre-run readiness summary — the run's inferred/hinted
            requirements checked against the assigned worker, shown between the candidate
            milestones and the plan body. Renders NOTHING when no CAPABILITY or TOOL was
            required or observed; ignored inference is informational. Size alone
            does not open it (see hasRequirements).
            Capability/tool names are a server-Filter-ed vocabulary, but rendered through
            stripUnsafeChars anyway (defense-in-depth, matching the candidate milestones above) —
            this is an approval dialog. */}
        {hasRequirements && (
          <div className="rounded-lg border border-edge bg-surface/60 p-3">
            <p className="mb-2 text-[11px] font-semibold uppercase tracking-wider text-faint">Run requirements</p>
            <CapabilitySources provenance={run.capability_provenance} />

            {requiredCaps.length > 0 && (
              <div className="mb-2">
                <div className="flex flex-wrap items-center gap-1.5">
                  {requiredCaps.map((cap) => {
                    const unmet = !workerCaps.has(cap);
                    return (
                      <Badge
                        key={cap}
                        tone={unmet ? "warning" : "ok"}
                        title={
                          unmet
                            ? `The assigned worker does not advertise "${stripUnsafeChars(cap)}" — this plan cannot run here until one that does claims it, or you run without it.`
                            : `The assigned worker advertises "${stripUnsafeChars(cap)}".`
                        }
                      >
                        {unmet ? "⚠ " : "✓ "}
                        {stripUnsafeChars(cap)}
                      </Badge>
                    );
                  })}
                </div>
                {unmetCaps.length > 0 && (
                  <p className="mt-1.5 text-xs text-warn">
                    Provision or start a worker with:{" "}
                    <span className="font-medium">{unmetCaps.map((c) => stripUnsafeChars(c)).join(", ")}</span>, or run
                    without it.
                  </p>
                )}
                {repo && missingRepoCaps.length > 0 && canSteer && (
                  <div className="mt-1.5 flex flex-wrap items-center gap-2">
                    <p className="text-xs text-muted">
                      This repo doesn't require{" "}
                      <span className="font-medium">{missingRepoCaps.map((c) => stripUnsafeChars(c)).join(", ")}</span>, so
                      later runs on it may land on a worker without it.
                    </p>
                    <Button variant="secondary" size="sm" disabled={requiring} onClick={() => void requireOnRepo()}>
                      Require on repo
                    </Button>
                  </div>
                )}
                {repo && requireError?.repoId === repo.id && (
                  <p role="alert" className="mt-1.5 text-xs text-danger">{requireError.message}</p>
                )}
                {repo && requiredCaps.includes("docker") && repo.docker_allowlisted === false && (
                  <p className="mt-1.5 text-xs text-warn">{isAdmin ? DOCKER_ALLOWLIST_ADMIN : DOCKER_ALLOWLIST_MEMBER}</p>
                )}
              </div>
            )}

            {requiredTools.length > 0 && (
              <div className="mb-2 flex flex-wrap items-center gap-1.5">
                {requiredTools.map((tool) => (
                  <Badge key={tool} tone="neutral" title={`Toolchain provisioned at run time: ${tool}`}>
                    {stripUnsafeChars(tool)}
                  </Badge>
                ))}
                <span className="text-[11px] text-faint">will be provisioned</span>
              </div>
            )}

            {sizeClass !== "" && (
              <span className="inline-flex items-center rounded-md border border-edge bg-raised/50 px-1.5 py-px text-[11px] font-medium text-muted">
                {`size: ${stripUnsafeChars(sizeClass)}`}
              </span>
            )}

            {/* The false-positive override (PRD #84 M4 4c/4d, Decision 12): when a required
                capability is unmet AND the viewer can steer, offer a distinct SECONDARY
                approve that clears the inferred requirements server-side ("run without it").
                Visually separated from the header's primary Approve so it never reads as the
                default path. */}
            {unmetCaps.length > 0 && canSteer && (
              <div className="mt-2.5 border-t border-edge/60 pt-2.5">
                <Button variant="secondary" size="sm" disabled={busy || submitting || !!resetDraft || semanticBlocked} onClick={() => void doApprove(true)}>
                  Run without {unmetCaps.map((c) => stripUnsafeChars(c)).join(", ")}
                </Button>
                <p className="mt-1 text-[11px] text-faint">
                  Approves the plan and drops the inferred capability requirement, in case the inference is a false
                  positive. The runtime guardrail still refuses the capability&rsquo;s use on a worker that lacks it.
                </p>
              </div>
            )}
          </div>
        )}

        {run.plan_md ? (
          <div className="max-h-96 overflow-auto rounded-lg border border-edge bg-surface p-3">
            <Markdown content={run.plan_md} />
          </div>
        ) : (
          <p className="text-sm text-faint">The agent has not attached a plan body.</p>
        )}

        {displayedComparison && <PlanChanges
          key={JSON.stringify([displayedComparison.target.seq, displayedComparison.target.text])}
          comparison={displayedComparison}
        />}

        {/* PRD #212: the git-status porcelain lines the plan turn wrote to the worktree,
            surfaced at the gate so the approving human sees writes that would otherwise be
            swept into the first implement commit unseen. Renders ONLY when non-empty (a
            clean plan turn and any pre-#212 run both show nothing). Each line is UNTRUSTED
            repo-controlled text — rendered as escaped plain JSX through stripUnsafeChars,
            NEVER <Markdown> and never into an href/URL sink (issue #124 hardening). One
            element may be a synthetic non-porcelain truncation marker (`… (+K more)`) that
            has no status code, so lines are printed verbatim, not parsed. */}
        {run.plan_changed_files && run.plan_changed_files.length > 0 && (
          <div className="rounded-lg border border-edge bg-surface p-3">
            <p className="mb-1 text-[11px] font-semibold uppercase tracking-wider text-faint">
              Files changed during planning
            </p>
            <p className="mb-2 text-xs text-faint">
              The planning turn wrote these changes to the worktree; they would be swept into the first commit if you
              approve.
            </p>
            <ul className="space-y-0.5 font-mono text-xs text-fg">
              {run.plan_changed_files.map((line, i) => (
                <li key={i} className="min-w-0 whitespace-pre-wrap break-all">
                  {stripUnsafeChars(line)}
                </li>
              ))}
            </ul>
          </div>
        )}

        {/* Request-changes composer: disclosed only after selecting the action, the
            same pattern as the reject-with-reason disclosure. "Send & revise" submits
            revise_plan; Cancel restores the header actions. */}
        {requesting && (
          <div className="space-y-2">
            <Textarea
              rows={3}
              placeholder="What should change? (sent to the planning session; the plan returns here for approval)"
              value={feedback}
              onChange={(e) => setFeedback(e.target.value)}
            />
            {restartComposer}
            <div className="flex flex-wrap items-center justify-between gap-2">
              <span className="text-[11px] text-faint">
                Feedback goes to the planning session; the agent revises and the plan returns here for approval.{" "}
                {MAX_REVISION_ROUNDS} revision rounds max.
              </span>
              <div className="flex gap-2">
                <Button
                  variant="ghost"
                  disabled={busy}
                  onClick={() => {
                    setRequesting(false);
                    setFrozenRevision(null);
                  }}
                >
                  Cancel
                </Button>
                <Button disabled={busy || feedback.trim() === ""} onClick={() => void sendRevise()}>
                  Send &amp; revise
                </Button>
              </div>
            </div>
          </div>
        )}

        {/* Reject-with-reason disclosure (unchanged semantics). */}
        {rejecting && (
          <div className="space-y-2">
            <Textarea
              rows={3}
              placeholder="What should change? (sent back to the agent as the next turn)"
              value={reason}
              onChange={(e) => setReason(e.target.value)}
            />
            {restartComposer}
            <div className="flex gap-2">
              <Button
                variant="danger"
                disabled={busy}
                onClick={() => (boundRevision !== undefined ? onReject(reason, boundRevision) : onReject(reason))}
              >
                Send rejection
              </Button>
              <Button
                variant="ghost"
                disabled={busy}
                onClick={() => {
                  setRejecting(false);
                  setFrozenRevision(null);
                }}
              >
                Cancel
              </Button>
            </div>
          </div>
        )}

        {/* After a revision the user's steering bubble stays visible above the gate. */}
        {revised && !disclosing && <RevisionThread feedback={rev.latestFeedback} />}

        {/* Collapsed history of superseded plan versions (v1, …) once a v2+ is gated. */}
        {rev.priorPlans.length > 0 && !disclosing && (
          <details className="rounded-lg border border-edge bg-surface/50">
            <summary className="cursor-pointer px-3 py-2 text-xs text-muted">
              {rev.priorPlans.length === 1
                ? "Plan v1 · superseded"
                : `${rev.priorPlans.length} superseded plan versions`}
            </summary>
            <div className="space-y-3 border-t border-edge p-3">
              {rev.priorPlans.map((md, i) => (
                <div key={i} className="border-l-2 border-edge-strong pl-3 text-xs text-muted">
                  <div className="mb-1 font-semibold text-faint">Plan v{i + 1}</div>
                  <Markdown content={md} />
                </div>
              ))}
            </div>
          </details>
        )}
      </div>
    </div>
  );
}

// SeededPlanPanel (PRD #209 M5): a seeded run receives its plan from the user at
// create time and never enters awaiting_approval, so PlanPanel — the approval UI —
// never renders and run.plan_md would otherwise be UNREACHABLE on the run page. This
// read-only collapsible surfaces the seeded plan in any state (queued through
// terminal). It is deliberately NOT the gate: it carries no approve/reject/revise
// actions and does not read the feed, so it cannot be confused with the approval UI
// and does not touch the awaiting_approval path (Success Criterion 2 / anti-regression).
//
// The plan is UNTRUSTED input (user-authored, D5) but is size-capped and secret-scrubbed
// server-side at create time; it renders through the same hardened <Markdown> the gate
// uses for plan_md, never a raw HTML sink. Defaults OPEN: the whole point of the
// milestone is that this content was unreachable, so hiding it behind a click would
// re-hide it; the inner max-h scroll keeps a long plan from dominating the page.
export function SeededPlanPanel({ run }: { run: Run }) {
  // Belt-and-braces: a seeded run always carries a non-empty plan_md (M1 rejects an
  // empty/whitespace plan with a 422 at create time), but render nothing rather than an
  // empty box if a caller ever passes a run without one.
  if (!run.plan_md) return null;
  return (
    <details open className="overflow-hidden rounded-xl border border-edge bg-raised/40">
      <summary className="cursor-pointer px-4 py-3 text-sm font-semibold text-fg">
        Seeded plan
        <span className="ml-2 text-xs font-normal text-faint">
          you supplied this plan when starting the run — it is implemented without an approval gate
        </span>
      </summary>
      <div className="border-t border-edge p-4">
        <div className="max-h-96 overflow-auto rounded-lg border border-edge bg-surface p-3">
          <Markdown content={run.plan_md} />
        </div>
      </div>
    </details>
  );
}
