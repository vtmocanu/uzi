// ScheduleModal — the create/edit modal for scheduled runs (PRD #241 M5, mock §2).
//
// One modal serves both timing modes (Once / Recurring) and all four user targets
// (Issue / Label sweep / Prompt / CI repair); the two segmented pickers swap the fields below
// them. A live "Next fires" preview calls POST /api/schedules/preview (debounced)
// so it always matches server truth. The cron STRING is canonical (Decision 6):
// presets translate to it, editing the raw cron flips the preset to "Custom", and
// only the cron string is ever sent — never a preset label.

import { normalizeCIArtifacts } from "../lib/ciArtifacts";
import { useCallback, useEffect, useMemo, useRef, useState } from "react";
import {
  api,
  type CatalogEntry,
  type Harness,
  type Repo,
  type Schedule,
  type ScheduleInput,
  type ScheduleTarget,
  type ScheduleTiming,
  type SecretMeta,
} from "../lib/api";
import { capacityCadence } from "../lib/scheduleCapacity";
import { CI_WATCH_APPROVE_NOTE, CI_WATCH_TARGET_NAME } from "../lib/scheduleList";
import { errorMessage } from "../lib/apiError";
import {
  scheduleCredentialPatch,
  selectionFromOverride,
  type CredentialSelection,
} from "../lib/credentialOverride";
import {
  bothHarnessesUsable,
  effectiveHarnessIsCodex,
  scheduleHarnessPatch,
  selectionFromHarness,
  type HarnessSelection,
} from "../lib/harnessSelection";
import { hasAnthropicToken, isCodexUsable } from "../lib/hasToken";
import { TokenPicker } from "./TokenPicker";
import { HarnessPicker } from "./HarnessPicker";
import {
  harnessInheritLabel,
  modelDefaultLabel,
  mrReworkInheritLabel,
  type ExecutionLabelInput,
} from "../lib/scheduleExecutionLabels";
import { useAuth } from "../auth/AuthContext";
import {
  Alert,
  Badge,
  Button,
  Field,
  Input,
  Select,
  Textarea,
  Toggle,
  cx,
} from "./ui";
import { SweepLabelWarn } from "./SweepLabelWarn";
import { RepoMultiSelect } from "./RepoMultiSelect";
import { useDemoMode } from "../lib/demoMode";
import { maskRepoPath } from "../lib/demoMask";
import { LockIcon } from "./icons";
import { XIcon, TrashIcon, CopyIcon } from "./icons";
import { ModelSelect } from "./ModelSelect";
import { SchedulePreviewPanel } from "./SchedulePreview";
import type { StartPreviewProvider } from "../lib/apiTypes";
import { schedulePreviewRequest, scheduleProviderLabel } from "../lib/schedulePreview";
import { supportsScheduleProvider } from "../lib/scheduleProvider";
import { useSchedulePreview } from "../lib/useSchedulePreview";
import { providerOptionLabel } from "../lib/providerOptionLabel";
import { modelFieldWarning } from "../lib/agentTemplates";
import { trimProductText } from "../lib/productText";
import { browserTimezone } from "../lib/timezone";
import {
  cronFromPreset,
  DEFAULT_PRESET_STATE,
  hhmm,
  humanizeCron,
  parseHHMM,
  presetFromCron,
  PRESET_OPTIONS,
  MINUTE_INTERVALS,
  type CronPreset,
  type PresetState,
} from "../lib/schedulePresets";

// PinnedIssue locks the modal to one issue (the issue-view "Schedule…" entry,
// mock §3): the target is forced to "issue" and the repo/issue are not editable.
export interface PinnedIssue {
  repoId: string;
  repoPath: string;
  issueIid: number;
}

const TARGET_OPTIONS: { value: ScheduleTarget; title: string; desc: string }[] = [
  { value: "issue", title: "Issue", desc: "Pin one issue" },
  { value: "sweep", title: "Label sweep", desc: "Issues matching a label" },
  { value: "prompt", title: "Prompt", desc: "No issue → opens an MR" },
  { value: "ci_watch", title: "CI repair", desc: "Fix failed default-branch CI" },
];

// The server's bounds on a ci_watch workflow list (PRD #2865, normalizeCIWorkflows):
// at most 20 entries, each 1..200 UTF-8 bytes after trimming, unique, no control chars.
const MAX_CI_WORKFLOWS = 20;
const MAX_CI_WORKFLOW_BYTES = 200;

// parseCIWorkflows reads the one-per-line workflow textarea into the request list
// (trimmed, blank lines dropped) plus the first rule it breaks, "" when it is valid.
// An empty list is valid: it watches every workflow in the listed window.
function parseCIWorkflows(text: string): { workflows: string[]; error: string } {
  const workflows = text
    .split("\n")
    .map((line) => line.trim())
    .filter((line) => line !== "");
  let error = "";
  if (workflows.length > MAX_CI_WORKFLOWS) {
    error = `Watch at most ${MAX_CI_WORKFLOWS} workflows.`;
  } else if (workflows.some((w) => new TextEncoder().encode(w).length > MAX_CI_WORKFLOW_BYTES)) {
    error = `Each workflow name must be at most ${MAX_CI_WORKFLOW_BYTES} bytes.`;
  } else if (workflows.some((w) => /\p{Cc}/u.test(w))) {
    error = "Workflow names can't contain control characters.";
  } else if (new Set(workflows).size !== workflows.length) {
    error = "Each workflow can be listed only once.";
  }
  return { workflows, error };
}

const TIMING_OPTIONS: { value: ScheduleTiming; title: string; desc: string }[] = [
  { value: "once", title: "Once", desc: "A single future moment" },
  { value: "recurring", title: "Recurring", desc: "On a repeating cadence" },
];

const COMMON_TIMEZONES = ["UTC", "Europe/Bucharest", "America/New_York", "Europe/London"];

// toLocalInput / fromLocalInput bridge an ISO instant and a <input type="datetime-local">
// value (which is a wall-clock string with no zone). We treat the picker as the
// browser's local zone, which is the least-surprising default for a once schedule.
function toLocalInput(iso: string | null): string {
  if (!iso) return "";
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return "";
  const p = (n: number) => n.toString().padStart(2, "0");
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
}

function fromLocalInput(v: string): string | null {
  if (!v) return null;
  const d = new Date(v);
  if (Number.isNaN(d.getTime())) return null;
  return d.toISOString();
}

// SegmentedControl is the radio-group picker the mock uses for Target and Timing.
function SegmentedControl<T extends string>({
  label,
  value,
  onChange,
  options,
  disabled = false,
}: {
  label: string;
  value: T;
  onChange: (v: T) => void;
  options: { value: T; title: string; desc: string }[];
  disabled?: boolean;
}) {
  return (
    <div className="space-y-2" role="radiogroup" aria-label={label}>
      <span className="text-xs font-semibold uppercase tracking-wide text-muted">{label}</span>
      <div className="grid grid-cols-2 gap-1.5 sm:grid-flow-col sm:grid-cols-none sm:auto-cols-fr">
        {options.map((o) => {
          const on = o.value === value;
          return (
            <button
              key={o.value}
              type="button"
              role="radio"
              aria-checked={on}
              disabled={disabled}
              onClick={() => onChange(o.value)}
              className={cx(
                "rounded-lg border px-3 py-2.5 text-left transition-colors disabled:cursor-not-allowed disabled:opacity-60",
                on ? "border-brand bg-brand/10" : "border-edge bg-raised hover:border-edge-strong",
              )}
            >
              <span className="flex items-center gap-2 text-[13px] font-semibold text-fg">
                <span
                  aria-hidden="true"
                  className={cx(
                    "h-3 w-3 shrink-0 rounded-full border-2",
                    on ? "border-brand bg-brand" : "border-edge-strong",
                  )}
                />
                {o.title}
              </span>
              <span className="mt-1 block pl-5 text-[11px] text-faint">{o.desc}</span>
            </button>
          );
        })}
      </div>
    </div>
  );
}

