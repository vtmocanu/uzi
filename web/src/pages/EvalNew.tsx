// /evals/new (PRD #4814 M2): create an eval draft. The form follows the PRD's reading order:
// repository and issue, the two candidates, the reviewers, limits, then publication. Creating a
// draft starts nothing; the owner reviews and confirms it on /evals/:id.
//
// Only ids travel (repository, provider): no credential is ever part of the form or the request,
// and nothing is written to browser storage. The idempotency key lives in memory only: a retry of
// the same request reuses it, so an interrupted create resolves to the draft the server already
// made; a request that differs in any field gets a new key (createForm.ts keyForSubmit).

import { useEffect, useId, useRef, useState, type FormEvent, type ReactNode } from "react";
import { useNavigate } from "react-router-dom";
import { api, type Repo } from "../lib/api";
import type { Card as BoardCard, Harness, ProviderDTO } from "../lib/apiTypes";
import { evalReasonText } from "../lib/evalReasons";
import { useDemoMode } from "../lib/demoMode";
import { maskRepoPath } from "../lib/demoMask";
import { stripUnsafeChars } from "../lib/safeText";
import { Alert, Button, Card, Input, PageHeader, Select, cx } from "../components/ui";
import { EffortSelect } from "../components/EffortSelect";
import { CandidateMark, SectionHeading } from "./evals/evalParts";
import {
  buildCreateBody,
  emptyForm,
  evalModelWarning,
  fingerprint,
  HARNESS_NAME,
  keyForSubmit,
  modelSuggestions,
  oppositeHarness,
  validateForm,
  type CandidateDraft,
  type CreateForm,
  type FieldErrors,
  type PublishChoice,
} from "./evals/createForm";
import { PublicationPolicyPanel, usePublicationPolicy } from "./evals/PublicationPolicyPanel";

const TRIAL_OPTIONS = [1, 2, 3];

function refusalLine(err: unknown): string {
  const text = evalReasonText(err);
  // On create, a 404 names a repository or provider the owner cannot use, never an eval.
  if (text.reason === "eval_resource_not_found") {
    return "The repository or a selected provider was not found, or is not yours to use. Check those choices, then create the draft again.";
  }
  return text.nextStep ? `${text.message} ${text.nextStep}` : text.message;
}

