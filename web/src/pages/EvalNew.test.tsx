// @vitest-environment jsdom
//
// The create form (/evals/new, PRD #4814 M2) against the in-memory eval server. createEval and the
// publication policy routes delegate to it, so the request the form sends meets the real
// normalization, idempotency and refusal order.
import { afterEach, beforeEach, describe, expect, it, vi, type Mock } from "vitest";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { EvalNew } from "./EvalNew";
import { api, type Repo } from "../lib/api";
import { ApiError } from "../lib/apiError";
import type { Card as BoardCard, EvalCreateRequest, EvalView as EvalViewData, ProviderDTO } from "../lib/apiTypes";
import { CODEX_CURATED_MODELS } from "../lib/codexModels";
import { evalMockControls as ctl, evalsApi } from "../mocks/mockApi/evals";
import { providersApi } from "../mocks/mockApi/providers";
import { expectNoStorageWrites, storageSnapshot } from "./evals/evalDraft.testkit";

vi.mock("../mocks/mockApi/shared", async (original) => ({
  ...(await original<typeof import("../mocks/mockApi/shared")>()),
  requireSession: () => ({ id: "owner" }),
  delay: <T,>(value: T) => Promise.resolve(value),
}));

vi.mock("../lib/api", async (original) => ({
  ...(await original<typeof import("../lib/api")>()),
  api: {
    listRepos: vi.fn(),
    listProviders: vi.fn(),
    getBoard: vi.fn(),
    createEval: vi.fn(),
    getEvalPublicationPolicy: vi.fn(),
    putEvalPublicationPolicy: vi.fn(),
  },
}));

const mocked = vi.mocked(api);
const REPOS = [
  { id: "repo-uzi", path_with_namespace: "vtmocanu/uzi", enabled: true },
  { id: "repo-atlas", path_with_namespace: "vtmocanu/atlas-api", enabled: true },
  { id: "repo-off", path_with_namespace: "vtmocanu/disabled", enabled: false },
] as Repo[];
const PROVIDERS = [
  { id: "prov-claude", name: "Team Anthropic", engine: "claude", retired: false },
  { id: "prov-codex", name: "Team OpenAI", engine: "codex", retired: false },
  { id: "prov-old", name: "Retired", engine: "codex", retired: true },
] as ProviderDTO[];
const CARDS = [
  { iid: 42, title: "Fix the flaky login", state: "opened" },
  { iid: 7, title: "Closed already", state: "closed" },
] as BoardCard[];

function Where() {
  const location = useLocation();
  return (
    <>
      <output data-testid="where">{location.pathname}</output>
      <output data-testid="router-state">{JSON.stringify(location.state ?? null)}</output>
    </>
  );
}

function renderForm() {
  return render(
    <MemoryRouter initialEntries={["/evals/new"]}>
      <Routes>
        <Route path="/evals/new" element={<EvalNew />} />
        <Route path="/evals/:id" element={<p>Eval detail page</p>} />
      </Routes>
      <Where />
    </MemoryRouter>,
  );
}

const group = (name: string) => screen.getByRole("group", { name });
const submitButton = () => screen.getByRole("button", { name: /^Create draft$|^Creating draft…$/ });
const sentBodies = () => mocked.createEval.mock.calls.map(([body]) => body as EvalCreateRequest);

async function fillValid(repo = "repo-uzi", issue = "42") {
  await waitFor(() => expect(screen.getByRole("option", { name: "vtmocanu/uzi" })).toBeTruthy());
  fireEvent.change(screen.getByLabelText("Repository"), { target: { value: repo } });
  fireEvent.change(screen.getByLabelText("Issue number"), { target: { value: issue } });
  fireEvent.change(within(group("Candidate A")).getByLabelText("Model"), { target: { value: "opus" } });
  fireEvent.change(within(group("Candidate B")).getByLabelText("Model"), { target: { value: "gpt-6-sol" } });
  fireEvent.change(within(group("Lead reviewer")).getByLabelText("Model"), { target: { value: "sonnet" } });
}

beforeEach(() => {
  vi.resetAllMocks();
  ctl.reset("empty");
  mocked.listRepos.mockResolvedValue({ repos: REPOS });
  mocked.listProviders.mockResolvedValue({ enabled: true, allowed_base_urls: [], providers: PROVIDERS });
  vi.spyOn(providersApi, "listProviders").mockImplementation(mocked.listProviders);
  mocked.getBoard.mockResolvedValue({ board: { cards: CARDS } } as Awaited<ReturnType<typeof api.getBoard>>);
  mocked.createEval.mockImplementation(evalsApi.createEval);
  mocked.getEvalPublicationPolicy.mockImplementation(evalsApi.getEvalPublicationPolicy);
  mocked.putEvalPublicationPolicy.mockImplementation(evalsApi.putEvalPublicationPolicy);
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
});