export function ScheduleModal({
  pinned,
  editing,
  onClose,
  onSaved,
  onCloneToEdit,
}: {
  // When set, the modal is pre-pinned to this issue (issue-view entry, mock §3).
  pinned?: PinnedIssue;
  // When set, the modal edits an existing schedule instead of creating one.
  editing?: Schedule;
  onClose: () => void;
  // Called after a successful create/update/delete so the caller can refresh.
  onSaved: () => void;
  // When editing a catalog default (PRD #589): the "Clone to edit" affordance, which
  // hands the read-only default off to the caller to clone into an editable user row.
  onCloneToEdit?: (s: Schedule) => void;
}) {
  const { uziLabel } = useAuth();
  const demo = useDemoMode();
  const isEdit = !!editing;
  // A catalog default (PRD #589) is catalog-owned: its target/prompt/labels/guidance are
  // read-only (shown as the baked, sealed values) and the cadence, model, run flags, and
  // override_subagent_model (issue #691) are editable. To get the full editable set
  // (including target/prompt/labels/guidance), the owner clones it to a user row (origin='user').
  const isDefault = editing?.origin === "default";

  const [repos, setRepos] = useState<Repo[]>([]);
  // Edit mode targets exactly one repo (the repoint select, PRD #344); this is that repo.
  const [repoId, setRepoId] = useState<string>(
    editing?.repo_id ?? pinned?.repoId ?? "",
  );
  // Create mode targets N repos (PRD #636 Decision 6): a multi-select whose fan-out makes
  // one independent schedule per repo. Seeded from a pinned repo when the modal is pinned
  // to an issue (the picker is hidden then); otherwise seeded to the first repo on load.
  const [selectedRepoIds, setSelectedRepoIds] = useState<string[]>(
    pinned?.repoId ? [pinned.repoId] : [],
  );

  const [target, setTarget] = useState<ScheduleTarget>(editing?.target ?? "issue");
  const savedProvider = editing?.provider ?? null;
  const [provider, setProvider] = useState(savedProvider);
  const [pickedProvider, setPickedProvider] = useState<StartPreviewProvider>();
  const providerSupported = supportsScheduleProvider(target);
  const providerPatch = providerSupported && provider !== savedProvider ? provider : undefined;
  const mustClearProviderFirst = !providerSupported && savedProvider !== null;
  const [issueIid, setIssueIid] = useState<string>(
    editing?.issue_iid != null
      ? String(editing.issue_iid)
      : pinned
        ? String(pinned.issueIid)
        : "",
  );
  const [labels, setLabels] = useState<string[]>(editing?.labels ?? []);
  const [labelInput, setLabelInput] = useState("");
  const [prompt, setPrompt] = useState(editing?.prompt ?? "");

  const [timing, setTiming] = useState<ScheduleTiming>(editing?.timing ?? "recurring");

  // Cadence: the canonical cron string plus the preset sub-state derived from it.
  const initialCron = editing?.timing === "recurring" ? editing.cron_expr : cronFromPreset(DEFAULT_PRESET_STATE);
  const [cron, setCron] = useState<string>(initialCron || cronFromPreset(DEFAULT_PRESET_STATE));
  const [presetState, setPresetState] = useState<PresetState>(
    presetFromCron(initialCron || cronFromPreset(DEFAULT_PRESET_STATE)),
  );

  const initialRunAtLocal = toLocalInput(editing?.run_at ?? null);
  const [runAtLocal, setRunAtLocal] = useState(initialRunAtLocal);
  // The minute-resolution picker cannot represent seconds in the stored instant.
  const keepRunAt = editing?.timing === "once" && runAtLocal === initialRunAtLocal;
  const runAtISO = keepRunAt ? editing.run_at : fromLocalInput(runAtLocal);
  const [timezone, setTimezone] = useState<string>(
    editing?.timezone ?? browserTimezone(),
  );
  const [advancedOpen, setAdvancedOpen] = useState(false);

  const [waitOnLimit, setWaitOnLimit] = useState<boolean>(editing?.wait_on_limit ?? true);
  // PRD #841: per-schedule MR-review-rework override, TRI-STATE (inherit/on/off). Unlike
  // waitOnLimit (a plain on/off), inherit is a first-class value AND the default (D5), so
  // a plain Toggle cannot express it — this is a 3-way <Select>. null = inherit (runs
  // this schedule fires follow the owner's global setting), true/false = explicit
  // override. Sent as an explicit `mr_rework_enabled` on both create and update so
  // inherit stays a real null and never collapses into false.
  const [mrRework, setMrRework] = useState<boolean | null>(editing?.mr_rework_enabled ?? null);
  // PRD #2865 D10: a new ci_watch schedule starts with auto-approve OFF (it reads CI logs,
  // which carry outside text); every other target keeps today's ON default. An edit shows
  // the stored value. Until the owner touches the toggle, switching target re-applies the
  // target's default, so the choice is never silently carried from another target.
  const [autoApprove, setAutoApprove] = useState<boolean>(editing?.auto_approve ?? true);
  const [autoApproveTouched, setAutoApproveTouched] = useState(false);
  const onAutoApproveChange = (on: boolean) => {
    setAutoApproveTouched(true);
    setAutoApprove(on);
  };
  // ci_watch workflow selector, one per line; blank = every workflow in the listed window.
  const [ciWorkflowsText, setCiWorkflowsText] = useState<string>((editing?.ci_workflows ?? []).join("\n"));
  const ciWorkflows = parseCIWorkflows(ciWorkflowsText);
  const [ciArtifactsText, setCiArtifactsText] = useState(() => (editing?.ci_artifacts ?? []).join("\n"));
  const [ciArtifactsTouched, setCiArtifactsTouched] = useState(false);
  // Newlines delimit entries; empty lines are ignored, but whitespace inside an
  // entry reaches the shared validator before trimming (controls must be rejected).
  const ciArtifacts = normalizeCIArtifacts(
    ciArtifactsText.split("\n").filter((line) => !/^\p{Z}*$/u.test(line)),
  );
  const artifactsPatch = () => target === "ci_watch" && (!editing || ciArtifactsTouched)
    ? ciArtifacts.selectors : undefined;

  // Create-only enabled/disabled toggle (PRD #344 Feature B): lets a schedule be created
  // already paused. Edit-mode enable/disable stays the job of pause/resume, so this state
  // seeds from editing but is only ever SENT on create (see buildInput).
  const [enabled, setEnabled] = useState<boolean>(editing?.enabled ?? true);
  // Sweep-only cap on issues per fire; null = unlimited. New sweeps default to 10
  // (agreeing with the server), an edit reflects the stored value (null included).
  const [maxIssues, setMaxIssues] = useState<number | null>(editing ? editing.max_issues : 10);
  const [capacityLimit, setCapacityLimit] = useState<number | null>(editing?.capacity_limit ?? null);
  const [capacityRoom, setCapacityRoom] = useState<number | null>(editing?.capacity_room_needed ?? null);
  const [removeLabel, setRemoveLabel] = useState(editing?.remove_label_on_dispatch ?? false);
  const [catalogEntry, setCatalogEntry] = useState<CatalogEntry | null>(null);
  useEffect(() => {
    if (!isDefault || !editing?.catalog_slug) return;
    let cancelled = false;
    api.listScheduleCatalog().then(({ entries }) => {
      if (!cancelled) setCatalogEntry(entries.find((entry) => entry.slug === editing.catalog_slug) ?? null);
    }).catch(() => {
      if (!cancelled) setError("Could not load the schedule's selector. Reopen this editor to retry.");
    });
    return () => { cancelled = true; };
  }, [isDefault, editing?.catalog_slug]);
  const capacitySupported = target === "sweep" && timing === "recurring" &&
    (!isDefault || (catalogEntry !== null && (catalogEntry.selector_kind ?? "label") === "label"));
  const selectorLabels = (isDefault ? catalogEntry?.labels ?? [] : labels).map((label) => label.trim()).filter(Boolean);
  const catalogPending = isDefault && catalogEntry === null;
  const removalVisible = target === "sweep" && timing === "recurring" &&
    (!isDefault || (catalogEntry !== null && (catalogEntry.selector_kind ?? "label") === "label"));
  const removalReason = selectorLabels.length !== 1
    ? "Needs a single selector label."
    : selectorLabels[0] === uziLabel
      ? `The ${uziLabel} eligibility label cannot be removed.` : "";
  const removalSupported = removalVisible && removalReason === "";
  // Omission keeps the stored flag while the effective catalog selector is unknown.
  const removalPatch = () => catalogPending ? undefined : removalSupported && removeLabel;
  const capacityOn = capacitySupported && capacityLimit !== null;
  const clearCapacity = () => { setCapacityLimit(null); setCapacityRoom(null); };
  const changeTarget = (value: ScheduleTarget) => {
    if (value !== "sweep") clearCapacity();
    // ci_watch defaults auto-approve off (D10); an edit converting INTO ci_watch does not
    // inherit the previous target's setting, and converting back restores the stored one.
    if (!autoApproveTouched) {
      if (!isEdit) setAutoApprove(value !== "ci_watch");
      else if (editing.target !== "ci_watch") {
        setAutoApprove(value === "ci_watch" ? false : editing.auto_approve);
      }
    }
    setTarget(value);
  };
  const changeTiming = (value: ScheduleTiming) => {
    if (value !== "recurring") clearCapacity();
    setTiming(value);
  };
  // Optional owner guidance for issue/sweep targets and a prompt-target default;
  // a string in state ("" = none).
  // Steers HOW a run approaches the task — the issue body stays the task.
  const [guidance, setGuidance] = useState<string>(editing?.guidance ?? "");
  // A sweep default's baked catalog guidance is read-only and travels in a SEPARATE
  // DTO field (issue #675); the editable `guidance` state above is the owner overlay.
  const bakedGuidance = editing?.baked_guidance ?? "";
  // Per-schedule model override; "" = use the owner's worker model (Settings →
  // Models) for the schedule's harness.
  // Applies to ALL targets (unlike guidance). Injection-suspect custom IDs are gated
  // below (modelWarning) mirroring the server's ValidateModel reject.
  const [model, setModel] = useState<string>(editing?.model ?? "");
  const modelWarning = modelFieldWarning(model, trimProductText);
  const modelPin = trimProductText(model) || null;
  // PRD #1247 M6/M7: per-schedule Anthropic credential override. Seeded from the stored
  // read-side override ({mode,label}); a pinned label is resolved to an id once the token
  // list loads. `credentialTouched` gates the omit-vs-send decision: an UNTOUCHED picker
  // sends NOTHING (the server's seed-and-keep preserves the stored value on an unrelated
  // edit), while a change sends {mode, secret_id?} — or {mode:"inherit"} for an explicit
  // clear. A ref mirrors it so the async token-load re-seed never clobbers a live edit.
  const [tokens, setTokens] = useState<SecretMeta[]>([]);
  // PRD #1429 M4a: the full secret list (all kinds), so the harness picker's D2
  // show/hide gate can compute Codex usability alongside `tokens`' Anthropic-only slice.
  const [allSecrets, setAllSecrets] = useState<SecretMeta[]>([]);
  // PRD #1429 M4a review Fix 1: the owner's own default_harness — a schedule with no
  // pin resolves at FIRE time from the then-current default (D11 rule 2), so this is
  // only an edit-time hint for the effective-Codex gate below, mirroring IssueView's
  // start dialog and Board's per-card gate.
  const [ownerDefaultHarness, setOwnerDefaultHarness] = useState<Harness | null>(null);
  // Issue #3719: the owner's codex_account_mode, from the same settings read, so the
  // Codex-usability gate applies the pool rule when the owner picks automatically.
  const [ownerCodexMode, setOwnerCodexMode] = useState<string | undefined>(undefined);
  // Label-only facts from the same settings read (never sent): they only word the
  // "Default" options. `loaded` stays false when the read fails.
  const [ownerLabels, setOwnerLabels] = useState<{
    loaded: boolean;
    overflowEnabled: boolean;
    mrRework: boolean | null | undefined;
    claudeModel: string | null | undefined;
    codexModel: string | null | undefined;
  }>({ loaded: false, overflowEnabled: false, mrRework: undefined, claudeModel: undefined, codexModel: undefined });
  const [credentialSel, setCredentialSel] = useState<CredentialSelection>(
    selectionFromOverride(editing?.credential_override, []),
  );
  const [credentialTouched, setCredentialTouched] = useState(false);
  const credentialTouchedRef = useRef(false);
  useEffect(() => {
    let cancelled = false;
    void (async () => {
      try {
        const [{ secrets }, { settings }] = await Promise.all([api.listSecrets(), api.getMySettings()]);
        if (cancelled) return;
        setAllSecrets(secrets);
        setOwnerDefaultHarness(settings.default_harness);
        setOwnerCodexMode(settings.codex_account_mode);
        setOwnerLabels({
          loaded: true,
          overflowEnabled: settings.harness_overflow_enabled === true,
          mrRework: settings.mr_rework_enabled,
          claudeModel: settings.default_claude_model,
          codexModel: settings.default_codex_model,
        });
        const anthropic = secrets.filter((s) => s.kind === "anthropic_token");
        setTokens(anthropic);
        // Re-seed to resolve a pinned label→id now that the list is known — unless the
        // user already changed the picker (then their choice stands).
        if (!credentialTouchedRef.current) {
          setCredentialSel(selectionFromOverride(editing?.credential_override, anthropic));
        }
      } catch {
        // keep the pre-load seed; the picker still renders its four states
      }
    })();
    return () => {
      cancelled = true;
    };
    // editing is a stable prop for the modal's lifetime; run once on mount.
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);
  const onCredentialChange = useCallback((sel: CredentialSelection) => {
    credentialTouchedRef.current = true;
    setCredentialTouched(true);
    setCredentialSel(sel);
  }, []);
  // The schedule credential body: OMITTED (undefined) when untouched, {mode:"inherit"} on
  // an explicit clear, else {mode, secret_id?}. Always undefined for a self_improve
  // schedule — that lane 409s any explicit override, so the modal never sends one.
  const credentialOverridePatch = () =>
    target === "self_improve" ? undefined : scheduleCredentialPatch(credentialSel, credentialTouched);

  // PRD #1429 M4a: the schedule's per-run harness pin. Seeded from the stored read-side
  // pin (a bare string, unlike credential_override — no id resolution needed, so no async
  // re-seed). `harnessTouched` gates the omit-vs-send decision exactly like the
  // credential override: an UNTOUCHED picker sends NOTHING (seed-and-keep), while a
  // change sends the bare harness string — or explicit null for a clear-to-implicit.
  // Unlike credential_override this is allowed on EVERY lane including self_improve (a
  // pin is a selection, not a per-run credential override — D2/D3).
  const [harnessSel, setHarnessSel] = useState<HarnessSelection>(selectionFromHarness(editing?.harness));
  const [harnessTouched, setHarnessTouched] = useState(false);
  const onHarnessChange = useCallback((sel: HarnessSelection) => {
    setHarnessTouched(true);
    setHarnessSel(sel);
  }, []);
  const harnessPatch = () => scheduleHarnessPatch(harnessSel, harnessTouched);
  // A saved harness pin stays editable so it can be cleared if it limits provider choices.
  const claudeUsableForHarness = hasAnthropicToken(allSecrets);
  const codexUsableForHarness = isCodexUsable(allSecrets, ownerCodexMode);
  const showHarnessPicker = bothHarnessesUsable(claudeUsableForHarness, codexUsableForHarness) ||
    (providerSupported && editing?.harness != null);
  // Fix 2 (M4a review): gate the Anthropic TokenPicker on the EFFECTIVE harness, not the
  // raw `harnessSel` — a Codex-only owner never sees the harness picker above
  // (showHarnessPicker is false), so `harnessSel` stays "inherit" even though every run
  // this schedule fires WILL resolve to Codex implicitly. Fix 1 (M4a review follow-up):
  // also thread the owner's CURRENT default_harness (an edit-time hint only — the real
  // resolution happens at fire time), so a both-usable owner with a usable Codex/Claude
  // default (D11 rule 2) sees the same hide/show the Run options dialog would.
  const scheduleStartsOnCodex = effectiveHarnessIsCodex(
    harnessSel,
    claudeUsableForHarness,
    codexUsableForHarness,
    ownerDefaultHarness,
  );
  // The harness the model picker's vocabulary and Default label follow; undefined when
  // the effective harness is not resolvable at edit time (inherit, resolved at fire time).
  const inheritedModelHarness: Harness | undefined = scheduleStartsOnCodex
    ? "codex"
    : harnessSel === "inherit"
      ? undefined
      : harnessSel;
  // Label-only inputs for the "Default" option text. Never feeds a payload, the token
  // gate (scheduleStartsOnCodex) or the model vocabulary (scheduleModelHarness).
  const execLabels: ExecutionLabelInput = {
    target,
    harnessSel,
    model,
    credentialMode: credentialSel.mode,
    claudeUsable: claudeUsableForHarness,
    codexUsable: codexUsableForHarness,
    ownerDefaultHarness,
    overflowEnabled: ownerLabels.overflowEnabled,
    defaultClaudeModel: ownerLabels.claudeModel,
    defaultCodexModel: ownerLabels.codexModel,
  };
  // PRD #929 M1: per-schedule output mode for prompt-target schedules. "" = inherit the
  // catalog/job default; "mr" opens a merge request from an idea file, "issues" files issues.
  const [outputMode, setOutputMode] = useState<string>(
    editing?.output_mode ?? "",
  );
  // PRD #305: apply the run model to every subagent (overriding pins). Default off.
  const [overrideSubagentModel, setOverrideSubagentModel] = useState<boolean>(
    editing?.override_subagent_model ?? false,
  );

  const issueNumber = Number(issueIid);
  const validIssueNumber = Number.isSafeInteger(issueNumber) && issueNumber > 0;
  // Issue-target edits stay on the stored repo, even after a repoint on another target.
  const effectiveRepoId = editing && target === "issue" ? editing.repo_id : repoId;
  const contextRepoIds = editing ? [effectiveRepoId] : selectedRepoIds;
  const hasProviderContext = providerSupported && !!contextRepoIds[0] &&
    (target !== "issue" || validIssueNumber);
  const previewRequest = mustClearProviderFirst || (!hasProviderContext && providerSupported && provider !== null)
    ? null
    : schedulePreviewRequest({
      scheduleId: editing?.id,
      target,
      repoId: hasProviderContext ? contextRepoIds[0] : undefined,
      issueIid: hasProviderContext && target === "issue" ? issueNumber : undefined,
      providerPatch,
      harnessPatch: harnessPatch(),
      credentialPatch: credentialOverridePatch(),
      model,
      overrideSubagentModel,
    });
  const executionPreview = useSchedulePreview(previewRequest, {
    debounceMs: 250,
    otherRepoIds: hasProviderContext ? contextRepoIds.slice(1) : undefined,
  });
  const candidates = hasProviderContext
    ? executionPreview.providerCandidates?.filter(({ engine }) => engine === "claude" || engine === "codex")
    : undefined;
  const namedProvider = providerSupported && provider !== null && provider !== "none" ? provider : null;
  const candidate = candidates?.find(({ id }) => id === namedProvider);
  const namedEngine = candidate?.engine ?? (pickedProvider?.id === namedProvider ? pickedProvider.engine : undefined);
  const scheduleModelHarness = namedEngine === "claude" || namedEngine === "codex" ? namedEngine : inheritedModelHarness;
  const providerUnavailable = namedProvider !== null && !candidate;
  const checkingProviders = hasProviderContext && executionPreview.status === "loading";
  const changeProvider = (choice: string) => {
    const picked = candidates?.find(({ id }) => id === choice);
    if (choice && choice !== "none" && !picked) return;
    setProvider(choice || null);
    setPickedProvider(picked);
  };

  const [fires, setFires] = useState<string[]>(editing?.next_fires ?? []);
  const [previewError, setPreviewError] = useState(false);
  const [saving, setSaving] = useState(false);
  const [deleting, setDeleting] = useState(false);
  const [error, setError] = useState("");

  // Focus management (a11y): on open we move focus into the dialog container
  // (tabIndex={-1} makes it programmatically focusable) so Tab starts inside and
  // a screen reader lands on the dialog. On close we restore focus to whatever
  // was focused when the dialog opened — captured here without threading a ref
  // from every caller, mirroring how CliTokens focuses a container ref on mount.
  const dialogRef = useRef<HTMLDivElement>(null);
  const restoreFocusRef = useRef<Element | null>(null);
  useEffect(() => {
    restoreFocusRef.current = document.activeElement;
    dialogRef.current?.focus();
    return () => {
      const prev = restoreFocusRef.current;
      if (prev instanceof HTMLElement) prev.focus();
    };
  }, []);

  // Escape closes (same handler as the × button) and Tab is trapped so focus
  // cycles within the dialog instead of reaching the list behind it. The trap is
  // a boundary wrap at the first/last focusable element — no new dependency.
  const onDialogKeyDown = (e: React.KeyboardEvent) => {
    if (e.key === "Escape") {
      e.stopPropagation();
      onClose();
      return;
    }
    if (e.key !== "Tab") return;
    const root = dialogRef.current;
    if (!root) return;
    const focusable = Array.from(
      root.querySelectorAll<HTMLElement>(
        'a[href], button:not([disabled]), input:not([disabled]), select:not([disabled]), textarea:not([disabled]), [tabindex]:not([tabindex="-1"])',
      ),
    ).filter((el) => el.offsetParent !== null || el === document.activeElement);
    if (focusable.length === 0) return;
    const first = focusable[0];
    const last = focusable[focusable.length - 1];
    const active = document.activeElement;
    if (e.shiftKey) {
      if (active === first || active === root) {
        e.preventDefault();
        last.focus();
      }
    } else if (active === last) {
      e.preventDefault();
      first.focus();
    }
  };

  // Load repos for the picker (create and edit; not pinned). Failure is non-fatal.
  // In edit mode the `cur ||` below preserves the edit-seeded current repo.
  useEffect(() => {
    if (pinned) return;
    let alive = true;
    api
      .listRepos()
      .then(({ repos }) => {
        if (!alive) return;
        setRepos(repos);
        setRepoId((cur) => cur || repos[0]?.id || "");
        // Create mode seeds the multi-select to the first repo so the form is submittable
        // out of the box (parity with the old single-select default); edit mode leaves it.
        setSelectedRepoIds((cur) => (cur.length > 0 ? cur : repos[0] ? [repos[0].id] : []));
      })
      .catch(() => {});
    return () => {
      alive = false;
    };
  }, [pinned]);

  // ── Preset ↔ cron keep-in-sync (Decision 6) ────────────────────────────────
  const applyPreset = useCallback((next: PresetState) => {
    setPresetState(next);
    if (next.preset !== "custom") setCron(cronFromPreset(next));
  }, []);

  const onPresetChange = (preset: CronPreset) => {
    if (preset === "custom") {
      setPresetState((s) => ({ ...s, preset }));
      return;
    }
    const everyN = preset === "everyNMinutes" && !MINUTE_INTERVALS.includes(presetState.everyN)
      ? 10 : preset === "everyNHours" && presetState.everyN > 23 ? 6 : presetState.everyN;
    applyPreset({ ...presetState, preset, everyN });
  };
  const onTimeChange = (v: string) => {
    const t = parseHHMM(v);
    if (!t) return;
    applyPreset({ ...presetState, ...t });
  };
  const onEveryNChange = (v: string) => {
    const n = Number(v);
    if (!Number.isInteger(n) || (presetState.preset === "everyNMinutes"
      ? !MINUTE_INTERVALS.includes(n) : n < 1 || n > 23)) return;
    applyPreset({ ...presetState, everyN: n });
  };
  const onRawCronChange = (v: string) => {
    setCron(v);
    setPresetState(presetFromCron(v, presetState));
  };

  // ── Live "Next fires" preview (debounced), always from the server ───────────
  const debounceRef = useRef<number | undefined>(undefined);
  useEffect(() => {
    window.clearTimeout(debounceRef.current);
    // Nothing to preview until the timing's key field is present.
    if (timing === "recurring" && cron.trim() === "") {
      setFires([]);
      setPreviewError(false);
      return;
    }
    if (timing === "once" && !runAtISO) {
      setFires([]);
      setPreviewError(false);
      return;
    }
    debounceRef.current = window.setTimeout(() => {
      api
        .previewSchedule({
          timing,
          cron_expr: timing === "recurring" ? cron : undefined,
          run_at: timing === "once" ? runAtISO : undefined,
          timezone,
          n: 3,
        })
        .then(({ fires }) => {
          setFires(fires);
          setPreviewError(false);
        })
        .catch(() => {
          setFires([]);
          setPreviewError(true);
        });
    }, 400);
    return () => window.clearTimeout(debounceRef.current);
  }, [timing, cron, runAtISO, timezone]);

  // Display-only (header line + SweepLabelWarn's repoPath, both pure display), so mask
  // here; no consumer uses it as a key/value/selection/dirty-check input.
  const repoPath = useMemo(() => {
    if (editing) return maskRepoPath(editing.repo_path, demo);
    if (pinned) return maskRepoPath(pinned.repoPath, demo);
    // Create mode: the header line is cosmetic over N repos, so it names the first.
    return maskRepoPath(repos.find((r) => r.id === selectedRepoIds[0])?.path_with_namespace ?? "", demo);
  }, [editing, pinned, repos, selectedRepoIds, demo]);

  const addLabel = () => {
    const t = labelInput.trim();
    if (t && !labels.includes(t)) setLabels((ls) => [...ls, t]);
    setLabelInput("");
  };

  const batchInput = <Input id="sched-max-issues" aria-label="Issues to send at a time"
    type="number" min={1} max={10000} value={maxIssues ?? ""}
    className={capacityOn ? "mx-1 inline-block w-20! text-center" : undefined}
    onChange={(e) => setMaxIssues(e.target.value.trim() === "" ? null : Number(e.target.value))}
    placeholder={capacityOn ? "room" : "unlimited"} />;
  const batchField = !capacityOn && (
    <Field label="Issues to send at a time" htmlFor="sched-max-issues">
      {batchInput}
      <p className="mt-1 text-[11px] text-faint">Oldest issues first. Leave blank for unlimited.</p>
    </Field>
  );

  const canSubmit = (): boolean => {
    if (mustClearProviderFirst) return false;
    if (providerPatch !== undefined && providerUnavailable) return false;
    if (providerOnlyEdit) return true;
    if (isDefault && target === "sweep" && catalogEntry === null) return false;
    if (capacityOn && !(Number.isInteger(capacityLimit) && Number.isInteger(capacityRoom) &&
      capacityRoom !== null && capacityLimit !== null && capacityRoom >= 1 &&
      capacityRoom <= capacityLimit && capacityLimit <= 50)) return false;
    // Edit repoints one repo; create fans out over the multi-select (≥1 required).
    if (isEdit ? !effectiveRepoId : selectedRepoIds.length === 0) return false;
    // A catalog default is always recurring: only its cron and model gate submit; the
    // catalog-owned target fields are read-only and always valid.
    if (target === "ci_watch" && (ciWorkflows.error !== "" || ciArtifacts.error !== "")) return false;
    if (isDefault) {
      if (cron.trim() === "") return false;
      if (modelWarning !== "") return false;
      if (target === "sweep" && maxIssues != null && !(Number.isInteger(maxIssues) && maxIssues > 0 && maxIssues <= 10000))
        return false;
      return true;
    }
    if (target === "issue" && !validIssueNumber) return false;
    if (target === "prompt" && prompt.trim() === "") return false;
    // ci_watch's prompt is optional (the server defaults it); its workflow list was
    // checked above.
    // Blank max_issues (null) = unlimited and is valid; a set value must be a
    // positive integer. The server validates too.
    if (target === "sweep" && maxIssues != null && !(Number.isInteger(maxIssues) && maxIssues > 0 && maxIssues <= 10000))
      return false;
    if (timing === "recurring" && cron.trim() === "") return false;
    if (timing === "once" && !runAtISO) return false;
    // An injection-suspect custom model ID blocks the form (mirrors ValidateModel).
    if (modelWarning !== "") return false;
    return true;
  };

  // A catalog default only sends its EDITABLE fields (PRD #589): cadence, timezone,
  // model, the two run flags, and (sweep) max_issues. Everything catalog-owned is
  // omitted entirely, NOT restated — the server (patchDefaultScheduleConfig) 400s ANY
  // default patch whose body carries a catalog-owned field, and `timing` is one of them:
  // it keeps timing="recurring" itself, so sending it (even as the correct value) is
  // rejected. The catalog-owned set the server rejects is target/prompt/labels/repo_id/
  // issue_iid/timing/run_at — none of these appear below.
  //
  // Guidance is owner-editable for a PROMPT default (issue #662) and a SWEEP default
  // (issue #675): the owner steers the baked prompt/guidance via an OVERLAY the server
  // appends to the catalog value at fire time, so it is owner-editable there. We send it
  // with replace-semantics (value, or explicit null to clear) each time. For issue/
  // self_improve defaults guidance stays catalog-owned and MUST be omitted (the server
  // 400s a default patch that carries it for those targets).
  const buildDefaultInput = (): ScheduleInput => ({
    cron_expr: cron.trim(),
    timezone,
    // A self_improve run is always auto-approved (the server forces auto_approve=true on
    // every path), so omit it here rather than send a client-chosen value the server ignores.
    auto_approve: target === "self_improve" ? undefined : autoApprove,
    wait_on_limit: waitOnLimit,
    // PRD #841: tri-state; null (inherit) is sent explicitly, never omitted, so a reset
    // to inherit clears any stored override (replace-semantics).
    mr_rework_enabled: mrRework,
    max_issues: target === "sweep" ? maxIssues : undefined,
    remove_label_on_dispatch: removalPatch(),
    capacity_limit: capacityOn ? capacityLimit : null,
    capacity_room_needed: capacityOn ? capacityRoom : null,
    // Catalog PATCH treats null as omission. An empty string clears an existing pin.
    model: modelPin ?? (editing?.model ? "" : null),
    // PRD #929 M1: output mode on the prompt target only; explicit null clears to the
    // catalog default. Omitted (undefined) on non-prompt so the server never sees a stray field.
    output_mode:
      target === "prompt" ? (outputMode.trim() === "" ? null : outputMode) : undefined,
    // PRD #305: apply the run model to every subagent. Editable on a default too
    // (issue #691) — always sent with replace-semantics.
    override_subagent_model: overrideSubagentModel,
    // PRD #1247 M6/M7: OMIT when untouched (seed-and-keep), {mode:"inherit"} on explicit
    // clear, {mode,secret_id?} on a pick; always omitted for self_improve.
    credential_override: credentialOverridePatch(),
    // PRD #1429 M4a: OMIT when untouched (seed-and-keep), null on explicit clear, the bare
    // harness string on a pick. Allowed on every lane including self_improve.
    harness: harnessPatch(),
    // A ci_watch default's guidance is an owner overlay too (PRD #2865), as is its
    // workflow selector: always sent, [] clears it back to every workflow.
    guidance:
      target === "prompt" || target === "sweep" || target === "ci_watch"
        ? guidance.trim() === ""
          ? null
          : guidance
        : undefined,
    ci_workflows: target === "ci_watch" ? ciWorkflows.workflows : undefined,
    ci_artifacts: artifactsPatch(),
  });

  const buildInput = (): ScheduleInput => ({
    target,
    issue_iid: target === "issue" ? Number(issueIid) : undefined,
    labels: target === "sweep" ? labels : undefined,
    // Sweep-only cap; send explicit null (not undefined) so clearing the field
    // clears the stored value to unlimited. Omitted on non-sweep targets.
    max_issues: target === "sweep" ? maxIssues : undefined,
    remove_label_on_dispatch: removalPatch(),
    capacity_limit: capacityOn ? capacityLimit : null,
    capacity_room_needed: capacityOn ? capacityRoom : null,
    // Owner guidance on issue/sweep only; a blank/cleared textarea sends explicit
    // null (clear to none). Omitted (undefined) on prompt so the server never rejects it.
    guidance:
      target === "issue" || target === "sweep"
        ? guidance.trim() === ""
          ? null
          : guidance
        : undefined,
    // A ci_watch prompt is optional: blank lets the server use the CI repair catalog
    // instructions (PRD #2865).
    prompt: target === "prompt" || target === "ci_watch" ? prompt : undefined,
    // PRD #2865: the ci_watch workflow selector, replace-semantics ([] = all workflows).
    // Omitted on every other target, which the server rejects it on.
    ci_workflows: target === "ci_watch" ? ciWorkflows.workflows : undefined,
    ci_artifacts: artifactsPatch(),
    timing,
    cron_expr: timing === "recurring" ? cron.trim() : undefined,
    ...(timing === "once" && !keepRunAt ? { run_at: runAtISO } : {}),
    timezone,
    // A self_improve run is always auto-approved (the server forces auto_approve=true on
    // every path), so omit it here rather than send a client-chosen value the server ignores.
    auto_approve: target === "self_improve" ? undefined : autoApprove,
    wait_on_limit: waitOnLimit,
    // PRD #841: tri-state MR-rework override; null (inherit) is sent explicitly so it is
    // never collapsed into false — inherit means "follow the owner's global setting".
    mr_rework_enabled: mrRework,
    // Model override on EVERY target (all-targets field, unlike guidance); an empty
    // control sends explicit null to clear-to-inherit (replace-semantics).
    model: modelPin,
    // PRD #929 M1: output mode on the prompt target only; explicit null clears to the
    // catalog default. Omitted (undefined) on non-prompt so the server never sees a stray field.
    output_mode:
      target === "prompt" ? (outputMode.trim() === "" ? null : outputMode) : undefined,
    // PRD #305: apply the run model to every subagent. Always sent (replace-semantics).
    override_subagent_model: overrideSubagentModel,
    // PRD #1247 M6/M7: OMIT when untouched (seed-and-keep preserves the stored override on
    // an unrelated edit), {mode:"inherit"} on explicit clear, {mode,secret_id?} on a pick;
    // always omitted for self_improve (that lane 409s an explicit override).
    credential_override: credentialOverridePatch(),
    // PRD #1429 M4a: OMIT when untouched (seed-and-keep), null on explicit clear, the bare
    // harness string on a pick. Allowed on every lane including self_improve.
    harness: harnessPatch(),
    // Sent only on create; on edit, enable/disable is pause/resume, so leave it absent
    // (undefined) here to avoid re-flipping enabled during a config edit.
    enabled: isEdit ? undefined : enabled,
    // Repoint (edit only): send the selected repo so a changed selection moves the
    // schedule. Omitted on create (repo comes from the URL) AND on an issue-target edit —
    // an issue schedule is repo-relative and the server 422s a repoint, so gate on `target`
    // (which is editable in edit mode) rather than only the selector's disabled state, or a
    // user who picks a repo then switches target to issue would provoke that 422. Omitting
    // it is safe: the server re-seeds repo_id from the current row (keep-on-empty).
    repo_id: isEdit && target !== "issue" ? repoId : undefined,
  });

  const configInput = isDefault ? buildDefaultInput() : buildInput();
  // Compare the fields this target would send. On default sweeps the catalog loads
  // asynchronously, so compare the removal and capacity controls independently of
  // whether the catalog has enabled their fields in the payload yet.
  const otherFields = JSON.stringify(isDefault && target === "sweep" ? {
    ...configInput,
    remove_label_on_dispatch: removeLabel,
    capacity_limit: capacityLimit,
    capacity_room_needed: capacityRoom,
  } : configInput);
  const [initialOtherFields] = useState(otherFields);
  const providerOnlyEdit = isEdit && providerPatch !== undefined && otherFields === initialOtherFields;

  const submit = async (e: React.FormEvent) => {
    e.preventDefault();
    if (!canSubmit()) return;
    setError("");
    setSaving(true);
    try {
      if (editing) {
        const input = providerOnlyEdit
          ? { provider: providerPatch }
          : {
            ...configInput,
            ...(providerPatch !== undefined ? { provider: providerPatch } : {}),
          };
        await api.updateSchedule(editing.id, input);
        onSaved();
      } else {
        await createFanOut();
      }
    } catch (err) {
      setError(errorMessage(err, "Could not save the schedule"));
    } finally {
      setSaving(false);
    }
  };

  // Create fan-out (PRD #636 Decision 4 + 7). A single-repo create is a plain standalone
  // schedule with no group id. A multi-repo create generates ONE client-side sibling group
  // id and issues N independent createSchedule calls that all carry it, so the rows share a
  // display group; the calls run via Promise.allSettled (mirroring enableDefault) so a
  // mid-fan-out failure does not roll back the rows that landed (Decision 7). On full
  // success the modal closes and the list refreshes (onSaved); on partial or full failure
  // the modal stays open with a "created N of M, K failed" message.
  const createFanOut = async () => {
    const repoIds = selectedRepoIds;
    const base = {
      ...configInput,
      ...(providerPatch !== undefined ? { provider: providerPatch } : {}),
    };
    if (repoIds.length === 1) {
      await api.createSchedule(repoIds[0], base);
      onSaved();
      return;
    }
    const groupId = crypto.randomUUID();
    const results = await Promise.allSettled(
      repoIds.map((rid) => api.createSchedule(rid, { ...base, sibling_group_id: groupId })),
    );
    const ok = results.filter((r) => r.status === "fulfilled").length;
    const failed = results.length - ok;
    if (failed > 0) {
      setError(`Created ${ok} of ${repoIds.length} schedules; ${failed} failed.`);
      return;
    }
    onSaved();
  };

  const remove = async () => {
    if (!editing) return;
    setError("");
    setDeleting(true);
    try {
      await api.deleteSchedule(editing.id);
      onSaved();
    } catch (err) {
      setError(errorMessage(err, "Could not delete the schedule"));
      setDeleting(false);
    }
  };

  // Optional guidance textarea. Rendered for the issue and sweep targets, and for a
  // prompt-target DEFAULT (issue #662: its baked prompt is catalog-owned, but owner
  // guidance overlays it at fire time) and a sweep-target DEFAULT (issue #675: its baked
  // catalog guidance is read-only, but this owner OVERLAY is appended at fire time) — NOT
  // for a user prompt schedule, which carries its own editable prompt text. Mirrors the
  // prompt textarea's markup.
  // A prompt-target default overlays this guidance on its baked catalog prompt, and a
  // sweep-target default overlays it on its baked catalog guidance (issue #675), so the
  // issue-centric wording ("every issue this schedule runs") does not apply to either;
  // give each default case its own help text stating the baked value stays in effect. A
  // user issue/sweep schedule keeps the issue-centric wording.
  const guidanceHelp =
    target === "prompt"
      ? "Steers how the run approaches the task. It's appended to the baked prompt each time this schedule fires; the baked prompt stays the task."
      : isDefault && target === "sweep"
        ? "Steers how the run approaches each swept issue. It's appended to the baked guidance each time this schedule fires; the baked guidance stays in effect."
        : "Steers how the run approaches the task, e.g. “always add a failing test first”. Applied to every issue this schedule runs; the issue itself stays the task.";
  const guidanceField = (
    <Field label="Guidance (optional)" htmlFor="sched-guidance">
      <Textarea
        id="sched-guidance"
        rows={3}
        maxLength={8192}
        value={guidance}
        onChange={(e) => setGuidance(e.target.value)}
        placeholder="always add a failing test first"
      />
      <p className="mt-1 text-[11px] text-faint">{guidanceHelp}</p>
    </Field>
  );

  // The ci_watch workflow selector (PRD #2865), shared by a user ci_watch schedule and a
  // ci_watch catalog default (whose selector is owner-editable, not catalog-owned).
  const ciWorkflowsField = (
    <Field label="Workflows to watch (optional)" htmlFor="sched-ci-workflows">
      <Textarea
        id="sched-ci-workflows"
        rows={3}
        className="font-mono"
        value={ciWorkflowsText}
        onChange={(e) => setCiWorkflowsText(e.target.value)}
        placeholder={"ci.yml\nrelease.yml"}
        aria-invalid={ciWorkflows.error !== "" || undefined}
        aria-describedby="sched-ci-workflows-help"
      />
      <p id="sched-ci-workflows-help" className={cx("mt-1 text-[11px]", ciWorkflows.error ? "text-danger" : "text-faint")}>
        {ciWorkflows.error ||
          "One workflow name or file per line, up to 20. Leave blank to watch all workflows in the listed window (newest 100 executions; 50 on Forgejo)."}
      </p>
    </Field>
  );

  const ciArtifactsField = (
    <Field label="Artifact names or globs (optional)" htmlFor="sched-ci-artifacts">
      <Textarea
        id="sched-ci-artifacts"
        rows={3}
        className="font-mono"
        value={ciArtifactsText}
        onChange={(e) => {
          setCiArtifactsText(e.target.value);
          setCiArtifactsTouched(true);
        }}
        placeholder={"test-results-*\nreports-*"}
        aria-invalid={ciArtifacts.error !== "" || undefined}
        aria-describedby="sched-ci-artifacts-help sched-ci-artifacts-error"
      />
      <p id="sched-ci-artifacts-help" className="mt-1 text-[11px] text-faint">
        One artifact name or glob per line, up to 20. Leave blank to fetch no artifacts.
        Fetching is GitHub-only; unsupported providers remain logs-only.
      </p>
      <p id="sched-ci-artifacts-error" className="mt-1 text-[11px] text-danger">{ciArtifacts.error}</p>
    </Field>
  );

  const footerSummarySegments = [
    timing === "once" ? "One time" : "Recurring",
    target === "sweep"
      ? "sweep"
      : target === "prompt"
        ? "prompt"
        : target === "self_improve"
          ? "self-improve"
          : target === "ci_watch"
            ? "CI repair"
            : "issue",
  ];
  // A self_improve run is always auto-approved (the server forces it), so drop the
  // approve segment entirely there — it is a fixed value, not a user choice.
  if (target !== "self_improve") {
    footerSummarySegments.push(autoApprove ? "auto-approve" : "manual approve");
  }
  const footerSummary = footerSummarySegments.join(" · ");

  return (
    <div
      ref={dialogRef}
      tabIndex={-1}
      className="fixed inset-0 z-50 flex items-start justify-center overflow-y-auto bg-black/60 p-4 outline-hidden sm:items-center"
      role="dialog"
      aria-modal="true"
      // Match the visible <h2> so the SR accessible name tracks the title: a catalog
      // default shows "Default job", not "Edit schedule".
      aria-label={isDefault ? "Default job" : isEdit ? "Edit schedule" : "New schedule"}
      onKeyDown={onDialogKeyDown}
      onMouseDown={(e) => {
        if (e.target === e.currentTarget) onClose();
      }}
    >
      <form
        onSubmit={submit}
        className="my-8 w-full max-w-xl overflow-hidden rounded-2xl border border-edge-strong bg-surface shadow-2xl"
      >
        {/* Header */}
        <div className="flex items-start justify-between gap-3 border-b border-edge px-5 py-4">
          <div>
            <div className="flex items-center gap-2">
              <h2 className="text-base font-semibold">
                {isDefault ? "Default job" : isEdit ? "Edit schedule" : "New schedule"}
              </h2>
              {isDefault && (
                <Badge tone="brand" dot>
                  DEFAULT
                </Badge>
              )}
            </div>
            <p className="mt-0.5 text-xs text-muted">
              {isDefault
                ? target === "self_improve"
                  ? `${repoPath} · cadence & run options are editable; the improvement directive is baked in worker-side`
                  : `${repoPath} · cadence & run options are editable; the prompt is baked in`
                : `${repoPath || "Pick a repo"} · fires as you, on your own credentials`}
            </p>
          </div>
          <button
            type="button"
            onClick={onClose}
            aria-label="Close"
            className="rounded-md p-1 text-muted hover:bg-raised hover:text-fg"
          >
            <XIcon />
          </button>
        </div>

        {/* Body */}
        <div className="max-h-[70vh] space-y-5 overflow-y-auto px-5 py-5">
          {error && <Alert message={error} />}
          {mustClearProviderFirst && (
            <Alert tone="warning" message="Switch back to Issue or Label sweep, select Account default for Provider, and save before changing to this target." />
          )}

          {/* Repo picker (non-pinned). Edit mode is a single repoint <Select> (PRD #344),
              except for an issue target which is repo-relative and cannot move. Create mode
              is a multi-repo picker (PRD #636 Decision 6): N repos → N independent schedules. */}
          {!pinned &&
            (isEdit ? (
              isDefault ? (
                <div className="flex items-center gap-2">
                  <span className="text-xs font-semibold uppercase tracking-wide text-muted">Repo</span>
                  <span className="inline-flex items-center gap-1 text-[13px] font-semibold text-fg">
                    <span aria-hidden="true" className="text-muted">
                      <LockIcon />
                    </span>
                    {editing?.repo_path ? maskRepoPath(editing.repo_path, demo) : editing?.repo_id}
                    <span className="text-[11px] font-normal text-faint">· fixed for this default</span>
                  </span>
                </div>
              ) : (
                <Field label="Repo" htmlFor="sched-repo">
                  <Select
                    id="sched-repo"
                    value={effectiveRepoId}
                    onChange={(e) => setRepoId(e.target.value)}
                    disabled={target === "issue"}
                  >
                    {repos.length === 0 && !effectiveRepoId && <option value="">No repos available</option>}
                    {effectiveRepoId && !repos.some((r) => r.id === effectiveRepoId) && (
                      <option value={effectiveRepoId}>{editing?.repo_path ? maskRepoPath(editing.repo_path, demo) : effectiveRepoId}</option>
                    )}
                    {repos.map((r) => (
                      <option key={r.id} value={r.id}>
                        {maskRepoPath(r.path_with_namespace, demo)}
                      </option>
                    ))}
                  </Select>
                  {target === "issue" && (
                    <p className="mt-1 text-[11px] text-faint">
                      An issue-target schedule can't be repointed — its issue number is
                      repo-specific. Delete and recreate it on the new repo.
                    </p>
                  )}
                </Field>
              )
            ) : (
              <div className="space-y-1.5">
                <RepoMultiSelect
                  id="sched-repos"
                  label="Repos"
                  repos={repos}
                  selected={selectedRepoIds}
                  onChange={setSelectedRepoIds}
                />
                <p className="text-right text-[12px] text-faint">
                  {selectedRepoIds.length === 0
                    ? "Pick at least one repo"
                    : `${selectedRepoIds.length} repo${selectedRepoIds.length === 1 ? "" : "s"} → ${selectedRepoIds.length} schedule${selectedRepoIds.length === 1 ? "" : "s"}`}
                </p>
              </div>
            ))}

          {/* Target — a catalog default's target/prompt/labels/guidance are catalog-owned,
              so they render read-only (the "baked" values); a user schedule keeps the full
              editable segmented control + fields. */}
          {isDefault ? (
            <>
              <BakedTargetDetail
                target={target}
                prompt={prompt}
                labels={labels}
                bakedGuidance={bakedGuidance}
              />
              {/* A PROMPT default's guidance (issue #662) and a SWEEP default's guidance
                  (issue #675) are owner-editable: the baked prompt/guidance stays read-only
                  above, but this OVERLAY is appended to it at fire time. issue/self_improve
                  defaults keep their guidance catalog-owned (baked, shown read-only). */}
              {target === "ci_watch" && (
                <>
                  {ciWorkflowsField}
                  {ciArtifactsField}
                </>
              )}
              {(target === "prompt" || target === "sweep" || target === "ci_watch") && guidanceField}
            </>
          ) : (
            <>
              <SegmentedControl
                label="Target"
                value={target}
                onChange={changeTarget}
                options={TARGET_OPTIONS}
                disabled={!!pinned}
              />

              {target === "issue" && (
                <>
                  <Field label="Issue number" htmlFor="sched-issue">
                    <Input
                      id="sched-issue"
                      type="number"
                      min={1}
                      value={issueIid}
                      disabled={!!pinned}
                      onChange={(e) => setIssueIid(e.target.value)}
                      placeholder="e.g. 142"
                    />
                  </Field>
                  {guidanceField}
                </>
              )}

              {target === "sweep" && (
                <div className="space-y-2">
                  <span className="text-sm font-medium text-muted">Labels</span>
                  <div className="flex flex-wrap items-center gap-1.5">
                    {labels.map((l) => (
                      <span
                        key={l}
                        className="inline-flex items-center gap-1 rounded-md border border-brand/40 bg-brand/10 px-2 py-0.5 text-[11px] text-brand"
                      >
                        {l}
                        <button
                          type="button"
                          aria-label={`Remove ${l}`}
                          onClick={() => setLabels((ls) => ls.filter((x) => x !== l))}
                          className="text-brand/70 hover:text-brand"
                        >
                          ✕
                        </button>
                      </span>
                    ))}
                    <input
                      value={labelInput}
                      onChange={(e) => setLabelInput(e.target.value)}
                      onKeyDown={(e) => {
                        if (e.key === "Enter" || e.key === ",") {
                          e.preventDefault();
                          addLabel();
                        }
                      }}
                      onBlur={addLabel}
                      placeholder="add label…"
                      className="min-w-[120px] flex-1 rounded-md border border-edge bg-raised px-2 py-1 text-xs text-fg placeholder:text-faint outline-hidden focus:border-brand/70"
                    />
                  </div>
                  <p className="text-[11px] text-faint">
                    Empty ⇒ the <span className="font-medium text-muted">{uziLabel}</span> label. A selector chooses
                    candidates; a candidate fires only when it also carries the{" "}
                    <span className="font-medium text-muted">{uziLabel}</span> label or is assigned to the uzi bot.
                  </p>
                  {/* Sweep-warn (success criterion 6): a selector label missing on a chosen
                      repo means the sweep matches nothing — advisory, never blocking. Edit
                      mode checks the single repoint target; create mode checks EACH selected
                      repo (PRD #636 Decision 8), since the fan-out lands one schedule per repo. */}
                  {isEdit ? (
                    <SweepLabelWarn
                      repoId={repoId}
                      repoPath={repoPath}
                      labels={labels}
                      linked={!!repos.find((r) => r.id === repoId)?.issue_tracker_link}
                    />
                  ) : (
                    selectedRepoIds.map((rid) => (
                      <SweepLabelWarn
                        key={rid}
                        repoId={rid}
                        repoPath={maskRepoPath(repos.find((r) => r.id === rid)?.path_with_namespace, demo)}
                        labels={labels}
                        linked={!!repos.find((r) => r.id === rid)?.issue_tracker_link}
                      />
                    ))
                  )}
                  {batchField}
                  {guidanceField}
                </div>
              )}

              {target === "prompt" && (
                <>
                  <Field label="Prompt" htmlFor="sched-prompt">
                    <Textarea
                      id="sched-prompt"
                      rows={3}
                      value={prompt}
                      onChange={(e) => setPrompt(e.target.value)}
                      placeholder="hunt for flaky tests and open an MR"
                    />
                  </Field>
                  <p className="-mt-2 text-[11px] text-faint">
                    No forge issue — runs against the repo and opens an MR. Bypasses the PRD-issue gate by design;
                    <code className="mx-1 rounded bg-raised px-1">main</code> stays protected by the unchanged guardrails.
                  </p>
                  {/* PRD #929 M1: per-schedule output mode (prompt target only). Empty
                      value = inherit the job/catalog default. */}
                  <Field label="Output mode (optional)" htmlFor="sched-output-mode">
                    <Select
                      id="sched-output-mode"
                      value={outputMode}
                      onChange={(e) => setOutputMode(e.target.value)}
                    >
                      <option value="">Job default</option>
                      <option value="mr">MR (idea file)</option>
                      <option value="issues">Issues</option>
                    </Select>
                    <p className="mt-1 text-[11px] text-faint">
                      How a prompt run delivers: MR opens a merge request from an idea file; Issues files a labeled <code className="rounded bg-raised px-1">proposal::&lt;slug&gt;</code> issue (not sweep-eligible until promoted). Leave as job default to inherit.
                    </p>
                  </Field>
                </>
              )}

              {target === "ci_watch" && (
                <>
                  <p className="-mt-2 text-[12px] text-muted">
                    Each fire checks the repo&rsquo;s default branch. When a watched workflow&rsquo;s
                    latest run failed, it starts a run that reproduces the failure and proposes the
                    smallest fix. No issue is needed.
                  </p>
                  {ciWorkflowsField}
                  {ciArtifactsField}
                  <Field label="Prompt (optional)" htmlFor="sched-prompt">
                    <Textarea
                      id="sched-prompt"
                      rows={3}
                      value={prompt}
                      onChange={(e) => setPrompt(e.target.value)}
                      placeholder="Leave blank to use the CI repair instructions"
                    />
                    <p className="mt-1 text-[11px] text-faint">
                      Leave blank to use the shipped CI repair instructions.
                    </p>
                  </Field>
                </>
              )}
            </>
          )}

          {/* A default's editable cadence/model/run flags still need max_issues for a
              sweep, since it IS editable on a default (unlike labels/guidance). */}
          {isDefault && target === "sweep" && batchField}

          {removalVisible && (
            <div>
              <div className="flex items-center gap-2.5">
                <Toggle checked={removalSupported && removeLabel} disabled={!removalSupported}
                  label="Remove the selector label when a run starts" onChange={setRemoveLabel} />
                <span className="text-[13px]">Remove {selectorLabels.length === 1 ? <b className="font-medium text-brand">{selectorLabels[0]}</b> : "the selector label"} when a run starts</span>
              </div>
              <p className="mt-1 text-[11px] text-faint">{removalReason || "Removed once the run starts, so each issue is normally tried once. If its run fails, add the label again to retry."}</p>
            </div>
          )}

          {capacitySupported && (
            <fieldset className="rounded-xl border border-brand/45 bg-brand/[0.04] p-4">
              <legend className="px-1.5 text-[13px] font-semibold">When to send issues</legend>
              <div className="flex items-center gap-2.5">
                <Toggle checked={capacityOn} label="Limit by unfinished runs"
                  onChange={(on) => { if (on) { setCapacityLimit(4); setCapacityRoom(2); } else clearCapacity(); }} />
                <span className="text-[13px]">Only send when I have room</span>
              </div>
              {capacityOn && (
                <>
                  <p className="mt-3 text-[14px] leading-loose">
                    Use <Input aria-label="Unfinished-run limit" type="number" min={1} max={50}
                      className="mx-1 inline-block w-16! text-center" value={Number.isNaN(capacityLimit) ? "" : capacityLimit ?? ""}
                      onChange={(e) => setCapacityLimit(e.target.value === "" ? NaN : Number(e.target.value))} /> unfinished runs as my limit. Wait until there's room for at least <Input
                      aria-label="Room needed to send" type="number" min={1} max={capacityLimit ?? 50}
                      className="mx-1 inline-block w-16! text-center" value={Number.isNaN(capacityRoom) ? "" : capacityRoom ?? ""}
                      onChange={(e) => setCapacityRoom(e.target.value === "" ? NaN : Number(e.target.value))} /> more, then send up to {batchInput} issue(s).
                  </p>
                  <p className="mt-1 text-[11px] text-faint">Leave the issue count blank to send as many as available room allows.</p>
                  <p className="mt-2 text-[11px] text-faint">
                    Counts your unfinished work across all repos, excluding chat and judge runs. Checked {capacityCadence(cron, timezone)}; other activity can exceed this limit.
                  </p>
                </>
              )}
            </fieldset>
          )}

          {/* A default prompt job's output mode IS editable (like max_issues for a default
              sweep). buildDefaultInput() sends output_mode for a prompt default, so without
              this control it could only ever re-send its initial value. outputMode seeds from
              the RAW override (editing?.output_mode, null → ""), never the resolved catalog
              mode, so "Job default" reflects an actually-cleared override. */}
          {isDefault && target === "prompt" && (
            <Field label="Output mode (optional)" htmlFor="sched-output-mode">
              <Select
                id="sched-output-mode"
                value={outputMode}
                onChange={(e) => setOutputMode(e.target.value)}
              >
                <option value="">Job default</option>
                <option value="mr">MR (idea file)</option>
                <option value="issues">Issues</option>
              </Select>
              <p className="mt-1 text-[11px] text-faint">
                How a prompt run delivers: MR opens a merge request from an idea file; Issues files a labeled <code className="rounded bg-raised px-1">proposal::&lt;slug&gt;</code> issue (not sweep-eligible until promoted). Leave as job default to inherit.
              </p>
            </Field>
          )}

          {/* Timing */}
          <SegmentedControl label="Timing" value={timing} onChange={changeTiming} options={TIMING_OPTIONS} />

          {timing === "recurring" ? (
            <Field label="Cadence" htmlFor="sched-preset">
              <div className="grid grid-cols-2 gap-2">
                <Select
                  id="sched-preset"
                  value={presetState.preset}
                  onChange={(e) => onPresetChange(e.target.value as CronPreset)}
                >
                  {PRESET_OPTIONS.map((o) => (
                    <option key={o.value} value={o.value}>
                      {o.label}
                    </option>
                  ))}
                </Select>
                {presetState.preset === "everyNMinutes" ? (
                  <Select aria-label="Every N minutes" value={presetState.everyN}
                    onChange={(e) => onEveryNChange(e.target.value)}>
                    {MINUTE_INTERVALS.map((n) => <option key={n} value={n}>{n}</option>)}
                  </Select>
                ) : presetState.preset === "everyNHours" ? (
                  <Input
                    type="number"
                    min={1}
                    max={23}
                    aria-label="Every N hours"
                    value={presetState.everyN}
                    onChange={(e) => onEveryNChange(e.target.value)}
                  />
                ) : presetState.preset === "custom" ? (
                  <div className="flex items-center px-1 text-xs text-faint">Set the cron below</div>
                ) : (
                  <Input
                    type="time"
                    aria-label="Time of day"
                    value={hhmm(presetState)}
                    onChange={(e) => onTimeChange(e.target.value)}
                  />
                )}
              </div>
            </Field>
          ) : (
            <Field label="Fire at" htmlFor="sched-runat">
              <Input
                id="sched-runat"
                type="datetime-local"
                value={runAtLocal}
                onChange={(e) => setRunAtLocal(e.target.value)}
              />
            </Field>
          )}

          {/* Advanced: raw cron + timezone */}
          <details
            open={advancedOpen}
            onToggle={(e) => setAdvancedOpen((e.currentTarget as HTMLDetailsElement).open)}
            className="border-t border-dashed border-edge pt-3"
          >
            <summary className="cursor-pointer text-xs font-medium text-brand">
              Advanced — raw cron &amp; timezone
            </summary>
            <div className="mt-3 space-y-3">
              {timing === "recurring" && (
                <Field label="Cron expression" htmlFor="sched-cron">
                  <Input
                    id="sched-cron"
                    className="font-mono"
                    value={cron}
                    onChange={(e) => onRawCronChange(e.target.value)}
                    placeholder="0 2 * * 1-5"
                  />
                  <p className="mt-1 text-[11px] text-faint">
                    Standard 5-field cron. The preset stays in sync; edit here to go beyond it
                    {presetState.preset === "custom" ? " (currently custom)" : ""}.
                  </p>
                </Field>
              )}
              <Field label="Timezone" htmlFor="sched-tz">
                <Input
                  id="sched-tz"
                  list="sched-tz-list"
                  value={timezone}
                  onChange={(e) => setTimezone(e.target.value)}
                  placeholder="UTC"
                />
                <datalist id="sched-tz-list">
                  {Array.from(new Set([browserTimezone(), ...COMMON_TIMEZONES])).map((tz) => (
                    <option key={tz} value={tz} />
                  ))}
                </datalist>
              </Field>
            </div>
          </details>

          {/* Keep provider, harness, model and token together so their defaults can be read in context. */}
          <fieldset className="space-y-3 rounded-xl border border-edge p-4">
            <legend className="px-1.5 text-[13px] font-semibold">Where it runs: harness, model &amp; token</legend>
            <p className="text-[11px] text-faint">
              Leave a field on Default to follow Settings. Harness is fixed when the schedule fires.
              A model pin is fixed when it fires; Default is read when a worker picks the run up.
            </p>

            {providerSupported && (
              <Field label="Provider" htmlFor="sched-provider">
                <Select
                  id="sched-provider"
                  value={provider ?? ""}
                  aria-describedby="sched-provider-help"
                  onChange={(e) => changeProvider(e.target.value)}
                >
                  <option value="">Account default</option>
                  <option value="none">{scheduleProviderLabel("none")}</option>
                  {candidates?.map((provider) => (
                    <option key={provider.id} value={provider.id}>
                      {providerOptionLabel(provider, candidates)}
                    </option>
                  ))}
                  {namedProvider && providerUnavailable && (
                    <option value={namedProvider} disabled>
                      {scheduleProviderLabel(namedProvider, namedProvider === savedProvider ? editing?.provider_name : pickedProvider?.name)}
                      {checkingProviders ? " (checking…)" : " (unavailable)"}
                    </option>
                  )}
                </Select>
                <p id="sched-provider-help" className="mt-1 text-[11px] text-faint">
                  {target === "sweep" && "Harness labels are checked on each issue when the sweep fires. "}
                  {!hasProviderContext
                    ? target === "issue" ? "Choose a repo and enter an issue number to find named providers." : "Choose a repo to find named providers."
                    : checkingProviders
                      ? "Checking available providers…"
                      : candidates === undefined
                        ? "Could not check named providers."
                        : candidates.length === 0 && "No named providers are available for this draft."}
                </p>
              </Field>
            )}

            {/* The harness picker also lets an editor clear any stored pin. */}
            {showHarnessPicker && (
              <Field label="Harness (optional)" htmlFor="sched-harness">
                <HarnessPicker
                  id="sched-harness"
                  label="Harness for this schedule"
                  value={harnessSel}
                  onChange={onHarnessChange}
                  inheritLabel={harnessInheritLabel(execLabels)}
                />
                <p className="mt-1 text-[11px] text-faint">Fixed when the schedule fires.</p>
              </Field>
            )}

            {/* Model override — shown for ALL targets (unlike guidance), in the common area.
                The vocabulary follows the EFFECTIVE harness, like the token picker below: an
                "inherit" pin that will resolve to Codex must offer Codex models, or the pick
                is accepted by the API and then dropped at claim (D6 fallback). */}
            <Field label="Model (optional)" htmlFor="sched-model">
              <ModelSelect
                id="sched-model"
                value={model}
                onChange={setModel}
                harness={scheduleModelHarness}
                defaultLabel={namedProvider ? "Default" : modelDefaultLabel(execLabels)}
              />
              <p className="mt-1 text-[11px] text-faint">
                A pin is fixed when the schedule fires; Default is read when a worker picks the run up.
              </p>
            </Field>
            {modelWarning && <Alert message={modelWarning} tone="warning" />}

            {/* PRD #1247 M6/M7: per-schedule Anthropic credential override, beside the model.
                HIDDEN for self_improve (that lane 409s an explicit override) and for a schedule
                that will EFFECTIVELY fire on Codex — an explicit pin, OR (M4a review fix) a
                Codex-only owner whose picker is hidden but who WILL resolve to Codex implicitly
                (a Codex run spends a Codex credential, never an Anthropic one — PRD #1429
                M4a) — each with a note in its place, so the modal never sends an override in
                either case. Inherit follows the worker binding. A self_improve run spends the
                judge's token on Claude (Settings → Run defaults → Token the judge spends) and the
                user's Codex credential on Codex, never the worker binding (issue #4968). */}
            {target === "self_improve" ? (
              <p className="text-[11px] text-faint">
                Self-improvement runs spend the judge's token on Claude (change it under Settings →
                Run defaults → Token the judge spends) and your Codex credential on Codex. No
                per-schedule override.
              </p>
            ) : namedProvider && credentialSel.mode === "inherit" ? (
              <p className="text-[11px] text-faint">A named provider uses its own key.</p>
            ) : scheduleStartsOnCodex && !(providerSupported && credentialSel.mode !== "inherit") ? (
              <p className="text-[11px] text-faint">
                This schedule fires on Codex — it spends a Codex credential, not an Anthropic
                token.
              </p>
            ) : (
              <Field label="Anthropic token (optional)" htmlFor="sched-token">
                <TokenPicker
                  id="sched-token"
                  label="Anthropic token for this schedule"
                  value={credentialSel}
                  onChange={onCredentialChange}
                  tokens={tokens}
                />
                <p className="mt-1 text-[11px] text-faint">
                  Runs fired by this schedule spend this token. Leave on Default to follow the
                  worker&rsquo;s binding.
                </p>
              </Field>
            )}

            {/* PRD #305: apply the run model to every subagent. Always enabled — first-class
                on Default (the applied model is the same one the lead resolves). Editable on a
                catalog default too (issue #691): the server now accepts it on a default patch,
                so it is a first-class run option on every schedule. */}
            <div className="flex items-start gap-3">
              <Toggle
                checked={overrideSubagentModel}
                onChange={setOverrideSubagentModel}
                label="Use the run's resolved model for subagents too"
              />
              <span className="text-[13px] text-fg">
                Use the run&rsquo;s resolved model for subagents too
                <span className="block text-[11px] text-faint">
                  On: overrides every subagent&rsquo;s own model pin. Off: subagents with their own pin keep it;
                  the rest follow the lead. Effort is not changed.
                </span>
              </span>
            </div>

            <SchedulePreviewPanel result={executionPreview} bothUsable={showHarnessPicker} />
          </fieldset>

          {/* Options */}
          <div className="space-y-3">
            <span className="text-xs font-semibold uppercase tracking-wide text-muted">Run options</span>
            <div className="flex items-start gap-3">
              <Toggle checked={waitOnLimit} onChange={setWaitOnLimit} label="Wait on usage limit" />
              <span className="text-[13px] text-fg">
                Wait on usage limit
                <span className="block text-[11px] text-faint">
                  Park the run until its usage-limit window reopens instead of failing it
                </span>
              </span>
            </div>
            {/* PRD #841: MR-review-rework is TRI-STATE (inherit/on/off), so a 3-way
                <Select> rather than a plain Toggle. Inherit (the default, D5) means runs
                this schedule fires follow the owner's global Settings default. */}
            <Field label="Auto-rework MR review comments" htmlFor="sched-mr-rework">
              <Select
                id="sched-mr-rework"
                value={mrRework === null ? "inherit" : mrRework ? "on" : "off"}
                onChange={(e) =>
                  setMrRework(
                    e.target.value === "inherit" ? null : e.target.value === "on",
                  )
                }
              >
                <option value="inherit">{mrReworkInheritLabel(ownerLabels.loaded, ownerLabels.mrRework)}</option>
                <option value="on">On</option>
                <option value="off">Off</option>
              </Select>
              <p className="mt-1 text-[11px] text-faint">
                Auto-rework this schedule's MRs when reviewers leave comments. Default follows your account setting.
              </p>
            </Field>
            {/* A self_improve run is always auto-approved (the server forces auto_approve=true),
                so hide the toggle rather than misrepresent a fixed value as a user choice. */}
            {target !== "self_improve" && (
              <div className="flex items-start gap-3">
                <Toggle checked={autoApprove} onChange={onAutoApproveChange} label="Auto-approve the plan" />
                <span className="text-[13px] text-fg">
                  Auto-approve the plan
                  <span className="block text-[11px] text-faint">
                    Skip the approval gate so unattended runs proceed (like autopilot). Off = the run waits at the gate.
                  </span>
                </span>
              </div>
            )}
            {target === "ci_watch" && <CIWatchApproveNote />}
            {!isEdit && (
              <div className="flex items-start gap-3">
                <Toggle checked={enabled} onChange={setEnabled} label="Enabled" />
                <span className="text-[13px] text-fg">
                  Enabled
                  <span className="block text-[11px] text-faint">
                    Off = create the schedule paused; it won't fire until you resume it.
                  </span>
                </span>
              </div>
            )}
          </div>

          {/* Next fires preview */}
          <div className="rounded-lg border border-edge bg-ink/50 inset-panel px-3 py-2.5">
            <p className="mb-1.5 font-mono text-[10px] font-semibold uppercase tracking-wider text-muted">
              Next fires
            </p>
            {previewError ? (
              <p className="text-xs text-danger">This timing is not valid yet.</p>
            ) : fires.length === 0 ? (
              <p className="text-xs text-faint">Nothing to preview yet.</p>
            ) : (
              <ul className="space-y-1">
                {fires.map((f) => (
                  <li key={f} className="flex gap-2 font-mono text-xs tabular-nums text-fg">
                    <span>{formatFire(f, timezone)}</span>
                    <span className="text-faint">{relativeFromNow(f)}</span>
                  </li>
                ))}
              </ul>
            )}
            {timing === "recurring" && presetState.preset !== "custom" && (
              <p className="mt-1.5 text-[11px] text-faint">{humanizeCron(cron)} · {timezone}</p>
            )}
          </div>
        </div>

        {/* Footer */}
        <div className="flex flex-wrap items-center justify-between gap-x-3 gap-y-2 border-t border-edge bg-ink/40 inset-panel px-5 py-3.5">
          <span className="hidden min-w-0 flex-1 truncate text-[11px] text-faint sm:block">{footerSummary}</span>
          <div className="ml-auto flex min-w-0 max-w-full flex-wrap items-center justify-end gap-2">
            {isEdit && (
              <Button type="button" variant="danger" size="sm" onClick={remove} disabled={deleting || saving}>
                <TrashIcon /> {deleting ? "Deleting…" : "Delete"}
              </Button>
            )}
            {isDefault && onCloneToEdit && editing && (
              <Button
                type="button"
                variant="secondary"
                size="sm"
                onClick={() => onCloneToEdit(editing)}
                disabled={saving || deleting}
              >
                <CopyIcon /> Clone to edit
              </Button>
            )}
            <Button type="button" variant="secondary" onClick={onClose} disabled={saving}>
              Cancel
            </Button>
            <Button type="submit" disabled={saving || !canSubmit()}>
              {saving ? "Saving…" : isEdit ? "Save changes" : "Create schedule"}
            </Button>
          </div>
        </div>
      </form>
    </div>
  );
}