export function EvalNew() {
  const navigate = useNavigate();
  const demo = useDemoMode();
  const [form, setForm] = useState<CreateForm>(emptyForm);
  const [repos, setRepos] = useState<Repo[] | null>(null);
  const [reposError, setReposError] = useState(false);
  const [providers, setProviders] = useState<ProviderDTO[]>([]);
  const [board, setBoard] = useState<{ repoId: string; cards: BoardCard[] } | null>(null);
  const [errors, setErrors] = useState<FieldErrors>({});
  const [submitting, setSubmitting] = useState(false);
  const [refusal, setRefusal] = useState("");
  const keysRef = useRef(new Map<string, string>());
  const inFlightRef = useRef(false);
  const refusalRef = useRef<HTMLDivElement>(null);
  const policy = usePublicationPolicy(form.repoId);

  useEffect(() => {
    let live = true;
    api.listRepos().then(
      (res) => live && setRepos(res.repos.filter((r) => r.enabled)),
      () => {
        if (live) {
          setRepos([]);
          setReposError(true);
        }
      },
    );
    api.listProviders().then(
      (res) => live && setProviders(res.enabled ? res.providers.filter((p) => !p.retired) : []),
      () => {
        // Without the list the owner can still create an eval on their own credentials.
      },
    );
    return () => {
      live = false;
    };
  }, []);

  // The selected repository's open issues, as a picker beside the number field.
  useEffect(() => {
    setBoard(null);
    const repoId = form.repoId;
    if (!repoId) return;
    let live = true;
    api.getBoard(repoId).then(
      (res) => live && setBoard({ repoId, cards: res.board.cards.filter((c) => c.state !== "closed") }),
      () => {
        // The number field still works without the picker.
      },
    );
    return () => {
      live = false;
    };
  }, [form.repoId]);

  useEffect(() => {
    if (refusal) refusalRef.current?.focus();
  }, [refusal]);

  const update = (patch: Partial<CreateForm>) => {
    setForm((f) => ({ ...f, ...patch }));
    setRefusal("");
  };
  const repoLabel = (id: string) => {
    const path = repos?.find((r) => r.id === id)?.path_with_namespace;
    return path ? maskRepoPath(path, demo) : id;
  };

  const submit = (e: FormEvent) => {
    e.preventDefault();
    if (inFlightRef.current) return;
    const found = validateForm(form);
    setErrors(found);
    const first = Object.keys(found)[0];
    if (first) {
      document.getElementById(`eval-${first}`)?.focus();
      return;
    }
    const body = buildCreateBody(form);
    const key = keyForSubmit(keysRef.current, fingerprint(body), () => crypto.randomUUID());
    inFlightRef.current = true;
    setSubmitting(true);
    setRefusal("");
    api.createEval({ ...body, idempotency_key: key }).then(
      // A replay of an earlier submit answers the eval it created, whatever its status now. The
      // draft page takes focus on arrival (EvalView reads evalCreated).
      (view) => navigate(`/evals/${encodeURIComponent(view.id)}`, { state: { evalCreated: true } }),
      (err: unknown) => {
        inFlightRef.current = false;
        setSubmitting(false);
        setRefusal(refusalLine(err));
      },
    );
  };

  const publishPreview = previewPublication(form.publish, policy.policy?.draft_pr_enabled);
  const cards = board?.repoId === form.repoId ? board.cards : [];

  return (
    <div className="space-y-6">
      <PageHeader
        title="Create eval"
        description="Run two configurations on the same issue and compare them. Creating a draft starts nothing."
        backTo="/evals"
        backLabel="Evals"
      />
      <ModelLists />
      <form noValidate onSubmit={submit} className="max-w-4xl space-y-6" aria-label="Create eval">
        <Card>
          <fieldset className="space-y-4">
            <legend className="mb-1 text-sm font-semibold text-fg">Repository and issue</legend>
            <FieldRow label="Repository" id="eval-repo" error={errors.repo}>
              <Select
                id="eval-repo"
                value={form.repoId}
                aria-invalid={errors.repo ? true : undefined}
                aria-describedby={errors.repo ? "eval-repo-error" : undefined}
                onChange={(e) => update({ repoId: e.target.value, issue: "" })}
              >
                <option value="">{repos === null ? "Loading repositories…" : "Choose a repository"}</option>
                {(repos ?? []).map((r) => (
                  <option key={r.id} value={r.id}>
                    {maskRepoPath(r.path_with_namespace, demo)}
                  </option>
                ))}
              </Select>
              {reposError && <p className="text-sm text-warn">Your repositories could not be loaded. Reload the page to try again.</p>}
            </FieldRow>
            <div className="grid gap-4 sm:grid-cols-[10rem_1fr]">
              <FieldRow label="Issue number" id="eval-issue" error={errors.issue}>
                <Input
                  id="eval-issue"
                  inputMode="numeric"
                  autoComplete="off"
                  value={form.issue}
                  aria-invalid={errors.issue ? true : undefined}
                  aria-describedby={errors.issue ? "eval-issue-error" : undefined}
                  onChange={(e) => update({ issue: e.target.value })}
                />
              </FieldRow>
              <FieldRow label="Or pick an open issue" id="eval-issue-pick" hint={form.repoId ? undefined : "Choose a repository first."}>
                <Select
                  id="eval-issue-pick"
                  value={cards.some((c) => String(c.iid) === form.issue.trim()) ? form.issue.trim() : ""}
                  disabled={!form.repoId || cards.length === 0}
                  aria-describedby={form.repoId ? undefined : "eval-issue-pick-hint"}
                  onChange={(e) => e.target.value && update({ issue: e.target.value })}
                >
                  <option value="">{form.repoId && cards.length === 0 ? "No open issues on the board" : "Choose from the board"}</option>
                  {cards.map((c) => (
                    <option key={c.iid} value={String(c.iid)}>
                      #{c.iid} {stripUnsafeChars(c.title)}
                    </option>
                  ))}
                </Select>
              </FieldRow>
            </div>
          </fieldset>
        </Card>

        <section aria-labelledby="candidates-form-heading" className="space-y-3">
          <SectionHeading id="candidates-form-heading">Candidates</SectionHeading>
          <p className="max-w-prose text-sm text-muted">
            Each candidate is a harness and model run on the issue up to three times.{" "}
            {form.paired ? "Each round admits A's and B's trials together." : "Trials run one at a time."}
          </p>
          <div className="grid gap-4 lg:grid-cols-2">
            {(["a", "b"] as const).map((label) => (
              <CandidateFields
                key={label}
                label={label}
                value={form[label]}
                error={label === "a" ? errors.aModel : errors.bModel}
                providers={providers}
                onChange={(next) => update({ [label]: next } as Partial<CreateForm>)}
              />
            ))}
          </div>
          <PairedField checked={form.paired} onChange={(paired) => update({ paired })} />
        </section>

        <Card>
          <div className="space-y-5">
            <fieldset className="space-y-4">
              <legend className="mb-1 text-sm font-semibold text-fg">Lead reviewer</legend>
              <p className="max-w-prose text-sm text-muted">
                Grades every trial against the issue. Required. Its endpoint receives the trial diffs.
              </p>
              <div className="grid gap-4 sm:grid-cols-2">
                <FieldRow label="Harness" id="eval-lead-harness">
                  <Select
                    id="eval-lead-harness"
                    value={form.lead.harness}
                    onChange={(e) => {
                      const harness = e.target.value as Harness;
                      // The cross reviewer follows the opposite family, so its provider is rechecked too.
                      update({
                        lead: { ...form.lead, harness, provider: matchingProvider(providers, form.lead.provider, harness) },
                        cross: {
                          ...form.cross,
                          provider: matchingProvider(providers, form.cross.provider, oppositeHarness(harness)),
                        },
                      });
                    }}
                  >
                    <HarnessOptions />
                  </Select>
                </FieldRow>
                <ProviderField
                  id="eval-lead-provider"
                  providers={providers}
                  harness={form.lead.harness}
                  value={form.lead.provider}
                  onChange={(provider) => update({ lead: { ...form.lead, provider } })}
                />
                <ModelField
                  id="eval-leadModel"
                  label="Model"
                  harness={form.lead.harness}
                  value={form.lead.model}
                  role="reviewer"
                  error={errors.leadModel}
                  onChange={(model) => update({ lead: { ...form.lead, model } })}
                />
                <FieldRow label="Effort" id="eval-lead-effort">
                  <EffortSelect
                    id="eval-lead-effort"
                    defaultLabel="Server default"
                    value={form.lead.effort}
                    onChange={(effort) => update({ lead: { ...form.lead, effort } })}
                  />
                </FieldRow>
              </div>
            </fieldset>

            <div className="border-t border-edge pt-5">
              <label className="flex items-start gap-3 text-sm text-fg">
                <input
                  type="checkbox"
                  className="mt-0.5 h-4 w-4 shrink-0 accent-brand"
                  checked={form.cross.enabled}
                  onChange={(e) => update({ cross: { ...form.cross, enabled: e.target.checked } })}
                />
                <span>
                  Add a cross reviewer
                  <span className="block text-muted">
                    A second reviewer on {HARNESS_NAME[oppositeHarness(form.lead.harness)]}, the other harness family. Its
                    endpoint also receives the trial diffs.
                  </span>
                </span>
              </label>
              {form.cross.enabled && (
                <fieldset className="mt-4 space-y-4">
                  <legend className="mb-1 text-sm font-semibold text-fg">
                    Cross reviewer ({HARNESS_NAME[oppositeHarness(form.lead.harness)]})
                  </legend>
                  <div className="grid gap-4 sm:grid-cols-2">
                    <ProviderField
                      id="eval-cross-provider"
                      providers={providers}
                      harness={oppositeHarness(form.lead.harness)}
                      value={form.cross.provider}
                      onChange={(provider) => update({ cross: { ...form.cross, provider } })}
                    />
                    <ModelField
                      id="eval-crossModel"
                      label="Model"
                      harness={oppositeHarness(form.lead.harness)}
                      value={form.cross.model}
                      role="reviewer"
                      error={errors.crossModel}
                      onChange={(model) => update({ cross: { ...form.cross, model } })}
                    />
                    <FieldRow label="Effort" id="eval-cross-effort">
                      <EffortSelect
                        id="eval-cross-effort"
                        defaultLabel="Server default"
                        value={form.cross.effort}
                        onChange={(effort) => update({ cross: { ...form.cross, effort } })}
                      />
                    </FieldRow>
                  </div>
                </fieldset>
              )}
            </div>
          </div>
        </Card>

        <Card>
          <fieldset className="space-y-4">
            <legend className="mb-1 text-sm font-semibold text-fg">Limits</legend>
            <div className="grid gap-4 sm:grid-cols-[12rem_1fr]">
              <FieldRow
                label="Spend threshold (USD)"
                id="eval-spend"
                error={errors.spend}
                hint="Optional. Once finalized metered costs reach it, no new trial, review or trial holdout starts. Work already started can still finish above it. Subscription and unreported usage do not count; their cost is unknown."
              >
                <Input
                  id="eval-spend"
                  type="text"
                  inputMode="decimal"
                  value={form.spend}
                  aria-invalid={errors.spend ? true : undefined}
                  aria-describedby={errors.spend ? "eval-spend-error" : "eval-spend-hint"}
                  onChange={(e) => update({ spend: e.target.value })}
                />
              </FieldRow>
              <FieldRow
                label="Trial time limit (minutes)"
                id="eval-trialWall"
                error={errors.trialWall}
                hint="Default 120 (2 hours). At least 30 minutes; the instance sets the maximum."
              >
                <Input
                  id="eval-trialWall"
                  type="text"
                  inputMode="numeric"
                  autoComplete="off"
                  value={form.trialWallMinutes}
                  aria-invalid={errors.trialWall ? true : undefined}
                  aria-describedby={errors.trialWall ? "eval-trialWall-error" : "eval-trialWall-hint"}
                  onChange={(e) => update({ trialWallMinutes: e.target.value })}
                />
              </FieldRow>
              <FieldRow
                label="Base commit"
                id="eval-baseSha"
                error={errors.baseSha}
                hint="Optional. A full commit SHA; empty uses the default branch head."
              >
                <Input
                  id="eval-baseSha"
                  autoComplete="off"
                  spellCheck={false}
                  className="font-mono"
                  value={form.baseSha}
                  aria-invalid={errors.baseSha ? true : undefined}
                  aria-describedby={errors.baseSha ? "eval-baseSha-error" : "eval-baseSha-hint"}
                  onChange={(e) => update({ baseSha: e.target.value })}
                />
              </FieldRow>
            </div>
          </fieldset>
        </Card>

        <Card>
          <div>
            <fieldset className="space-y-3" aria-describedby="eval-publish-preview">
              <legend className="mb-1 text-sm font-semibold text-fg">Publication</legend>
              <div className="grid gap-2 sm:grid-cols-3">
                {PUBLISH_OPTIONS.map((o) => (
                  <label
                    key={o.value}
                    className={cx(
                      "flex cursor-pointer items-start gap-2.5 rounded-lg border px-3 py-2.5 text-sm",
                      form.publish === o.value ? "border-brand/60 bg-brand/5 text-fg" : "border-edge text-muted hover:border-edge-strong",
                    )}
                  >
                    <input
                      type="radio"
                      name="eval-publish"
                      value={o.value}
                      className="mt-0.5 h-4 w-4 shrink-0 accent-brand"
                      checked={form.publish === o.value}
                      onChange={() => update({ publish: o.value })}
                    />
                    <span>
                      <span className="block font-medium text-fg">{o.label}</span>
                      <span className="block text-xs text-muted">{o.hint}</span>
                    </span>
                  </label>
                ))}
              </div>
              <p id="eval-publish-preview" data-testid="publish-preview" className="text-sm text-fg">
                {publishPreview}
              </p>
            </fieldset>
          </div>
        </Card>

        {refusal && (
          <div ref={refusalRef} tabIndex={-1} className="outline-hidden">
            <Alert tone="danger" message={refusal} />
          </div>
        )}
        <div className="flex flex-wrap items-center gap-3">
          <Button type="submit" disabled={submitting}>
            {submitting ? "Creating draft…" : "Create draft"}
          </Button>
          <p className="text-sm text-muted">You review the draft and confirm it before any trial starts.</p>
        </div>
      </form>

      {/* The repository's policy saves on its own, so it sits outside the create form: Enter in one
          of its fields saves the policy, never creates a draft. */}
      {form.repoId && (
        <details className="max-w-4xl rounded-xl border border-edge bg-surface px-5 py-4">
          <summary className="cursor-pointer select-none rounded text-sm font-medium text-muted outline-hidden hover:text-fg focus-visible:ring-2 focus-visible:ring-ring focus-visible:ring-offset-2 focus-visible:ring-offset-ink">
            Repository publication policy
          </summary>
          <div className="mt-3">
            <PublicationPolicyPanel key={form.repoId} repoLabel={repoLabel(form.repoId)} state={policy} />
          </div>
        </details>
      )}
    </div>
  );
}

