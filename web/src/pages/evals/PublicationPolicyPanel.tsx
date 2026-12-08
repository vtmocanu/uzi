// A repository's eval publication policy (PRD #4814 M2): whether evals on it open draft pull
// requests by default, and which checks a draft pull request is expected to report. It is the
// repository's setting, shared by every eval on it, so it saves on its own rather than with the
// create form. GET/PUT /api/evals/publication/{repo}; the PUT carries the revision it was edited
// from, and a 409 eval_publication_policy_conflict means someone saved first: the panel says so and
// reloads the current policy.
//
// The panel is its own <form>, rendered outside the create form: Enter in one of its fields saves
// the policy (when there is a change to save) and never submits the eval draft.

import { useCallback, useEffect, useRef, useState, type FormEvent } from "react";
import { api } from "../../lib/api";
import type { EvalExpectedCheck, EvalPublicationPolicy } from "../../lib/apiTypes";
import { evalReasonText } from "../../lib/evalReasons";
import { Alert, Button, Input } from "../../components/ui";
import { PlusIcon, TrashIcon } from "../../components/icons";

const MAX_CHECKS = 16;

type CheckRow = { key: number; appId: string; name: string };

export interface PolicyState {
  policy: EvalPublicationPolicy | null;
  loading: boolean;
  error: string;
  reload: () => void;
  trackSave: () => () => boolean;
  setPolicy: (policy: EvalPublicationPolicy) => void;
}

/**
 * The selected repository's policy, reloaded when the repository changes. Late answers for another
 * repository are dropped: a read, and a save's or a conflict's callback, made for a repository that
 * is no longer selected changes nothing, and a policy is only ever reported for the selected one.
 */
export function usePublicationPolicy(repoId: string): PolicyState {
  const [policy, setPolicyState] = useState<EvalPublicationPolicy | null>(null);
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState("");
  const seqRef = useRef(0);
  // The selection as of the latest render: callbacks created for an earlier one compare against it.
  const currentRef = useRef(repoId);
  currentRef.current = repoId;

  const reload = useCallback(() => {
    if (repoId !== currentRef.current) return;
    const seq = ++seqRef.current;
    setPolicyState(null);
    setError("");
    if (!repoId) {
      setLoading(false);
      return;
    }
    setLoading(true);
    api.getEvalPublicationPolicy(repoId).then(
      (p) => {
        if (seq !== seqRef.current) return;
        setPolicyState(p);
        setLoading(false);
      },
      (err: unknown) => {
        if (seq !== seqRef.current) return;
        const text = evalReasonText(err);
        setError(text.nextStep ? `${text.message} ${text.nextStep}` : text.message);
        setLoading(false);
      },
    );
  }, [repoId]);

  useEffect(() => {
    reload();
  }, [reload]);

  const trackSave = useCallback(() => {
    const seq = seqRef.current;
    return () => repoId === currentRef.current && seq === seqRef.current;
  }, [repoId]);

  const setPolicy = useCallback(
    (p: EvalPublicationPolicy) => {
      if (p.repo_id !== repoId || repoId !== currentRef.current) return;
      seqRef.current += 1;
      setPolicyState(p);
    },
    [repoId],
  );

  return { policy: policy?.repo_id === repoId ? policy : null, loading, error, reload, trackSave, setPolicy };
}

let rowKey = 0;
const rowsOf = (checks: EvalExpectedCheck[]): CheckRow[] =>
  checks.map((c) => ({ key: ++rowKey, appId: String(c.app_id), name: c.name }));

type Notice = { tone: "success" | "danger"; text: string };

export function PublicationPolicyPanel({ repoLabel, state }: { repoLabel: string; state: PolicyState }) {
  // The notice outlives the editor, which remounts for every policy revision it edits.
  const [notice, setNotice] = useState<Notice | null>(null);
  const { policy } = state;
  // A save's answer takes focus: the Save button disables itself while saving and the editor
  // remounts on the saved revision, so focus must not fall to <body>.
  const noticeRef = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (notice) noticeRef.current?.focus();
  }, [notice]);
  return (
    <div className="space-y-4">
      {state.loading && <p className="text-sm text-muted">Loading the repository's publication policy…</p>}
      {state.error && <Alert tone="danger" message={state.error} />}
      {policy && (
        <PolicyEditor
          key={`${policy.repo_id}:${policy.revision}`}
          policy={policy}
          repoLabel={repoLabel}
          state={state}
          onNotice={setNotice}
        />
      )}
      {notice && (
        <div ref={noticeRef} tabIndex={-1} data-testid="policy-status" className="outline-hidden">
          <Alert tone={notice.tone} message={notice.text} />
        </div>
      )}
    </div>
  );
}

