// Repos home: the projects the bot can see. Enabling one starts tracking its
// issues on a kanban board.

import { useCallback, useEffect, useRef, useState } from "react";
import { Link } from "react-router-dom";
import { api, ApiError, isHttpsUrl, type AgentSource, type ForgeConnection, type IssueTrackerConnection, type IssueTrackerLinkResult, type GuardrailFinding, type ProjectSyncOwnerKind, type ProjectSyncStatus, type Repo, type ToolAllowlistEntry } from "../lib/api";
import { errorMessage } from "../lib/apiError";
import { repoFindings } from "../lib/privilege";
import { useAuth } from "../auth/AuthContext";
import { Alert, Badge, Button, Card, cx, EmptyState, Input, ListSkeleton, PageHeader, Select, Textarea, Toggle } from "../components/ui";
import { PipelineBadge } from "../components/PipelineBadge";
import { RepoSetupChip } from "../components/RepoSetupChip";
import { RepoEnvPanel } from "../components/RepoEnvPanel";
import { RepoAgentSourceSetting } from "../components/RepoAgentSourceSetting";
import { Modal } from "../components/Modal";
import { BoardIcon, XIcon } from "../components/icons";
import { DocLink } from "../components/DocLink";
import { DOC_GITHUB_PROJECT_SYNC, DOC_REPO_AGENTS } from "../lib/doclinks";
import { selectedForge } from "../lib/prefs";
import { CAPABILITY_VOCABULARY } from "../lib/capabilityVocabulary";
import { useDemoMode } from "../lib/demoMode";
import { maskEmail, maskHost, maskRepoPath, maskUsername } from "../lib/demoMask";
import { stripUnsafeChars } from "../lib/safeText";
import { issueTrackerKindLabel } from "../lib/issueTrackerText";
import { IssueTrackerLinkDialog } from "../components/IssueTrackerLinkDialog";
import { IssueTrackerStatesPanel } from "../components/IssueTrackerStatesPanel";

