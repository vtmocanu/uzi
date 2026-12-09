// AdminShell: one header + tab bar shared by the admin surfaces (Users, Rate limits,
// Tool allowlist, Blocked repos, Instance, Workers, Holdout images, Branding, Site lists, Shared providers, Products, Health). The same
// treatment SettingsShell gives the user-scoped settings: the pages used to be separate
// top-level sidebar entries wired together only by proximity, which crowded the
// sidebar for admins and hid that they are one area — this instance's controls.
// The sidebar now carries a single "Admin" entry; the tabs carry the rest.

import { useEffect, useRef } from "react";
import { NavLink, useLocation } from "react-router-dom";
import type { ReactNode } from "react";
import { CountPill, cx, PageHeader } from "./ui";
import { healthPipLabel } from "../lib/healthView";
import { useHealthStatus } from "../lib/useAdminHealth";
import { SeverityShape } from "./healthSeverity";
import { keepInRowView, PinnedBlock, TabRow, tabClass } from "./TabRow";

// Health is last (PRD #1484 D1); its entry points are the sidebar pip
// (M5) and the Overview HealthChip (M5), not tab position. `pip: true` marks the aggregate
// health severity pip; Instance separately carries the agent-source advisory mark.
export const TABS = [
  { to: "/admin/users", label: "Users" },
  { to: "/admin/rate-limits", label: "Rate limits" },
  { to: "/admin/tool-allowlist", label: "Tool allowlist" },
  { to: "/admin/blocked-repos", label: "Blocked repos" },
  { to: "/admin/settings", label: "Instance" },
  { to: "/admin/workers", label: "Workers" },
  { to: "/admin/holdout-images", label: "Holdout images" },
  { to: "/admin/branding", label: "Branding" },
  // Optional external-products/jobs controls follow instance configuration. Site lists
  // come first: jobs use them, and products can only allow lists that already exist.
  { to: "/admin/egress-profiles", label: "Site lists" },
  // PRD #4324: Claude gateway definitions users select with their own key.
  { to: "/admin/shared-providers", label: "Shared providers" },
  { to: "/admin/products", label: "Products" },
  { to: "/admin/health", label: "Health", pip: true },
];

export function AdminShell({
  description,
  pinned,
  children,
}: {
  description: ReactNode;
  /** Extra rows pinned with the tabs, under them (e.g. a page's section pills). */
  pinned?: ReactNode;
  children: ReactNode;
}) {
  // The tab pip must show on EVERY admin tab, not only while viewing Health. Both this pip
  // and the page read the ONE shared HealthStatusProvider mounted in AppShell (PRD #1484 M5),
  // so there is a single poll app-wide and the isAdmin gate lives in the provider alone.
  const { doc: health, attentionCount: attention } = useHealthStatus();
  // Danger dominates the pip tone, else warn (warn covers unknown, which ranks as warn). The
  // label names every non-zero severity in words (PRD #1648 D9), so the tone is never the
  // only carrier of severity.
  const sourceSeverity = health?.checks.find((c) => c.id === "agentsource.update")?.severity;
  const sourcePip = sourceSeverity === "warn" || sourceSeverity === "unknown";
  const pipDanger = (health?.counts.danger ?? 0) > 0;
  const pipLabel = health ? healthPipLabel(health.counts) : "";

  // On a narrow tab strip the row scrolls (overflow-x-auto); keep the ACTIVE tab in view so
  // Health — the last, rightmost tab — is reachable without a horizontal scroll the user
  // has to discover. Re-run when the route changes so switching tabs re-centres, AND when the
  // health pip appears or changes severity: the pip is fed by a best-effort fetch that resolves
  // 100-300 ms after mount, widening the (rightmost) Health tab; without it in the deps the
  // scroll runs once on the pre-pip width and leaves the just-rendered pip's count clipped at
  // the strip's right edge on a narrow viewport (PRD #1484 M4 review). `attention`/`pipDanger`
  // are the inputs to the aggregate pip's rendered width. Source severity/presence
  // also re-run the scroll when the independent Instance mark changes.
  const stripRef = useRef<HTMLDivElement>(null);
  const { pathname } = useLocation();
  useEffect(() => {
    // keepInRowView adjusts only the row's scrollLeft: scrollIntoView would also move the
    // window under the pinned block's scroll-padding on every pip re-render (#4419).
    keepInRowView(stripRef.current, stripRef.current?.querySelector<HTMLElement>('[aria-current="page"]'));
  }, [pathname, attention, pipDanger, sourcePip, sourceSeverity]);

  return (
    <div className="space-y-6">
      {/* The header description is CONSTANT across tabs, deliberately: the per-tab
          description used to render here, and its varying line count moved the tab
          strip up and down on every switch (round-3 feedback: "the tabs jump").
          Everything above the strip is now byte-identical whichever tab is active;
          the per-tab sentence renders below the strip, where varying height is
          ordinary content flow. */}
      <PageHeader title="Admin" description="Configuration and controls for this uzi instance." />
      {/* Same overflow contract as SettingsShell (issue #204): the tab row scrolls
          within its own container so the page body never scrolls horizontally. */}
      <PinnedBlock>
      <TabRow ref={stripRef}>
        {TABS.map((t) => (
          <NavLink
            key={t.to}
            to={t.to}
            className={({ isActive }) => cx(tabClass(isActive), "flex items-center gap-1.5")}
          >
            {t.label}
            {t.to === "/admin/settings" && sourcePip && (
              <SeverityShape
                severity={sourceSeverity!}
                label={
                  sourceSeverity === "warn"
                    ? "Agent source update available"
                    : "Agent source update status unavailable"
                }
                className={sourceSeverity === "warn" ? "text-warn" : "text-muted"}
              />
            )}
            {t.pip && attention > 0 && (
              <CountPill count={attention} tone={pipDanger ? "alert" : "warn"} label={pipLabel} />
            )}
          </NavLink>
        ))}
      </TabRow>
      {pinned}
      </PinnedBlock>
      {description && <p className="text-sm text-muted">{description}</p>}
      {children}
    </div>
  );
}
