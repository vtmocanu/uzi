// Shared scaffolding for the draft review page tests (EvalView.draft.test.tsx,
// EvalView.holdout.test.tsx). Each test file still declares its own vi.mock calls (they are hoisted
// per file); this module only builds drafts, renders the route and holds reads back on demand.

import { fireEvent, render, screen } from "@testing-library/react";
import { Link, MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { expect, type Mock } from "vitest";
import type { EvalCreateRequest, EvalView as EvalViewData } from "../../lib/apiTypes";
import { evalsApi } from "../../mocks/mockApi/evals";
import { mockHoldoutImageSeeds } from "../../mocks/data/evals";
import { EvalView } from "../EvalView";

export const APPROVED_IMAGE = mockHoldoutImageSeeds[0];
export const UNAPPROVED_IMAGE = `sha256:${"c".repeat(64)}`;
export const LEAD_ENDPOINT = "https://api.anthropic.com";
export const CROSS_ENDPOINT = "https://api.openai.com";

let keys = 0;

/** A draft created through the in-memory server, as the create form would. */
export async function createDraft(
  overrides: Partial<Pick<EvalCreateRequest, "publish" | "issue_iid" | "repo_id" | "spend_threshold_usd">> & {
    trials?: [number, number];
    cross?: boolean;
    paired?: boolean;
  } = {},
): Promise<EvalViewData> {
  const [ta, tb] = overrides.trials ?? [1, 1];
  return evalsApi.createEval({
    repo_id: overrides.repo_id ?? "repo-uzi",
    issue_iid: overrides.issue_iid ?? 42,
    idempotency_key: `draft-${++keys}`,
    ...(overrides.publish ? { publish: overrides.publish } : {}),
    ...(overrides.spend_threshold_usd !== undefined ? { spend_threshold_usd: overrides.spend_threshold_usd } : {}),
    candidates: [
      { label: "a", harness: "claude", model: "claude-opus-4-7", trials: ta },
      { label: "b", harness: "codex", model: "gpt-5.5", trials: tb },
    ],
    lead_reviewer: { harness: "claude", model: "claude-opus-4-7" },
    ...(overrides.cross ? { cross_reviewer: { harness: "codex", model: "gpt-5.5" } } : {}),
    ...(overrides.paired ? { paired: true } : {}),
  });
}

function Where() {
  const location = useLocation();
  return (
    <output data-testid="where" data-state={JSON.stringify(location.state ?? null)}>
      {location.pathname}
    </output>
  );
}

/** The detail route, plus links to hop between evals the way a user would. `state` is the arriving navigation's. */
export function renderEval(id: string, others: string[] = [], state?: unknown) {
  return render(
    <MemoryRouter initialEntries={[{ pathname: `/evals/${id}`, state }]}>
      <nav>
        {[id, ...others].map((x) => (
          <Link key={x} to={`/evals/${x}`}>
            {`go ${x}`}
          </Link>
        ))}
      </nav>
      <Routes>
        <Route path="/evals" element={<p>Eval list page</p>} />
        <Route path="/evals/:id" element={<EvalView />} />
      </Routes>
      <Where />
    </MemoryRouter>,
  );
}

export const confirmButton = () => screen.getByRole("button", { name: /^Confirm revision \d+$|^Confirming…$/ });
export const consentBoxes = () => screen.queryAllByRole("checkbox");
export const renderedRevision = () => Number(screen.getByTestId("confirm-revision").textContent);

/** Ticks every consent statement the page offers. */
export function consentAll() {
  for (const box of consentBoxes()) if (!(box as HTMLInputElement).checked) fireEvent.click(box);
}

export function manifestFile(imageDigest = APPROVED_IMAGE, extra = "suite"): File {
  return new File(
    [
      JSON.stringify({
        version: 1,
        image_digest: imageDigest,
        assertion: `pkg.Test_${extra}`,
        build_argv: ["make"],
        test_argv: ["pytest", "--junitxml={UZI_JUNIT_PATH}"],
        files: [],
      }),
    ],
    "holdout.json",
    { type: "application/json" },
  );
}

export const fileInput = () => document.getElementById("holdout-file") as HTMLInputElement;

export function chooseFile(file: File) {
  fireEvent.change(fileInput(), { target: { files: [file] } });
}

type Held = { release: () => Promise<void>; forId: string };

/**
 * From now on, every getEval call reads the server NOW (so its answer reflects the moment the read
 * started) but resolves only when the test releases it. Returns the queue of held reads, oldest first.
 */
export function holdReads(getEval: Mock): Held[] {
  const held: Held[] = [];
  getEval.mockImplementation((id: string) => {
    const answer = evalsApi.getEval(id);
    return new Promise((resolve, reject) => {
      held.push({
        forId: id,
        release: async () => {
          await answer.then(resolve, reject);
        },
      });
    });
  });
  return held;
}

/** Every item in both browser storages, to prove an operation wrote nothing. */
export function storageSnapshot(): string {
  const dump = (s: Storage | undefined) => {
    if (!s) return {};
    const out: Record<string, string | null> = {};
    for (let i = 0; i < s.length; i++) {
      const k = s.key(i);
      if (k !== null) out[k] = s.getItem(k);
    }
    return out;
  };
  return JSON.stringify({ local: dump(globalThis.localStorage), session: dump(globalThis.sessionStorage) });
}

export function expectNoStorageWrites(spies: Mock[], before: string, forbidden: string[] = []) {
  for (const spy of spies) expect(spy).not.toHaveBeenCalled();
  const after = storageSnapshot();
  expect(after).toBe(before);
  for (const text of forbidden) expect(after).not.toContain(text);
}