const PUBLISH_OPTIONS: { value: PublishChoice; label: string; hint: string }[] = [
  { value: "default", label: "Repository default", hint: "Follow this repository's policy." },
  { value: "local", label: "Local only", hint: "Keep trial changes in uzi." },
  { value: "draft-pr", label: "Draft PR", hint: "Ask for a draft pull request per trial." },
];

function previewPublication(choice: PublishChoice, repoAllowsDrafts: boolean | undefined): string {
  if (choice === "local") return "Trials stay local. No pull request is opened.";
  // Draft PR is a request: the server can still resolve it to local (a forge without draft pull
  // request support, an unverified connection, an unavailable target) and caps how many drafts open.
  if (choice === "draft-pr") {
    const outcome =
      "uzi may still keep trials local, for example when the forge connection cannot open them, and caps how many open. The draft review shows the mode that applies.";
    return repoAllowsDrafts === false
      ? `Requests draft pull requests for this eval only, overriding the repository's opt-out. ${outcome}`
      : `Requests draft pull requests, which run CI and installed apps on the repository. ${outcome}`;
  }
  if (repoAllowsDrafts === undefined) return "The repository's publication policy decides.";
  return repoAllowsDrafts
    ? "This repository allows draft pull requests, so trials can open draft pull requests; the draft review shows the resolved mode."
    : "This repository opted out of draft pull requests, so trials stay local.";
}

