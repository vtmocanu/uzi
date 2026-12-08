// Admin → Holdout images (PRD #4814): the allowlist of container image digests an eval
// holdout manifest may name. Admin-only (AdminRoute + the admin-only API); owners cannot
// list it, so this page is the one place the set is visible. Holdout verification also
// needs holdouts enabled for the instance (default off; the administrator setting lives on
// Admin → Instance, not here, and the Evals guide documents it).

import { useEffect, useRef, useState } from "react";
import type { FormEvent } from "react";
import { api } from "../lib/api";
import { errorMessage } from "../lib/apiError";
import { useAsyncData } from "../lib/useAsyncData";
import { Alert, Button, Card, EmptyState, Field, Input, ListSkeleton } from "../components/ui";
import { AdminShell } from "../components/AdminShell";
import { Modal } from "../components/Modal";
import { ShieldIcon } from "../components/icons";

// The same shape the client and server accept: sha256: plus 64 lowercase hex digits. Checked
// here first so a typo gets an inline message instead of a request that is bound to fail.
const DIGEST_RE = /^sha256:[0-9a-f]{64}$/;

const DIGEST_HINT = "A sha256: prefix followed by 64 lowercase hex characters.";
const DIGEST_INVALID = "Enter sha256: followed by exactly 64 lowercase hex characters (0-9, a-f).";

const HINT_ID = "holdout-image-hint";
const ERROR_ID = "holdout-image-error";

