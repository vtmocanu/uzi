import { Navigate, Route, Routes, useLocation } from "react-router-dom";
import type { ReactElement } from "react";
import { AppShell } from "./components/AppShell";
import { AdminRoute, GuestRoute, ProtectedRoute } from "./components/RouteGuards";
import { Landing } from "./pages/Landing";
import { Login } from "./pages/Login";
import { Register } from "./pages/Register";
import { OverviewNext } from "./pages/OverviewNext";
import { AdminUsers } from "./pages/AdminUsers";
import { AdminRateLimits } from "./pages/AdminRateLimits";
import { AdminSettings } from "./pages/AdminSettings";
import { AdminWorkers } from "./pages/AdminWorkers";
import { AdminBranding } from "./pages/AdminBranding";
import { AdminHealth } from "./pages/AdminHealth";
import { AdminProducts } from "./pages/AdminProducts";
import { Settings } from "./pages/Settings";
import { AppearanceSettings } from "./pages/AppearanceSettings";
import { RunDefaults } from "./pages/RunDefaults";
import { ModelsSettings } from "./pages/ModelsSettings";
import { AccessSettings } from "./pages/AccessSettings";
import { MemorySettings } from "./pages/MemorySettings";
import { CliAuth } from "./pages/CliAuth";
import { Connect } from "./pages/Connect";
import { ResetAccount } from "./pages/ResetAccount";
import { Agents } from "./pages/Agents";
import { AgentNew } from "./pages/AgentNew";
import { AgentDetail } from "./pages/AgentDetail";
import { Skills } from "./pages/Skills";
import { ToolAllowlist } from "./pages/ToolAllowlist";
import { AdminBlockedRepos } from "./pages/AdminBlockedRepos";
import { AdminEgressProfiles } from "./pages/AdminEgressProfiles";
import { AdminSharedProviders } from "./pages/AdminSharedProviders";
import { AdminHoldoutImages } from "./pages/AdminHoldoutImages";
import { ForgeSettings } from "./pages/ForgeSettings";
import { IssueTrackerSettings } from "./pages/IssueTrackerSettings";
import { Repos } from "./pages/Repos";
import { Board } from "./pages/Board";
import { IssueView } from "./pages/IssueView";
import { RunsHistory, RunsLayout, RunsList } from "./pages/RunsList";
import { RunView } from "./pages/RunView";
import { Schedules } from "./pages/Schedules";
import { Judge } from "./pages/Judge";
import { Findings } from "./pages/Findings";
import { Evals } from "./pages/Evals";
import { EvalNew } from "./pages/EvalNew";
import { EvalView } from "./pages/EvalView";
import { ChatList, ChatConversation } from "./pages/Chat";
import { WorkersSettings } from "./pages/WorkersSettings";
import { Docs } from "./pages/Docs";
import { DocPage } from "./pages/DocPage";
import { ModulePage } from "./modules/ModulePage";

// The guard wrapping a route's page. "public" means the page renders with NO
// guard (still inside AppShell) — the docs pages, the CLI-auth and Connect consent pages,
// which handle their own auth, and the account reset page, which needs none. "guest" is
// the inverse of "protected": the landing/login/register pages are for signed-out visitors only.
export type RouteGuard = "guest" | "public" | "protected" | "admin";

// One row of the route table. This array is the SINGLE SOURCE the router and the
// mock-mode route smoke test both consume, so a new route cannot be added without
// it appearing in the test (loud failure by construction).
export interface AppRoute {
  // The path pattern. May contain :params; unique across the array.
  path: string;
  // The page element, UNWRAPPED by any guard — withGuard applies the guard at
  // render time, and the smoke test mounts it inside its own providers.
  element: ReactElement;
  // Which guard wraps the element; "public" renders it unwrapped.
  guard: RouteGuard;
  // A concrete, fixture-valid path for a :param route, which drives the smoke
  // test's mount (a bare pattern like /runs/:id would not match).
  sample?: string;
  // Renders as a CHILD of the shared RunsLayout parent rather than as its own
  // top-level guarded route, so the shared layout survives tab switches.
  layout?: "runs";
}

// The legacy Overview URLs (/overview/next, the preview bookmark, and /overview/classic, the
// retired old page) both land on the default Overview, keeping a demo scenario and fragment.
function OverviewRedirect() {
  const { search, hash } = useLocation();
  return <Navigate to={{ pathname: "/dashboard", search, hash }} replace />;
}