// BakedTargetDetail renders a catalog default's catalog-owned fields read-only (PRD
// #589): the target as a static line, and the sealed prompt (prompt target) or the
// selector labels + baked guidance (sweep target). The 🔒 marker and the mono block
// signal "shipped and sealed" — these are edited by cloning to a user row, not here.
function BakedTargetDetail({
  target,
  prompt,
  labels,
  bakedGuidance,
}: {
  target: ScheduleTarget;
  prompt: string;
  labels: string[];
  bakedGuidance: string;
}) {
  const { uziLabel } = useAuth();
  return (
    <div className="space-y-3">
      <div className="flex items-center gap-2">
        <span className="text-xs font-semibold uppercase tracking-wide text-muted">Target</span>
        <span className="inline-flex items-center gap-1 text-[13px] font-semibold text-fg">
          <span aria-hidden="true" className="text-muted">
            <LockIcon />
          </span>
          {target === "sweep"
            ? "Label sweep"
            : target === "prompt"
              ? "Prompt"
              : target === "self_improve"
                ? "Self-improvement"
                : target === "ci_watch"
                  ? CI_WATCH_TARGET_NAME
                  : "Issue"}
          <span className="text-[11px] font-normal text-faint">· baked into the default</span>
        </span>
      </div>

      {/* A self_improve default carries no prompt, labels, or guidance — its tracking
          issue is resolved at fire time — so there is no baked text to seal. Only the
          cadence/model editors below apply. */}
      {target === "self_improve" && (
        <p className="text-[12px] text-faint">
          No baked prompt or labels — this default audits uzi's own codebase and opens one
          improvement MR per cycle. Edit its cadence and model below.
        </p>
      )}

      {target === "sweep" && (
        <div className="space-y-1.5">
          <span className="block text-sm font-medium text-muted">Labels</span>
          <div className="flex flex-wrap gap-1.5">
            {labels.length === 0 ? (
              <span className="text-[12px] text-faint">the {uziLabel} label</span>
            ) : (
              labels.map((l) => (
                <span
                  key={l}
                  className="inline-flex items-center rounded-md border border-edge bg-raised px-2 py-0.5 font-mono text-[11px] text-muted"
                >
                  {l}
                </span>
              ))
            )}
          </div>
        </div>
      )}

      {target !== "self_improve" && (
        <BakedBlock
          label={target === "sweep" ? "Baked guidance" : target === "ci_watch" ? "Baked instructions" : "Baked prompt"}
          text={target === "sweep" ? bakedGuidance : prompt}
        />
      )}
    </div>
  );
}