// One suggestion list per harness family; a model field points at its harness's list.
function ModelLists() {
  return (
    <>
      {(["claude", "codex"] as const).map((h) => (
        <datalist key={h} id={`eval-models-${h}`}>
          {modelSuggestions(h).map((m) => (
            <option key={m} value={m} />
          ))}
        </datalist>
      ))}
    </>
  );
}

function HarnessOptions() {
  return (
    <>
      <option value="claude">Claude</option>
      <option value="codex">Codex</option>
    </>
  );
}

function FieldRow({
  label,
  id,
  error,
  hint,
  children,
}: {
  label: string;
  id: string;
  error?: string;
  hint?: string;
  children: ReactNode;
}) {
  return (
    <div className="space-y-1.5">
      <label htmlFor={id} className="block text-sm font-medium text-muted">
        {label}
      </label>
      {children}
      {hint && !error && (
        <p id={`${id}-hint`} className="text-xs text-faint">
          {hint}
        </p>
      )}
      {error && (
        <p id={`${id}-error`} className="text-sm text-danger">
          {error}
        </p>
      )}
    </div>
  );
}

function ModelField({
  id,
  label,
  harness,
  value,
  role,
  error,
  onChange,
}: {
  id: string;
  label: string;
  harness: Harness;
  value: string;
  role: "candidate" | "reviewer";
  error?: string;
  onChange: (model: string) => void;
}) {
  const warning = evalModelWarning(value, harness, role);
  const warningId = `${id}-warning`;
  const describedBy = [error ? `${id}-error` : "", warning ? warningId : ""].filter(Boolean).join(" ") || undefined;
  return (
    <FieldRow label={label} id={id} error={error}>
      <Input
        id={id}
        list={`eval-models-${harness}`}
        autoComplete="off"
        spellCheck={false}
        value={value}
        aria-invalid={error ? true : undefined}
        aria-describedby={describedBy}
        onChange={(e) => onChange(e.target.value)}
      />
      {warning && (
        <p id={warningId} className="text-sm text-warn">
          {warning}
        </p>
      )}
    </FieldRow>
  );
}