// Every route the app serves. React Router v6 ranks matches by specificity, not
// source/array order, so building the <Routes> by mapping this in any order is
// safe — /runs/history out-ranks /runs/:id by construction (a static segment
// beats a param), and run ids are "run-…" prefixes or UUIDs, never "history".
export const APP_ROUTES: AppRoute[] = [
  // Signed-out only: a signed-in user is redirected to /dashboard rather than
  // rendering the public page inside the authenticated shell.
  { path: "/", element: <Landing />, guard: "guest" },
  { path: "/login", element: <Login />, guard: "guest" },
  { path: "/register", element: <Register />, guard: "guest" },
  // Public, unauthenticated: onboarding howtos are needed before login.
  { path: "/docs", element: <Docs />, guard: "public" },
  { path: "/docs/:slug", element: <DocPage />, guard: "public", sample: "/docs/agent-templates" },
  // CLI browser-login consent (PRD #64). Not guarded: it handles its own auth so
  // it can preserve ?request= across the login redirect (a ProtectedRoute would
  // drop the query on the way to /login).
  { path: "/cli-auth", element: <CliAuth />, guard: "public" },
  // OAuth consent (PRD #1910): reached from /api/oauth/authorize with ?request=<id>. Not guarded,
  // for the same reason as /cli-auth: it handles its own auth so it can keep the request across
  // the login redirect (and store a return path for an OIDC login, which cannot carry ?next=).
  { path: "/connect", element: <Connect />, guard: "public" },
  // Admin-issued account reset link (PRD #3989): public, because the holder has no working
  // credential. The token rides the URL fragment (/reset#<token>); the page clears it at once
  // and sends it only in POST bodies.
  { path: "/reset", element: <ResetAccount />, guard: "public" },
  // Workers moved out of the Settings tabs to a first-class Factory page; the old
  // URL keeps working for bookmarks and stale deep links.
  // The <Navigate> renders unwrapped via the "public" guard, exactly as the old
  // bare redirect route did.
  { path: "/settings/workers", element: <Navigate to="/workers" replace />, guard: "public" },
  // The sidebar's single Admin entry lands on the first AdminShell tab.
  { path: "/admin", element: <Navigate to="/admin/users" replace />, guard: "public" },
  // Authenticated app.
  { path: "/dashboard", element: <OverviewNext />, guard: "protected" },
  // PRD #3877 M2: the old page is retired; its URL keeps working as a redirect.
  { path: "/overview/classic", element: <OverviewRedirect />, guard: "protected" },
  { path: "/overview/next", element: <OverviewRedirect />, guard: "protected" },
  { path: "/settings", element: <Settings />, guard: "protected" },
  // Appearance (theme/mode/typeface) + demo mode, split out of the Account tab.
  { path: "/settings/appearance", element: <AppearanceSettings />, guard: "protected" },
  // PRD #3263: every model and effort default in one grid, saved together.
  { path: "/settings/models", element: <ModelsSettings />, guard: "protected" },
  // Run-behavior defaults, split out of the overloaded Account tab.
  { path: "/settings/run-defaults", element: <RunDefaults />, guard: "protected" },
  { path: "/settings/forge", element: <ForgeSettings />, guard: "protected" },
  // External issue tracker connections (PRD #4173 M6).
  { path: "/settings/issue-trackers", element: <IssueTrackerSettings />, guard: "protected" },
  { path: "/workers", element: <WorkersSettings />, guard: "protected" },
  { path: "/settings/access", element: <AccessSettings />, guard: "protected" },
  { path: "/settings/memory", element: <MemorySettings />, guard: "protected" },
  // The Runs tabs (ux-tweaks amendment 3) nest under a LAYOUT route: the shared
  // header + tab strip + the one runs fetch live in RunsLayout, which survives tab
  // switches — so the counted "Past runs · N" tab neither refetches nor blanks on
  // a switch (the 2026-08-14 nit).
  { path: "/runs", element: <RunsList />, guard: "protected", layout: "runs" },
  { path: "/runs/history", element: <RunsHistory />, guard: "protected", layout: "runs" },
  { path: "/runs/:id", element: <RunView />, guard: "protected", sample: "/runs/run-done" },
  // PRD #241: scheduled runs (one-time + recurring).
  { path: "/schedules", element: <Schedules />, guard: "protected" },
  // PRD #98: the cross-run recommendation workbench. ?run= is the judge
  // notification deep-link anchor.
  { path: "/judge", element: <Judge />, guard: "protected" },
  // PRD #333: the per-repo incidental-findings backlog. ?run= is the finding
  // notification deep-link anchor; ?repo= / ?bucket= drive the scope + segmented control.
  { path: "/findings", element: <Findings />, guard: "protected" },
  // PRD #4814: evals. /evals/new is a static segment, so it out-ranks /evals/:id.
  { path: "/evals", element: <Evals />, guard: "protected" },
  { path: "/evals/new", element: <EvalNew />, guard: "protected" },
  { path: "/evals/:id", element: <EvalView />, guard: "protected", sample: "/evals/eval-running" },
  { path: "/chat", element: <ChatList />, guard: "protected" },
  { path: "/chat/:id", element: <ChatConversation />, guard: "protected", sample: "/chat/chat-uzi-1" },
  { path: "/agents", element: <Agents />, guard: "protected" },
  { path: "/agents/new", element: <AgentNew />, guard: "protected" },
  { path: "/agents/:id", element: <AgentDetail />, guard: "protected", sample: "/agents/t-spec-keeper" },
  { path: "/skills", element: <Skills />, guard: "protected" },
  { path: "/repos", element: <Repos />, guard: "protected" },
  { path: "/repos/:id/board", element: <Board />, guard: "protected", sample: "/repos/repo-uzi/board" },
  {
    path: "/repos/:repoId/issues/:iid",
    element: <IssueView />,
    guard: "protected",
    sample: "/repos/repo-uzi/issues/31",
  },
  // PRD #4686: runtime web modules. One generic route; ModulePage resolves the id against
  // /modules.json and adds AdminRoute for an adminOnly module. No `sample`: there is no
  // fixture module, so the route smoke test mounts the bare pattern (the unknown-module view).
  { path: "/m/:id/*", element: <ModulePage />, guard: "protected" },
  // Admin.
  { path: "/admin/users", element: <AdminUsers />, guard: "admin" },
  { path: "/admin/rate-limits", element: <AdminRateLimits />, guard: "admin" },
  { path: "/admin/settings", element: <AdminSettings />, guard: "admin" },
  { path: "/admin/workers", element: <AdminWorkers />, guard: "admin" },
  // PRD #4814 M2: the eval holdout image digest allowlist (owners cannot list it).
  { path: "/admin/holdout-images", element: <AdminHoldoutImages />, guard: "admin" },
  { path: "/admin/branding", element: <AdminBranding />, guard: "admin" },
  { path: "/admin/tool-allowlist", element: <ToolAllowlist />, guard: "admin" },
  { path: "/admin/blocked-repos", element: <AdminBlockedRepos />, guard: "admin" },
  // PRD #1907 M4: the external-product registry and its token inventory.
  { path: "/admin/products", element: <AdminProducts />, guard: "admin" },
  // PRD #1906 M1w: egress profiles ("site lists"), the only write surface for them.
  { path: "/admin/egress-profiles", element: <AdminEgressProfiles />, guard: "admin" },
  // PRD #4324: admin-shared Claude provider definitions (users attach their own keys).
  { path: "/admin/shared-providers", element: <AdminSharedProviders />, guard: "admin" },
  // PRD #1484 M4: the Admin → Health tab. LAST row (D1), guarded admin like its siblings.
  { path: "/admin/health", element: <AdminHealth />, guard: "admin" },
];