// BakedBlock is the read-only, sealed catalog text: a labelled mono panel with a brand
// left-border, distinguishing catalog-owned wording from the editable fields around it.
function BakedBlock({ label, text }: { label: string; text: string }) {
  return (
    <div className="space-y-1.5">
      <span className="flex items-center gap-1.5 text-sm font-medium text-muted">
        <span aria-hidden="true">
          <LockIcon />
        </span>
        {label} <span className="text-[11px] font-normal text-faint">(read-only)</span>
      </span>
      <div className="max-h-52 overflow-y-auto whitespace-pre-wrap rounded-lg border border-edge border-l-2 border-l-brand/60 bg-ink/50 inset-panel px-3 py-2.5 font-mono text-[12px] leading-relaxed text-muted">
        {text || "—"}
      </div>
      <p className="text-[11px] text-faint">
        This wording ships with the default. To change it, clone the default to an editable copy.
      </p>
    </div>
  );
}

// CIWatchApproveNote explains why a ci_watch schedule's auto-approve starts off (PRD
// #2865 D10). The schedule's CI detail panel shows the same note.
export function CIWatchApproveNote() {
  return (
    <p className="rounded-lg border border-info/40 bg-info/10 px-3 py-2 text-[12px] leading-relaxed text-info">
      {CI_WATCH_APPROVE_NOTE}
    </p>
  );
}

// formatFire renders one preview instant. The API returns UTC; we render in the
// schedule's chosen timezone so the preview reads the way the schedule fires.
function formatFire(iso: string, timezone: string): string {
  const d = new Date(iso);
  if (Number.isNaN(d.getTime())) return iso;
  try {
    return new Intl.DateTimeFormat(undefined, {
      weekday: "short",
      day: "2-digit",
      month: "short",
      hour: "2-digit",
      minute: "2-digit",
      timeZone: timezone,
    }).format(d);
  } catch {
    return d.toISOString();
  }
}

// relativeFromNow renders a compact "in 6h 12m" / "in 2d 6h" hint.
export function relativeFromNow(iso: string): string {
  const d = new Date(iso).getTime();
  if (Number.isNaN(d)) return "";
  const ms = d - Date.now();
  if (ms <= 0) return "now";
  const mins = Math.round(ms / 60000);
  const days = Math.floor(mins / 1440);
  const hours = Math.floor((mins % 1440) / 60);
  const rem = mins % 60;
  if (days > 0) return `in ${days}d ${hours}h`;
  if (hours > 0) return `in ${hours}h ${rem}m`;
  return `in ${rem}m`;
}