// Edits start from the policy as the server last reported it (the editor is keyed by its revision).
function PolicyEditor({
  policy,
  repoLabel,
  state,
  onNotice,
}: {
  policy: EvalPublicationPolicy;
  repoLabel: string;
  state: PolicyState;
  onNotice: (notice: Notice | null) => void;
}) {
  const [draftPr, setDraftPr] = useState(policy.draft_pr_enabled);
  const [rows, setRows] = useState<CheckRow[]>(() => rowsOf(policy.expected_checks));
  const [checksDirty, setChecksDirty] = useState(false);
  const [saving, setSaving] = useState(false);
  const [rowError, setRowError] = useState("");

  const dirty = checksDirty || draftPr !== policy.draft_pr_enabled;
  const editRows = (next: CheckRow[]) => {
    setRows(next);
    setChecksDirty(true);
    onNotice(null);
  };

  const save = (e: FormEvent) => {
    e.preventDefault();
    if (!dirty || saving) return;
    const checks: EvalExpectedCheck[] = [];
    for (const r of rows) {
      const appId = Number(r.appId.trim());
      // Trimming only finds a blank name. The server keeps a check name exactly as sent, so every
      // name goes out as the row holds it: an untouched row keeps its stored name, spaces included.
      if (!/^\d+$/.test(r.appId.trim()) || !Number.isSafeInteger(appId) || appId <= 0 || !r.name.trim()) {
        setRowError("Each expected check needs a positive app ID and a check name.");
        return;
      }
      checks.push({ app_id: appId, name: r.name });
    }
    setRowError("");
    setSaving(true);
    onNotice(null);
    const isCurrent = state.trackSave();
    api
      .putEvalPublicationPolicy(policy.repo_id, {
        revision: policy.revision,
        draft_pr_enabled: draftPr,
        // Omitted keeps the stored checks; an empty list clears them.
        ...(checksDirty ? { expected_checks: checks } : {}),
      })
      .then(
        (saved) => {
          if (!isCurrent()) {
            // A read on a return visit can precede this commit. Reload checks the current
            // selection and reads the server instead of applying an older visit's response.
            state.reload();
            return;
          }
          setSaving(false);
          onNotice({ tone: "success", text: "Publication policy saved." });
          state.setPolicy(saved);
        },
        (err: unknown) => {
          if (!isCurrent()) return;
          const text = evalReasonText(err);
          onNotice({ tone: "danger", text: text.nextStep ? `${text.message} ${text.nextStep}` : text.message });
          setSaving(false);
          if (text.reason === "eval_publication_policy_conflict") state.reload();
        },
      );
  };

  const errorId = "policy-checks-error";
  return (
    <form noValidate onSubmit={save} aria-label="Repository publication policy" className="space-y-4">
      <p className="max-w-prose text-sm text-muted">
        These settings belong to {repoLabel} and apply to every eval on it. Policy revision {policy.revision}.
      </p>
      <label className="flex items-start gap-3 text-sm text-fg">
        <input
          type="checkbox"
          className="mt-0.5 h-4 w-4 shrink-0 accent-brand"
          aria-describedby="policy-draft-pr-help"
          checked={draftPr}
          disabled={saving}
          onChange={(e) => {
            setDraftPr(e.target.checked);
            onNotice(null);
          }}
        />
        <span>Open draft pull requests for evals by default</span>
      </label>
      <p id="policy-draft-pr-help" className="-mt-3 pl-7 text-sm text-muted">
        Turning this off also stops draft pull requests for evals already confirmed on this repository.
      </p>

      <fieldset className="space-y-2" disabled={saving} aria-describedby={rowError ? errorId : undefined}>
        <legend className="text-sm font-medium text-muted">Expected checks on each draft pull request</legend>
        {rows.length === 0 ? (
          <p className="text-sm text-faint">No expected checks.</p>
        ) : (
          // Visible column labels; each input's own name repeats its column and row.
          <div aria-hidden="true" className="grid grid-cols-[7rem_1fr_auto] gap-2 text-xs font-medium text-muted">
            <span>GitHub App ID</span>
            <span>Check name</span>
          </div>
        )}
        <ul className="space-y-2">
          {rows.map((r, i) => (
            <li key={r.key} className="grid grid-cols-[7rem_1fr_auto] items-center gap-2">
              <Input
                aria-label={`GitHub App ID for expected check ${i + 1}`}
                inputMode="numeric"
                value={r.appId}
                aria-invalid={rowError ? true : undefined}
                onChange={(e) => editRows(rows.map((x) => (x.key === r.key ? { ...x, appId: e.target.value } : x)))}
              />
              <Input
                aria-label={`Check name for expected check ${i + 1}`}
                value={r.name}
                aria-invalid={rowError ? true : undefined}
                onChange={(e) => editRows(rows.map((x) => (x.key === r.key ? { ...x, name: e.target.value } : x)))}
              />
              <Button
                type="button"
                variant="ghost"
                size="sm"
                aria-label={`Remove expected check ${i + 1}`}
                onClick={() => editRows(rows.filter((x) => x.key !== r.key))}
              >
                <TrashIcon />
              </Button>
            </li>
          ))}
        </ul>
        {rowError && (
          <p id={errorId} className="text-sm text-danger">
            {rowError}
          </p>
        )}
        <Button
          type="button"
          variant="ghost"
          size="sm"
          disabled={rows.length >= MAX_CHECKS}
          onClick={() => editRows([...rows, { key: ++rowKey, appId: "", name: "" }])}
        >
          <PlusIcon /> Add expected check
        </Button>
        {rows.length >= MAX_CHECKS && <p className="text-xs text-faint">A repository can expect at most {MAX_CHECKS} checks.</p>}
      </fieldset>

      <Button type="submit" variant="secondary" disabled={!dirty || saving}>
        {saving ? "Saving…" : "Save policy"}
      </Button>
    </form>
  );
}