// withGuard wraps a page element in its guard. "public" (and the two redirects,
// which are "public") returns the element unwrapped.
function withGuard(guard: RouteGuard, element: ReactElement): ReactElement {
  switch (guard) {
    case "guest":
      return <GuestRoute>{element}</GuestRoute>;
    case "protected":
      return <ProtectedRoute>{element}</ProtectedRoute>;
    case "admin":
      return <AdminRoute>{element}</AdminRoute>;
    case "public":
      return element;
  }
}

export default function App() {
  return (
    <AppShell>
      <Routes>
        {APP_ROUTES.filter((r) => !r.layout).map((r) => (
          <Route key={r.path} path={r.path} element={withGuard(r.guard, r.element)} />
        ))}
        {/* The two Runs tabs render as CHILD routes of a single guarded RunsLayout
            parent, so the shared layout (and its one runs fetch) survives tab
            switches instead of remounting per leaf. */}
        <Route
          element={
            <ProtectedRoute>
              <RunsLayout />
            </ProtectedRoute>
          }
        >
          {APP_ROUTES.filter((r) => r.layout === "runs").map((r) => (
            <Route key={r.path} path={r.path} element={r.element} />
          ))}
        </Route>
        <Route path="*" element={<Navigate to="/" replace />} />
      </Routes>
    </AppShell>
  );
}