export function AdminHoldoutImages() {
  const { data, loading, error: loadError, reload } = useAsyncData(
    async () => (await api.adminListHoldoutImages()).digests,
    [],
    { fallback: "Failed to load the approved holdout images" },
  );
  const digests = data ?? [];

  const [draft, setDraft] = useState("");
  // Inline validation message for the field (client-side), separate from a server refusal.
  const [fieldError, setFieldError] = useState("");
  const [addError, setAddError] = useState("");
  const [adding, setAdding] = useState(false);

  // The digest whose removal is awaiting confirmation, plus the in-flight DELETE and its
  // error, shown inside the dialog (a page-level Alert would sit behind the backdrop).
  const [removing, setRemoving] = useState<string | null>(null);
  const [removeBusy, setRemoveBusy] = useState(false);
  const [removeError, setRemoveError] = useState("");
  const cancelRef = useRef<HTMLButtonElement>(null);
  const inputRef = useRef<HTMLInputElement>(null);
  // Remove buttons by digest, and where focus goes once the confirmation closes after a
  // successful removal: a digest (its Remove button) or "input".
  const removeButtons = useRef(new Map<string, HTMLButtonElement>());
  const focusAfterRemove = useRef<string | null>(null);

  // Polite status line for the last completed action (a live region, so it is announced).
  const [status, setStatus] = useState("");

  // Modal moves focus to the dialog container on open; land it on the safe choice instead.
  // This page effect runs after the Modal's own mount effect, so it wins. On close after a
  // removal it likewise runs after the Modal's focus restore (the removed row's button),
  // so focus lands on a row that stays, or on the input when none remain.
  useEffect(() => {
    if (removing) {
      cancelRef.current?.focus();
      return;
    }
    const target = focusAfterRemove.current;
    focusAfterRemove.current = null;
    if (target === null) return;
    (target === "input" ? inputRef.current : removeButtons.current.get(target))?.focus();
  }, [removing]);

  const submitAdd = async (e: FormEvent) => {
    e.preventDefault();
    if (adding) return;
    const digest = draft.trim();
    setAddError("");
    setStatus("");
    if (!DIGEST_RE.test(digest)) {
      setFieldError(DIGEST_INVALID);
      return;
    }
    setFieldError("");
    // Always send the PUT: the server is idempotent, and the loaded list may be stale (another
    // admin may have removed the digest since), so it cannot prove the digest is still approved.
    const listed = digests.includes(digest);
    setAdding(true);
    try {
      await api.adminPutHoldoutImage(digest);
      setDraft("");
      setStatus(listed ? `Already approved ${digest}` : `Approved ${digest}`);
      await reload();
    } catch (err) {
      setAddError(errorMessage(err, "Failed to approve the image"));
    } finally {
      setAdding(false);
      inputRef.current?.focus();
    }
  };

  const openRemove = (digest: string) => {
    setRemoveError("");
    setRemoving(digest);
  };

  // A no-op while the DELETE is in flight, so neither Escape nor a backdrop click can
  // dismiss a submitting dialog.
  const closeRemove = () => {
    if (removeBusy) return;
    setRemoving(null);
    setRemoveError("");
  };

  const confirmRemove = async () => {
    if (!removing) return;
    setRemoveError("");
    setRemoveBusy(true);
    try {
      await api.adminDeleteHoldoutImage(removing);
      const i = digests.indexOf(removing);
      focusAfterRemove.current = digests[i + 1] ?? digests[i - 1] ?? "input";
      setStatus(`Removed ${removing}`);
      setRemoving(null);
      await reload();
    } catch (err) {
      setRemoveError(errorMessage(err, "Failed to remove the image"));
    } finally {
      setRemoveBusy(false);
    }
  };

  const invalid = fieldError !== "";

  return (
    <AdminShell description="Approved container image digests that eval holdout manifests may name. Owners cannot list this allowlist. Holdout verification also requires holdouts to be enabled for this instance (off by default; see the Evals guide).">
      {loadError && <Alert message={loadError} />}

      <Card className="space-y-3">
        <h2 className="text-sm font-semibold text-fg">Approve an image</h2>
        <form onSubmit={submitAdd} noValidate className="space-y-3">
          <Field label="Image digest" htmlFor="holdout-image-digest">
            <Input
              id="holdout-image-digest"
              className="font-mono"
              ref={inputRef}
              value={draft}
              readOnly={adding}
              aria-busy={adding || undefined}
              placeholder="sha256:…"
              autoComplete="off"
              spellCheck={false}
              aria-invalid={invalid || undefined}
              aria-describedby={invalid ? `${HINT_ID} ${ERROR_ID}` : HINT_ID}
              onChange={(e) => {
                setDraft(e.target.value);
                if (fieldError) setFieldError("");
              }}
            />
          </Field>
          <p id={HINT_ID} className="text-xs text-muted">
            {DIGEST_HINT}
          </p>
          {invalid && (
            <p id={ERROR_ID} role="alert" className="text-xs text-danger">
              {fieldError}
            </p>
          )}
          {addError && <Alert message={addError} />}
          <Button type="submit" size="sm" disabled={adding}>
            {adding ? "Approving…" : "Approve image"}
          </Button>
        </form>
        <p role="status" aria-live="polite" className="break-all text-xs text-muted">
          {status}
        </p>
      </Card>

      {loading ? (
        <ListSkeleton rows={3} />
      ) : digests.length === 0 ? (
        <EmptyState
          icon={<ShieldIcon />}
          title="No approved holdout images"
          description="Until an image digest is approved here, no holdout manifest can name an image."
        />
      ) : (
        <Card flush>
          <ul className="divide-y divide-edge" aria-label="Approved holdout images">
            {digests.map((d) => (
              <li key={d} className="flex items-center justify-between gap-3 px-5 py-3">
                <code className="min-w-0 break-all font-mono text-xs text-fg">{d}</code>
                <Button
                  ref={(el) => {
                    if (el) removeButtons.current.set(d, el);
                    else removeButtons.current.delete(d);
                  }}
                  variant="ghost"
                  size="sm"
                  aria-label={`Remove ${d}`}
                  onClick={() => openRemove(d)}
                >
                  Remove
                </Button>
              </li>
            ))}
          </ul>
        </Card>
      )}

      {removing && (
        <Modal label="Remove approved holdout image" onClose={closeRemove} closeOnBackdrop={!removeBusy}>
          <div className="my-8 w-full max-w-lg overflow-hidden rounded-2xl border border-edge-strong bg-surface shadow-2xl">
            <div className="border-b border-edge px-5 py-4">
              <h2 className="text-base font-semibold">Remove this image?</h2>
            </div>
            <div className="space-y-4 px-5 py-5">
              {removeError && <Alert message={removeError} />}
              <code className="block break-all font-mono text-xs text-fg">{removing}</code>
              <p className="text-sm text-muted">
                Holdout manifests naming this digest stop verifying, and open verification attempts for it are
                revoked. You can approve it again later.
              </p>
            </div>
            <div className="flex items-center justify-end gap-2 border-t border-edge bg-ink/40 inset-panel px-5 py-3.5">
              <Button ref={cancelRef} variant="ghost" size="sm" disabled={removeBusy} onClick={closeRemove}>
                Cancel
              </Button>
              <Button variant="dangerSolid" size="sm" disabled={removeBusy} onClick={() => void confirmRemove()}>
                {removeBusy ? "Removing…" : "Remove image"}
              </Button>
            </div>
          </div>
        </Modal>
      )}
    </AdminShell>
  );
}