export function Repos() {
  // The guardrail override write is admin-only (PRD #66 D8): a member sees the block
  // and a pointer to ask an admin, never an Allow/Revoke control.
  const { user, vaultUnlocked } = useAuth();
  const isAdmin = user?.is_admin ?? false;
  const demo = useDemoMode();
  const [connections, setConnections] = useState<ForgeConnection[]>([]);
  const [connectionId, setConnectionId] = useState("");
  const [repos, setRepos] = useState<Repo[]>([]);
  const [error, setError] = useState("");
  const [loading, setLoading] = useState(true);
  const [refreshing, setRefreshing] = useState(false);
  const [busyId, setBusyId] = useState<string | null>(null);
  // A 422 enable-guardrail refusal, tied to the repo it refused (issue #1432) rather
  // than a page-level banner, so the row can offer a "Request admin approval"
  // affordance when the block is WAIVABLE. violations render below the page Alert as
  // before (PRD #345); findings + waivable drive the per-repo request CTA. waivable is
  // absent on the pre-#1432 422 shape, so it is read as false (never offer a doomed
  // request against a protection that cannot be waived).
  const [enableRefusal, setEnableRefusal] = useState<{
    repoId: string;
    violations: string[];
    findings: GuardrailFinding[];
    waivable: boolean;
  } | null>(null);
  // The error / refusal banner renders above the repo list, so a click far down a long
  // list would otherwise fail off-screen and read as "nothing happened".
  const bannerRef = useRef<HTMLDivElement | null>(null);
  useEffect(() => {
    if (error || enableRefusal) bannerRef.current?.scrollIntoView?.({ block: "nearest", behavior: reducedMotion() ? "auto" : "smooth" });
  }, [error, enableRefusal]);
  // The repo whose "Trusted repo" panel is currently expanded. The panel groups a
  // master control over two independently-revocable capabilities — Repo skills and
  // Repo instructions (PRD #246). It renders OUTSIDE the horizontally-scrolling
  // table so its security copy is never clipped at narrow widths.
  const [trustRepoId, setTrustRepoId] = useState<string | null>(null);
  // Enabling the master is a trust decision, so it is gated behind a confirm step;
  // this holds the repo whose enable-confirm is showing. Disabling (master or a
  // sub-toggle) is immediate, matching the existing opt-in patterns.
  const [confirmTrustId, setConfirmTrustId] = useState<string | null>(null);
  // Explicit per-repo remove (PRD #357): the disabled repo whose row-inline
  // "Confirm remove / Cancel" affordance is showing. Its own state, distinct from
  // confirmTrustId — that confirm renders in the panel OUTSIDE the table, this one
  // stays in the row's action cell.
  const [confirmRemoveId, setConfirmRemoveId] = useState<string | null>(null);
  // Per-capability busy state so each PATCH disables only its own control.
  const [skillsBusyId, setSkillsBusyId] = useState<string | null>(null);
  const [claudemdBusyId, setClaudemdBusyId] = useState<string | null>(null);
  const [trustBusyId, setTrustBusyId] = useState<string | null>(null);
  const [agentSourceBusyId, setAgentSourceBusyId] = useState<string | null>(null);
  // The repo whose "Code cross-check" panel is expanded (PRD #2170 M3). Like the
  // Trusted-repo panel it renders OUTSIDE the scrolling table. Its two inputs are a
  // draft saved together in one PATCH: owner guidance and the checker's own
  // CLAUDE.md consent (separate from the lead's Repo instructions above).
  const [crossCheckRepoId, setCrossCheckRepoId] = useState<string | null>(null);
  const [guidanceDraft, setGuidanceDraft] = useState("");
  const [checkerClaudemdDraft, setCheckerClaudemdDraft] = useState(false);
  const [crossCheckBusy, setCrossCheckBusy] = useState(false);
  // The panel's current repo and the latest save, read after an await: a save that resolves
  // after the owner opened another repo's panel must not write into that repo's draft.
  const crossCheckRepoIdRef = useRef<string | null>(null);
  crossCheckRepoIdRef.current = crossCheckRepoId;
  const crossCheckSaveSeq = useRef(0);
  // Inline, inside the panel (like the Project-sync panel): a refusal belongs next
  // to the field it is about, not in the page Alert far above the table.
  const [crossCheckError, setCrossCheckError] = useState("");
  // "Saved" confirmation, cleared by the next edit so it never describes a draft.
  const [crossCheckSaved, setCrossCheckSaved] = useState(false);
  // Tool profile picker (PRD #18 M4): the repo whose package picker is open, the
  // admin allowlist (loaded once), the currently-selected package strings for the
  // open repo, and the in-flight save.
  const [toolsRepoId, setToolsRepoId] = useState<string | null>(null);
  const [allowlist, setAllowlist] = useState<ToolAllowlistEntry[] | null>(null);
  const [toolSelection, setToolSelection] = useState<Set<string>>(new Set());
  const [toolsBusy, setToolsBusy] = useState(false);
  // Environment variables panel (PRD #4416 M1): the repo whose panel is open. The panel
  // reports the live count back so the row badge follows adds and deletes.
  const [envRepoId, setEnvRepoId] = useState<string | null>(null);
  const setEnvLiveCount = useCallback(
    (n: number) => {
      setRepos((prev) => prev.map((r) => (r.id === envRepoId && r.env_var_count !== n ? { ...r, env_var_count: n } : r)));
    },
    [envRepoId],
  );
  // GitHub Projects v2 sync panel (PRD #534): the repo whose sync panel is open,
  // the fetched status (null until loaded, or when the repo is not linked), and
  // the load/action flags. The panel renders OUTSIDE the table like the Trusted/
  // Tools panels. syncLinked distinguishes a 200 (linked → readout) from a 404
  // (not linked → provision/adopt forms); a non-404 fetch error goes in syncError.
  const [syncRepoId, setSyncRepoId] = useState<string | null>(null);
  const [syncStatus, setSyncStatus] = useState<ProjectSyncStatus | null>(null);
  const [syncLinked, setSyncLinked] = useState(false);
  const [syncLoading, setSyncLoading] = useState(false);
  const [syncBusy, setSyncBusy] = useState(false);
  // After uzi creates its own "uzi Status" field (provision or auto-create), the
  // GitHub board still groups by the built-in Status, so the values uzi writes stay
  // invisible until the user switches the board's "Column by" to "uzi Status". Set
  // on those actions; a persistent panel hint tells them to make that switch. Reset
  // whenever the panel reloads (loadSyncStatus) so it only follows the action.
  const [columnByHint, setColumnByHint] = useState(false);
  // Inline error for the sync panel (load or action). 409 → "ask an admin" copy;
  // 422 → GitHub-only/scope copy. Rendered inside the panel, not the page Alert.
  const [syncError, setSyncError] = useState("");
  // Provision + Adopt form fields, reset each time the panel opens.
  const [provisionOwnerKind, setProvisionOwnerKind] = useState<ProjectSyncOwnerKind>("user");
  const [provisionTitle, setProvisionTitle] = useState("");
  const [adoptOwnerKind, setAdoptOwnerKind] = useState<ProjectSyncOwnerKind>("user");
  const [adoptProjectNumber, setAdoptProjectNumber] = useState("");
  // Owner type of the repo, for the Adopt-first Provision feasibility nudge (PRD
  // #576 M1): fetched (resiliently) when the panel opens for a NOT-linked repo.
  // "User" → Provision is infeasible (disabled with a reason); "Organization" →
  // Provision is available; null → unresolved/error → fall back to both enabled.
  const [syncOwnerType, setSyncOwnerType] = useState<"User" | "Organization" | null>(null);
  // Board access (PRD #557), inside the linked readout. Visibility is fetched
  // lazily when the panel opens, in its OWN call (D4): null = not-yet-loaded or
  // unavailable (toggle disabled), true/false = the board's public flag.
  // A visibility fetch/toggle failure lands in syncVisibilityError — a small
  // inline caption — so it never blows away the whole linked readout.
  const [syncPublic, setSyncPublic] = useState<boolean | null>(null);
  const [syncVisibilityError, setSyncVisibilityError] = useState("");
  const [syncVisibilityBusy, setSyncVisibilityBusy] = useState(false);
  // Write-only sharing (D2): GitHub exposes no collaborator list, so we grant/
  // revoke by username and remember just the usernames granted THIS session so a
  // revoke affordance and a transient confirmation can show for them.
  const [shareUsername, setShareUsername] = useState("");
  const [sharedThisSession, setSharedThisSession] = useState<string[]>([]);
  const [shareBusy, setShareBusy] = useState(false);
  const [shareError, setShareError] = useState("");
  const [shareConfirmation, setShareConfirmation] = useState("");
  // The guardrail Allow-anyway modal (PRD #66 M9, D8): the repo whose modal is open,
  // the admin's reason, and the in-flight POST. Revoke reuses overrideBusyId.
  const [allowRepoId, setAllowRepoId] = useState<string | null>(null);
  const [allowReason, setAllowReason] = useState("");
  const [allowBusy, setAllowBusy] = useState(false);
  // Submit error for the Allow-anyway modal, rendered INSIDE the dialog (a page-level
  // Alert would sit behind the backdrop, unseen). Distinct from the page `error`.
  const [allowError, setAllowError] = useState("");
  const [overrideBusyId, setOverrideBusyId] = useState<string | null>(null);
  // The member "Request admin approval" modal (issue #1432): the repo whose modal is
  // open, the member's reason, the in-flight POST, and the inline submit error. Cloned
  // from the admin Allow-anyway modal state above — same required-reason pattern, but
  // it POSTs the member override-request endpoint instead of the admin override.
  const [requestRepoId, setRequestRepoId] = useState<string | null>(null);
  // Issue trackers (PRD #4173 M6): the link dialog's repo, the States panel's repo, and
  // the issue tracker connections, read only once a listed repo is linked, to name the
  // kind on its row. The States panel returns focus to its row trigger on close.
  const [linkRepoId, setLinkRepoId] = useState<string | null>(null);
  const [statesRepoId, setStatesRepoId] = useState<string | null>(null);
  const [issueTrackerConns, setIssueTrackerConns] = useState<IssueTrackerConnection[] | null>(null);
  const statesTriggerRef = useRef<HTMLButtonElement | null>(null);
  const [requestReason, setRequestReason] = useState("");
  const [requestBusy, setRequestBusy] = useState(false);
  const [requestError, setRequestError] = useState("");
  // Focus management: remember the cell trigger so focus returns to it when the
  // panel closes, and move focus into the panel (its master switch) when it opens.
  const trustTriggerRef = useRef<HTMLButtonElement | null>(null);
  const trustPanelRef = useRef<HTMLDivElement | null>(null);
  // The enable-confirm block; when it opens, focus moves to its primary button
  // ("Mark as trusted", the first button inside) so a screen-reader user hears it —
  // the master switch's aria-checked stays false until the PATCH lands.
  const confirmTrustRef = useRef<HTMLDivElement | null>(null);
  // The row-inline remove-confirm block; when it opens, focus moves to its primary
  // button ("Confirm remove", the first button inside) for screen-reader users —
  // same a11y pattern as the trust confirm above.
  const confirmRemoveRef = useRef<HTMLDivElement | null>(null);
  // Focus management for the Project-sync panel (PRD #534): remember its cell
  // trigger so focus returns to it on close, and move focus into the panel on open.
  const syncTriggerRef = useRef<HTMLButtonElement | null>(null);
  const syncPanelRef = useRef<HTMLDivElement | null>(null);
  // Code cross-check panel focus: return to the cell trigger on close, and move
  // focus to the guidance field (the panel's first input) on open.
  const crossCheckTriggerRef = useRef<HTMLButtonElement | null>(null);
  const crossCheckPanelRef = useRef<HTMLDivElement | null>(null);
  useEffect(() => {
    if (trustRepoId) trustPanelRef.current?.querySelector<HTMLButtonElement>("button")?.focus();
  }, [trustRepoId]);
  useEffect(() => {
    if (crossCheckRepoId) crossCheckPanelRef.current?.querySelector<HTMLTextAreaElement>("textarea")?.focus();
  }, [crossCheckRepoId]);
  useEffect(() => {
    if (confirmTrustId) confirmTrustRef.current?.querySelector<HTMLButtonElement>("button")?.focus();
  }, [confirmTrustId]);
  useEffect(() => {
    if (confirmRemoveId) confirmRemoveRef.current?.querySelector<HTMLButtonElement>("button")?.focus();
  }, [confirmRemoveId]);

  const closeTrust = () => {
    setTrustRepoId(null);
    setConfirmTrustId(null);
    trustTriggerRef.current?.focus();
  };

  // Open (or close, on a second click) the Code cross-check panel, seeding the
  // draft from the repo's saved inputs so an abandoned edit never carries over.
  const toggleCrossCheck = (repo: Repo, trigger: HTMLButtonElement) => {
    crossCheckTriggerRef.current = trigger;
    setCrossCheckError("");
    setCrossCheckSaved(false);
    // Any save still in flight is superseded: it no longer owns the draft or the busy flag.
    crossCheckSaveSeq.current++;
    setCrossCheckBusy(false);
    if (crossCheckRepoId === repo.id) {
      setCrossCheckRepoId(null);
      return;
    }
    setGuidanceDraft(repo.code_cross_check_guidance ?? "");
    setCheckerClaudemdDraft(repo.cross_check_repo_instructions_enabled ?? false);
    setCrossCheckRepoId(repo.id);
  };

  const closeCrossCheck = () => {
    setCrossCheckRepoId(null);
    setCrossCheckError("");
    crossCheckTriggerRef.current?.focus();
  };

  // One PATCH for both inputs. A blank field clears the guidance (null), so an
  // empty or whitespace-only text never reaches the checker's brief.
  const saveCrossCheck = async (repo: Repo) => {
    const seq = ++crossCheckSaveSeq.current;
    // True only while this repo's panel is still the one open (and this is the latest save).
    const current = () => crossCheckRepoIdRef.current === repo.id && crossCheckSaveSeq.current === seq;
    setCrossCheckError("");
    setCrossCheckSaved(false);
    setCrossCheckBusy(true);
    try {
      const { repo: updated } = await api.setRepoCodeCrossCheckInputs(repo.id, {
        code_cross_check_guidance: guidanceDraft.trim() === "" ? null : guidanceDraft,
        cross_check_repo_instructions_enabled: checkerClaudemdDraft,
      });
      // The saved row is the repo's own truth wherever the panel is.
      setRepos((prev) => prev.map((r) => (r.id === updated.id ? updated : r)));
      if (current()) {
        setGuidanceDraft(updated.code_cross_check_guidance ?? "");
        setCheckerClaudemdDraft(updated.cross_check_repo_instructions_enabled ?? false);
        setCrossCheckSaved(true);
      }
    } catch (err) {
      if (current()) setCrossCheckError(errorMessage(err, "Save failed"));
    } finally {
      if (crossCheckSaveSeq.current === seq) setCrossCheckBusy(false);
    }
  };

  // Load the repo's Projects-sync status (PRD #534). A 404 is the expected "not
  // linked yet" signal — treated as a state, not an error — so the panel shows
  // the provision/adopt forms. Any other failure lands in syncError.
  const loadSyncStatus = useCallback(async (repoId: string) => {
    setSyncError("");
    // Board-access state is per-board; reset it on every (re)load so state from a
    // previously linked board never bleeds onto a re-linked one. provision/adopt/
    // disable re-enter here WITHOUT the panel-open reset effect, so this — not that
    // effect — is the single place that clears it (PRD #557 review).
    setSyncPublic(null);
    setSyncVisibilityError("");
    setShareUsername("");
    setSharedThisSession([]);
    setShareError("");
    setShareConfirmation("");
    setSyncOwnerType(null);
    // Only the provision/auto-create success paths re-raise this (right after this
    // load); a plain (re)load must clear it so the hint follows the action, not the board.
    setColumnByHint(false);
    setSyncLoading(true);
    try {
      const status = await api.getProjectSyncStatus(repoId);
      setSyncStatus(status);
      setSyncLinked(true);
      // Board visibility is a SEPARATE live-forge call (D4), only worth making
      // once we know the repo is linked. Its own try/catch: a failure sets a
      // small inline caption and leaves syncPublic=null (toggle disabled) — it
      // must NOT set the big syncError alert or break the rest of the readout.
      try {
        const vis = await api.getProjectSyncVisibility(repoId);
        setSyncPublic(vis.public);
      } catch (visErr) {
        setSyncPublic(null);
        // Route the read failure through the SAME mapper as the toggle write
        // (syncErrorMessage), so the same 409/422 cause renders identical friendly
        // copy whether it surfaced on read or on write (#569 finding #3).
        setSyncVisibilityError(syncErrorMessage(visErr));
      }
    } catch (err) {
      if (err instanceof ApiError && err.status === 404) {
        setSyncStatus(null);
        setSyncLinked(false);
        // Not linked: resolve the owner type for the Provision feasibility nudge
        // (PRD #576 M1). Resilient — any failure leaves it null, which falls back
        // to showing BOTH paths fully enabled (current behavior).
        try {
          const ot = await api.getProjectSyncOwnerType(repoId);
          setSyncOwnerType(ot?.owner_type ?? null);
        } catch {
          setSyncOwnerType(null);
        }
      } else {
        setSyncStatus(null);
        setSyncLinked(false);
        setSyncError(errorMessage(err, "Failed to load the sync status"));
      }
    } finally {
      setSyncLoading(false);
    }
  }, []);

  // On open, reset the forms and (re)load status; move focus into the panel.
  useEffect(() => {
    if (!syncRepoId) return;
    setSyncError("");
    setProvisionOwnerKind("user");
    setProvisionTitle("");
    setAdoptOwnerKind("user");
    setAdoptProjectNumber("");
    // Board-access state is reset inside loadSyncStatus (the single place that owns
    // it, so provision/adopt/disable re-entries clear it too — PRD #557 review).
    loadSyncStatus(syncRepoId);
    syncPanelRef.current?.querySelector<HTMLButtonElement>("button")?.focus();
  }, [syncRepoId, loadSyncStatus]);

  const closeSync = () => {
    setSyncRepoId(null);
    syncTriggerRef.current?.focus();
  };

  // Map a sync-action failure to inline copy. 409 is ErrProjectSyncDisabled (the
  // instance flag is off — v1 also folds already-linked into this copy per D3);
  // 422 is not-GitHub / unsupported / missing-scope.
  const syncErrorMessage = (err: unknown): string => {
    if (err instanceof ApiError) {
      if (err.status === 409)
        return "Projects sync is turned off for this instance — ask an admin to enable it.";
      if (err.status === 422)
        return (
          err.message ||
          "This repo can't use Projects sync (GitHub repos only, and your token needs project scope)."
        );
      return err.message;
    }
    return "Something went wrong. Please try again.";
  };

  const provisionSync = async (repoId: string) => {
    setSyncError("");
    setSyncBusy(true);
    try {
      await api.provisionProjectSync(repoId, {
        owner_kind: provisionOwnerKind,
        title: provisionTitle.trim() || undefined,
      });
      await loadSyncStatus(repoId);
      // Provision creates a "uzi Status" field; nudge the user to group the board by it.
      setColumnByHint(true);
    } catch (err) {
      setSyncError(syncErrorMessage(err));
    } finally {
      setSyncBusy(false);
    }
  };

  const adoptSync = async (repoId: string) => {
    const num = Number(adoptProjectNumber);
    if (!Number.isInteger(num) || num <= 0) {
      setSyncError("Enter the project's number (a positive whole number).");
      return;
    }
    setSyncError("");
    setSyncBusy(true);
    try {
      await api.adoptProjectSync(repoId, { project_number: num, owner_kind: adoptOwnerKind });
      await loadSyncStatus(repoId);
    } catch (err) {
      setSyncError(syncErrorMessage(err));
    } finally {
      setSyncBusy(false);
    }
  };

  // Re-seed an already-linked board (PRD #576 M3): re-reads the Status field so
  // newly-added options resolve, then reloads status so the skipped-columns list and
  // health reflect the result. Reuses the syncBusy pattern from adopt/provision.
  const resyncSync = async (repoId: string) => {
    setSyncError("");
    setSyncBusy(true);
    try {
      await api.resyncProjectSync(repoId);
      await loadSyncStatus(repoId);
    } catch (err) {
      setSyncError(syncErrorMessage(err));
    } finally {
      setSyncBusy(false);
    }
  };

  // Safe column auto-create (PRD #576 M6): create a fresh uzi-owned "uzi Status" field
  // carrying every board column and switch the link to it, so the skipped columns start
  // syncing without a manual GitHub edit. Reuses the syncBusy pattern; reloads status so
  // the (now empty) skipped-columns list and health reflect the result.
  const autocreateSyncColumns = async (repoId: string) => {
    setSyncError("");
    setSyncBusy(true);
    try {
      await api.autocreateProjectSyncColumns(repoId);
      await loadSyncStatus(repoId);
      // Auto-create switches the link to a fresh "uzi Status" field; nudge the user to
      // group the board by it, or the values uzi writes stay hidden behind built-in Status.
      setColumnByHint(true);
    } catch (err) {
      setSyncError(syncErrorMessage(err));
    } finally {
      setSyncBusy(false);
    }
  };

  const disableSync = async (repoId: string) => {
    setSyncError("");
    setSyncBusy(true);
    try {
      await api.disableProjectSync(repoId);
      await loadSyncStatus(repoId);
    } catch (err) {
      setSyncError(syncErrorMessage(err));
    } finally {
      setSyncBusy(false);
    }
  };

  // Board access — visibility toggle + write-only sharing (PRD #557). All three
  // route failures through inline copy near their control, never the top Alert.

  // Flip the board's public flag. Awaits the PUT and adopts the response's
  // `public` (authoritative), so the toggle reflects true state; an error keeps
  // the last-known value and shows an inline caption.
  const toggleVisibility = async (repoId: string, next: boolean) => {
    setSyncVisibilityError("");
    setSyncVisibilityBusy(true);
    try {
      const vis = await api.setProjectSyncVisibility(repoId, next);
      setSyncPublic(vis.public);
    } catch (err) {
      setSyncVisibilityError(syncErrorMessage(err));
    } finally {
      setSyncVisibilityBusy(false);
    }
  };

  // Map a share/unshare failure to inline copy. 422 is a bad username
  // (ErrProjectSyncUserNotFound); everything else reuses the shared mapping.
  const shareErrorMessage = (err: unknown, username: string): string => {
    if (err instanceof ApiError && err.status === 422)
      return `No GitHub user named "${username}".`;
    return syncErrorMessage(err);
  };

  const shareSync = async (repoId: string) => {
    const username = shareUsername.trim();
    setShareError("");
    setShareConfirmation("");
    if (!username) {
      setShareError("Enter a GitHub username.");
      return;
    }
    setShareBusy(true);
    try {
      await api.shareProjectSync(repoId, username);
      setSharedThisSession((prev) => (prev.includes(username) ? prev : [...prev, username]));
      setShareUsername("");
      setShareConfirmation(`Shared with ${username} as Reader.`);
    } catch (err) {
      setShareError(shareErrorMessage(err, username));
    } finally {
      setShareBusy(false);
    }
  };

  const unshareSync = async (repoId: string, username: string) => {
    setShareError("");
    setShareConfirmation("");
    setShareBusy(true);
    try {
      await api.unshareProjectSync(repoId, username);
      setSharedThisSession((prev) => prev.filter((u) => u !== username));
      setShareConfirmation(`Revoked ${username}'s access.`);
    } catch (err) {
      setShareError(shareErrorMessage(err, username));
    } finally {
      setShareBusy(false);
    }
  };

  useEffect(() => {
    (async () => {
      try {
        const { connections } = await api.listConnections();
        setConnections(connections);
        if (connections.length > 0) {
          // Prefer the remembered connection, but validate it against the live
          // list — a since-deleted connection falls back to the first (issue #578).
          const remembered = selectedForge.get();
          const match = remembered && connections.some((c) => c.id === remembered) ? remembered : connections[0].id;
          setConnectionId(match);
        }
      } catch (err) {
        setError(errorMessage(err, "Failed to load connections"));
      } finally {
        setLoading(false);
      }
    })();
  }, []);

  const loadProjects = useCallback(async (connId: string) => {
    if (!connId) return;
    setError("");
    setRefreshing(true);
    try {
      const { repos } = await api.listProjects(connId);
      setRepos(repos);
    } catch (err) {
      setError(errorMessage(err, "Failed to load projects"));
    } finally {
      setRefreshing(false);
    }
  }, []);

  useEffect(() => {
    if (connectionId) loadProjects(connectionId);
  }, [connectionId, loadProjects]);

  // The kind on a linked row comes from the issue tracker connection list. A failed read
  // only loses the kind: the row then says "issue tracker".
  const anyLinked = repos.some((r) => r.issue_tracker_link);
  useEffect(() => {
    if (!anyLinked || issueTrackerConns !== null) return;
    let live = true;
    (async () => {
      try {
        const { connections } = await api.listIssueTrackerConnections();
        if (live) setIssueTrackerConns(connections);
      } catch {
        if (live) setIssueTrackerConns([]);
      }
    })();
    return () => {
      live = false;
    };
  }, [anyLinked, issueTrackerConns]);

  const onIssueTrackerLinked = (link: IssueTrackerLinkResult, conn: IssueTrackerConnection | null) => {
    const { repo_id: repoId, ...stored } = link;
    setRepos((prev) =>
      prev.map((r) => (r.id === repoId ? { ...r, issue_tracker_link: stored, issue_tracker_linkable: false } : r)),
    );
    if (conn) setIssueTrackerConns((prev) => (prev?.some((c) => c.id === conn.id) ? prev : [...(prev ?? []), conn]));
    setLinkRepoId(null);
    // The next step on a linked repo is its State mapping: open it right away.
    statesTriggerRef.current = null;
    setStatesRepoId(repoId);
  };

  // Focus returns to the row's Map States button, also when the panel opened straight
  // after a link (there was no click on it then).
  const closeStates = () => {
    const repoId = statesRepoId;
    setStatesRepoId(null);
    const trigger =
      statesTriggerRef.current?.isConnected === true
        ? statesTriggerRef.current
        : Array.from(document.querySelectorAll<HTMLButtonElement>("button[data-states-trigger]")).find(
            (b) => b.dataset.statesTrigger === repoId,
          );
    trigger?.focus();
  };

  const toggle = async (repo: Repo) => {
    setError("");
    setEnableRefusal(null);
    setBusyId(repo.id);
    try {
      const { repo: updated } = await api.setRepoEnabled(repo.id, !repo.enabled);
      setRepos((prev) => prev.map((r) => (r.id === updated.id ? updated : r)));
      setEnableRefusal(null);
    } catch (err) {
      if (err instanceof ApiError && err.status === 422) {
        // PRD #345 body carried only violations[]; issue #1432 adds coded findings and
        // waivable. Tie the refusal to THIS repo so the row (not just the page banner)
        // can offer a Request-approval path when the block is waivable.
        const body = err.body as
          | { violations?: string[]; findings?: GuardrailFinding[]; waivable?: boolean }
          | null;
        // A guardrail refusal speaks ONLY through the rich, actionable refusal Card
        // below (the violations, fix guidance, and — when waivable — a Request-approval
        // CTA). Do NOT also raise the terse top-level Alert, which would duplicate the
        // same failure in a weaker form (issue #1432). error stays cleared (the "" set
        // at the top of toggle).
        setEnableRefusal({
          repoId: repo.id,
          violations: body?.violations ?? [],
          findings: body?.findings ?? [],
          waivable: body?.waivable === true,
        });
      } else {
        setError(errorMessage(err, "Update failed"));
      }
    } finally {
      setBusyId(null);
    }
  };

  // Explicit per-repo remove (PRD #357), modeled on `toggle`: clear any error,
  // DELETE the repo, then drop it from local state so the row disappears. On a
  // failure (e.g. the server's 409 for an enabled/in-flight repo) surface the
  // message the same way `toggle` does. Reachable only from the row-inline confirm.
  const removeRepo = async (repo: Repo) => {
    setError("");
    setBusyId(repo.id);
    try {
      await api.deleteRepo(repo.id);
      setRepos((prev) => prev.filter((r) => r.id !== repo.id));
      setConfirmRemoveId(null);
    } catch (err) {
      setError(errorMessage(err, "Remove failed"));
    } finally {
      setBusyId(null);
    }
  };

  // A repo is "trusted" when either capability is on; the master control is derived
  // from that, never stored (PRD #246 open question 1).
  const isTrusted = (repo: Repo) => repo.repo_skills_enabled || repo.repo_claudemd_enabled;

  // Repo skills sub-toggle → repo_skills_enabled. Immediate; refining an already-
  // trusted repo is not a new trust decision.
  const setRepoSkills = async (repo: Repo, enabled: boolean) => {
    setError("");
    setSkillsBusyId(repo.id);
    try {
      const { repo: updated } = await api.setRepoSkillsEnabled(repo.id, enabled);
      setRepos((prev) => prev.map((r) => (r.id === updated.id ? updated : r)));
    } catch (err) {
      setError(errorMessage(err, "Update failed"));
    } finally {
      setSkillsBusyId(null);
    }
  };

  // Repo instructions sub-toggle → repo_claudemd_enabled. Immediate.
  const setRepoClaudemd = async (repo: Repo, enabled: boolean) => {
    setError("");
    setClaudemdBusyId(repo.id);
    try {
      const { repo: updated } = await api.setRepoClaudemdEnabled(repo.id, enabled);
      setRepos((prev) => prev.map((r) => (r.id === updated.id ? updated : r)));
    } catch (err) {
      setError(errorMessage(err, "Update failed"));
    } finally {
      setClaudemdBusyId(null);
    }
  };

  const setRepoAgentSourceDefault = async (repo: Repo, value: AgentSource | null) => {
    setError("");
    setAgentSourceBusyId(repo.id);
    try {
      const { repo: updated } = await api.setRepoAgentSourceDefault(repo.id, value);
      setRepos((prev) => prev.map((r) => (r.id === updated.id ? updated : r)));
    } catch (err) {
      setError(errorMessage(err, "Update failed"));
    } finally {
      setAgentSourceBusyId(null);
    }
  };

  // Master control → both trust flags in one request. Enabling defaults both on
  // (the trust decision, gated behind the confirm); disabling turns both off.
  const setRepoTrust = async (repo: Repo, enabled: boolean) => {
    setError("");
    setTrustBusyId(repo.id);
    try {
      const { repo: updated } = await api.setRepoTrustFlags(repo.id, {
        repo_skills_enabled: enabled,
        repo_claudemd_enabled: enabled,
      });
      setRepos((prev) => prev.map((r) => (r.id === updated.id ? updated : r)));
      setConfirmTrustId(null);
    } catch (err) {
      setError(errorMessage(err, "Update failed"));
    } finally {
      setTrustBusyId(null);
    }
  };

  // Master switch click: turning off is immediate; turning on reveals the confirm.
  const onMasterToggle = (repo: Repo) => {
    if (isTrusted(repo)) setRepoTrust(repo, false);
    else setConfirmTrustId(repo.id);
  };

  // The package string an allowlist entry contributes: name@version when the entry
  // pins a version, else the bare name (any version).
  const entryPkg = (e: ToolAllowlistEntry): string =>
    e.pinned_version ? `${e.name}@${e.pinned_version}` : e.name;

  const openTools = async (repo: Repo) => {
    if (toolsRepoId === repo.id) {
      setToolsRepoId(null);
      return;
    }
    setError("");
    setToolsBusy(true);
    try {
      const [profile, list] = await Promise.all([
        api.getRepoToolProfile(repo.id),
        allowlist ? Promise.resolve({ allowlist }) : api.listToolAllowlist(),
      ]);
      setAllowlist(list.allowlist);
      setToolSelection(new Set(profile.packages));
      setToolsRepoId(repo.id);
    } catch (err) {
      setError(errorMessage(err, "Failed to load the tool profile"));
    } finally {
      setToolsBusy(false);
    }
  };

  const toggleTool = (pkg: string) => {
    setToolSelection((prev) => {
      const next = new Set(prev);
      if (next.has(pkg)) next.delete(pkg);
      else next.add(pkg);
      return next;
    });
  };

  const saveTools = async (repoId: string) => {
    setError("");
    setToolsBusy(true);
    try {
      await api.setRepoToolProfile(repoId, [...toolSelection]);
      setToolsRepoId(null);
    } catch (err) {
      setError(errorMessage(err, "Failed to save the tool profile"));
    } finally {
      setToolsBusy(false);
    }
  };

  // Tier-2 opt-in (PRD #18 M5): trust the repo's own devbox.json packages. Applied
  // immediately (a trust decision, like the repo-skills toggle) and reflected in
  // repo state so the checkbox stays in sync.
  const setRepoDevbox = async (repo: Repo, enabled: boolean) => {
    setError("");
    setToolsBusy(true);
    try {
      const { repo: updated } = await api.setRepoDevboxOptIn(repo.id, enabled);
      setRepos((prev) => prev.map((r) => (r.id === updated.id ? updated : r)));
    } catch (err) {
      setError(errorMessage(err, "Update failed"));
    } finally {
      setToolsBusy(false);
    }
  };

  // Per-repo self-improve dogfooding capability (PRD #686): fold the owner's
  // improve_uzi judge backlog into the scheduled self-improvement run and select
  // the uzi worker directive. Owner-or-admin (the server enforces it); applied
  // immediately like the devbox toggle and reflected in repo state so the checkbox
  // stays in sync.
  const setRepoFoldImproveUziBacklog = async (repo: Repo, enabled: boolean) => {
    setError("");
    setToolsBusy(true);
    try {
      const { repo: updated } = await api.setRepoFoldImproveUziBacklog(repo.id, enabled);
      setRepos((prev) => prev.map((r) => (r.id === updated.id ? updated : r)));
    } catch (err) {
      setError(errorMessage(err, "Update failed"));
    } finally {
      setToolsBusy(false);
    }
  };

  // Static per-repo capability hint (PRD #84 M2): route this repo's runs only to
  // workers that have the ticked capabilities. Applied immediately like the devbox
  // toggle; the server capability.Filters the list, so the response is authoritative
  // and reflected in repo state so the checkboxes stay in sync.
  const setRepoRequiredCapabilities = async (repo: Repo, nextCaps: string[]) => {
    setError("");
    setToolsBusy(true);
    try {
      const { repo: updated } = await api.setRepoRequiredCapabilities(repo.id, nextCaps);
      setRepos((prev) => prev.map((r) => (r.id === updated.id ? updated : r)));
    } catch (err) {
      setError(errorMessage(err, "Update failed"));
    } finally {
      setToolsBusy(false);
    }
  };

  const setRepoIgnoredInferredCapabilities = async (repo: Repo, nextCaps: string[]) => {
    setError("");
    setToolsBusy(true);
    try {
      const { repo: updated } = await api.setRepoIgnoredInferredCapabilities(repo.id, nextCaps);
      setRepos((prev) => prev.map((r) => (r.id === updated.id ? updated : r)));
    } catch (err) {
      setError(errorMessage(err, "Update failed"));
    } finally {
      setToolsBusy(false);
    }
  };

  // Open the Allow-anyway modal for a blocked repo (admin only). Resets the reason.
  const openAllow = (repo: Repo) => {
    setError("");
    setAllowReason("");
    setAllowError("");
    setAllowRepoId(repo.id);
  };

  // Close the Allow-anyway modal. A no-op while a POST is in flight so neither Escape
  // nor a backdrop click can dismiss a submitting form (matching the disabled ×).
  const closeAllow = () => {
    if (allowBusy) return;
    setAllowRepoId(null);
    setAllowError("");
  };

  // POST the admin per-repo override with the typed reason, then refetch so the
  // server-recomputed guardrail_blocked / guardrail_override drive the badge (the web
  // never re-derives the block rule). A blank reason is rejected client- and
  // server-side (D8).
  const submitAllow = async (repoId: string) => {
    const reason = allowReason.trim();
    if (!reason) return;
    setAllowError("");
    setAllowBusy(true);
    try {
      await api.setRepoGuardrailOverride(repoId, reason);
      setAllowRepoId(null);
      setAllowReason("");
      await loadProjects(connectionId);
    } catch (err) {
      setAllowError(errorMessage(err, "Failed to allow the repo"));
    } finally {
      setAllowBusy(false);
    }
  };

  // Revoke an active override (admin only): re-arms the guardrail immediately, then
  // refetch so the badge flips back to blocked/clean per the fresh server state.
  const revokeOverride = async (repo: Repo) => {
    setError("");
    setOverrideBusyId(repo.id);
    try {
      await api.clearRepoGuardrailOverride(repo.id);
      await loadProjects(connectionId);
    } catch (err) {
      setError(errorMessage(err, "Failed to revoke the override"));
    } finally {
      setOverrideBusyId(null);
    }
  };

  // Open the member "Request admin approval" modal (issue #1432): for a repo whose
  // waivable enable was just refused, or to re-request after a rejection. Resets the reason.
  const openRequest = (repo: Repo) => {
    setError("");
    setRequestReason("");
    setRequestError("");
    setRequestRepoId(repo.id);
  };

  // Close the request modal. A no-op while a POST is in flight so neither Escape nor a
  // backdrop click can dismiss a submitting form (matching the disabled ×).
  const closeRequest = () => {
    if (requestBusy) return;
    setRequestRepoId(null);
    setRequestError("");
  };

  // POST the member override request with the typed reason, then reload the repos list
  // (like submitAllow) so the row shows the new pending override_request. A 409 (not
  // blocked), 422 (not waivable), or 400 (bad reason) surfaces inline in the modal.
  const submitRequest = async (repoId: string) => {
    const reason = requestReason.trim();
    if (!reason) return;
    setRequestError("");
    setRequestBusy(true);
    try {
      await api.requestGuardrailOverride(repoId, reason);
      setRequestRepoId(null);
      setRequestReason("");
      // The request supersedes the transient enable-refusal for this repo; drop it so
      // the row falls through to the freshly-loaded pending override_request state.
      setEnableRefusal((prev) => (prev?.repoId === repoId ? null : prev));
      await loadProjects(connectionId);
    } catch (err) {
      setRequestError(errorMessage(err, "Failed to request approval"));
    } finally {
      setRequestBusy(false);
    }
  };

  // The selected connection's latest privilege report drives the per-repo
  // findings badges (null until a check has run).
  const privilegeReport = connections.find((c) => c.id === connectionId)?.privilege_report ?? null;

  // GitHub Projects v2 sync (PRD #534) applies only to GitHub connections. Derive
  // GitHub-ness from the SELECTED connection's forge_type — never by parsing
  // web_url. The Project-sync cell renders only when this is true.
  const isGithub = connections.find((c) => c.id === connectionId)?.forge_type === "github";
  // The repo whose Project-sync panel is expanded (rendered below the table).
  const syncRepo = repos.find((r) => r.id === syncRepoId && !r.issue_tracker_link) ?? null;

  // The repo whose Trusted-repo panel is expanded (rendered below the table,
  // outside its horizontal scroll container).
  const trustRepo = repos.find((r) => r.id === trustRepoId) ?? null;
  // True while ANY of the three trust-related PATCHes (skills / instructions /
  // master) is in flight for the open repo. Each PATCH response replaces the whole
  // repo object, so two in flight at once can clobber each other with a stale
  // snapshot; disabling every trust control while one runs serializes them.
  const anyTrustBusy =
    trustRepo != null &&
    (skillsBusyId === trustRepo.id || claudemdBusyId === trustRepo.id || trustBusyId === trustRepo.id ||
      agentSourceBusyId === trustRepo.id);
  // The repo whose Code cross-check panel is expanded, and its draft's state:
  // the UTF-8 byte size the server caps, and whether the draft differs from what
  // is saved (blank and null are the same saved value).
  const crossCheckRepo = repos.find((r) => r.id === crossCheckRepoId) ?? null;
  const guidanceBytes = utf8Bytes(guidanceDraft);
  const guidanceOverCap = guidanceBytes > GUIDANCE_MAX_BYTES;
  const crossCheckDirty =
    crossCheckRepo != null &&
    ((guidanceDraft.trim() === "" ? null : guidanceDraft) !== (crossCheckRepo.code_cross_check_guidance || null) ||
      checkerClaudemdDraft !== (crossCheckRepo.cross_check_repo_instructions_enabled ?? false));
  // The repo whose tool-profile picker is expanded (rendered below the table).
  const toolsRepo = repos.find((r) => r.id === toolsRepoId) ?? null;
  const envRepo = repos.find((r) => r.id === envRepoId) ?? null;
  // The repo whose Allow-anyway modal is open, and the exact block findings it will
  // accept — read from the connection report for DISPLAY only (the STATE decision is
  // r.guardrail_blocked; the block rule is never re-implemented here).
  const allowRepo = repos.find((r) => r.id === allowRepoId) ?? null;
  const allowFindings = allowRepo ? repoFindings(privilegeReport, allowRepo.id)?.violations ?? [] : [];
  // The repo whose Request-approval modal is open (issue #1432), and the coded findings
  // to show inside it — read from the just-captured enable-422 for THIS repo (empty on a
  // re-request after rejection, where there is no fresh refusal to draw from).
  const requestRepo = repos.find((r) => r.id === requestRepoId) ?? null;
  const requestFindings = enableRefusal?.repoId === requestRepoId ? enableRefusal.findings : [];

  return (
    <div className="space-y-6">
      <PageHeader
        title="Repos"
        description={
          <>
            Projects your bot can see. Enable one to track its issues on a board. See the{" "}
            <DocLink slug={DOC_REPO_AGENTS}>repo agents</DocLink> guide.
          </>
        }
        actions={
          connectionId ? (
            <Button variant="secondary" size="sm" disabled={refreshing} onClick={() => loadProjects(connectionId)}>
              {refreshing ? "Refreshing…" : "Refresh list"}
            </Button>
          ) : undefined
        }
      />

      <div ref={bannerRef} className="space-y-6 empty:hidden">
      {error && <Alert message={error} />}
      {enableRefusal && (
        <Card className="border-danger/40 bg-danger/5">
          {/* role="alert" so the reasons are announced to assistive tech when they
              appear; Card does not forward a role, so it sits on the wrapper (PRD #345 M3). */}
          <div role="alert">
            <p className="text-sm font-medium text-danger">This repository was not enabled — the guardrail refused it:</p>
            <ul className="mt-2 list-disc space-y-1 pl-5 text-sm text-fg">
              {enableRefusal.violations.map((v, i) => (
                <li key={i}>{v}</li>
              ))}
            </ul>
            {enableRefusal.waivable ? (
              // Waivable (issue #1432): fixing protection is still the clean fix, but the
              // refusal can also be allowed through. The guidance is role-specific — an
              // admin allows it themselves (Allow anyway); a member asks an admin.
              isAdmin ? (
                <p className="mt-3 text-sm text-muted">
                  Fix the repository's default-branch protection on the forge, then click Enable again — or
                  use Allow anyway on the repo below to allow it through the guardrail.
                </p>
              ) : (
                <p className="mt-3 text-sm text-muted">
                  Fix the repository's default-branch protection on the forge, then click Enable again — or
                  use Request admin approval on the repo below to ask an admin to allow it.
                </p>
              )
            ) : (
              <p className="mt-3 text-sm text-muted">
                Fix the repository's default-branch protection on the forge so the bot cannot push or
                merge to it directly, then click Enable again.
              </p>
            )}
          </div>
        </Card>
      )}
      </div>

      {loading ? (
        <ListSkeleton rows={4} />
      ) : connections.length === 0 ? (
        <EmptyState
          icon={<BoardIcon />}
          title="No forge connection yet"
          description="uzi needs a bot before it can see any projects."
          action={
            <Link to="/settings/forge">
              <Button size="sm">Connect the forge</Button>
            </Link>
          }
        />
      ) : (
        <>
          {connections.length > 1 && (
            <div className="max-w-md">
              <Select
                value={connectionId}
                onChange={(e) => {
                  setConnectionId(e.target.value);
                  // Persist ONLY on an explicit user change, not the mount fallback (issue #578).
                  selectedForge.set(e.target.value);
                }}
              >
                {connections.map((c) => (
                  <option key={c.id} value={c.id}>
                    {maskUsername(c.bot_username, "bot", demo)} — {maskHost(c.base_url, demo)}
                  </option>
                ))}
              </Select>
            </div>
          )}

          {/* Grouping div, not a Card: the board list grows down the page like
              /schedules rather than reading as a padded scroll container (issue
              #578). The table and its three detail panels are siblings here — the
              panels stay OUTSIDE the table's horizontal-scroll box so their copy is
              never clipped; a 16px gap (space-y-4) separates them. */}
          <div className="space-y-4">
            <div className="overflow-x-auto rounded-xl border border-edge bg-surface">
              <table className="w-full text-left text-sm">
                <thead className="border-b border-edge text-muted">
                  <tr>
                    <th className="px-4 py-3 font-medium">Project</th>
                    <th className="px-4 py-3 font-medium">Default branch</th>
                    <th className="px-4 py-3 font-medium">Status</th>
                    <th className="px-4 py-3 font-medium">Trusted repo</th>
                    <th className="px-4 py-3 font-medium">Code cross-check</th>
                    <th className="px-4 py-3 font-medium">Tools</th>
                    <th className="px-4 py-3 font-medium">Variables</th>
                    <th className="px-4 py-3 font-medium">Project sync</th>
                    <th className="px-4 py-3 text-right font-medium">Actions</th>
                  </tr>
                </thead>
                <tbody className="divide-y divide-edge">
                  {repos.length === 0 ? (
                    <tr>
                      <td colSpan={9} className="px-4 py-6 text-center text-faint">
                        {refreshing ? "Loading…" : "No projects found for this bot."}
                      </td>
                    </tr>
                  ) : (
                    repos.map((r) => (
                      <tr key={r.id} className="transition-colors hover:bg-raised/30">
                        <td className="px-4 py-3">
                          {isHttpsUrl(r.web_url) ? (
                            <a
                              href={r.web_url}
                              target="_blank"
                              rel="noreferrer"
                              className="font-medium text-fg hover:text-brand-hover"
                            >
                              {maskRepoPath(r.path_with_namespace, demo)}
                            </a>
                          ) : (
                            <span className="font-medium text-fg">{maskRepoPath(r.path_with_namespace, demo)}</span>
                          )}
                          {r.issue_tracker_link && (
                            <IssueSourceLine
                              link={r.issue_tracker_link}
                              kind={issueTrackerConns?.find((c) => c.id === r.issue_tracker_link?.connection_id)?.kind}
                            />
                          )}
                        </td>
                        <td className="px-4 py-3 font-mono text-xs text-muted">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <span>{r.default_branch ?? "—"}</span>
                            {r.pipeline && <PipelineBadge pipeline={r.pipeline} />}
                          </div>
                        </td>
                        <td className="px-4 py-3">
                          <div className="flex flex-wrap items-center gap-1.5">
                            <Badge tone={r.enabled ? "ok" : "neutral"} dot>
                              {r.enabled ? "Enabled" : "Disabled"}
                            </Badge>
                            {(() => {
                              const f = repoFindings(privilegeReport, r.id);
                              // PRD #66 M9 (D8): the badge STATE reads the SERVER's
                              // guardrail_blocked (the single Go block rule, override
                              // already applied) — never re-derived here. Three states:
                              // blocked, allowed-by-admin, and (fall-through) warn-only.
                              if (r.guardrail_blocked) {
                                // uzi REFUSES runs on this repo (the bot can push/merge
                                // to main, or it could not be verified). The sign on the
                                // wall (D4). Admins get an inline Allow-anyway; members
                                // get a pointer to ask an admin (they cannot self-allow).
                                return (
                                  <>
                                    <Badge
                                      tone="danger"
                                      dot
                                      title={(f?.violations ?? []).map((x) => x.message).join("\n")}
                                    >
                                      runs blocked
                                    </Badge>
                                    {isAdmin ? (
                                      <Button
                                        variant="secondary"
                                        size="sm"
                                        onClick={() => openAllow(r)}
                                      >
                                        Allow anyway
                                      </Button>
                                    ) : !r.override_request &&
                                      !(enableRefusal?.repoId === r.id && enableRefusal.waivable) ? (
                                      // Only the PASSIVE pointer, and only when the member has
                                      // no actionable path: no waivable refusal just now (which
                                      // would show the Request-approval CTA below) and no
                                      // existing override_request state. Showing the passive
                                      // "ask an admin" alongside an actionable request path
                                      // contradicts itself (issue #1432).
                                      <span
                                        className="text-xs text-faint"
                                        title="Only an instance admin can allow a repo through this guardrail."
                                      >
                                        ask an admin to allow this repo
                                      </span>
                                    ) : null}
                                  </>
                                );
                              }
                              if (r.guardrail_override) {
                                // An admin explicitly allowed this repo (D8): a distinct,
                                // neutral-warning tone, with the reason/actor/when in the
                                // title. Admins can Revoke, re-arming the guardrail.
                                const ov = r.guardrail_override;
                                return (
                                  <>
                                    <Badge
                                      tone="warning"
                                      dot
                                      title={`Allowed by ${maskEmail(ov.by, demo)} on ${new Date(ov.at).toLocaleString()}\nReason: ${ov.reason}`}
                                    >
                                      allowed by admin
                                    </Badge>
                                    {isAdmin && (
                                      <Button
                                        variant="ghost"
                                        size="sm"
                                        disabled={overrideBusyId === r.id}
                                        onClick={() => revokeOverride(r)}
                                      >
                                        {overrideBusyId === r.id ? "Revoking…" : "Revoke"}
                                      </Button>
                                    )}
                                  </>
                                );
                              }
                              // Warn-only repos keep the existing advisory badge.
                              if (!f || f.warnings.length === 0) return null;
                              const n = f.warnings.length;
                              return (
                                <Badge
                                  tone="warning"
                                  dot
                                  title={f.warnings.map((x) => x.message).join("\n")}
                                >
                                  {n} privilege warning{n === 1 ? "" : "s"}
                                </Badge>
                              );
                            })()}
                            {/* PRD #361 M4: the neutral per-repo Setup chip, appended
                                after the guardrail badges. Enabled-only, matching the
                                Trusted/Tools cells' `!r.enabled` guards — a disabled
                                repo has no capabilities to report. */}
                            {r.enabled && <RepoSetupChip repo={r} />}
                            {/* Member guardrail override-request state (issue #1432).
                                Driven off r.override_request — NOT guardrail_blocked,
                                which is false for the disabled repos this serves — so a
                                pending/approved/rejected request shows on the row. */}
                            {r.override_request && (() => {
                              const or = r.override_request;
                              if (or.status === "pending") {
                                return (
                                  <Badge tone="info" dot title={`Your reason: ${or.reason}`}>
                                    Approval requested — awaiting an admin
                                  </Badge>
                                );
                              }
                              if (or.status === "approved") {
                                // The normal Enable action lives in the Actions cell; on
                                // retry the live guard re-runs. The badge just says why, and
                                // any admin note renders as VISIBLE text too (mirroring the
                                // rejected state) so a keyboard/touch user sees the conditions
                                // the admin left, not only a hover tooltip (issue #1432).
                                return (
                                  <>
                                    <Badge
                                      tone="ok"
                                      dot
                                      title={
                                        or.decision_note
                                          ? `Admin note: ${or.decision_note}`
                                          : "An admin approved your request — click Enable to retry."
                                      }
                                    >
                                      Approved by an admin
                                    </Badge>
                                    {or.decision_note && (
                                      <span className="text-xs text-faint" title={or.decision_note}>
                                        {or.decision_note}
                                      </span>
                                    )}
                                  </>
                                );
                              }
                              if (or.status === "rejected") {
                                return (
                                  <>
                                    <Badge tone="neutral" dot>
                                      Request rejected
                                    </Badge>
                                    {or.decision_note && (
                                      <span className="text-xs text-faint" title={or.decision_note}>
                                        {or.decision_note}
                                      </span>
                                    )}
                                    <Button variant="secondary" size="sm" onClick={() => openRequest(r)}>
                                      Request again
                                    </Button>
                                  </>
                                );
                              }
                              return null;
                            })()}
                            {/* A just-refused WAIVABLE enable (issue #1432): offer the
                                Request-approval path for THIS repo. Suppressed once a
                                request exists (override_request drives that state). */}
                            {enableRefusal?.repoId === r.id && enableRefusal.waivable && !r.override_request && (
                              isAdmin ? (
                                // An admin allows the repo directly (openAllow); openRequest is a member-only path
                                // that would ask ANOTHER admin. Guarded on !guardrail_blocked so it does not double
                                // the "Allow anyway" the badge-state block already renders when guardrail_blocked.
                                !r.guardrail_blocked && (
                                  <Button variant="secondary" size="sm" onClick={() => openAllow(r)}>
                                    Allow anyway
                                  </Button>
                                )
                              ) : (
                                <Button variant="secondary" size="sm" onClick={() => openRequest(r)}>
                                  Request admin approval
                                </Button>
                              )
                            )}
                          </div>
                        </td>
                        <td className="px-4 py-3">
                          {!r.enabled ? (
                            <span className="text-xs text-faint">—</span>
                          ) : (
                            <div className="flex flex-wrap items-center gap-2">
                              <Badge tone={isTrusted(r) ? "ok" : "neutral"} dot>
                                {isTrusted(r) ? "Trusted" : "Off"}
                              </Badge>
                              <Button
                                variant="secondary"
                                size="sm"
                                aria-expanded={trustRepoId === r.id}
                                aria-label={`Trusted repo settings for ${maskRepoPath(r.path_with_namespace, demo)}`}
                                onClick={(e) => {
                                  trustTriggerRef.current = e.currentTarget;
                                  setConfirmTrustId(null);
                                  setTrustRepoId((id) => (id === r.id ? null : r.id));
                                }}
                              >
                                {trustRepoId === r.id ? "Close" : "Manage"}
                              </Button>
                            </div>
                          )}
                        </td>
                        <td className="px-4 py-3">
                          {!r.enabled ? (
                            <span className="text-xs text-faint">—</span>
                          ) : (
                            <div className="flex flex-wrap items-center gap-2">
                              <Badge tone={crossCheckInputsLabel(r) === "Default" ? "neutral" : "info"} dot>
                                {crossCheckInputsLabel(r)}
                              </Badge>
                              <Button
                                variant="secondary"
                                size="sm"
                                aria-expanded={crossCheckRepoId === r.id}
                                aria-label={`Code cross-check settings for ${maskRepoPath(r.path_with_namespace, demo)}`}
                                onClick={(e) => toggleCrossCheck(r, e.currentTarget)}
                              >
                                {crossCheckRepoId === r.id ? "Close" : "Manage"}
                              </Button>
                            </div>
                          )}
                        </td>
                        <td className="px-4 py-3">
                          {!r.enabled ? (
                            <span className="text-xs text-faint">—</span>
                          ) : (
                            <Button
                              variant="secondary"
                              size="sm"
                              aria-expanded={toolsRepoId === r.id}
                              disabled={toolsBusy && toolsRepoId !== r.id}
                              onClick={() => openTools(r)}
                            >
                              {toolsRepoId === r.id ? "Close" : "Tools"}
                            </Button>
                          )}
                        </td>
                        <td className="px-4 py-3">
                          {!r.enabled ? (
                            <span className="text-xs text-faint">—</span>
                          ) : (
                            <div className="flex flex-wrap items-center gap-2">
                              <Badge tone={r.env_var_count > 0 ? "info" : "neutral"} dot>
                                {r.env_var_count}
                              </Badge>
                              <Button
                                variant="secondary"
                                size="sm"
                                aria-expanded={envRepoId === r.id}
                                aria-label={`Environment variables for ${maskRepoPath(r.path_with_namespace, demo)}`}
                                onClick={() => setEnvRepoId((id) => (id === r.id ? null : r.id))}
                              >
                                {envRepoId === r.id ? "Close" : "Manage"}
                              </Button>
                            </div>
                          )}
                        </td>
                        <td className="px-4 py-3">
                          {/* Project sync (PRD #534) is GitHub-only, and — like the
                              Trusted/Tools cells — offered only on an enabled repo. A
                              non-GitHub or disabled repo shows nothing actionable. */}
                          {r.issue_tracker_link ? (
                            // The API refuses project sync on a linked repo (PRD 4173 M6),
                            // so the controls are not drawn at all.
                            <span className="text-xs text-muted">Not offered on a repo linked to an issue tracker</span>
                          ) : !isGithub || !r.enabled ? (
                            <span className="text-xs text-faint">—</span>
                          ) : (
                            <div className="flex flex-wrap items-center gap-2">
                              {/* Health-aware sync badge (PRD #576 M2): green when the
                                  repo is linked and the last sync recorded no error,
                                  danger when a last_error is set (with the error in the
                                  title/aria), neutral when the repo is not linked. */}
                              {(() => {
                                const sync = r.github_project_sync;
                                if (sync && sync.linked && !sync.healthy) {
                                  return (
                                    <Badge
                                      tone="danger"
                                      dot
                                      title={sync.last_error ?? "Sync error"}
                                      aria-label={`Sync error: ${sync.last_error ?? "unknown"}`}
                                    >
                                      Sync
                                    </Badge>
                                  );
                                }
                                if (sync && sync.linked) {
                                  return (
                                    <Badge tone="ok" dot title="Sync healthy">
                                      Sync
                                    </Badge>
                                  );
                                }
                                return (
                                  <Badge tone="neutral" dot>
                                    Sync
                                  </Badge>
                                );
                              })()}
                              <Button
                                variant="secondary"
                                size="sm"
                                aria-expanded={syncRepoId === r.id}
                                aria-label={`Project sync settings for ${maskRepoPath(r.path_with_namespace, demo)}`}
                                onClick={(e) => {
                                  syncTriggerRef.current = e.currentTarget;
                                  setSyncRepoId((id) => (id === r.id ? null : r.id));
                                }}
                              >
                                {syncRepoId === r.id ? "Close" : "Manage"}
                              </Button>
                            </div>
                          )}
                        </td>
                        <td className="px-4 py-3 text-right">
                          {/* Remove is reachable only from the disabled state (PRD #357
                              D2); confirming it is permanent. The confirm is row-inline
                              (its own state), replacing the action buttons in place. */}
                          {confirmRemoveId === r.id ? (
                            <div
                              ref={confirmRemoveRef}
                              role="group"
                              aria-label={`Confirm removing ${maskRepoPath(r.path_with_namespace, demo)}`}
                              className="ml-auto max-w-xs space-y-2 rounded-md border border-danger/40 bg-danger/5 p-3 text-left"
                            >
                              <p className="text-xs text-fg">
                                <span className="font-medium">Remove {maskRepoPath(r.path_with_namespace, demo)}?</span> This is
                                permanent and deletes its board and run history. If the bot still has access to
                                the project, a refresh re-adds it as a disabled repo.
                              </p>
                              <div className="flex justify-end gap-2">
                                <Button
                                  variant="danger"
                                  size="sm"
                                  disabled={busyId === r.id}
                                  onClick={() => removeRepo(r)}
                                >
                                  {busyId === r.id ? "Removing…" : "Confirm remove"}
                                </Button>
                                <Button
                                  variant="ghost"
                                  size="sm"
                                  disabled={busyId === r.id}
                                  onClick={() => setConfirmRemoveId(null)}
                                >
                                  Cancel
                                </Button>
                              </div>
                            </div>
                          ) : (
                            <div
                              className={cx(
                                "flex justify-end gap-2",
                                (r.issue_tracker_link || r.issue_tracker_linkable) && "flex-wrap",
                              )}
                            >
                              {/* PRD #4173 M6: a never-enabled repo can take its issues from an
                                  issue tracker; a linked one maps its columns to States. There
                                  is no unlink or relink control. Only a row with the extra
                                  button wraps; every other row keeps its actions as before. */}
                              {r.issue_tracker_link ? (
                                <Button
                                  variant="secondary"
                                  size="sm"
                                  aria-expanded={statesRepoId === r.id}
                                  data-states-trigger={r.id}
                                  aria-label={`Map issue tracker States for ${maskRepoPath(r.path_with_namespace, demo)}`}
                                  onClick={(e) => {
                                    statesTriggerRef.current = e.currentTarget;
                                    setStatesRepoId((id) => (id === r.id ? null : r.id));
                                  }}
                                >
                                  Map States
                                </Button>
                              ) : (
                                r.issue_tracker_linkable && (
                                  <Button
                                    variant="secondary"
                                    size="sm"
                                    aria-label={`Link ${maskRepoPath(r.path_with_namespace, demo)} to an issue tracker`}
                                    onClick={() => setLinkRepoId(r.id)}
                                  >
                                    Link to an issue tracker
                                  </Button>
                                )
                              )}
                              {r.enabled && (
                                <Link to={`/repos/${r.id}/board`}>
                                  <Button variant="secondary" size="sm">
                                    Open board
                                  </Button>
                                </Link>
                              )}
                              <Button
                                variant={r.enabled ? "danger" : "primary"}
                                size="sm"
                                disabled={busyId === r.id}
                                onClick={() => toggle(r)}
                              >
                                {r.enabled ? "Disable" : "Enable"}
                              </Button>
                              {/* Remove only on a DISABLED repo (PRD #357 D2). An enabled
                                  repo shows no Remove button; disable it first. */}
                              {!r.enabled && (
                                <Button
                                  variant="danger"
                                  size="sm"
                                  disabled={busyId === r.id}
                                  onClick={() => setConfirmRemoveId(r.id)}
                                >
                                  Remove
                                </Button>
                              )}
                            </div>
                          )}
                        </td>
                      </tr>
                    ))
                  )}
                </tbody>
              </table>
            </div>

            {/* The issue tracker States panel (PRD #4173 M6), outside the table's
                scroll box like the panels below. */}
            {(() => {
              const statesRepo = repos.find((r) => r.id === statesRepoId && r.issue_tracker_link);
              return statesRepo ? (
                <IssueTrackerStatesPanel
                  key={statesRepo.id}
                  repoId={statesRepo.id}
                  repoLabel={maskRepoPath(statesRepo.path_with_namespace, demo)}
                  onClose={closeStates}
                />
              ) : null;
            })()}

            {/* The Trusted-repo panel (PRD #246). Rendered OUTSIDE the
                overflow-x-auto div above so its security copy stays fully readable
                at any width (never clipped behind a horizontal scroll). Only one
                repo's panel shows at a time. */}
            {trustRepo && (
              <div
                ref={trustPanelRef}
                role="group"
                aria-label={`Trusted repo for ${maskRepoPath(trustRepo.path_with_namespace, demo)}`}
                className="space-y-4 rounded-xl border border-edge bg-raised/20 p-4"
              >
                {/* Header: what "trusted" means, plus the master switch. */}
                <div className="flex items-start gap-4">
                  <div className="min-w-0 flex-1 space-y-1">
                    <h3 className="flex items-center gap-2 text-sm font-semibold text-fg">
                      Trusted repo
                      <Badge tone={isTrusted(trustRepo) ? "ok" : "neutral"} dot>
                        {isTrusted(trustRepo) ? "Trusted" : "Off"}
                      </Badge>
                    </h3>
                    <p className="max-w-2xl text-sm text-muted">
                      You vouch that every committer to {maskRepoPath(trustRepo.path_with_namespace, demo)} is trusted. This
                      unlocks repo-authored context below, applied to new runs immediately. It grants{" "}
                      <span className="font-medium text-fg">context, not permissions</span>: the guardrails do
                      not change.
                    </p>
                  </div>
                  <Toggle
                    label="Trusted repo"
                    checked={isTrusted(trustRepo)}
                    disabled={anyTrustBusy}
                    onChange={() => onMasterToggle(trustRepo)}
                  />
                </div>

                {/* Enable is a trust decision → confirm before the master turns on. */}
                {confirmTrustId === trustRepo.id && !isTrusted(trustRepo) && (
                  <div
                    ref={confirmTrustRef}
                    role="group"
                    aria-label={`Confirm trusting ${maskRepoPath(trustRepo.path_with_namespace, demo)}`}
                    className="space-y-3 rounded-md border border-warn/40 bg-warn/5 p-3"
                  >
                    <p className="text-sm text-fg">
                      <span className="font-medium">Mark {maskRepoPath(trustRepo.path_with_namespace, demo)} as trusted?</span>{" "}
                      This turns on both capabilities: it loads skills from the repo&rsquo;s own{" "}
                      <code className="rounded bg-raised px-1 py-0.5 font-mono text-xs">.claude/skills/</code>, and
                      lets the lead read the repo&rsquo;s root{" "}
                      <code className="rounded bg-raised px-1 py-0.5 font-mono text-xs">CLAUDE.md</code> as{" "}
                      <span className="font-medium">advisory</span> context. Repo content can steer an agent, so
                      enable this only for a repo whose merge-request review discipline you trust. The{" "}
                      <span className="font-medium">guardrails are unchanged</span> — trust grants context, never
                      permissions. You can turn either capability off on its own afterward.
                    </p>
                    <div className="flex gap-2">
                      <Button
                        size="sm"
                        disabled={anyTrustBusy}
                        onClick={() => setRepoTrust(trustRepo, true)}
                      >
                        {trustBusyId === trustRepo.id ? "Enabling…" : "Mark as trusted"}
                      </Button>
                      <Button
                        variant="ghost"
                        size="sm"
                        disabled={anyTrustBusy}
                        onClick={() => setConfirmTrustId(null)}
                      >
                        Cancel
                      </Button>
                    </div>
                  </div>
                )}

                {/* Two independently-revocable capabilities, shown once trusted. */}
                {isTrusted(trustRepo) && (
                  <div className="grid gap-3">
                    {/* Repo skills */}
                    <div className="flex items-start gap-3 rounded-md border border-edge bg-raised p-3">
                      <div className="min-w-0 flex-1 space-y-2">
                        <h4 className="text-sm font-semibold text-fg">Repo skills</h4>
                        <p className="text-sm text-muted">
                          Load skills from the repo&rsquo;s own{" "}
                          <code className="rounded bg-surface px-1 py-0.5 font-mono text-xs">.claude/skills/</code>.
                          The agent invokes them on demand; they rank below every built-in skill.
                        </p>
                        <div className="flex flex-wrap gap-1.5 font-mono text-[11px] text-faint">
                          <span className="rounded border border-edge px-1.5 py-0.5">.claude/skills/</span>
                          <span className="rounded border border-ok/40 px-1.5 py-0.5 text-ok">name + description kept</span>
                          <span className="rounded border border-danger/40 px-1.5 py-0.5 text-danger">tool grants stripped</span>
                          <span className="rounded border border-edge px-1.5 py-0.5">lowest precedence</span>
                        </div>
                      </div>
                      <Toggle
                        label="Repo skills"
                        checked={trustRepo.repo_skills_enabled}
                        disabled={anyTrustBusy}
                        onChange={(next) => setRepoSkills(trustRepo, next)}
                      />
                    </div>

                    {/* Repo instructions */}
                    <div className="flex items-start gap-3 rounded-md border border-edge bg-raised p-3">
                      <div className="min-w-0 flex-1 space-y-2">
                        <h4 className="text-sm font-semibold text-fg">Repo instructions</h4>
                        <p className="text-sm text-muted">
                          Let the lead read the repo&rsquo;s root{" "}
                          <code className="rounded bg-surface px-1 py-0.5 font-mono text-xs">CLAUDE.md</code> as{" "}
                          <span className="font-medium text-fg">advisory context</span> about project conventions.
                          The lead verifies tools and paths against the worker before relying on any of it.
                        </p>
                        <div className="flex flex-wrap gap-1.5 font-mono text-[11px] text-faint">
                          <span className="rounded border border-edge px-1.5 py-0.5">root CLAUDE.md</span>
                          <span className="rounded border border-ok/40 px-1.5 py-0.5 text-ok">lead (+ plan checker with its consent)</span>
                          <span className="rounded border border-danger/40 px-1.5 py-0.5 text-danger">@-imports stripped</span>
                          <span className="rounded border border-danger/40 px-1.5 py-0.5 text-danger">cannot override guardrails</span>
                          <span className="rounded border border-edge px-1.5 py-0.5">64 KB cap</span>
                        </div>
                      </div>
                      <Toggle
                        label="Repo instructions"
                        checked={trustRepo.repo_claudemd_enabled}
                        disabled={anyTrustBusy}
                        onChange={(next) => setRepoClaudemd(trustRepo, next)}
                      />
                    </div>
                  </div>
                )}

                <RepoAgentSourceSetting
                  value={trustRepo.agent_source_default}
                  disabled={anyTrustBusy}
                  onChange={(next) => setRepoAgentSourceDefault(trustRepo, next)}
                />

                {/* Guardrails-unchanged strip — true whether or not the repo is trusted. */}
                <div className="rounded-md border border-ok/30 bg-ok/5 p-3">
                  <h4 className="mb-2 text-sm font-semibold text-fg">Guardrails are unchanged</h4>
                  <ul className="grid gap-1.5 text-sm text-muted sm:grid-cols-2">
                    <li>
                      <code className="font-mono text-xs">main</code> is never touched
                    </li>
                    <li>The worker holds the token, not the agent</li>
                    <li>Protected branch + Developer role on the forge</li>
                    <li>
                      <code className="font-mono text-xs">settingSources</code> stays empty — no hooks or settings load
                    </li>
                  </ul>
                  <p className="mt-2 text-xs text-faint">
                    Trust adds what the agent reads. It never adds what the agent can do. Every merge still goes
                    through human review.
                  </p>
                </div>

                <div className="flex">
                  <Button variant="ghost" size="sm" onClick={closeTrust}>
                    Close
                  </Button>
                </div>
              </div>
            )}

            {/* The Code cross-check panel (PRD #2170 M3), beside the Trusted-repo
                panel and, like it, outside the scrolling table. The owner adds
                checks; the locked base brief and read-only rules stay as they are. */}
            {crossCheckRepo && (
              <div
                ref={crossCheckPanelRef}
                role="group"
                aria-label={`Code cross-check for ${maskRepoPath(crossCheckRepo.path_with_namespace, demo)}`}
                className="space-y-4 rounded-xl border border-edge bg-raised/20 p-4"
              >
                <div className="min-w-0 space-y-1">
                  <h3 className="flex items-center gap-2 text-sm font-semibold text-fg">
                    Code cross-check
                    <Badge tone={crossCheckInputsLabel(crossCheckRepo) === "Default" ? "neutral" : "info"} dot>
                      {crossCheckInputsLabel(crossCheckRepo)}
                    </Badge>
                  </h3>
                  <p id="cross-check-explainer" className="max-w-2xl text-sm text-muted">
                    Additional checks for the code cross-checker on this repository. Guidance cannot remove the
                    required checks or change the read-only rules.
                  </p>
                </div>

                <div className="space-y-2 rounded-md border border-edge bg-raised p-3">
                  <label htmlFor="cross-check-guidance" className="block text-sm font-semibold text-fg">
                    Guidance
                  </label>
                  <Textarea
                    id="cross-check-guidance"
                    rows={6}
                    value={guidanceDraft}
                    readOnly={crossCheckBusy}
                    aria-invalid={guidanceOverCap || undefined}
                    aria-describedby="cross-check-explainer cross-check-bytes"
                    placeholder="For example: flag any new migration that has no down step."
                    onChange={(e) => {
                      setGuidanceDraft(e.target.value);
                      setCrossCheckSaved(false);
                    }}
                  />
                  {/* The byte meter: a hairline that fills toward the server's cap,
                      warning at 90% and turning danger past it. The number is the
                      truth; the bar only makes the headroom visible at a glance. */}
                  <div
                    aria-hidden="true"
                    className="h-0.5 w-full overflow-hidden rounded-full bg-edge"
                  >
                    <div
                      data-testid="cross-check-byte-meter"
                      className={cx(
                        "h-full rounded-full motion-safe:transition-[width] motion-safe:duration-150",
                        guidanceOverCap
                          ? "bg-danger"
                          : guidanceBytes >= GUIDANCE_MAX_BYTES * 0.9
                            ? "bg-warn"
                            : "bg-brand",
                      )}
                      style={{ width: `${Math.min(100, (guidanceBytes / GUIDANCE_MAX_BYTES) * 100)}%` }}
                    />
                  </div>
                  <p
                    id="cross-check-bytes"
                    className={cx("text-xs tabular-nums", guidanceOverCap ? "text-danger" : "text-faint")}
                  >
                    {guidanceOverCap
                      ? `${guidanceBytes} of ${GUIDANCE_MAX_BYTES} bytes. Remove ${guidanceBytes - GUIDANCE_MAX_BYTES} ${guidanceBytes - GUIDANCE_MAX_BYTES === 1 ? "byte" : "bytes"} to save.`
                      : `${guidanceBytes} of ${GUIDANCE_MAX_BYTES} bytes`}
                  </p>
                </div>

                <div className="flex items-start gap-3 rounded-md border border-edge bg-raised p-3">
                  <div className="min-w-0 flex-1 space-y-2">
                    <p id="cross-check-claudemd" className="text-sm font-semibold text-fg">
                      Give the cross-checkers this repository&rsquo;s CLAUDE.md
                    </p>
                    <p className="text-sm text-muted">
                      Code checks read the root{" "}
                      <code className="rounded bg-surface px-1 py-0.5 font-mono text-xs">CLAUDE.md</code> at a freshly
                      fetched default-branch tip, so a run cannot write the instructions it is checked against; their
                      consent is frozen when the check is created. Plan checks read it at the plan&rsquo;s frozen base
                      commit, and only when the lead&rsquo;s Repo instructions setting is also on. Plan-check consent is
                      read when the checker starts, so a change here also affects a plan check still waiting to start.
                      On a resumed branch that commit can include the run&rsquo;s own earlier changes.
                    </p>
                    <div className="flex flex-wrap gap-1.5 font-mono text-[11px] text-faint">
                      <span className="rounded border border-edge px-1.5 py-0.5">root CLAUDE.md</span>
                      <span className="rounded border border-ok/40 px-1.5 py-0.5 text-ok">code: default-branch tip</span>
                      <span className="rounded border border-edge px-1.5 py-0.5">plan: frozen base commit</span>
                      <span className="rounded border border-danger/40 px-1.5 py-0.5 text-danger">@-imports stripped</span>
                      <span className="rounded border border-edge px-1.5 py-0.5">64 KB cap</span>
                    </div>
                  </div>
                  <Toggle
                    label="Give the cross-checkers this repository's CLAUDE.md"
                    checked={checkerClaudemdDraft}
                    disabled={crossCheckBusy}
                    onChange={(next) => {
                      setCheckerClaudemdDraft(next);
                      setCrossCheckSaved(false);
                    }}
                  />
                </div>

                {crossCheckError && <Alert message={crossCheckError} />}

                <div className="flex flex-wrap items-center gap-2">
                  <Button
                    size="sm"
                    disabled={crossCheckBusy || guidanceOverCap || !crossCheckDirty}
                    onClick={() => saveCrossCheck(crossCheckRepo)}
                  >
                    {crossCheckBusy ? "Saving…" : "Save"}
                  </Button>
                  <Button variant="ghost" size="sm" onClick={closeCrossCheck}>
                    Close
                  </Button>
                  <span role="status" className="text-xs text-ok">
                    {crossCheckSaved ? "Saved. New code cross-checks use these settings; plan cross-checks read the CLAUDE.md setting when their checker starts." : ""}
                  </span>
                </div>
              </div>
            )}

            {/* Tool-profile picker for one repo, below the table so the checkbox
                list is never clipped by the horizontal scroll. The selectable set
                is the admin allowlist; saving replaces the repo's package list. */}
            {toolsRepo && (
              <div
                role="group"
                aria-label={`Tool profile for ${maskRepoPath(toolsRepo.path_with_namespace, demo)}`}
                className="space-y-3 rounded-xl border border-edge bg-raised/20 p-4"
              >
                <p className="text-sm text-fg">
                  <span className="font-medium">Tools for {maskRepoPath(toolsRepo.path_with_namespace, demo)}</span> — the worker installs
                  these with devbox before every run on this repo. The list is what an admin has allowed.
                </p>
                {allowlist && allowlist.length === 0 ? (
                  <p className="text-sm text-faint">
                    No packages are on the allowlist yet. An admin adds them under Admin → Tool allowlist.
                  </p>
                ) : (
                  <div className="flex flex-wrap gap-x-6 gap-y-2">
                    {(allowlist ?? []).map((e) => {
                      const pkg = entryPkg(e);
                      return (
                        <label key={e.id} className="flex items-center gap-2 text-sm text-fg">
                          <input
                            type="checkbox"
                            checked={toolSelection.has(pkg)}
                            onChange={() => toggleTool(pkg)}
                          />
                          <span className="font-mono text-xs">{pkg}</span>
                        </label>
                      );
                    })}
                  </div>
                )}
                <div className="flex gap-2">
                  <Button size="sm" disabled={toolsBusy} onClick={() => saveTools(toolsRepo.id)}>
                    {toolsBusy ? "Saving…" : "Save tools"}
                  </Button>
                  <Button variant="ghost" size="sm" disabled={toolsBusy} onClick={() => setToolsRepoId(null)}>
                    Cancel
                  </Button>
                </div>

                {/* Tier-2 opt-in (PRD #18 M5): trust the repo's own devbox.json. */}
                <div className="space-y-1.5 border-t border-edge pt-3">
                  <label className="flex items-start gap-2 text-sm text-fg">
                    <input
                      type="checkbox"
                      className="mt-0.5"
                      checked={toolsRepo.repo_devbox_opt_in}
                      disabled={toolsBusy}
                      onChange={(e) => setRepoDevbox(toolsRepo, e.target.checked)}
                    />
                    <span>
                      Also trust this repo&rsquo;s own{" "}
                      <code className="rounded bg-raised px-1 py-0.5 font-mono text-xs">devbox.json</code> packages
                    </span>
                  </label>
                  <p className="pl-6 text-xs text-muted">
                    Only the <code className="font-mono">packages</code> list is read from the repo&rsquo;s{" "}
                    <code className="font-mono">devbox.json</code>; its <code className="font-mono">shell.init_hook</code>,{" "}
                    <code className="font-mono">scripts</code>, flake references, and every other key are ignored and
                    never run. Even so, a package it lists gets installed on your worker (bypassing the admin allowlist),
                    so enable this only for a repo whose review discipline you trust. Your tools above always win a version
                    conflict.
                  </p>
                </div>

                {/* Per-repo self-improve dogfooding capability (PRD #686). */}
                <div className="space-y-1.5 border-t border-edge pt-3">
                  <label className="flex items-start gap-2 text-sm text-fg">
                    <input
                      type="checkbox"
                      className="mt-0.5"
                      checked={toolsRepo.repo_fold_improve_uzi_backlog}
                      disabled={toolsBusy}
                      onChange={(e) => setRepoFoldImproveUziBacklog(toolsRepo, e.target.checked)}
                    />
                    <span>Fold improve-uzi backlog (uzi dogfooding)</span>
                  </label>
                  <p className="pl-6 text-xs text-muted">
                    Folds this owner&rsquo;s <code className="font-mono">improve_uzi</code> judge backlog into the
                    scheduled self-improvement run and gives the agent the uzi-specific directive. Leave off for a normal
                    project (the default).
                  </p>
                </div>

                {/* Static per-repo capability hint (PRD #84 M2): route this repo's
                    runs only to workers with the ticked capabilities. Fixed
                    vocabulary, no free-form entry. */}
                <div
                  role="group"
                  aria-label="Required capabilities"
                  className="space-y-1.5 border-t border-edge pt-3"
                >
                  <p className="text-sm text-fg">Required capabilities</p>
                  <p className="text-xs text-muted">
                    Route this repo&rsquo;s runs only to workers that have them.
                  </p>
                  <div className="flex flex-wrap gap-x-6 gap-y-2 pt-1">
                    {CAPABILITY_VOCABULARY.map((cap) => {
                      const current = toolsRepo.required_capabilities ?? [];
                      const checked = current.includes(cap);
                      return (
                        <label key={cap} className="flex items-center gap-2 text-sm text-fg">
                          <input
                            type="checkbox"
                            checked={checked}
                            disabled={toolsBusy}
                            onChange={(e) => {
                              const next = e.target.checked
                                ? [...current, cap]
                                : current.filter((c) => c !== cap);
                              setRepoRequiredCapabilities(toolsRepo, next);
                            }}
                          />
                          <span className="font-mono text-xs">{cap}</span>
                        </label>
                      );
                    })}
                  </div>
                </div>
                <div role="group" aria-label="Ignored inferred capabilities" className="space-y-1.5 border-t border-edge pt-3">
                  <p className="text-sm text-fg">Ignored inferred capabilities</p>
                  <p className="text-xs text-muted">
                    New runs ignore these inferred scheduling requirements. Explicitly required capabilities still win.
                    Tool provisioning and runtime guardrails stay unchanged.
                  </p>
                  <div className="flex flex-wrap gap-x-6 gap-y-2 pt-1">
                    {CAPABILITY_VOCABULARY.map((cap) => {
                      const current = toolsRepo.ignored_inferred_capabilities ?? [];
                      return (
                        <label key={cap} className="flex items-center gap-2 text-sm text-fg">
                          <input type="checkbox" checked={current.includes(cap)} disabled={toolsBusy}
                            onChange={(e) => setRepoIgnoredInferredCapabilities(toolsRepo,
                              e.target.checked ? [...current, cap] : current.filter((c) => c !== cap))} />
                          <span className="font-mono text-xs">{cap}</span>
                        </label>
                      );
                    })}
                  </div>
                  {(toolsRepo.required_capabilities ?? []).some((cap) => (toolsRepo.ignored_inferred_capabilities ?? []).includes(cap)) && (
                    <p role="note" className="text-xs text-muted">
                      Explicit requirements take precedence: {(toolsRepo.required_capabilities ?? [])
                        .filter((cap) => (toolsRepo.ignored_inferred_capabilities ?? []).includes(cap))
                        .map((cap) => stripUnsafeChars(cap)).join(", ")} remain required.
                    </p>
                  )}
                </div>
              </div>
            )}

            {/* Environment variables for one repo (PRD #4416 M1), below the table like
                the Tools panel so the list is never clipped by the horizontal scroll. */}
            {envRepo && (
              <RepoEnvPanel
                key={envRepo.id}
                repoId={envRepo.id}
                repoLabel={maskRepoPath(envRepo.path_with_namespace, demo)}
                onLiveCount={setEnvLiveCount}
                vaultUnlocked={vaultUnlocked}
              />
            )}

            {/* GitHub Projects v2 sync panel (PRD #534). Rendered OUTSIDE the
                overflow-x-auto table above, like the Trusted/Tools panels, so its
                forms are never clipped. Opening it fetches the repo's link status:
                a 404 means "not linked" (the provision/adopt entry state, not an
                error); a 200 is the linked readout + Disable. */}
            {syncRepo && (
              <div
                ref={syncPanelRef}
                role="group"
                aria-label={`Project sync for ${maskRepoPath(syncRepo.path_with_namespace, demo)}`}
                className="space-y-4 rounded-xl border border-edge bg-raised/20 p-4"
              >
                <div className="min-w-0 space-y-1">
                  <h3 className="flex items-center gap-2 text-sm font-semibold text-fg">
                    GitHub Projects sync
                    <Badge tone={syncLinked ? "ok" : "neutral"} dot>
                      {syncLinked ? "Linked" : "Not linked"}
                    </Badge>
                  </h3>
                  <p className="max-w-2xl text-sm text-muted">
                    Mirror {maskRepoPath(syncRepo.path_with_namespace, demo)}&rsquo;s board onto a GitHub Projects v2
                    board. See the{" "}
                    <DocLink slug={DOC_GITHUB_PROJECT_SYNC}>GitHub Projects v2 sync</DocLink> guide.
                  </p>
                </div>

                {syncError && <Alert message={syncError} />}

                {syncLoading ? (
                  <p className="text-sm text-faint">Loading…</p>
                ) : syncLinked && syncStatus ? (
                  // Linked: a readout of the current link + a Disable (unlink) control.
                  <div className="space-y-3">
                    <dl className="grid gap-x-6 gap-y-1.5 rounded-md border border-edge bg-raised p-3 text-sm sm:grid-cols-2">
                      <div className="flex justify-between gap-2 sm:block">
                        <dt className="text-muted">Project number</dt>
                        <dd className="font-mono text-fg">#{syncStatus.project_number}</dd>
                      </div>
                      <div className="flex justify-between gap-2 sm:block">
                        <dt className="text-muted">Ownership</dt>
                        <dd className="text-fg">{syncStatus.owned_by_uzi ? "owned by uzi" : "adopted"}</dd>
                      </div>
                      <div className="flex justify-between gap-2 sm:block">
                        <dt className="text-muted">Items</dt>
                        <dd className="text-fg">{syncStatus.item_count}</dd>
                      </div>
                      <div className="flex justify-between gap-2 sm:block">
                        <dt className="text-muted">Last synced</dt>
                        <dd className="text-fg">
                          {syncStatus.last_synced_at
                            ? new Date(syncStatus.last_synced_at).toLocaleString()
                            : "never"}
                        </dd>
                      </div>
                      <div className="flex justify-between gap-2 sm:col-span-2 sm:block">
                        <dt className="text-muted">Last error</dt>
                        <dd className="text-fg">{syncStatus.last_error ?? "none"}</dd>
                      </div>
                    </dl>

                    {/* Skipped columns advisory (PRD #576 M3): board columns with no
                        matching Status option never sync. Surface them with a Resync
                        loop — add the options in GitHub, then Resync to pick them up. */}
                    {syncStatus.unmatched_columns &&
                      syncStatus.unmatched_columns.length > 0 && (
                        <div
                          role="alert"
                          className="space-y-2 rounded-md border border-warn/40 bg-warn/10 p-3 text-sm"
                        >
                          <p className="text-fg">
                            These board columns have no matching Status option and won&rsquo;t
                            sync: {syncStatus.unmatched_columns.join(", ")}. Add them as Status
                            options in GitHub, then Resync.
                          </p>
                          {/* Safe auto-create (PRD #576 M6): create uzi's own field with all
                              columns rather than editing the user's field (no data-loss risk).
                              Document the two-status-field tradeoff. */}
                          <p className="text-muted">
                            Or let uzi create its own &ldquo;uzi Status&rdquo; field with all your
                            columns; your board will then show two status-like fields.
                          </p>
                          <Button
                            size="sm"
                            disabled={syncBusy}
                            onClick={() => autocreateSyncColumns(syncRepo.id)}
                          >
                            {syncBusy ? "Working…" : "Auto-create the missing columns"}
                          </Button>
                        </div>
                      )}

                    {/* No-Done-option advisory (PRD #584 M4): the synced Status field
                        has no reserved "Done" option, so a closed issue cannot be
                        projected to Done. Recovery is to add a "Done" option in GitHub
                        then Resync (the Resync control below), or re-provision. */}
                    {syncStatus.no_done_option && (
                      <div
                        role="alert"
                        className="space-y-2 rounded-md border border-warn/40 bg-warn/10 p-3 text-sm"
                      >
                        <p className="text-fg">
                          Closed issues won&rsquo;t show a Done status. Add a &ldquo;Done&rdquo;
                          option to the synced field and Resync, or re-provision.
                        </p>
                      </div>
                    )}

                    {/* Column-by nudge (PRD #593): after uzi creates its own "uzi Status"
                        field, the board still groups by the built-in Status, so the values
                        uzi writes stay hidden until the user switches Column by. See
                        docs/github-project-sync.md ("point the board view at uzi Status"). */}
                    {columnByHint && (
                      <div
                        role="status"
                        className="space-y-2 rounded-md border border-ok/30 bg-ok/5 p-3 text-sm"
                      >
                        <p className="text-fg">
                          uzi now writes your columns to a &ldquo;uzi Status&rdquo; field. Your board
                          still groups by GitHub&rsquo;s built-in Status, so set{" "}
                          <span className="font-medium">Column by</span> to{" "}
                          <span className="font-medium">uzi Status</span> to see them: open the board,
                          click <span className="font-medium">View</span> &rarr;{" "}
                          <span className="font-medium">Column by</span> &rarr;{" "}
                          <span className="font-medium">uzi Status</span>, then{" "}
                          <span className="font-medium">Save view</span>.
                        </p>
                      </div>
                    )}

                    <Button
                      size="sm"
                      disabled={syncBusy}
                      onClick={() => resyncSync(syncRepo.id)}
                    >
                      {syncBusy ? "Working…" : "Resync"}
                    </Button>

                    {/* Board access (PRD #557): visibility toggle + write-only
                        sharing. GitHub-gated already (linked implies GitHub). */}
                    <div className="space-y-3 rounded-md border border-edge bg-raised p-3">
                      <h4 className="text-sm font-semibold text-fg">Board access</h4>

                      {/* Visibility toggle. syncPublic===null (and no error) reads
                          as loading/unavailable → disabled. */}
                      <div className="space-y-1">
                        <div className="flex items-center gap-2">
                          <Toggle
                            label="Board visibility"
                            checked={syncPublic === true}
                            disabled={syncPublic === null || syncVisibilityBusy}
                            onChange={(next) => toggleVisibility(syncRepo.id, next)}
                          />
                          <span className="text-sm text-fg">
                            {/* Key off syncPublic first: a transient toggle failure
                                leaves syncPublic a valid boolean, so keep the known
                                Public/Private caption and let the separate alert below
                                carry the error. Only a truly-unknown state (null)
                                reads as unavailable/loading (#569 finding #4). */}
                            {syncPublic === null
                              ? syncVisibilityError
                                ? "Visibility unavailable"
                                : "Loading visibility…"
                              : syncPublic === true
                                ? "Public board"
                                : "Private board"}
                          </span>
                        </div>
                        {syncPublic === true && (
                          <p className="text-xs text-warn">
                            This board is visible to anyone on the internet.
                          </p>
                        )}
                        {syncVisibilityError && (
                          <p role="alert" className="text-xs text-danger">
                            {syncVisibilityError}
                          </p>
                        )}
                      </div>

                      {/* Share field (write-only). */}
                      <div className="space-y-2">
                        <div className="flex flex-wrap items-end gap-2">
                          <label className="block flex-1 space-y-1">
                            {/* The visible label IS the input's accessible name
                                (no overriding aria-label) — WCAG 2.5.3 label-in-name. */}
                            <span className="text-xs text-muted">Share with a GitHub user (Reader)</span>
                            <Input
                              value={shareUsername}
                              disabled={shareBusy}
                              placeholder="octocat"
                              onChange={(e) => setShareUsername(e.target.value)}
                            />
                          </label>
                          <Button size="sm" disabled={shareBusy} onClick={() => shareSync(syncRepo.id)}>
                            {shareBusy ? "Working…" : "Share (Reader)"}
                          </Button>
                        </div>
                        {/* Async grant/revoke outcomes announce to assistive tech:
                            errors assertively (role=alert), confirmations politely
                            (role=status), matching the panel's <Alert> precedent. */}
                        {shareError && (
                          <p role="alert" className="text-xs text-danger">
                            {shareError}
                          </p>
                        )}
                        {shareConfirmation && (
                          <p role="status" className="text-xs text-ok">
                            {shareConfirmation}
                          </p>
                        )}
                        {sharedThisSession.length > 0 && (
                          <div className="space-y-1">
                            {/* Scope this list so it is not misread as an
                                authoritative current-collaborators list (D2). */}
                            <p className="text-xs text-muted">Granted this session:</p>
                            <ul
                              className="space-y-1"
                              aria-label="Users granted access this session (GitHub does not expose the full current list)"
                            >
                              {sharedThisSession.map((name) => (
                                <li key={name} className="flex items-center justify-between gap-2 text-sm">
                                  <span className="font-mono text-fg">{name}</span>
                                  <Button
                                    variant="ghost"
                                    size="sm"
                                    disabled={shareBusy}
                                    onClick={() => unshareSync(syncRepo.id, name)}
                                  >
                                    Revoke
                                  </Button>
                                </li>
                              ))}
                            </ul>
                          </div>
                        )}
                        {/* The honesty note (SC-5): a positive, always-present
                            element — GitHub exposes no readable collaborator list. */}
                        <p className="text-xs text-muted">
                          GitHub does not expose a board&rsquo;s current sharing list, so uzi grants
                          and revokes access by username rather than showing who currently has it.
                        </p>
                      </div>
                    </div>

                    <Button
                      variant="danger"
                      size="sm"
                      disabled={syncBusy}
                      onClick={() => disableSync(syncRepo.id)}
                    >
                      {syncBusy ? "Disabling…" : "Disable sync"}
                    </Button>
                  </div>
                ) : (
                  // Not linked: Adopt is the recommended default (PRD #576 M1);
                  // Provision stays available but is nudged to secondary and, for a
                  // user-owned repo, disabled with a reason (uzi can't own a Project
                  // under a personal account — F-A). syncOwnerType null → both enabled.
                  <div className="space-y-3">
                    <p className="text-sm text-muted">
                      Adopt a Project you already created (recommended); Provision only if
                      uzi should create one for you (org repos).
                    </p>
                    <div className="grid gap-3 sm:grid-cols-2">
                      <div className="space-y-2 rounded-md border border-edge bg-raised p-3">
                        <h4 className="text-sm font-semibold text-fg">Adopt an existing project</h4>
                        <p className="text-sm text-muted">
                          Link an existing Project v2 by its number.
                        </p>
                        <label className="block space-y-1">
                          <span className="text-xs text-muted">Owner</span>
                          <Select
                            aria-label="Adopt owner"
                            value={adoptOwnerKind}
                            disabled={syncBusy}
                            onChange={(e) => setAdoptOwnerKind(e.target.value as ProjectSyncOwnerKind)}
                          >
                            <option value="user">User</option>
                            <option value="org">Org</option>
                            <option value="viewer">Viewer</option>
                          </Select>
                        </label>
                        <label className="block space-y-1">
                          <span className="text-xs text-muted">Project number</span>
                          <Input
                            type="number"
                            aria-label="Project number"
                            value={adoptProjectNumber}
                            disabled={syncBusy}
                            placeholder="42"
                            onChange={(e) => setAdoptProjectNumber(e.target.value)}
                          />
                        </label>
                        <Button size="sm" disabled={syncBusy} onClick={() => adoptSync(syncRepo.id)}>
                          {syncBusy ? "Working…" : "Adopt"}
                        </Button>
                      </div>

                      <div className="space-y-2 rounded-md border border-edge bg-raised p-3 opacity-90">
                        <h4 className="text-sm font-semibold text-fg">Create a new project</h4>
                        <p className="text-sm text-muted">
                          uzi provisions a fresh Project v2 for this repo and owns it.
                        </p>
                        {syncOwnerType === "User" && (
                          <p className="text-xs text-warn" role="note">
                            uzi can&rsquo;t own a Project under a personal account — Adopt instead.
                          </p>
                        )}
                        <label className="block space-y-1">
                          <span className="text-xs text-muted">Owner</span>
                          <Select
                            aria-label="Provision owner"
                            value={provisionOwnerKind}
                            disabled={syncBusy || syncOwnerType === "User"}
                            onChange={(e) => setProvisionOwnerKind(e.target.value as ProjectSyncOwnerKind)}
                          >
                            <option value="user">User</option>
                            <option value="org">Org</option>
                            <option value="viewer">Viewer</option>
                          </Select>
                        </label>
                        <label className="block space-y-1">
                          <span className="text-xs text-muted">Title (optional)</span>
                          <Input
                            aria-label="Project title"
                            value={provisionTitle}
                            disabled={syncBusy || syncOwnerType === "User"}
                            placeholder="uzi board"
                            onChange={(e) => setProvisionTitle(e.target.value)}
                          />
                        </label>
                        <Button
                          variant="secondary"
                          size="sm"
                          disabled={syncBusy || syncOwnerType === "User"}
                          onClick={() => provisionSync(syncRepo.id)}
                        >
                          {syncBusy ? "Working…" : "Provision"}
                        </Button>
                      </div>
                    </div>
                  </div>
                )}

                <div className="flex">
                  <Button variant="ghost" size="sm" onClick={closeSync}>
                    Close
                  </Button>
                </div>
              </div>
            )}
          </div>
        </>
      )}

      {/* Allow-anyway modal (PRD #66 M9, D8): admin-only. It names the EXACT block
          findings being accepted (display-only, read from the connection report) and
          requires a non-empty reason before it will POST the override. */}
      {allowRepo && (
        <Modal
          label={`Allow runs on ${maskRepoPath(allowRepo.path_with_namespace, demo)}`}
          onClose={closeAllow}
          closeOnBackdrop={!allowBusy}
        >
          <div className="my-8 w-full max-w-lg overflow-hidden rounded-2xl border border-edge-strong bg-surface shadow-2xl">
            <div className="flex items-start justify-between gap-3 border-b border-edge px-5 py-4">
              <div>
                <h2 className="text-base font-semibold">Allow runs on this repo?</h2>
                <p className="mt-0.5 text-xs text-muted">{maskRepoPath(allowRepo.path_with_namespace, demo)}</p>
              </div>
              <button
                type="button"
                onClick={closeAllow}
                disabled={allowBusy}
                aria-label="Close"
                className="rounded-md p-1 text-muted hover:bg-raised hover:text-fg"
              >
                <XIcon />
              </button>
            </div>
            <div className="space-y-4 px-5 py-5">
              {allowError && <Alert message={allowError} />}
              <p className="text-sm text-muted">
                uzi refuses runs on this repo because the bot can reach the default branch. Allowing it is a
                per-repo, recorded exception — it accepts the risk; it does <span className="font-medium text-fg">not</span>{" "}
                change branch protection, and it never waives a protection that could not be read.
              </p>
              {allowFindings.length > 0 ? (
                <div className="rounded-md border border-danger/40 bg-danger/5 p-3">
                  <h3 className="mb-1.5 text-sm font-semibold text-fg">You are accepting these findings</h3>
                  <ul className="list-disc space-y-1 pl-5 text-sm text-muted">
                    {allowFindings.map((v, i) => (
                      // Composite key: a single refusal can return two findings sharing a
                      // code (e.g. two write_role_can_push), so code alone collides (#1432).
                      <li key={`${v.code}-${i}`}>{v.message}</li>
                    ))}
                  </ul>
                </div>
              ) : (
                <p className="text-xs text-faint">
                  The specific findings are not in the last sync; the run gates enforce them live regardless.
                </p>
              )}
              <label className="block space-y-1.5">
                <span className="text-sm font-medium text-fg">
                  Reason <span className="text-danger">*</span>
                </span>
                <Textarea
                  rows={3}
                  value={allowReason}
                  disabled={allowBusy}
                  placeholder="Why this repo is allowed through the guardrail (recorded with your name)"
                  onChange={(e) => setAllowReason(e.target.value)}
                />
              </label>
            </div>
            <div className="flex items-center justify-end gap-2 border-t border-edge bg-ink/40 inset-panel px-5 py-3.5">
              <Button variant="ghost" size="sm" disabled={allowBusy} onClick={closeAllow}>
                Cancel
              </Button>
              <Button
                size="sm"
                disabled={allowBusy || allowReason.trim() === ""}
                onClick={() => submitAllow(allowRepo.id)}
              >
                {allowBusy ? "Allowing…" : "Allow anyway"}
              </Button>
            </div>
          </div>
        </Modal>
      )}

      {(() => {
        const linkRepo = repos.find((r) => r.id === linkRepoId);
        return linkRepo ? (
          <IssueTrackerLinkDialog
            repoId={linkRepo.id}
            repoLabel={maskRepoPath(linkRepo.path_with_namespace, demo)}
            demo={demo}
            onLinked={onIssueTrackerLinked}
            onClose={() => setLinkRepoId(null)}
          />
        ) : null;
      })()}

      {/* Request-admin-approval modal (issue #1432): a member whose WAIVABLE enable was
          refused asks an admin to allow the repo. Cloned from the Allow-anyway modal —
          same required-reason pattern — but the reason is the member's justification and
          it POSTs the member override-request endpoint. */}
      {requestRepo && (
        <Modal
          label={`Request approval to enable ${maskRepoPath(requestRepo.path_with_namespace, demo)}`}
          onClose={closeRequest}
          closeOnBackdrop={!requestBusy}
        >
          <div className="my-8 w-full max-w-lg overflow-hidden rounded-2xl border border-edge-strong bg-surface shadow-2xl">
            <div className="flex items-start justify-between gap-3 border-b border-edge px-5 py-4">
              <div>
                <h2 className="text-base font-semibold">Request approval to enable this repo?</h2>
                <p className="mt-0.5 text-xs text-muted">{maskRepoPath(requestRepo.path_with_namespace, demo)}</p>
              </div>
              <button
                type="button"
                onClick={closeRequest}
                disabled={requestBusy}
                aria-label="Close"
                className="rounded-md p-1 text-muted hover:bg-raised hover:text-fg"
              >
                <XIcon />
              </button>
            </div>
            <div className="space-y-4 px-5 py-5">
              {requestError && <Alert message={requestError} />}
              <p className="text-sm text-muted">
                uzi will not enable this repo while the bot can reach the default branch. Ask an admin to
                allow it — they read your reason, and if they approve you can enable the repo (the guardrail
                re-runs live when you retry).
              </p>
              {requestFindings.length > 0 && (
                <div className="rounded-md border border-danger/40 bg-danger/5 p-3">
                  <h3 className="mb-1.5 text-sm font-semibold text-fg">What blocked the enable</h3>
                  <ul className="list-disc space-y-1 pl-5 text-sm text-muted">
                    {requestFindings.map((f, i) => (
                      // Composite key: a single refusal can return two findings sharing a
                      // code (e.g. two write_role_can_push), so code alone collides (#1432).
                      <li key={`${f.code}-${i}`}>{f.message}</li>
                    ))}
                  </ul>
                </div>
              )}
              <label className="block space-y-1.5">
                <span className="text-sm font-medium text-fg">
                  Reason <span className="text-danger">*</span>
                </span>
                <Textarea
                  rows={3}
                  value={requestReason}
                  disabled={requestBusy}
                  placeholder="Why this repo should be allowed through the guardrail (an admin reads this)"
                  onChange={(e) => setRequestReason(e.target.value)}
                />
              </label>
            </div>
            <div className="flex items-center justify-end gap-2 border-t border-edge bg-ink/40 inset-panel px-5 py-3.5">
              <Button variant="ghost" size="sm" disabled={requestBusy} onClick={closeRequest}>
                Cancel
              </Button>
              <Button
                size="sm"
                disabled={requestBusy || requestReason.trim() === ""}
                onClick={() => submitRequest(requestRepo.id)}
              >
                {requestBusy ? "Requesting…" : "Request approval"}
              </Button>
            </div>
          </div>
        </Modal>
      )}
    </div>
  );
}