describe("EvalNew", () => {
  it("orders the form: repository and issue, candidates, lead reviewer, limits, publication", async () => {
    renderForm();
    await screen.findByRole("option", { name: "vtmocanu/uzi" });
    // A group's name is its legend without the decorative candidate mark.
    const nameOf = (g: HTMLElement) => {
      const legend = g.querySelector("legend")?.cloneNode(true) as HTMLElement | undefined;
      legend?.querySelectorAll('[aria-hidden="true"]').forEach((n) => n.remove());
      return legend?.textContent?.trim();
    };
    const groups = screen.getAllByRole("group").map(nameOf);
    expect(groups.filter((n) => n !== "Expected checks on each draft pull request")).toEqual([
      "Repository and issue",
      "Candidate A",
      "Candidate B",
      "Lead reviewer",
      "Limits",
      "Publication",
    ]);
    const form = screen.getByRole("form", { name: "Create eval" });
    const labelOf = (el: Element) =>
      (el as HTMLInputElement).labels?.[0]?.textContent?.trim().split("\n")[0] ?? el.getAttribute("aria-label");
    const first = [...form.querySelectorAll("input, select")].slice(0, 8).map(labelOf);
    expect(first).toEqual(["Repository", "Issue number", "Or pick an open issue", "Harness", "Provider", "Model", "Effort", "Trials"]);
    // Only enabled repositories are offered.
    expect(screen.queryByRole("option", { name: "vtmocanu/disabled" })).toBeNull();
  });

  it("strips bidirectional and zero-width characters from the board's issue titles", async () => {
    mocked.getBoard.mockResolvedValue({
      board: { cards: [{ iid: 9, title: "Fix \u202Etxt.exe\u202C the \u200Blogin", state: "opened" }] },
    } as Awaited<ReturnType<typeof api.getBoard>>);
    renderForm();
    await fillValid("repo-uzi", "");
    const option = await screen.findByRole("option", { name: /^#9 / });
    expect(option.textContent).toBe("#9 Fix txt.exe the login");
    expect(option.textContent).not.toContain("\u202E");
  });

  it("picks an open issue from the board into the number field", async () => {
    renderForm();
    await fillValid("repo-uzi", "");
    await waitFor(() => expect(screen.getByRole("option", { name: "#42 Fix the flaky login" })).toBeTruthy());
    expect(screen.queryByRole("option", { name: /Closed already/ })).toBeNull();
    fireEvent.change(screen.getByLabelText("Or pick an open issue"), { target: { value: "42" } });
    expect((screen.getByLabelText("Issue number") as HTMLInputElement).value).toBe("42");
    expect(mocked.getBoard).toHaveBeenCalledWith("repo-uzi");
  });

  it("requires a fresh issue choice after switching repositories", async () => {
    let finishBoard!: (value: Awaited<ReturnType<typeof api.getBoard>>) => void;
    mocked.getBoard.mockImplementation((repo) => repo === "repo-atlas"
      ? new Promise((resolve) => { finishBoard = resolve; })
      : Promise.resolve({ board: { cards: CARDS } } as Awaited<ReturnType<typeof api.getBoard>>));
    renderForm();
    await fillValid("repo-uzi", "");
    await screen.findByRole("option", { name: "#42 Fix the flaky login" });
    const picker = screen.getByLabelText("Or pick an open issue");
    const issue = screen.getByLabelText<HTMLInputElement>("Issue number");
    fireEvent.change(picker, { target: { value: "42" } });
    expect(issue.value).toBe("42");

    fireEvent.change(screen.getByLabelText("Repository"), { target: { value: "repo-atlas" } });
    expect(issue.value).toBe("");
    expect(screen.queryByRole("option", { name: "#42 Fix the flaky login" })).toBeNull();
    expect(picker.matches(":disabled")).toBe(true);
    fireEvent.click(submitButton());
    expect(mocked.createEval).not.toHaveBeenCalled();

    const atlasCards = [{ iid: 42, title: "Atlas issue 42", state: "opened" }];
    await act(async () => finishBoard({ board: { cards: atlasCards } } as Awaited<ReturnType<typeof api.getBoard>>));
    await screen.findByRole("option", { name: "#42 Atlas issue 42" });
    fireEvent.change(picker, { target: { value: "42" } });
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    expect(sentBodies()).toEqual([expect.objectContaining({ repo_id: "repo-atlas", issue_iid: 42 })]);
  });

  it("omits publish for the repository default, then navigates to the new draft", async () => {
    renderForm();
    await fillValid();
    expect((screen.getByRole("radio", { name: /Repository default/ }) as HTMLInputElement).checked).toBe(true);
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    const [body] = sentBodies();
    expect("publish" in body).toBe(false);
    expect(body).toMatchObject({
      repo_id: "repo-uzi",
      issue_iid: 42,
      candidates: [
        { label: "a", harness: "claude", model: "opus", trials: 1 },
        { label: "b", harness: "codex", model: "gpt-6-sol", trials: 1 },
      ],
      lead_reviewer: { harness: "claude", model: "sonnet" },
    });
    expect(body.idempotency_key).toMatch(/^[0-9a-f-]{36}$/);
    const created = (await mocked.createEval.mock.results[0].value) as EvalViewData;
    expect(screen.getByTestId("where").textContent).toBe(`/evals/${created.id}`);
    // The draft page focuses its heading on arrival when told it came from here.
    expect(screen.getByTestId("router-state").textContent).toBe(JSON.stringify({ evalCreated: true }));
    expect(created.admission_summary.publication?.mode).toBe("draft_pr");
  });

  it("focuses a malformed trial time limit and sends nothing", async () => {
    renderForm();
    await fillValid();
    const field = screen.getByLabelText<HTMLInputElement>("Trial time limit (minutes)");
    expect(field.type).toBe("text");
    expect(field.value).toBe("120");
    fireEvent.change(field, { target: { value: "" } });
    fireEvent.change(field, { target: { value: "1e" } });
    fireEvent.click(submitButton());
    await screen.findByText(/Enter a whole number of minutes, at least 30/);
    expect(document.activeElement).toBe(field);
    expect(mocked.createEval).not.toHaveBeenCalled();
  });

  it("sends a trial time limit override in seconds", async () => {
    renderForm();
    await fillValid();
    fireEvent.change(screen.getByLabelText("Trial time limit (minutes)"), { target: { value: "300" } });
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    expect(sentBodies()[0].trial_wall_seconds).toBe(18000);
  });

  it("omits the trial time limit when it is the default or blank", async () => {
    renderForm();
    await fillValid();
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    expect("trial_wall_seconds" in sentBodies()[0]).toBe(false);
    cleanup();
    renderForm();
    await fillValid("repo-uzi", "43");
    fireEvent.change(screen.getByLabelText("Trial time limit (minutes)"), { target: { value: "" } });
    fireEvent.click(submitButton());
    await waitFor(() => expect(sentBodies()).toHaveLength(2));
    expect("trial_wall_seconds" in sentBodies()[1]).toBe(false);
  });

  it.each([
    ["Local only", "local"],
    ["Draft PR", "draft-pr"],
  ] as const)("sends publish %s as %s", async (label, value) => {
    renderForm();
    await fillValid();
    fireEvent.click(screen.getByRole("radio", { name: new RegExp(`^${label}`) }));
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    expect(sentBodies()[0].publish).toBe(value);
  });

  it("discloses a repository opt-out: the default stays local (repository_opted_out)", async () => {
    renderForm();
    await fillValid("repo-atlas");
    await waitFor(() =>
      expect(screen.getByTestId("publish-preview").textContent).toBe(
        "This repository opted out of draft pull requests, so trials stay local.",
      ),
    );
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    const created = (await mocked.createEval.mock.results[0].value) as EvalViewData;
    expect(created.admission_summary.publication).toMatchObject({ mode: "local", reason: "repository_opted_out" });
  });

  it("lets Draft PR override the repository opt-out for this eval", async () => {
    renderForm();
    await fillValid("repo-atlas");
    await waitFor(() => expect(screen.getByTestId("publish-preview").textContent).toMatch(/opted out/));
    fireEvent.click(screen.getByRole("radio", { name: /^Draft PR/ }));
    // Draft PR is a request: the preview names it as one and says where the resolved mode shows.
    expect(screen.getByTestId("publish-preview").textContent).toBe(
      "Requests draft pull requests for this eval only, overriding the repository's opt-out. uzi may still keep trials local, for example when the forge connection cannot open them, and caps how many open. The draft review shows the mode that applies.",
    );
    expect(screen.getByTestId("publish-preview").textContent).not.toMatch(/Each trial opens/);
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    const created = (await mocked.createEval.mock.results[0].value) as EvalViewData;
    expect(created.admission_summary.publication).toMatchObject({ mode: "draft_pr" });
    expect(created.admission_summary.publication?.reason).toBeUndefined();
    expect(created.admission_summary.publication?.expected_check_pairs).toEqual([{ app_id: 15368, name: "build" }]);
  });

  it("describes an explicit Draft PR on a repository that allows drafts as a request, not a promise", async () => {
    renderForm();
    await fillValid("repo-uzi");
    await waitFor(() => expect(screen.getByTestId("publish-preview").textContent).toMatch(/allows draft pull requests/));
    const radio = screen.getByRole("radio", { name: /^Draft PR/ });
    expect(radio.closest("label")?.textContent).toMatch(/Ask for a draft pull request per trial\./);
    fireEvent.click(radio);
    const preview = screen.getByTestId("publish-preview").textContent ?? "";
    expect(preview).toMatch(/^Requests draft pull requests, which run CI and installed apps on the repository\./);
    expect(preview).toMatch(/may still keep trials local/);
    expect(preview).toMatch(/caps how many open/);
    expect(preview).toMatch(/The draft review shows the mode that applies\./);
    expect(preview).not.toMatch(/Each trial opens/);
  });

  it("ignores a save that answers after the repository changed: the editor stays on the new repository", async () => {
    renderForm();
    await fillValid("repo-atlas");
    fireEvent.click(screen.getByText("Repository publication policy"));
    await screen.findByText(/Policy revision 2/);
    // repo-atlas's save is held until the owner has moved on to repo-uzi.
    let releaseSave: () => Promise<void> = async () => {};
    mocked.putEvalPublicationPolicy.mockImplementationOnce(
      (repo, body) =>
        new Promise((resolve, reject) => {
          releaseSave = async () => {
            await evalsApi.putEvalPublicationPolicy(repo, body).then(resolve, reject);
          };
        }),
    );
    fireEvent.click(screen.getByRole("checkbox", { name: "Open draft pull requests for evals by default" }));
    fireEvent.click(screen.getByRole("button", { name: "Save policy" }));
    fireEvent.change(screen.getByLabelText("Repository"), { target: { value: "repo-uzi" } });
    await screen.findByText(/These settings belong to vtmocanu\/uzi .* Policy revision 0\./);
    await act(async () => {
      await releaseSave();
    });
    // The late answer for repo-atlas neither replaces nor relabels repo-uzi's policy.
    expect(screen.getByText(/These settings belong to vtmocanu\/uzi .* Policy revision 0\./)).toBeTruthy();
    expect(screen.queryByText(/Policy revision 3/)).toBeNull();
    expect(screen.getByTestId("publish-preview").textContent).toMatch(/allows draft pull requests/);
    // The next save goes to the repository the editor names.
    fireEvent.click(screen.getByRole("checkbox", { name: "Open draft pull requests for evals by default" }));
    fireEvent.click(screen.getByRole("button", { name: "Save policy" }));
    await screen.findByText(/Policy revision 1\./);
    expect(mocked.putEvalPublicationPolicy).toHaveBeenLastCalledWith("repo-uzi", { revision: 0, draft_pr_enabled: false });
    expect((await evalsApi.getEvalPublicationPolicy("repo-atlas")).revision).toBe(3);
  });

  it("keeps the newest server policy when a save from a previous visit to the same repository answers", async () => {
    renderForm();
    await fillValid("repo-atlas");
    fireEvent.click(screen.getByText("Repository publication policy"));
    await screen.findByText(/Policy revision 2/);
    let finishSave!: (policy: Awaited<ReturnType<typeof api.putEvalPublicationPolicy>>) => void;
    mocked.putEvalPublicationPolicy.mockImplementationOnce(() => new Promise((resolve) => { finishSave = resolve; }));
    fireEvent.click(screen.getByRole("checkbox", { name: "Open draft pull requests for evals by default" }));
    fireEvent.click(screen.getByRole("button", { name: "Save policy" }));
    fireEvent.change(screen.getByLabelText("Repository"), { target: { value: "repo-uzi" } });
    await screen.findByText(/These settings belong to vtmocanu\/uzi .* Policy revision 0\./);
    let finishRead!: (policy: Awaited<ReturnType<typeof api.getEvalPublicationPolicy>>) => void;
    mocked.getEvalPublicationPolicy.mockImplementationOnce(() => new Promise((resolve) => { finishRead = resolve; }));
    fireEvent.change(screen.getByLabelText("Repository"), { target: { value: "repo-atlas" } });
    const saved = await evalsApi.putEvalPublicationPolicy("repo-atlas", { revision: 2, draft_pr_enabled: false });
    const newer = await evalsApi.putEvalPublicationPolicy("repo-atlas", { revision: 3, draft_pr_enabled: true });
    await act(async () => finishSave(saved));
    expect(screen.queryByText(/Policy revision 3/)).toBeNull();
    expect(await screen.findByText(/Policy revision 4/)).toBeTruthy();
    await act(async () => finishRead(saved));
    expect(screen.getByText(`Policy revision ${newer.revision}.`, { exact: false })).toBeTruthy();
    expect(screen.queryByText(/Loading the repository/)).toBeNull();
  });

  it("reloads the selected repository if its earlier save commits after the return read", async () => {
    renderForm();
    await fillValid("repo-atlas");
    fireEvent.click(screen.getByText("Repository publication policy"));
    await screen.findByText(/Policy revision 2/);
    let releaseSave!: () => Promise<void>;
    mocked.putEvalPublicationPolicy.mockImplementationOnce((repo, body) => new Promise((resolve, reject) => {
      releaseSave = async () => { await evalsApi.putEvalPublicationPolicy(repo, body).then(resolve, reject); };
    }));
    fireEvent.click(screen.getByRole("checkbox", { name: "Open draft pull requests for evals by default" }));
    fireEvent.click(screen.getByRole("button", { name: "Save policy" }));
    fireEvent.change(screen.getByLabelText("Repository"), { target: { value: "repo-uzi" } });
    await screen.findByText(/These settings belong to vtmocanu\/uzi .* Policy revision 0\./);
    fireEvent.change(screen.getByLabelText("Repository"), { target: { value: "repo-atlas" } });
    await screen.findByText(/These settings belong to vtmocanu\/atlas-api .* Policy revision 2\./);
    const readsBeforeSave = mocked.getEvalPublicationPolicy.mock.calls.length;

    await act(async () => { await releaseSave(); });
    expect(mocked.getEvalPublicationPolicy).toHaveBeenCalledTimes(readsBeforeSave + 1);
    expect(mocked.getEvalPublicationPolicy).toHaveBeenLastCalledWith("repo-atlas");
    expect(await screen.findByText(/Policy revision 3/)).toBeTruthy();
  });

  it("disables policy edits while saving and restores them on failure", async () => {
    await evalsApi.putEvalPublicationPolicy("repo-uzi", {
      revision: 0, draft_pr_enabled: true, expected_checks: [{ app_id: 7, name: "lint" }],
    });
    renderForm();
    await fillValid();
    fireEvent.click(screen.getByText("Repository publication policy"));
    const toggle = await screen.findByRole("checkbox", { name: "Open draft pull requests for evals by default" });
    const controls = [
      toggle,
      screen.getByLabelText("GitHub App ID for expected check 1"),
      screen.getByLabelText("Check name for expected check 1"),
      screen.getByRole("button", { name: "Remove expected check 1" }),
      screen.getByRole("button", { name: "Add expected check" }),
    ];
    let failSave!: (err: Error) => void;
    mocked.putEvalPublicationPolicy.mockImplementationOnce(() => new Promise((_, reject) => { failSave = reject; }));
    fireEvent.click(toggle);
    fireEvent.click(screen.getByRole("button", { name: "Save policy" }));
    expect(controls.map((control) => control.matches(":disabled"))).toEqual([true, true, true, true, true]);
    await act(async () => failSave(new Error("network unavailable")));
    expect(controls.every((control) => !control.matches(":disabled"))).toBe(true);
    expect(screen.getByRole("button", { name: "Save policy" }).matches(":disabled")).toBe(false);
  });

  it("does not reload the previous repository's policy when its save conflict answers after the switch", async () => {
    renderForm();
    await fillValid("repo-atlas");
    fireEvent.click(screen.getByText("Repository publication policy"));
    await screen.findByText(/Policy revision 2/);
    // Another client saves repo-atlas first; this page's save is held, then refused.
    await evalsApi.putEvalPublicationPolicy("repo-atlas", { revision: 2, draft_pr_enabled: false });
    let releaseSave: () => Promise<void> = async () => {};
    mocked.putEvalPublicationPolicy.mockImplementationOnce(
      (repo, body) =>
        new Promise((resolve, reject) => {
          releaseSave = async () => {
            await evalsApi.putEvalPublicationPolicy(repo, body).then(resolve, reject);
          };
        }),
    );
    fireEvent.click(screen.getByRole("checkbox", { name: "Open draft pull requests for evals by default" }));
    fireEvent.click(screen.getByRole("button", { name: "Save policy" }));
    fireEvent.change(screen.getByLabelText("Repository"), { target: { value: "repo-uzi" } });
    await screen.findByText(/These settings belong to vtmocanu\/uzi .* Policy revision 0\./);
    const reads = mocked.getEvalPublicationPolicy.mock.calls.map(([repo]) => repo);
    await act(async () => {
      await releaseSave();
    });
    expect(mocked.getEvalPublicationPolicy.mock.calls.map(([repo]) => repo)).toEqual(reads);
    expect(screen.getByText(/These settings belong to vtmocanu\/uzi .* Policy revision 0\./)).toBeTruthy();
  });

  it("keeps an untouched check's stored name, spaces included, when another check is edited", async () => {
    await evalsApi.putEvalPublicationPolicy("repo-uzi", {
      revision: 0,
      draft_pr_enabled: true,
      expected_checks: [{ app_id: 7, name: " lint " }, { app_id: 9, name: "build" }],
    });
    renderForm();
    await fillValid("repo-uzi");
    fireEvent.click(screen.getByText("Repository publication policy"));
    await screen.findByText(/Policy revision 1/);
    expect((screen.getByLabelText("Check name for expected check 1") as HTMLInputElement).value).toBe(" lint ");
    fireEvent.change(screen.getByLabelText("Check name for expected check 2"), { target: { value: "build-and-test" } });
    fireEvent.click(screen.getByRole("button", { name: "Save policy" }));
    await screen.findByText("Publication policy saved.");
    expect(mocked.putEvalPublicationPolicy).toHaveBeenLastCalledWith("repo-uzi", {
      revision: 1,
      draft_pr_enabled: true,
      expected_checks: [
        { app_id: 7, name: " lint " },
        { app_id: 9, name: "build-and-test" },
      ],
    });
    expect((await evalsApi.getEvalPublicationPolicy("repo-uzi")).expected_checks).toContainEqual({ app_id: 7, name: " lint " });
  });

  it("edits the repository's expected checks, keeps them on a toggle-only save, and reloads after a policy conflict", async () => {
    renderForm();
    await fillValid("repo-atlas");
    fireEvent.click(screen.getByText("Repository publication policy"));
    await screen.findByText(/Policy revision 2/);
    expect((screen.getByLabelText("GitHub App ID for expected check 1") as HTMLInputElement).value).toBe("15368");
    expect((screen.getByLabelText("Check name for expected check 1") as HTMLInputElement).value).toBe("build");

    // Add a check and save: the PUT carries the revision it was edited from and the full list.
    fireEvent.click(screen.getByRole("button", { name: /Add expected check/ }));
    fireEvent.change(screen.getByLabelText("GitHub App ID for expected check 2"), { target: { value: "42" } });
    fireEvent.change(screen.getByLabelText("Check name for expected check 2"), { target: { value: "lint" } });
    fireEvent.click(screen.getByRole("button", { name: "Save policy" }));
    await screen.findByText("Publication policy saved.");
    expect(mocked.putEvalPublicationPolicy).toHaveBeenLastCalledWith("repo-atlas", {
      revision: 2,
      draft_pr_enabled: false,
      expected_checks: [
        { app_id: 15368, name: "build" },
        { app_id: 42, name: "lint" },
      ],
    });
    await screen.findByText(/Policy revision 3/);

    // A toggle-only save omits expected_checks, so the stored ones are kept.
    fireEvent.click(screen.getByRole("checkbox", { name: "Open draft pull requests for evals by default" }));
    fireEvent.click(screen.getByRole("button", { name: "Save policy" }));
    await screen.findByText(/Policy revision 4/);
    expect(mocked.putEvalPublicationPolicy).toHaveBeenLastCalledWith("repo-atlas", { revision: 3, draft_pr_enabled: true });
    expect((await evalsApi.getEvalPublicationPolicy("repo-atlas")).expected_checks).toHaveLength(2);
    // The preview follows the saved policy.
    expect(screen.getByTestId("publish-preview").textContent).toMatch(/allows draft pull requests/);

    // Another client saves first; this page's save is refused and the policy is read again.
    await evalsApi.putEvalPublicationPolicy("repo-atlas", { revision: 4, draft_pr_enabled: true, expected_checks: [] });
    const reads = mocked.getEvalPublicationPolicy.mock.calls.length;
    fireEvent.click(screen.getByRole("button", { name: "Remove expected check 1" }));
    fireEvent.click(screen.getByRole("button", { name: "Save policy" }));
    await screen.findByText(
      "The repository's publication policy changed since you loaded it. Reload the policy and apply your change again.",
    );
    await waitFor(() => expect(mocked.getEvalPublicationPolicy.mock.calls.length).toBe(reads + 1));
    await screen.findByText(/Policy revision 5/);
    expect(screen.getByText("No expected checks.")).toBeTruthy();
  });

  it("keeps the policy panel out of the create form: Enter in a check field saves the policy, never creates a draft", async () => {
    renderForm();
    await fillValid("repo-atlas");
    fireEvent.click(screen.getByText("Repository publication policy"));
    await screen.findByText(/Policy revision 2/);
    // Visible column labels name the two fields of each row.
    expect(screen.getByText("GitHub App ID")).toBeTruthy();
    expect(screen.getByText("Check name")).toBeTruthy();
    const createForm = screen.getByRole("form", { name: "Create eval" });
    const name = screen.getByLabelText("Check name for expected check 1") as HTMLInputElement;
    expect(createForm.contains(name)).toBe(false);
    fireEvent.change(name, { target: { value: "build-and-test" } });
    // Enter in a text field submits the form that owns it (implicit submission): the policy's own.
    const owner = name.form;
    expect(owner).toBe(screen.getByRole("form", { name: "Repository publication policy" }));
    fireEvent.submit(owner as HTMLFormElement);
    await screen.findByText("Publication policy saved.");
    expect(mocked.createEval).not.toHaveBeenCalled();
    expect(mocked.putEvalPublicationPolicy).toHaveBeenCalledTimes(1);
    expect(mocked.putEvalPublicationPolicy).toHaveBeenLastCalledWith("repo-atlas", {
      revision: 2,
      draft_pr_enabled: false,
      expected_checks: [{ app_id: 15368, name: "build-and-test" }],
    });
    // The saved answer takes focus: the Save button disabled itself and its editor remounted.
    await waitFor(() => expect(document.activeElement).toBe(screen.getByTestId("policy-status")));
    // With nothing left to save, Enter does nothing.
    fireEvent.submit(screen.getByRole("form", { name: "Repository publication policy" }));
    expect(mocked.putEvalPublicationPolicy).toHaveBeenCalledTimes(1);
    expect(mocked.createEval).not.toHaveBeenCalled();
    expect(screen.getByTestId("where").textContent).toBe("/evals/new");
  });

  it("says what turning off the draft pull request default does to evals already confirmed", async () => {
    renderForm();
    await fillValid("repo-uzi");
    fireEvent.click(screen.getByText("Repository publication policy"));
    const toggle = await screen.findByRole("checkbox", { name: "Open draft pull requests for evals by default" });
    expect(document.getElementById(toggle.getAttribute("aria-describedby") ?? "")?.textContent).toBe(
      "Turning this off also stops draft pull requests for evals already confirmed on this repository.",
    );
  });

  it("describes the spend threshold as a stop on new admissions, and the allowing default without over-promising", async () => {
    renderForm();
    await fillValid("repo-uzi");
    const hint = document.getElementById("eval-spend-hint")?.textContent ?? "";
    expect(hint).toMatch(/no new trial, review or trial holdout starts/);
    expect(hint).toMatch(/Work already started can still finish above it/);
    expect(hint).toMatch(/Subscription and unreported usage do not count/);
    expect(hint).not.toMatch(/warning level|hard ceiling/);
    await waitFor(() =>
      expect(screen.getByTestId("publish-preview").textContent).toBe(
        "This repository allows draft pull requests, so trials can open draft pull requests; the draft review shows the resolved mode.",
      ),
    );
    // A reviewer's empty effort is the server's cross-check default, not the runtime's.
    const leadEffort = within(group("Lead reviewer")).getByLabelText("Effort") as HTMLSelectElement;
    expect(leadEffort.options[0].text).toBe("Server default");
    // A blank candidate effort uses the owner's effort setting for that harness.
    const candidateEffort = within(group("Candidate A")).getByLabelText("Effort") as HTMLSelectElement;
    expect(candidateEffort.options[0].text).toBe("Use your effort setting for this harness");
  });

  it("retries an interrupted create with the same idempotency key and lands on the draft the server made", async () => {
    // The first request reaches the server, but its answer is lost on the way back.
    mocked.createEval.mockImplementationOnce(async (body) => {
      await evalsApi.createEval(body);
      throw new TypeError("Failed to fetch");
    });
    renderForm();
    await fillValid();
    fireEvent.click(submitButton());
    await screen.findByText(/The request could not be completed/);
    expect(screen.getByTestId("where").textContent).toBe("/evals/new");
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    const [first, second] = sentBodies();
    expect(second.idempotency_key).toBe(first.idempotency_key);
    // The replay answered the draft the first request created: one draft, not two.
    expect((await evalsApi.listEvals()).evals).toHaveLength(1);
  });

  it("replays an interrupted create after a different payload fails", async () => {
    let original!: EvalViewData;
    mocked.createEval
      .mockImplementationOnce(async (body) => {
        original = await evalsApi.createEval(body);
        throw new TypeError("Failed to fetch");
      })
      .mockRejectedValueOnce(new ApiError(503, "service unavailable", { error: "service unavailable" }));
    renderForm();
    await fillValid();
    fireEvent.click(submitButton());
    await screen.findByText(/The request could not be completed/);

    const trials = within(group("Candidate A")).getByLabelText("Trials");
    fireEvent.change(trials, { target: { value: "2" } });
    fireEvent.click(submitButton());
    await screen.findByText("service unavailable");
    fireEvent.change(trials, { target: { value: "1" } });
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");

    const [first, different, restored] = sentBodies();
    expect(different.idempotency_key).not.toBe(first.idempotency_key);
    expect(restored).toEqual(first);
    expect(screen.getByTestId("where").textContent).toBe(`/evals/${original.id}`);
    expect((await evalsApi.listEvals()).evals).toHaveLength(1);
  });

  it("reuses the key after a 5xx and mints a new one once any field changes", async () => {
    mocked.createEval
      .mockRejectedValueOnce(new ApiError(503, "service unavailable", { error: "service unavailable" }))
      .mockRejectedValueOnce(new ApiError(503, "service unavailable", { error: "service unavailable" }));
    renderForm();
    await fillValid();
    fireEvent.click(submitButton());
    await screen.findByText("service unavailable");
    fireEvent.click(submitButton());
    await waitFor(() => expect(mocked.createEval).toHaveBeenCalledTimes(2));
    await screen.findByText("service unavailable");
    fireEvent.change(within(group("Candidate A")).getByLabelText("Trials"), { target: { value: "2" } });
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    const [a, b, c] = sentBodies();
    expect(b.idempotency_key).toBe(a.idempotency_key);
    expect(c.idempotency_key).not.toBe(a.idempotency_key);
    expect(c.candidates[0].trials).toBe(2);
  });

  it("sends one request for a double submit", async () => {
    let finish: () => void = () => {};
    mocked.createEval.mockImplementationOnce(
      (body) =>
        new Promise((resolve, reject) => {
          finish = () => void evalsApi.createEval(body).then(resolve, reject);
        }),
    );
    renderForm();
    await fillValid();
    const form = screen.getByRole("form", { name: "Create eval" });
    fireEvent.submit(form);
    fireEvent.submit(form);
    expect(mocked.createEval).toHaveBeenCalledTimes(1);
    expect((submitButton() as HTMLButtonElement).disabled).toBe(true);
    await act(async () => finish());
    await screen.findByText("Eval detail page");
    expect(mocked.createEval).toHaveBeenCalledTimes(1);
  });

  it("explains the two-active-evals refusal with its next step", async () => {
    await evalsApi.createEval({
      repo_id: "repo-uzi",
      issue_iid: 1,
      idempotency_key: "one",
      candidates: [
        { label: "a", harness: "claude", model: "opus", trials: 1 },
        { label: "b", harness: "codex", model: "gpt-6-sol", trials: 1 },
      ],
      lead_reviewer: { harness: "claude", model: "sonnet" },
    });
    await evalsApi.createEval({
      repo_id: "repo-uzi",
      issue_iid: 2,
      idempotency_key: "two",
      candidates: [
        { label: "a", harness: "claude", model: "opus", trials: 1 },
        { label: "b", harness: "codex", model: "gpt-6-sol", trials: 1 },
      ],
      lead_reviewer: { harness: "claude", model: "sonnet" },
    });
    renderForm();
    await fillValid();
    fireEvent.click(submitButton());
    const alert = await screen.findByText("You already have two active evals. Cancel or delete a stale draft, then retry.");
    await waitFor(() => expect(document.activeElement).toBe(alert.parentElement));
  });

  it.each([
    [new ApiError(422, "no credential", { error: "no credential", reason: "no_credential_for_harness" }), "No usable credential for the selected harness. Connect a credential for that harness, or choose another harness."],
    [new ApiError(404, "eval resource not found", { error: "eval resource not found", reason: "eval_resource_not_found" }), "The repository or a selected provider was not found, or is not yours to use. Check those choices, then create the draft again."],
    [new ApiError(409, "issue is not open", { error: "issue is not open", reason: "issue_not_open" }), "The issue is no longer open. Choose an open issue, then create a new draft."],
    [new ApiError(409, "idempotency", { error: "idempotency", reason: "eval_idempotency_conflict" }), "That submission was already used for a different request. Submit the form again, or open the draft that was already created."],
  ])("explains a refusal by its reason (%#)", async (err, text) => {
    mocked.createEval.mockRejectedValueOnce(err);
    renderForm();
    await fillValid();
    fireEvent.click(submitButton());
    await screen.findByText(text);
    expect(screen.getByTestId("where").textContent).toBe("/evals/new");
  });

  it("offers Run A and B together unchecked, describes it, and sends no paired field for a sequential eval", async () => {
    renderForm();
    await fillValid();
    // The exact name pins that the hint is the description only, not repeated in the name.
    const paired = screen.getByRole("checkbox", { name: "Run A and B together" }) as HTMLInputElement;
    expect(paired.checked).toBe(false);
    const hint = document.getElementById(paired.getAttribute("aria-describedby") ?? "")?.textContent ?? "";
    expect(hint).toMatch(/each round's A and B trials at the same time/);
    expect(hint).toMatch(/An administrator must enable paired admission on this instance\./);
    expect(hint).toMatch(/fixed once the draft is created/);
    const candidates = screen.getByRole("heading", { name: "Candidates" }).parentElement as HTMLElement;
    expect(candidates.textContent).toMatch(/Trials run one at a time\./);
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    const [body] = sentBodies();
    expect("paired" in body).toBe(false);
    const created = (await mocked.createEval.mock.results[0].value) as EvalViewData;
    expect(created.admission_summary.paired).toBe(false);
  });

  it("sends paired: true when Run A and B together is checked, and says rounds run together", async () => {
    renderForm();
    await fillValid();
    fireEvent.click(screen.getByRole("checkbox", { name: /^Run A and B together/ }));
    const candidates = screen.getByRole("heading", { name: "Candidates" }).parentElement as HTMLElement;
    expect(candidates.textContent).toMatch(/Each round admits A's and B's trials together\./);
    expect(candidates.textContent).not.toMatch(/Trials run one at a time\./);
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    expect(sentBodies()[0].paired).toBe(true);
    const created = (await mocked.createEval.mock.results[0].value) as EvalViewData;
    expect(created.admission_summary.paired).toBe(true);
    expect(created.admission_summary.capacity_notice).toMatch(/A paired round can hold two run slots at once\.$/);
  });

  it("explains a paired create refused because paired admission is off, and keeps the form", async () => {
    ctl.setPairedAdmissionEnabled(false);
    renderForm();
    await fillValid();
    fireEvent.click(screen.getByRole("checkbox", { name: /^Run A and B together/ }));
    fireEvent.click(submitButton());
    const alert = await screen.findByText(
      'Paired admission is not enabled on this instance. Clear "Run A and B together" to admit trials one at a time, or ask an administrator to enable paired admission.',
    );
    await waitFor(() => expect(document.activeElement).toBe(alert.parentElement));
    await expect(mocked.createEval.mock.results[0].value).rejects.toMatchObject({
      status: 409,
      body: { reason: "paired_admission_disabled", error: "paired admission is not enabled on this instance" },
    });
    expect(screen.getByTestId("where").textContent).toBe("/evals/new");
    // Clearing the box sends a sequential create, which the instance accepts.
    fireEvent.click(screen.getByRole("checkbox", { name: /^Run A and B together/ }));
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    expect("paired" in sentBodies()[1]).toBe(false);
  });

  it("navigates to the eval when a replay answers an eval that is no longer a draft", async () => {
    // The key was already used by a submit that the server confirmed since; it answers that eval.
    const running = { id: "00000000-0000-4000-8000-0000000000aa", status: "running", revision: 2 } as EvalViewData;
    mocked.createEval.mockResolvedValueOnce(running);
    renderForm();
    await fillValid();
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    expect(screen.getByTestId("where").textContent).toBe("/evals/00000000-0000-4000-8000-0000000000aa");
  });

  it("checks required fields and shapes before sending, with errors tied to their fields", async () => {
    renderForm();
    await screen.findByRole("option", { name: "vtmocanu/uzi" });
    fireEvent.change(screen.getByLabelText("Base commit"), { target: { value: "abc" } });
    fireEvent.click(submitButton());
    expect(mocked.createEval).not.toHaveBeenCalled();
    const repo = screen.getByLabelText("Repository");
    expect(repo.getAttribute("aria-invalid")).toBe("true");
    expect(document.getElementById(repo.getAttribute("aria-describedby") ?? "")?.textContent).toBe("Choose a repository.");
    expect(document.activeElement).toBe(repo);
    const base = screen.getByLabelText("Base commit");
    expect(document.getElementById(base.getAttribute("aria-describedby") ?? "")?.textContent).toMatch(/full commit SHA/);
  });

  it("warns that a reviewer model cannot be inherit, describing the field", async () => {
    renderForm();
    await fillValid();
    const model = within(group("Lead reviewer")).getByLabelText("Model");
    fireEvent.change(model, { target: { value: "inherit" } });
    const warning = screen.getByText("An eval reviewer needs an explicit model; inherit is not accepted.");
    expect(model.getAttribute("aria-describedby")).toContain(warning.id);
    // A model of the other family warns in eval words.
    fireEvent.change(model, { target: { value: CODEX_CURATED_MODELS[0] } });
    expect(screen.getByText(new RegExp(`${CODEX_CURATED_MODELS[0]} is a Codex model`)).textContent).not.toMatch(/checker/i);
  });

  it("suggests cross reviewer models from the family opposite the lead's, and sends no cross harness", async () => {
    renderForm();
    await fillValid();
    fireEvent.click(screen.getByRole("checkbox", { name: /Add a cross reviewer/ }));
    const cross = group("Cross reviewer (Codex)");
    const model = within(cross).getByLabelText("Model") as HTMLInputElement;
    const options = (id: string) => [...(document.getElementById(id)?.querySelectorAll("option") ?? [])].map((o) => o.value);
    expect(options(model.getAttribute("list") ?? "")).toEqual([...CODEX_CURATED_MODELS]);
    // The lead reviewer's own list is its family's.
    expect(options(within(group("Lead reviewer")).getByLabelText("Model").getAttribute("list") ?? "")).toEqual(["opus", "sonnet", "haiku", "fable"]);
    // Switch the lead to Codex: the cross reviewer becomes Claude.
    fireEvent.change(within(group("Lead reviewer")).getByLabelText("Harness"), { target: { value: "codex" } });
    const claudeCross = within(group("Cross reviewer (Claude)")).getByLabelText("Model") as HTMLInputElement;
    expect(options(claudeCross.getAttribute("list") ?? "")).toEqual(["opus", "sonnet", "haiku", "fable"]);
    fireEvent.change(within(group("Lead reviewer")).getByLabelText("Model"), { target: { value: "gpt-6-sol" } });
    fireEvent.change(claudeCross, { target: { value: "haiku" } });
    fireEvent.change(within(group("Cross reviewer (Claude)")).getByLabelText("Provider"), { target: { value: "prov-claude" } });
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    expect(sentBodies()[0].cross_reviewer).toEqual({ model: "haiku", provider: "prov-claude" });
  });

  it("distinguishes candidate and reviewer provider defaults", async () => {
    renderForm();
    await fillValid();
    const candidate = within(group("Candidate A")).getByLabelText("Provider");
    const reviewer = within(group("Lead reviewer")).getByLabelText("Provider");
    expect(within(candidate).getByRole("option", { name: "Use your selected source for this harness" })).toBeTruthy();
    expect(within(reviewer).getByRole("option", { name: "None (your own credential)" })).toBeTruthy();
  });

  it("offers the live providers of the candidate's harness by name and engine and sends only their ids", async () => {
    renderForm();
    await fillValid();
    const select = within(group("Candidate A")).getByLabelText("Provider");
    expect(within(select).getAllByRole("option").slice(1).map((o) => o.textContent)).toEqual(["Team Anthropic (Claude)"]);
    fireEvent.change(select, { target: { value: "prov-claude" } });
    fireEvent.change(within(group("Lead reviewer")).getByLabelText("Provider"), { target: { value: "prov-claude" } });
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    const body = sentBodies()[0];
    expect(body.candidates[0].provider_id).toBe("prov-claude");
    expect(body.lead_reviewer?.provider).toBe("prov-claude");
    expect(JSON.stringify(body)).not.toMatch(/Team|secret|token|key_/i);
  });

  it("lists only the providers whose engine matches each field's harness", async () => {
    renderForm();
    await fillValid();
    const offered = (scope: string) =>
      within(within(group(scope)).getByLabelText("Provider"))
        .getAllByRole("option")
        .slice(1)
        .map((o) => o.textContent);
    expect(offered("Candidate A")).toEqual(["Team Anthropic (Claude)"]);
    expect(offered("Candidate B")).toEqual(["Team OpenAI (Codex)"]);
    fireEvent.change(within(group("Candidate A")).getByLabelText("Harness"), { target: { value: "codex" } });
    expect(offered("Candidate A")).toEqual(["Team OpenAI (Codex)"]);
    expect(offered("Lead reviewer")).toEqual(["Team Anthropic (Claude)"]);
    fireEvent.click(screen.getByRole("checkbox", { name: /Add a cross reviewer/ }));
    expect(offered("Cross reviewer (Codex)")).toEqual(["Team OpenAI (Codex)"]);
    fireEvent.change(within(group("Lead reviewer")).getByLabelText("Harness"), { target: { value: "codex" } });
    expect(offered("Lead reviewer")).toEqual(["Team OpenAI (Codex)"]);
    expect(offered("Cross reviewer (Claude)")).toEqual(["Team Anthropic (Claude)"]);
  });

  it("clears a candidate's provider when its harness changes, leaving the other candidate's", async () => {
    renderForm();
    await fillValid();
    const a = within(group("Candidate A"));
    const b = within(group("Candidate B"));
    fireEvent.change(b.getByLabelText("Harness"), { target: { value: "claude" } });
    fireEvent.change(b.getByLabelText("Model"), { target: { value: "sonnet" } });
    fireEvent.change(a.getByLabelText("Provider"), { target: { value: "prov-claude" } });
    fireEvent.change(b.getByLabelText("Provider"), { target: { value: "prov-claude" } });
    expect((a.getByLabelText("Provider") as HTMLSelectElement).value).toBe("prov-claude");
    expect((b.getByLabelText("Provider") as HTMLSelectElement).value).toBe("prov-claude");
    fireEvent.change(a.getByLabelText("Harness"), { target: { value: "codex" } });
    fireEvent.change(a.getByLabelText("Model"), { target: { value: "gpt-6-sol" } });
    expect((a.getByLabelText("Provider") as HTMLSelectElement).value).toBe("");
    expect((b.getByLabelText("Provider") as HTMLSelectElement).value).toBe("prov-claude");
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    const [candA, candB] = sentBodies()[0].candidates;
    expect("provider_id" in candA).toBe(false);
    expect(candB.provider_id).toBe("prov-claude");
  });

  it("clears the lead and cross reviewer providers when the lead harness changes", async () => {
    renderForm();
    await fillValid();
    fireEvent.click(screen.getByRole("checkbox", { name: /Add a cross reviewer/ }));
    const lead = within(group("Lead reviewer"));
    fireEvent.change(lead.getByLabelText("Provider"), { target: { value: "prov-claude" } });
    fireEvent.change(within(group("Cross reviewer (Codex)")).getByLabelText("Provider"), { target: { value: "prov-codex" } });
    expect((lead.getByLabelText("Provider") as HTMLSelectElement).value).toBe("prov-claude");
    expect((within(group("Cross reviewer (Codex)")).getByLabelText("Provider") as HTMLSelectElement).value).toBe("prov-codex");
    fireEvent.change(lead.getByLabelText("Harness"), { target: { value: "codex" } });
    const cross = within(group("Cross reviewer (Claude)"));
    expect((lead.getByLabelText("Provider") as HTMLSelectElement).value).toBe("");
    expect((cross.getByLabelText("Provider") as HTMLSelectElement).value).toBe("");
    fireEvent.change(lead.getByLabelText("Model"), { target: { value: "gpt-6-sol" } });
    fireEvent.change(cross.getByLabelText("Model"), { target: { value: "haiku" } });
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    const body = sentBodies()[0];
    expect(body.lead_reviewer).toBeDefined();
    expect(body.cross_reviewer).toBeDefined();
    expect("provider" in (body.lead_reviewer ?? {})).toBe(false);
    expect("provider" in (body.cross_reviewer ?? {})).toBe(false);
  });

  it("refuses an incomplete spend amount without creating a draft", async () => {
    renderForm();
    await fillValid();
    fireEvent.change(screen.getByLabelText("Spend threshold (USD)"), { target: { value: "1e" } });
    fireEvent.click(submitButton());
    expect(screen.queryByText("Enter an amount of zero or more, or leave it empty.")).toBeTruthy();
    expect(mocked.createEval).not.toHaveBeenCalled();
  });

  it.each([["", undefined], ["0", 0]])("sends the optional spend threshold for %j", async (input, expected) => {
    renderForm();
    await fillValid();
    fireEvent.change(screen.getByLabelText("Spend threshold (USD)"), { target: { value: input } });
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    expect(sentBodies()[0].spend_threshold_usd).toBe(expected);
    expect("spend_threshold_usd" in sentBodies()[0]).toBe(expected !== undefined);
  });

  it("writes nothing to browser storage", async () => {
    const spies = [vi.spyOn(globalThis.localStorage, "setItem"), vi.spyOn(globalThis.sessionStorage, "setItem")];
    const before = storageSnapshot();
    renderForm();
    await fillValid();
    fireEvent.change(screen.getByLabelText("Spend threshold (USD)"), { target: { value: "12.5" } });
    fireEvent.click(submitButton());
    await screen.findByText("Eval detail page");
    expect(sentBodies()[0].spend_threshold_usd).toBe(12.5);
    expectNoStorageWrites(spies as unknown as Mock[], before, [sentBodies()[0].idempotency_key]);
  });
});