// A selected provider survives a harness change only while its engine still matches the harness;
// otherwise the field falls back to its default (the server refuses a cross-family provider).
function matchingProvider(providers: ProviderDTO[], id: string, harness: Harness): string {
  return providers.some((p) => p.id === id && p.engine === harness) ? id : "";
}

function ProviderField({
  id,
  providers,
  harness,
  value,
  defaultLabel = "None (your own credential)",
  onChange,
}: {
  id: string;
  providers: ProviderDTO[];
  harness: Harness;
  value: string;
  defaultLabel?: string;
  onChange: (providerId: string) => void;
}) {
  return (
    <FieldRow label="Provider" id={id}>
      <Select id={id} value={value} onChange={(e) => onChange(e.target.value)}>
        <option value="">{defaultLabel}</option>
        {providers.filter((p) => p.engine === harness).map((p) => (
          <option key={p.id} value={p.id}>
            {p.name} ({HARNESS_NAME[p.engine]})
          </option>
        ))}
      </Select>
    </FieldRow>
  );
}

// The admission mode is chosen at create (here, or `uzi eval create --paired`): the server freezes it,
// so a draft cannot switch it later. Sequential stays the default and sends no field at all.
function PairedField({ checked, onChange }: { checked: boolean; onChange: (paired: boolean) => void }) {
  return (
    <label
      className={cx(
        "flex cursor-pointer items-start gap-3 rounded-xl border px-5 py-4 text-sm text-fg",
        checked ? "border-brand/60 bg-brand/5" : "border-edge bg-surface hover:border-edge-strong",
      )}
    >
      <input
        id="eval-paired"
        type="checkbox"
        className="mt-0.5 h-4 w-4 shrink-0 accent-brand"
        checked={checked}
        aria-labelledby="eval-paired-label"
        aria-describedby="eval-paired-hint"
        onChange={(e) => onChange(e.target.checked)}
      />
      <span>
        <span id="eval-paired-label" className="block font-medium">
          Run A and B together
        </span>
        <span id="eval-paired-hint" className="mt-0.5 block max-w-prose text-muted">
          Admits each round's A and B trials at the same time, so the eval can hold two run slots at once. A round
          starts after the previous round's runs finish. An administrator must enable paired admission on this
          instance. The mode is fixed once the draft is created.
        </span>
      </span>
    </label>
  );
}