// IssueSourceLine names a linked repo's issue source under its path: the issue tracker
// kind (when the connection list has it), the project short name and the eligibility tag,
// all as stored at link time.
function IssueSourceLine({ link, kind }: { link: NonNullable<Repo["issue_tracker_link"]>; kind?: string }) {
  return (
    <p className="mt-1 text-xs text-muted" data-testid="repo-issue-source">
      Issues: {kind ? issueTrackerKindLabel(kind) : "issue tracker"} project{" "}
      <span className="font-medium text-fg">{stripUnsafeChars(link.project_short_name)}</span>, tag{" "}
      <span className="font-medium text-fg">{stripUnsafeChars(link.tag_name)}</span>
    </p>
  );
}

// Smooth scrolling unless the user asked for reduced motion (same rule as AdminHealth).
function reducedMotion(): boolean {
  try {
    return window.matchMedia("(prefers-reduced-motion: reduce)").matches;
  } catch {
    return false;
  }
}

// The code cross-check guidance cap, in UTF-8 bytes (PatchRepo, PRD #2170 M3).
const GUIDANCE_MAX_BYTES = 8192;

function utf8Bytes(text: string): number {
  return new TextEncoder().encode(text).length;
}

// The cell/panel badge: which owner inputs a repo's code cross-check carries.
function crossCheckInputsLabel(repo: Repo): string {
  const guided = (repo.code_cross_check_guidance ?? "") !== "";
  const claudemd = repo.cross_check_repo_instructions_enabled ?? false;
  if (guided && claudemd) return "Guidance + CLAUDE.md";
  if (guided) return "Guidance";
  if (claudemd) return "CLAUDE.md";
  return "Default";
}
