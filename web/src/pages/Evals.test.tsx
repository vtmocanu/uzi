// @vitest-environment jsdom
//
// The eval list (PRD #4814 M1) against the in-memory eval server: columns, the repo label and its
// UUID fallback, issue links, status as text, and server paging through next_cursor.
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter, Route, Routes, useLocation } from "react-router-dom";
import { Evals } from "./Evals";
import { api, type Repo } from "../lib/api";
import { ApiError } from "../lib/apiError";
import { evalMockControls as ctl, evalsApi } from "../mocks/mockApi/evals";

vi.mock("../mocks/mockApi/shared", async (original) => ({
  ...(await original<typeof import("../mocks/mockApi/shared")>()),
  requireSession: () => ({ id: "owner" }),
  delay: <T,>(value: T) => Promise.resolve(value),
}));

vi.mock("../lib/api", async (original) => ({
  ...(await original<typeof import("../lib/api")>()),
  api: { listEvals: vi.fn(), listRepos: vi.fn() },
}));

const mocked = vi.mocked(api);

function RouterState() {
  return <output data-testid="router-state">{JSON.stringify(useLocation().state)}</output>;
}

function renderList(state?: unknown) {
  return render(
    <MemoryRouter initialEntries={[{ pathname: "/evals", state }]}>
      <Routes>
        <Route path="/evals" element={<Evals />} />
      </Routes>
      <RouterState />
    </MemoryRouter>,
  );
}

const table = async () => screen.findByRole("table", { name: "Your evals, newest first" });
const bodyRows = (t: HTMLElement) => within(t).getAllByRole("row").slice(1);

beforeEach(() => {
  vi.resetAllMocks();
  ctl.reset("fixtures");
  mocked.listEvals.mockImplementation(evalsApi.listEvals);
  // repo-atlas is deliberately absent: its rows fall back to the UUID.
  mocked.listRepos.mockResolvedValue({ repos: [{ id: "repo-uzi", path_with_namespace: "vtmocanu/uzi" }] as Repo[] });
});

afterEach(() => cleanup());

describe("Evals list", () => {
  it("renders the columns, repo labels with a UUID fallback, issue links, status text and a local timestamp", async () => {
    renderList();
    const t = await table();
    expect(within(t).getAllByRole("columnheader").map((th) => th.textContent)).toEqual([
      "Repo",
      "Issue",
      "Status",
      "Revision",
      "Created",
      "Reason",
    ]);
    await waitFor(() => expect(within(t).getAllByText("vtmocanu/uzi").length).toBeGreaterThan(0));
    const rows = bodyRows(t);
    // Newest first: running (22 min), completed (5 h), cancelled (26 h), failed (50 h).
    expect(rows.map((r) => r.querySelectorAll("td")[0].textContent)).toEqual([
      "vtmocanu/uzi",
      "vtmocanu/uzi",
      "repo-atlas",
      "vtmocanu/uzi",
    ]);
    const [running, , cancelled, failed] = rows.map((r) => within(r));
    expect(running.getByRole("link", { name: "Open eval: vtmocanu/uzi, issue #4810" }).getAttribute("href")).toBe("/evals/eval-running");
    expect(running.getByRole("link", { name: "#4810" }).getAttribute("href")).toBe("/repos/repo-uzi/issues/4810");
    expect(cancelled.getByRole("link", { name: "Open eval: repo-atlas, issue #290" }).getAttribute("href")).toBe("/evals/eval-cancelled");
    expect(cancelled.getByRole("link", { name: "#290" }).getAttribute("href")).toBe("/repos/repo-atlas/issues/290");
    // Status is text; revision and created are their own cells; the reason shows only when set.
    expect(rows.map((r) => r.querySelectorAll("td")[2].textContent)).toEqual(["Running", "Completed", "Cancelled", "Failed"]);
    expect(rows.map((r) => r.querySelectorAll("td")[3].textContent)).toEqual(["2", "3", "2", "2"]);
    const created = rows[0].querySelectorAll("td")[4].querySelector("time");
    const listed = (await evalsApi.listEvals()).evals[0];
    expect(created?.getAttribute("dateTime")).toBe(listed.created_at);
    expect(created?.textContent).toBe(new Date(listed.created_at).toLocaleString(undefined, { dateStyle: "medium", timeStyle: "short" }));
    expect(failed.getByText("Configuration invalidated")).toBeTruthy();
    expect(rows[0].querySelectorAll("td")[5].textContent).toBe("");
    expect(screen.getByRole("link", { name: "Create eval" }).getAttribute("href")).toBe("/evals/new");
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
  });

  it("pages through next_cursor with Load more until the last page", async () => {
    ctl.reset("empty");
    ctl.seedCompleted(120);
    renderList();
    const t = await table();
    expect(bodyRows(t)).toHaveLength(50);
    expect(mocked.listEvals).toHaveBeenLastCalledWith(undefined);
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await waitFor(() => expect(bodyRows(t)).toHaveLength(100));
    expect(mocked.listEvals.mock.calls[1][0]).toEqual(expect.any(String));
    fireEvent.click(screen.getByRole("button", { name: "Load more" }));
    await waitFor(() => expect(bodyRows(t)).toHaveLength(120));
    expect(screen.queryByRole("button", { name: "Load more" })).toBeNull();
    expect(mocked.listEvals).toHaveBeenCalledTimes(3);
    const ids = bodyRows(t).map((r) => within(r).getAllByRole("link")[0].getAttribute("href"));
    expect(new Set(ids).size).toBe(120);
    expect(screen.getByText("120 evals")).toBeTruthy();
  });

  it("invites the owner to create one when there are no evals", async () => {
    ctl.reset("empty");
    renderList();
    expect(await screen.findByRole("heading", { name: "No evals yet" })).toBeTruthy();
    expect(screen.getAllByRole("link", { name: "Create eval" })).toHaveLength(2);
  });

  it("shows the server's reason with a retry when the first page fails", async () => {
    mocked.listEvals.mockRejectedValueOnce(new ApiError(429, "too many requests", { error: "too many requests" }));
    renderList();
    expect(await screen.findByRole("alert")).toBeTruthy();
    expect(screen.getByRole("alert").textContent).toBe("too many requests");
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    // The button leaves with the error; focus lands on the page heading, not <body>.
    expect(document.activeElement).toBe(screen.getByRole("heading", { level: 1, name: "Evals" }));
    await table();
    expect(document.activeElement).toBe(screen.getByRole("heading", { level: 1, name: "Evals" }));
  });

  it("puts the table in a keyboard-reachable scroll region", async () => {
    renderList();
    const t = await table();
    const scroller = screen.getByRole("region", { name: "Eval list" });
    expect(scroller.getAttribute("tabindex")).toBe("0");
    expect(scroller.contains(t)).toBe(true);
  });

  it("confirms a delete the detail page reported, then clears the router state so it does not repeat", async () => {
    renderList({ evalDeleted: true });
    expect(await screen.findByText("Eval deleted.")).toBeTruthy();
    await waitFor(() => expect(screen.getByTestId("router-state").textContent).toBe("null"));
    // The notice stays for this visit.
    expect(screen.getByText("Eval deleted.")).toBeTruthy();
  });
});