function CandidateFields({
  label,
  value,
  error,
  providers,
  onChange,
}: {
  label: "a" | "b";
  value: CandidateDraft;
  error?: string;
  providers: ProviderDTO[];
  onChange: (next: CandidateDraft) => void;
}) {
  const uid = useId();
  const idFor = (field: string) => `eval-${label}-${field}-${uid}`;
  return (
    <div className="rounded-xl border border-edge bg-surface p-5">
      <fieldset className="space-y-4">
        <legend className="mb-4 flex items-center gap-3 text-sm font-semibold text-fg">
          <CandidateMark label={label} size="lg" />
          Candidate {label.toUpperCase()}
        </legend>
        <FieldRow label="Harness" id={idFor("harness")}>
          <Select
            id={idFor("harness")}
            value={value.harness}
            onChange={(e) => {
              const harness = e.target.value as Harness;
              onChange({ ...value, harness, providerId: matchingProvider(providers, value.providerId, harness) });
            }}
          >
            <HarnessOptions />
          </Select>
        </FieldRow>
        <ProviderField
          id={idFor("provider")}
          providers={providers}
          harness={value.harness}
          value={value.providerId}
          defaultLabel="Use your selected source for this harness"
          onChange={(providerId) => onChange({ ...value, providerId })}
        />
        <ModelField
          id={`eval-${label}Model`}
          label="Model"
          harness={value.harness}
          value={value.model}
          role="candidate"
          error={error}
          onChange={(model) => onChange({ ...value, model })}
        />
        <div className="grid gap-4 sm:grid-cols-2">
          <FieldRow label="Effort" id={idFor("effort")}>
            <EffortSelect
              id={idFor("effort")}
              defaultLabel="Use your effort setting for this harness"
              value={value.effort}
              onChange={(effort) => onChange({ ...value, effort })}
            />
          </FieldRow>
          <FieldRow label="Trials" id={idFor("trials")}>
            <Select
              id={idFor("trials")}
              value={String(value.trials)}
              onChange={(e) => onChange({ ...value, trials: Number(e.target.value) })}
            >
              {TRIAL_OPTIONS.map((n) => (
                <option key={n} value={n}>
                  {n}
                </option>
              ))}
            </Select>
          </FieldRow>
        </div>
      </fieldset>
    </div>
  );
}
