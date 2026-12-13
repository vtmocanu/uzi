// The app shell: a persistent grouped sidebar + content pane. Three tiers the
// old single-row topbar could not express: product identity up top, grouped
// destinations (Work / Factory, then an unlabeled Settings / Admin / Docs
// cluster) in the middle — with enabled repos' boards as real nav children
// instead of a <select> — and the signed-in user pinned to the footer.
// Active-state logic keeps a parent lit on child routes.

import { Link, useLocation, useNavigate } from "react-router-dom";
import { Fragment, useCallback, useEffect, useMemo, useRef, useState, type ReactNode, type RefObject } from "react";
import { useAuth } from "../auth/AuthContext";
import { api, MOCK_MODE, type Branding, type BuildInfo, type HealthDoc, type Repo } from "../lib/api";
import { prefs } from "../lib/prefs";
import { consumePendingReturn } from "../lib/pendingReturn";
import { presetAssetForSlug, presetForSlug } from "../lib/brandPresets";
import { CountPill, cx, type CountPillTone } from "./ui";
import { useDemoMode } from "../lib/demoMode";
import { maskEmail, maskName, maskRepoPath } from "../lib/demoMask";
import { VaultBadge } from "./VaultControls";
import { AppBanners } from "./AppBanners";
import { PageHeaderSlotContext } from "./PageHeaderSlot";
import { healthPipLabel } from "../lib/healthView";
import { HealthStatusProvider, useHealthStatus } from "../lib/useAdminHealth";
import { MaintenanceProvider } from "../lib/useMaintenance";
import { RateLimitAnnouncer } from "./RateLimitMeters";
import { SidebarUsageLimits } from "./SidebarUsageLimits";
import { useFavicon } from "../lib/useFavicon";
import { brandTabTitle } from "../lib/brandTitle";
import { licenseCreditEnabled } from "../lib/flags";
import { JudgeTodoContext } from "./JudgeTodoContext";
import { FindingsOpenContext, FindingsOpenValueContext } from "./FindingsOpenContext";
import { BuildInfoPopover } from "./BuildInfoPopover";
import { ChangelogDrawer } from "./ChangelogDrawer";
import { type NavBadgeKey } from "./navItems";
import { useNavSections } from "../modules/nav";
import { sidebarMotionGlyph, useNavIconMotion } from "./sidebarMotion";
import { CommandMenu } from "./CommandMenu";
import { CommandMenuContext } from "./CommandMenuContext";
import { isApplePlatform } from "../lib/platform";
import {
  ChevronRightIcon,
  FactoryIcon,
  GitIcon,
  GitLabIcon,
  LogOutIcon,
  MenuIcon,
  XIcon,
} from "./icons";

// localStorage key for the desktop sidebar's collapsed state (per browser).
const SIDEBAR_COLLAPSED_KEY = "uzi.sidebar.collapsed";

// 60s. Slower than the Workers page's 10s liveness poll on purpose: this one exists to
// notice a state that persists for minutes (a stuck roll), not to animate a gauge, and it
// runs on every page for every logged-in user.
const WORKERS_ATTENTION_POLL_MS = 60_000;

// The server build info, fetched once and shared. Memoised at module scope so the
// two SidebarContent mounts (desktop rail + mobile drawer) and any remount reuse a
// single unauthenticated GET /api/version. A failed fetch is SWALLOWED, never a
// thrown error in the shell — a 401 or a 500 on this endpoint must not take the
// chrome down with it.
//
// THREE STATES, DISCRIMINATED, and the discriminant is the point. `null` used to
// mean both "still in flight" and "the fetch failed", which made
// FleetUpgradePanel's third arm unreachable: a fleet page whose /api/version call
// 500s showed a permanent blank "pending" instead of telling the operator that
// upgrade classification was off. Resolving a failure to `null` and resolving a
// success to an object are indistinguishable to a consumer holding only the
// result, so the failure needs a value of its own rather than an absence.
//
//   snapshot === null   -> IN FLIGHT. Nothing has settled yet.
//   { status: "failed" } -> settled, and we will never know. Permanent.
//   { status: "ok", … }  -> settled with a body.
//
// fetchedAtMs rides along with the payload rather than being read at render time:
// `uptime_seconds` is a reading taken at the fetch, and the popover re-bases it
// against the wall clock so a session left open for hours does not keep reporting
// the uptime the API had at mount. Sampling the instant HERE (once, when the
// shared promise settles) rather than in each consumer is what keeps the two
// mounts agreeing.
type BuildInfoSnapshot =
  | { status: "ok"; info: BuildInfo; fetchedAtMs: number }
  | { status: "failed" };

const BUILD_INFO_FAILED: BuildInfoSnapshot = { status: "failed" };

let buildInfoPromise: Promise<BuildInfoSnapshot> | null = null;

// Test-only reset of the module-memoised build-info fetch, mirroring
// __resetBrandingForTests below. Needed because the branding test file now drives
// both a pending and a resolved build state within one file, so the memo must be
// resettable between those tests.
export function __resetBuildInfoForTests(): void {
  buildInfoPromise = null;
}

function useBuildInfoSnapshot(): BuildInfoSnapshot | null {
  const [snapshot, setSnapshot] = useState<BuildInfoSnapshot | null>(null);
  useEffect(() => {
    if (!buildInfoPromise) {
      buildInfoPromise = api
        .version()
        .then((info): BuildInfoSnapshot => ({ status: "ok", info, fetchedAtMs: Date.now() }))
        // The swallow is unchanged in strength — nothing rethrows, and the shell
        // renders on. What changed is that it now resolves to a VALUE saying the
        // fetch failed, instead of to the same `null` an unsettled promise looks
        // like.
        .catch((): BuildInfoSnapshot => BUILD_INFO_FAILED);
    }
    let live = true;
    buildInfoPromise.then((s) => {
      if (live) setSnapshot(s);
    });
    return () => {
      live = false;
    };
  }, []);
  return snapshot;
}

// The whole build-info object (PRD #175). The seam the PRD's M2 bullet names.
//
// ⚠️ IT HAS ZERO PRODUCTION CALLERS, and that is a fact rather than an oversight —
// stated because a grep for callers now returns only AppShell.hooks.empty.test.tsx
// and the next reader deserves to know that was noticed. SidebarContent needs
// `fetchedAtMs` so it uses the private snapshot hook; useAppVersion needs the
// discriminant so it does too, and it was this hook's last caller until the
// tri-state landed.
//
// KEPT ANYWAY, deliberately: it is the seam the PRD specifies, and its intended
// consumers are that PRD's named follow-ups — an /about page and the CLI's
// `server` block — both of which want the whole object rather than a projection.
// Deleting it would delete the contract, not just an unused function. If those
// follow-ups are ever abandoned, this is the thing to remove with them.
//
// DELIBERATELY two-state, and it does not gain the third: there is nothing to
// render for a failed fetch and nothing to render while one is in flight, so both
// are `null` here. The distinction lives in useAppVersion below, whose consumer
// renders different copy for the two.
export function useBuildInfo(): BuildInfo | null {
  const s = useBuildInfoSnapshot();
  return s?.status === "ok" ? s.info : null;
}

// Exported so the Workers page can state the fleet's target release from the SAME
// coordinate the footer shows (PRD #113 M5). The promise is memoised at module scope, so
// reusing this hook costs no extra request and — more importantly — makes it impossible
// for the panel and the footer to disagree about what release the control plane is.
//
// THE TRI-STATE IS NOW REAL, and this hook is the only place it is produced:
//
//   null  -> IN FLIGHT.        FleetUpgradePanel renders &nbsp; — it asserts nothing
//                              while the answer is still coming.
//   ""    -> SETTLED, UNKNOWN. The fetch failed, or the body carried an empty
//                              version. The panel says "control-plane release
//                              unknown — targets unchecked", which is true and
//                              actionable; a permanent blank is neither.
//   "x"   -> SETTLED, STAMPED. The panel says "target release vx".
//
// Until this change the middle state was UNREACHABLE. `"" || null` is `null` and a
// failed fetch resolved the shared promise to `null` too, so `versionPending` was
// true both while the fetch was in flight AND forever after it had failed — the
// third arm of a panel written for three could never fire. The conflation it was
// written to prevent is a measured one: a full fleet bar rendered under a heading
// saying classification was off, at T+270ms, flipping at T+670ms.
//
// FLIPPING `||` TO `??` WOULD NOT HAVE FIXED IT, and remains the obvious wrong
// move if anyone revisits this: a failed fetch produced no BuildInfo at all, so no
// operator on `.version` could distinguish it. The fix had to be the discriminated
// snapshot above; this projection is downstream of it.
//
// `?? ""` rather than `|| ""` on the last line, and the difference is the whole
// point: `||` would fold a resolved empty version back into the same bucket as…
// itself, harmlessly, but `??` states the intent — only ABSENT becomes "", and a
// server-sent "" is already the settled-unknown value we want to pass through.
//
// Reads the SNAPSHOT directly rather than going through useBuildInfo, because it
// needs the discriminant and useBuildInfo deliberately discards it. (This comment
// said "kept as a projection over useBuildInfo" until the tri-state landed and the
// call moved; the INTENT below survived that change and the stated mechanism did
// not.)
//
// The intent, unchanged and still the reason this hook exists at all: ONE place
// owns the mapping, so every consumer sees the same three-state value instead of
// reimplementing it at its own call site — which is exactly how the two failure
// modes got conflated in the first place.
export function useAppVersion(): string | null {
  const s = useBuildInfoSnapshot();
  if (s === null) return null;
  return s.status === "ok" ? (s.info.version ?? "") : "";
}

// The instance branding config (GET /api/branding, PRD #685), fetched once and
// shared across every chrome surface. Memoised at module scope exactly like
// buildInfoPromise above, so the two SidebarContent mounts, the signed-out
// PublicShell and the mobile signed-in top bar all ride ONE unauthenticated GET
// rather than issuing a request each.
//
// A FAILED FETCH DEGRADES TO THE UNBRANDED DEFAULT, never throws: the shell must
// render its stock uzi mark when /api/branding 500s exactly as it does before the
// fetch settles, so the promise resolves to `null` on rejection and useBranding
// hands that `null` (its pending value too) to the surfaces, which read it as the
// default (app_logo_mode "default", keep_name true).
let brandingPromise: Promise<Branding | null> | null = null;

// Test-only reset of the module-memoised branding fetch, paired with
// __resetBuildInfoForTests above (both memos are cleared between tests). The M3a
// chrome tests exercise DIFFERENT branding per test (default / custom / white-label)
// within one file, so the memo must be cleared between them or the first test's
// value would pin the whole file.
export function __resetBrandingForTests(): void {
  brandingPromise = null;
}

function useBranding(): Branding | null {
  const demoMode = useDemoMode();
  const [branding, setBranding] = useState<Branding | null>(null);
  useEffect(() => {
    if (!brandingPromise) {
      // The swallow, both arms: a rejected fetch resolves to `null` (the unbranded
      // default) via .catch, and a SYNCHRONOUS throw from the call itself is caught
      // here too — either way the shell degrades to the default mark, it never
      // rethrows.
      try {
        brandingPromise = api.branding().catch((): Branding | null => null);
      } catch {
        brandingPromise = Promise.resolve(null);
      }
    }
    let live = true;
    brandingPromise.then((b) => {
      if (live) setBranding(b);
    });
    return () => {
      live = false;
    };
  }, []);
  // Keep the real response cached so toggling demo off restores it immediately.
  // All chrome, title and favicon consumers share the stock null-branding path.
  return demoMode ? null : branding;
}

// The app-logo <img> src, or null when the mark should render the default inline
// FactoryIcon. Three modes (PRD #780): `custom` serves the uploaded logo when
// present and otherwise renders the FactoryIcon (no upload → no <img>); `preset`
// resolves the shipped asset from the web-owned catalog by slug, degrading to the
// FactoryIcon on an empty/unknown slug; `default` (and null/pending branding) is
// the FactoryIcon. NEVER inline SVG: a resolved mark is always an <img> so an
// uploaded/preset SVG stays passive.
function appMarkImgSrc(branding: Branding | null): string | null {
  if (!branding) return null;
  if (branding.app_logo_mode === "custom") {
    return branding.app_logo_present ? "/api/branding/logo/app" : null;
  }
  if (branding.app_logo_mode === "preset") {
    return presetAssetForSlug(branding.app_logo_preset);
  }
  return null;
}

// Whether to render the "uzi" / "uzinele întunecate" name beside the mark. Hidden
// only in a full white-label — a non-default mode (custom or preset) with
// keep_name=false; default mode and any keep-name co-brand keep it. `null`/pending
// branding is the default (shown). (PRD #780 D4.)
function appMarkShowName(branding: Branding | null): boolean {
  if (!branding) return true;
  if (branding.app_logo_mode === "custom" || branding.app_logo_mode === "preset") {
    return branding.app_logo_keep_name;
  }
  return true;
}

// The framed app mark, shared across all four chrome surfaces (PRD #685 M3a). Each
// surface passes its own frame sizing via `className` (h-8 sidebar, h-7 top bars);
// the frame carries the brand tint for the default FactoryIcon and a neutral bg for
// a custom logo, and clips the <img> to the rounded frame.
function AppMark({ branding, className }: { branding: Branding | null; className?: string }) {
  const src = appMarkImgSrc(branding);
  // In preset mode the mark IS the brand identity (a full white-label hides the
  // wordmark), so give the <img> the preset's label as its accessible name;
  // custom-logo mode keeps the generic "app logo". (PRD #780 M4 / a11y from M2.)
  const presetLabel =
    branding?.app_logo_mode === "preset"
      ? presetForSlug(branding.app_logo_preset)?.label
      : undefined;
  return (
    <span
      className={cx(
        "flex shrink-0 items-center justify-center overflow-hidden",
        src ? "bg-raised" : "bg-brand/15 text-brand",
        className,
      )}
    >
      {src ? (
        <img
          src={src}
          alt={presetLabel ?? "app logo"}
          data-testid="app-logo-img"
          className="h-full w-full object-contain"
        />
      ) : (
        <FactoryIcon data-testid="app-mark-fallback" />
      )}
    </span>
  );
}

// The license/author credit, gated on the build-time source constant
// SHOW_LICENSE_CREDIT (see lib/flags.ts), default OFF (hidden). Still never a
// setting — a rebrand or full white-label cannot show or strip it; only editing
// the source flag and rebuilding does. Demo mode hides it for screenshots.
// When enabled it renders independently of
// the build-info fetch (so it shows during load and on fetch failure) on both
// the signed-in sidebar footer and the signed-out shell. `©` (U+00A9), not `·`.
const LICENSE_CREDIT = "MIT © Vlad Mocanu";

function LicenseCredit({ className }: { className?: string }) {
  const demoMode = useDemoMode();
  if (demoMode || !licenseCreditEnabled()) return null;
  return (
    <span data-testid="license-credit" className={cx("font-mono text-[10px] text-faint", className)}>
      {LICENSE_CREDIT}
    </span>
  );
}

// The custom brand-logo <img> src for the POWERED BY block (PRD #685 M3b). Serves
// the uploaded brand logo when present, else the shipped preset /brand-default.svg.
// Only called in logo mode; like the app mark it is ALWAYS an <img> so an uploaded
// SVG stays passive (never inline SVG).
function brandLogoImgSrc(branding: Branding): string {
  return branding.brand_logo_present ? "/api/branding/logo/brand" : "/brand-default.svg";
}

// The POWERED BY brand block (PRD #685 M3b), reading the same module-memoised
// useBranding() the app mark uses. Renders ONLY in the expanded signed-in sidebar:
// a null/pending branding, brand_mode "none", or a collapsed rail all render
// nothing (the unbranded default — never throws).
//
// `slot` fixes where the block sits, and the component self-selects by
// brand_placement so each mount renders only when its slot matches:
//   "below"    — a single right-aligned line UNDER the header: a faint lowercase
//                "powered by" label inline with the company text or the logo,
//                tucked close under the wordmark, no separator (the default
//                placement).
//   "topright" — logo-only (~96px max, ~26px tall), NO label, sharing the header
//                row. Top-right is a LOGO-only option (Decision D6), so text mode
//                always renders below regardless of brand_placement — this keeps the
//                chrome in step with the admin live preview, which shows text below.
//
// A custom brand logo is ALWAYS an <img> (uploaded → /api/branding/logo/brand, else
// the shipped preset /brand-default.svg), never inline SVG — the XSS control. The
// logo dims to opacity-80 (a CSS constant, not a setting); brand_plaque adds a light
// rounded plaque behind it (bg-[#f6f6f8]) for dark-ink uploads.
function PoweredBy({
  branding,
  collapsed = false,
  slot,
}: {
  branding: Branding | null;
  collapsed?: boolean;
  slot: "below" | "topright";
}) {
  if (collapsed || !branding || branding.brand_mode === "none") return null;
  const isLogo = branding.brand_mode === "logo";
  // Top-right is logo-only (D6); text mode always renders below, so a stale
  // "topright" left over from a prior logo config never strands a bare company
  // label in the header row.
  const placement = isLogo && branding.brand_placement === "topright" ? "topright" : "below";
  if (placement !== slot) return null;

  const logoImg = (
    <img
      src={brandLogoImgSrc(branding)}
      alt="brand logo"
      data-testid="brand-logo-img"
      className={cx("w-auto object-contain opacity-80", slot === "topright" ? "h-[26px]" : "h-6")}
    />
  );

  if (slot === "topright") {
    // Reached only for logo mode (see the placement guard above), so this is
    // always the logo — top-right never carries text.
    return (
      <span className="ml-auto flex max-w-[96px] items-center">
        <span className={branding.brand_plaque ? "rounded-md bg-[#f6f6f8] px-1.5 py-1" : undefined}>
          {logoImg}
        </span>
      </span>
    );
  }

  return (
    <div className="flex items-center justify-end gap-1.5 px-4 pt-1 pb-2 text-right">
      <span className="text-[10px] font-medium tracking-wider text-faint">powered by</span>
      {isLogo ? (
        <span className={branding.brand_plaque ? "rounded-md bg-[#f6f6f8] px-1.5 py-1" : undefined}>
          {logoImg}
        </span>
      ) : (
        <span className="text-sm text-fg">{branding.brand_company}</span>
      )}
    </div>
  );
}

function isNavActive(pathname: string, href: string): boolean {
  return pathname === href || pathname.startsWith(href + "/");
}

// forgeIcon picks a board entry's glyph from its connection's forge type
// (Decision 2): GitLab gets the tanuki, anything else (or an unknown/missing
// type when the connections join is unavailable) falls back to the generic Git
// mark. Exported so the mapping is unit-testable without the DOM.
export function forgeIcon(forgeType: string | undefined): ReactNode {
  return forgeType === "gitlab" ? <GitLabIcon /> : <GitIcon />;
}

// A count badge and its accessible noun travel together: `badgeLabel` is required
// whenever `badge` is passed, so no caller can announce a bare number.
type NavItemBadge =
  | {
      // badge is a count: expanded, a count pill trails the label; collapsed, a dot
      // overlaps the icon since a rail has no room for a number. 0 renders nothing.
      badge: number;
      // badgeLabel is the NOUN the accessible count announces ("in progress" for the
      // Runs badge, so a screen reader says "Runs, 5 in progress"). Only the item knows
      // what its number MEANS, so there is no per-tone fallback noun: the former
      // "unread" fallback belonged to the retired Notifications inbox (PRD #1650) and
      // was wrong for every other count that inherited it.
      badgeLabel: string;
    }
  | { badge?: undefined; badgeLabel?: undefined };

export function NavItem({
  to,
  icon,
  motionKey,
  label,
  exactOnly = false,
  indent = false,
  onNavigate,
  collapsed = false,
  badge = 0,
  badgeTone = "count",
  badgeLabel = "",
  healthPip,
}: NavItemBadge & {
  to: string;
  icon?: ReactNode;
  // Opt-in animated glyph (issue #4510): a sidebarMotionGlyph key (a NAV_SECTIONS key, or
  // `module-<icon>` for a runtime module entry) whose glyph replaces `icon`. Only the
  // top-level destinations and module entries pass it; repo child rows do not.
  motionKey?: string;
  label: string;
  exactOnly?: boolean;
  indent?: boolean;
  onNavigate?: () => void;
  // When collapsed the item is an icon-only rail button; the label moves to a
  // native title tooltip so the destination is still identifiable on hover.
  collapsed?: boolean;
  // badgeTone distinguishes "go look" from "there is a queue" (PRD #113 Decision 2).
  // The default `count` tone is the brand pill most badges use — runs in progress, a
  // Judge backlog: things to get to. `alert` is red, and it means something
  // needs attention now: a worker, or a parked schedule (PRD #1650 D6).
  //
  // A new TONE rather than a new mechanism, deliberately: two badge implementations
  // would drift in position, size and collapsed-rail behaviour, and the rail's dot has
  // no room to distinguish them by anything but colour. `warn` (amber, PRD #1648 D9) is
  // health attention tone; its contrast measurement lives
  // with the pill in CountPill (ui.tsx).
  badgeTone?: CountPillTone;
  // badgeLabel is the NOUN the accessible count announces — "in progress" for the Runs
  // badge, so a screen reader says "Runs, 5 in progress". Every count badge passes its
  // own noun, because only the item knows what its number MEANS. The fallback exists for
  // the tones, not for any caller: `alert` falls back to "needing attention" (Workers)
  // and `count` to a neutral "pending". It no longer falls back to "unread": that noun
  // belonged to the retired Notifications inbox (PRD #1650) and was wrong for every
  // other count that inherited it.
  badgeLabel?: string;
  // The Admin entry's health severity pip (PRD #1484 M5, reshaped by PRD #1648 D9): the
  // doc's per-severity tally. No attention (danger + unknown + warn = 0) or null renders
  // nothing. Expanded it is a CountPill (alert tone when any check is danger, else warn)
  // carrying the attention total; on the collapsed rail it becomes a severity dot on the
  // icon with sr-only text. Both name every non-zero severity in words (healthPipLabel),
  // so the severity is never colour-only. Distinct from `badge` so the Admin item's pip and
  // any future count badge would not fight over the one trailing slot.
  healthPip?: HealthDoc["counts"] | null;
}) {
  const { pathname } = useLocation();
  const motion = useNavIconMotion();
  const motionGlyph = motionKey ? sidebarMotionGlyph(motionKey) : undefined;
  const iconNode = motionGlyph ? motionGlyph() : icon;
  const active = exactOnly ? pathname === to : isNavActive(pathname, to);
  const hasBadge = badge > 0;
  const alert = badgeTone === "alert";
  const pipCount = healthPip ? healthPip.danger + healthPip.unknown + healthPip.warn : 0;
  const pip =
    healthPip && pipCount > 0
      ? { count: pipCount, danger: healthPip.danger > 0, label: healthPipLabel(healthPip) }
      : null;
  // The accessible noun: explicit override, else the per-tone default.
  const badgeNoun = badgeLabel ?? (alert || badgeTone === "warn" ? "needing attention" : "pending");
  return (
    <Link
      to={to}
      ref={motion.ref as RefObject<HTMLAnchorElement>}
      onClick={() => {
        onNavigate?.();
        if (motionGlyph) motion.onClick();
      }}
      aria-current={active ? "page" : undefined}
      title={collapsed ? label : undefined}
      className={cx(
        "group flex items-center rounded-lg text-sm transition-colors",
        // lg:py-1 tightens the desktop rail only (the mobile drawer keeps its
        // 36px touch rows): 4px per row, plus the lg: chrome trims on the nav
        // container, group headers, divider and footer, is what lets an admin's
        // full nav — both groups, three board children and the bottom cluster —
        // fit a 900px-tall laptop. Measured 2026-08-14 at 1440x900, demo data,
        // default one-pair footer: content 574px in a 597px nav (23px slack);
        // before the trims the same nav needed ~660px. Each extra pinned token
        // meter costs ~66px of footer and can push the nav back into scroll —
        // that is the user's explicit choice (sidebar_token_ids), not a layout
        // regression.
        collapsed ? "justify-center px-2.5 py-2" : "gap-2.5 px-2.5 py-1.5 lg:py-1",
        indent && !collapsed && "ml-4",
        active ? "bg-raised font-medium text-fg" : "text-muted hover:bg-raised/60 hover:text-fg",
      )}
    >
      {iconNode && (
        <span className={cx("relative text-base", active ? "text-brand" : "text-faint group-hover:text-muted")}>
          {iconNode}
          {collapsed && hasBadge && (
            <span
              aria-hidden="true"
              className={cx(
                "absolute -right-1 -top-1 h-2 w-2 rounded-full ring-2 ring-surface",
                alert ? "bg-danger" : badgeTone === "warn" ? "bg-warn" : "bg-brand",
              )}
            />
          )}
          {/* Collapsed rail: a severity dot on the Admin icon (the count moves to the
              sr-only span below, since a rail has no room for a number). */}
          {collapsed && pip && (
            <span
              aria-hidden="true"
              className={cx(
                "absolute -right-1 -top-1 h-2 w-2 rounded-full ring-2 ring-surface",
                pip.danger ? "bg-danger" : "bg-warn",
              )}
            />
          )}
        </span>
      )}
      {!collapsed && <span className="truncate">{label}</span>}
      {/* The health pip's count survives collapse as sr-only text, mirroring the badge: a
          collapsed rail is not a reason to withhold an incident count from assistive tech. */}
      {collapsed && pip && (
        <span className="sr-only">{pip.label}</span>
      )}
      {/* Expanded: the shared CountPill with the worded label, the same anatomy the Admin >
          Health tab carries so the two entry points read identically (PRD #1648 D9). */}
      {!collapsed && pip && (
        <CountPill className="ml-auto" count={pip.count} tone={pip.danger ? "alert" : "warn"} label={pip.label} />
      )}
      {/* The count SURVIVES COLLAPSE. The pill below is gated on !collapsed and the rail's
          dot is aria-hidden, so without this an assistive-tech user got no count and no
          tone at all in the collapsed rail — measured: no aria-label, empty innerText, only
          title="Workers". That is the information not being there, not a visual
          degradation, and it happens in the layout where the operator has least context.
          "The sidebar was collapsed" is not a reason to withhold an incident count.
          sr-only rather than an aria-label on the Link, so the destination name and the
          count stay separate strings rather than one run-on label. */}
      {collapsed && hasBadge && (
        <span className="sr-only">{`${badge} ${badgeLabel}`}</span>
      )}
      {!collapsed && hasBadge && (
        // The label says what the number MEANS. "3 pending" for a worker count would be
        // wrong in a way a screen-reader user could not recover from — nothing else on
        // the page would explain it. Contrast notes for every tone live in CountPill.
        <CountPill className="ml-auto" count={badge} tone={badgeTone} label={`${badge} ${badgeNoun}`} />
      )}
    </Link>
  );
}

function NavGroup({
  label,
  children,
  collapsed = false,
}: {
  // Optional: the bottom cluster (Settings / Admin / Docs) is grouped by a rule
  // alone — naming it would just restate its members, and the old single-item
  // "Configure" and "Help" headers were labels costing a row each to introduce
  // one entry each.
  label?: string;
  children: ReactNode;
  collapsed?: boolean;
}) {
  return (
    <div className="space-y-0.5">
      {collapsed || !label ? (
        // No room for a group label on the rail (and none wanted for an
        // unlabeled group); a thin rule keeps the grouping.
        <div className="mx-2.5 my-2 border-t border-edge lg:my-1.5" aria-hidden="true" />
      ) : (
        <p className="px-2.5 pb-1 pt-4 text-[11px] font-semibold uppercase tracking-wider text-faint/80 lg:pt-3">
          {label}
        </p>
      )}
      {children}
    </div>
  );
}

function SidebarContent({
  onNavigate,
  collapsed = false,
  onToggleCollapse,
  judgeTodo = 0,
  runsInProgress = 0,
  evalsInProgress = 0,
  schedulesEnabled = 0,
  schedulesParked = 0,
  workersAttention = 0,
  findingsOpen = 0,
  onOpenChangelog,
}: {
  onNavigate?: () => void;
  // Desktop-only icon-rail mode. The mobile sheet always renders expanded (it is
  // already a full-width overlay) and passes neither prop.
  collapsed?: boolean;
  onToggleCollapse?: () => void;
  // Judge to-triage count for the Judge nav badge (PRD #98). Owned by AppShell alongside
  // the other nav counts, sourced from /me/judge/stats.todo — the ONE canonical number, so
  // the badge agrees with the Judge page's To-triage tab to the digit.
  judgeTodo?: number;
  // In-progress run count for the Runs nav badge (PRD #239). Owned by AppShell alongside
  // `judgeTodo`, sourced from /me/runs/in-progress-count — the caller's non-terminal runs
  // (kind NOT IN chat/judge, Decision 4). Brand "count" tone, NOT the Workers `alert` red:
  // in-progress runs are healthy activity / a queue to get to, not "go look now".
  runsInProgress?: number;
  // In-progress eval count for the Evals nav badge: the caller's running + grading evals,
  // from /me/evals/in-progress-count. Same brand tone and noun as the Runs badge.
  evalsInProgress?: number;
  // Enabled-schedule count for the Schedules nav badge (PRD #241 M5). The caller's
  // enabled schedules (paused ones don't nag), brand "count" tone like Runs. 0 renders
  // nothing.
  schedulesEnabled?: number;
  // Parked-schedule count (PRD #1650 D6): the caller's schedules with status "error".
  // Non-zero replaces the enabled count on the Schedules badge, in the alert tone.
  schedulesParked?: number;
  // Count for the Workers nav badge (PRD #113 M6). 0 renders nothing at all — not a
  // badge showing zero, which would be a permanent ornament that means nothing.
  workersAttention?: number;
  // Open-findings count for the Findings nav badge (PRD #333 M7, D8). The caller's open
  // finding coordinates, sourced from the GET /api/findings response `open_count` meta — a
  // count source of its own. Brand "count" tone, 0 hides it.
  findingsOpen?: number;
  // Opens the app-level changelog drawer (PRD #415 M2). AppShell passes the SAME
  // callback to both SidebarContent mounts so the two footer triggers open one
  // drawer instance mounted at AppShell scope — the drawer must NOT live here.
  onOpenChangelog?: () => void;
}) {
  const { user, logout } = useAuth();
  const navigate = useNavigate();
  const location = useLocation();
  const demoMode = useDemoMode();
  // NAV_SECTIONS merged with the runtime module list (PRD #4686); re-renders when it resolves.
  const navSections = useNavSections();
  // The Admin entry's health pip (PRD #1484 M5): a severity entry point in the sidebar (D1),
  // fed by the ONE shared HealthStatusProvider — no second poll here, and a non-admin never
  // fetches (the provider's isAdmin gate leaves doc null, so no pip). NavItem derives the
  // attention total, the tone (danger dominates, else warn) and the worded label from the
  // doc's per-severity counts.
  const { doc: health } = useHealthStatus();
  // Single masked identity label (PRD #886 M3). Preserve the raw display_name ?? email
  // fallback precedence, masking whichever branch is chosen, and derive the initial from
  // the masked label so it matches the shown name (decision 7: Vlad → V, not the raw one).
  const identityLabel = user ? (user.display_name ? maskName(user.display_name, demoMode) : maskEmail(user.email, demoMode)) : "";
  const identityInitial = identityLabel[0]?.toUpperCase() ?? "?";
  const build = useBuildInfoSnapshot();
  const branding = useBranding();
  const showName = appMarkShowName(branding);
  const [repos, setRepos] = useState<Repo[]>([]);
  // connection_id → forge_type, joined web-side so board entries can show a forge
  // glyph (the Repo DTO has no forge_type). Kept separate from repos so a failed
  // connections call degrades to the Git fallback rather than blanking the boards.
  const [forgeTypeById, setForgeTypeById] = useState<Record<string, string>>({});

  // Boards in the nav mirror the user's enabled repos; refetched on navigation
  // so enabling/disabling a repo shows up without a reload.
  useEffect(() => {
    if (!user) {
      setRepos([]);
      return;
    }
    // A superseded request must not overwrite (or wipe) a newer one's result.
    let active = true;
    api
      .listRepos()
      .then(({ repos }) => {
        if (active) setRepos(repos);
      })
      .catch(() => {
        if (active) setRepos([]);
      });
    return () => {
      active = false;
    };
  }, [user, location.pathname]);

  // Connections change rarely, so this join is fetched once per session, not per
  // navigation. Failure is non-fatal: the map stays empty and every board falls
  // back to the generic Git icon.
  useEffect(() => {
    if (!user) {
      setForgeTypeById({});
      return;
    }
    let active = true;
    api
      .listConnections()
      .then(({ connections }) => {
        if (active) setForgeTypeById(Object.fromEntries(connections.map((c) => [c.id, c.forge_type])));
      })
      .catch(() => {
        if (active) setForgeTypeById({});
      });
    return () => {
      active = false;
    };
  }, [user]);

  // Resolves a nav definition's badge key to the count, tone and accessible noun the
  // sidebar renders (the NOUN says what the number MEANS; see NavItem's badgeLabel).
  const badgeProps = (key: NavBadgeKey): NavItemBadge & { badgeTone?: CountPillTone } => {
    switch (key) {
      case "runs":
        // "in progress": the noun the mock spec'd for this count. Brand tone (Decision 2),
        // not the Workers alert red.
        return { badge: runsInProgress, badgeLabel: "in progress" };
      case "evals":
        return { badge: evalsInProgress, badgeLabel: "in progress" };
      case "findings":
        return { badge: findingsOpen, badgeTone: "count", badgeLabel: "open" };
      case "schedules":
        // Any parked schedule (PRD #1650 D6) replaces the enabled count with the parked
        // count in the alert tone: a parked schedule has stopped firing until it is fixed.
        return schedulesParked > 0
          ? {
              badge: schedulesParked,
              badgeTone: "alert",
              badgeLabel: schedulesParked === 1 ? "parked schedule" : "parked schedules",
            }
          : { badge: schedulesEnabled, badgeLabel: "enabled" };
      case "workers":
        // alert, not the default count tone: red reads "go look", while the grey Judge
        // pill beside it reads "there is a queue" (Decision 2).
        return { badge: workersAttention, badgeTone: "alert", badgeLabel: "needing attention" };
      case "judge":
        // The Judge page's own tab name for this number, so the badge and the tab
        // announce the same thing.
        return { badge: judgeTodo, badgeLabel: "to triage" };
    }
  };

  const handleLogout = async () => {
    onNavigate?.();
    await logout();
    navigate("/login");
  };

  // Whether the below-wordmark "powered by" row renders, mirroring PoweredBy's
  // own gating for slot="below" (null when collapsed / no branding / mode
  // "none"; resolves to "topright" only for logo+topright, else "below"). Used
  // to trim the wordmark Link's bottom padding so the row tucks up close.
  const belowPoweredByPresent =
    !collapsed &&
    !!branding &&
    branding.brand_mode !== "none" &&
    !(branding.brand_mode === "logo" && branding.brand_placement === "topright");

  return (
    // No `frame` here: this shared root mounts inside the desktop <aside> and the
    // mobile drawer, both of which now carry `frame` themselves (PRD #1167 M4). Hall's
    // dark-remap must land on the element that carries `bg-surface` — a var set here
    // (a child) would not remap the ancestor panel's own background. SidebarContent
    // inherits the ember vars from the framed ancestor.
    <div className="flex h-full flex-col">
      {/* Header cluster: the app wordmark/logo Link and the below-wordmark "powered
          by" row share ONE bottom divider, so the border bounds the whole cluster
          rather than only the Link (issue #828). */}
      <div className="border-b border-edge">
        <Link
          to="/dashboard"
          onClick={onNavigate}
          title={collapsed ? (showName ? "uzi · uzinele întunecate" : "app logo") : undefined}
          className={cx(
            "flex items-center",
            // When the below-wordmark "powered by" row renders (its own gating,
            // mirrored here), drop the Link's bottom padding so the row tucks
            // ~4px under the tagline, matching AdminBranding's `mt-1` preview
            // (issue #866). Otherwise keep the symmetric py-4.
            collapsed
              ? "justify-center px-2 py-4"
              : cx("gap-2.5 px-4 pt-4", belowPoweredByPresent ? "pb-0" : "pb-4"),
          )}
        >
          <AppMark branding={branding} className="h-8 w-8 rounded-lg text-lg" />
          {!collapsed && (
            <>
              {showName && (
                <span className="min-w-0">
                  <span className="block text-sm font-semibold leading-tight tracking-tight">uzi</span>
                  <span className="block truncate text-[11px] leading-tight text-faint">
                    uzinele întunecate
                  </span>
                </span>
              )}
              {MOCK_MODE && (
                <span
                  title="This build runs entirely in your browser on demo data — no backend."
                  className="ml-auto rounded-md border border-brand/40 bg-brand/10 px-1.5 py-0.5 text-[10px] font-semibold uppercase tracking-wide text-brand"
                >
                  demo
                </span>
              )}
            </>
          )}
          {/* POWERED BY, top-right placement (PRD #685 M3b): logo-only, no label,
              sharing the header row. Self-gates on placement/mode/collapsed. */}
          <PoweredBy branding={branding} collapsed={collapsed} slot="topright" />
        </Link>

        {/* POWERED BY, below-wordmark placement (PRD #685 M3b, the default): a row
            under the header carrying the faint uppercase label + text or logo.
            Self-gates on placement/mode/collapsed. */}
        <PoweredBy branding={branding} collapsed={collapsed} slot="below" />
      </div>

      <nav className="flex-1 space-y-1 overflow-y-auto px-2 pb-4 lg:space-y-0.5 lg:pb-2">
        {navSections.map((section) => {
          const items = section.items
            .filter((def) => !def.adminOnly || user?.is_admin)
            .map((def) => (
              <Fragment key={def.key}>
                <NavItem
                  to={def.to}
                  icon={def.icon}
                  motionKey={def.motionKey ?? def.key}
                  label={def.label}
                  exactOnly={def.exactOnly}
                  onNavigate={onNavigate}
                  collapsed={collapsed}
                  {...(def.badge ? badgeProps(def.badge) : {})}
                  healthPip={def.healthPip ? (health?.counts ?? null) : undefined}
                />
                {/* Board children collapse into the "Repos" parent: on the rail every
                    repo would render as an identical forge glyph, so hide them and let
                    /repos stand in (Decision: reviewer #7). */}
                {def.key === "repos" &&
                  !collapsed &&
                  repos.map((r) => (
                    <NavItem
                      key={r.id}
                      to={`/repos/${r.id}/board`}
                      icon={forgeIcon(forgeTypeById[r.connection_id])}
                      label={maskRepoPath(r.path_with_namespace, demoMode)}
                      indent
                      onNavigate={onNavigate}
                    />
                  ))}
              </Fragment>
            ));
          // A labelled section whose items are all hidden (a Modules section holding only
          // admin-only entries, for a non-admin) renders nothing, not an empty heading.
          if (section.group !== null && items.length === 0) return null;
          return section.leading ? (
            <div key={section.id} className="space-y-0.5 pt-3 lg:pt-2">
              {items}
            </div>
          ) : (
            <NavGroup key={section.id} label={section.group ?? undefined} collapsed={collapsed}>
              {items}
            </NavGroup>
          );
        })}
      </nav>

      <div className="border-t border-edge">
        {/* The desktop collapse toggle used to be its own full-width row pinned above
            this footer — a whole row spent on one chevron (ux-tweaks item 1). It now
            rides the footer's user cluster as its last element in both states, past a
            hairline divider so it reads as chrome, not as part of the user's identity.
            Still persistent (not hover-only), still keyboard-reachable, and
            aria-expanded tracks the sidebar, not a popup, so screen readers announce
            the rail's state. */}
        {user &&
          (collapsed ? (
            <div className="flex flex-col items-center gap-2 px-3 py-3">
              {/* Vault status glyph (PRD #32); the lock/unlock action lives in
                  Settings and the app-wide banner. */}
              <VaultBadge compact />
              <span
                title={`${identityLabel} · ${user.is_admin ? "Administrator" : "User"}`}
                className="flex h-7 w-7 shrink-0 items-center justify-center rounded-full bg-raised text-xs font-semibold text-muted"
              >
                {identityInitial}
              </span>
              <button
                onClick={handleLogout}
                title="Log out"
                aria-label="Log out"
                className="rounded-md p-1.5 text-faint transition-colors hover:bg-raised hover:text-fg"
              >
                <LogOutIcon />
              </button>
              {onToggleCollapse && (
                <>
                  <span aria-hidden="true" className="hidden h-px w-4 bg-edge lg:block" />
                  <button
                    type="button"
                    onClick={onToggleCollapse}
                    aria-expanded={false}
                    aria-label="Expand sidebar"
                    title="Expand sidebar"
                    className="hidden rounded-md p-1.5 text-faint transition-colors hover:bg-raised hover:text-fg lg:inline-flex"
                  >
                    <ChevronRightIcon />
                  </button>
                </>
              )}
            </div>
          ) : (
            <div className="px-3 py-3 lg:py-2">
              <div className="mb-2 lg:mb-1.5">
                <VaultBadge />
              </div>
              <div className="flex items-center gap-2">
                <span className="flex h-7 w-7 shrink-0 items-center justify-center rounded-full bg-raised text-xs font-semibold text-muted">
                  {identityInitial}
                </span>
                <span className="min-w-0 flex-1">
                  <span className="block truncate text-xs font-medium text-fg">
                    {identityLabel}
                  </span>
                  <span className="block truncate text-[11px] text-faint">
                    {user.is_admin ? "Administrator" : "User"}
                  </span>
                </span>
                <button
                  onClick={handleLogout}
                  title="Log out"
                  aria-label="Log out"
                  className="rounded-md p-1.5 text-faint transition-colors hover:bg-raised hover:text-fg"
                >
                  <LogOutIcon />
                </button>
                {onToggleCollapse && (
                  <>
                    <span aria-hidden="true" className="hidden h-4 w-px bg-edge lg:block" />
                    <button
                      type="button"
                      onClick={onToggleCollapse}
                      aria-expanded={true}
                      aria-label="Collapse sidebar"
                      title="Collapse sidebar"
                      className="hidden rounded-md p-1.5 text-faint transition-colors hover:bg-raised hover:text-fg lg:inline-flex"
                    >
                      <span className="inline-flex rotate-180">
                        <ChevronRightIcon />
                      </span>
                    </button>
                  </>
                )}
              </div>
              {/* Usage micro-meters under the user block (PRD #1653 D-W2): one list
                  of accounts, Claude tokens then Codex accounts, each named under its
                  provider logo. Self-gates — renders nothing without a live reading. */}
              <SidebarUsageLimits />
            </div>
          ))}

        {/* Footer row. Server build info (GET /api/version, PRD #175): the badge
            reads "v0.6.0" / "dev"; hovering, focusing or tapping it opens the rest of
            the coordinate set. The native `title` is GONE deliberately — a browser
            tooltip firing alongside a custom popover is two overlapping panels saying
            different things. It renders nothing until the fetch resolves with a
            version, exactly as the old badge did.

            The license/author credit (issue #833) is the RIGHT-HAND item of this
            one-row footer when shown. It is gated on the build-time SHOW_LICENSE_CREDIT
            flag (default OFF, hidden) via LicenseCredit, and is NOT gated on the build
            fetch, so when enabled it renders during the /api/version load and on its
            failure alike; a rebrand or full white-label still cannot toggle it (not a
            branding setting). When the rail is collapsed there is no room for it: the
            footer falls back to just the build popover's collapsed variant. */}
        {collapsed ? (
          build?.status === "ok" &&
          build.info.version && (
            <BuildInfoPopover
              info={build.info}
              collapsed={true}
              isAdmin={!!user?.is_admin}
              fetchedAtMs={build.fetchedAtMs}
              onOpenChangelog={onOpenChangelog}
            />
          )
        ) : (
          <div className="flex items-center justify-between gap-2 border-t border-edge px-3 pb-2 pt-1">
            {build?.status === "ok" && build.info.version ? (
              <BuildInfoPopover
                info={build.info}
                collapsed={false}
                isAdmin={!!user?.is_admin}
                fetchedAtMs={build.fetchedAtMs}
                onOpenChangelog={onOpenChangelog}
              />
            ) : (
              <span aria-hidden="true" />
            )}
            <LicenseCredit />
          </div>
        )}
      </div>
    </div>
  );
}

// Public (signed-out) chrome: a minimal top bar; the sidebar only exists for
// signed-in sessions.
function PublicShell({ children }: { children: ReactNode }) {
  const branding = useBranding();
  return (
    <div className="flex min-h-screen flex-col">
      <header className="border-b border-edge">
        <div className="mx-auto flex max-w-5xl items-center justify-between px-4 py-3">
          <Link to="/" className="flex items-center gap-2 text-sm font-semibold tracking-tight">
            <AppMark branding={branding} className="h-7 w-7 rounded-lg" />
            {appMarkShowName(branding) && (
              <span>
                uzi <span className="font-normal text-faint">· uzinele întunecate</span>
              </span>
            )}
          </Link>
          <nav className="flex items-center gap-4 text-sm">
            <Link to="/docs" className="text-muted hover:text-fg">
              Docs
            </Link>
            <Link to="/login" className="text-muted hover:text-fg">
              Log in
            </Link>
            <Link
              to="/register"
              className="rounded-lg bg-brand px-3 py-1.5 text-sm font-medium text-on-brand hover:bg-brand-hover"
            >
              Register
            </Link>
          </nav>
        </div>
      </header>
      <main className="mx-auto w-full max-w-5xl flex-1 px-4 py-10">{children}</main>
      {/* License credit (issue #833) on the signed-out shell, which has no version
          row: a footer carries it here. Gated on the build-time SHOW_LICENSE_CREDIT
          flag (default OFF) via LicenseCredit, independent of any fetch. */}
      <footer className="border-t border-edge">
        <div className="mx-auto max-w-5xl px-4 py-4">
          <LicenseCredit />
        </div>
      </footer>
    </div>
  );
}

export function AppShell({ children }: { children: ReactNode }) {
  const { user, loading: authLoading } = useAuth();
  const location = useLocation();
  const navigate = useNavigate();
  // Return to a consent page after a login that could not carry ?next= (PRD #1910 D3): an OIDC
  // login always lands on "/", so /connect stored its path in sessionStorage before sending the
  // user to /login. Consumed once, and only if it is still a /connect?request=<uuid> that passes
  // safeNextPath; /connect clears the entry on load, so a password login that came back through
  // ?next= never triggers a second navigation from here.
  useEffect(() => {
    if (authLoading || !user) return;
    const back = consumePendingReturn();
    if (back) navigate(back, { replace: true });
  }, [authLoading, user, navigate]);
  const [mobileOpen, setMobileOpen] = useState(false);
  // Command menu (PRD #3875). State and shortcut live above the guest early return so the
  // hook order stays stable; the listener is active only while signed in.
  const [menuOpen, setMenuOpen] = useState(false);
  const openNavRef = useRef<HTMLButtonElement>(null);
  // The mobile bar's measured height feeds --app-bar-h (index.css), which every sticky
  // offset below the bar reads (Board toolbar, PinnedBlock). Hidden at lg+ (height 0),
  // the last measured value is kept.
  // State, not a ref object: AppShell renders <PublicShell> while signed out, so the bar
  // mounts later (after sign-in) and the effect must re-run when it appears.
  const [appBar, setAppBar] = useState<HTMLDivElement | null>(null);
  useEffect(() => {
    const bar = appBar;
    if (!bar || typeof ResizeObserver === "undefined") return;
    const write = () => {
      const h = bar.getBoundingClientRect().height;
      if (h > 0) {
        document.documentElement.style.setProperty("--app-bar-h", `${h}px`);
        // PinnedBlock's stuck observer reads its sticky `top` once; tell it the offset moved.
        window.dispatchEvent(new CustomEvent("uzi:app-bar-h"));
      }
    };
    write();
    const ro = new ResizeObserver(write);
    ro.observe(bar);
    return () => ro.disconnect();
  }, [appBar]);
  // Opening from the mobile drawer: the drawer unmounts in the same commit the menu
  // mounts, so a drawer link holding focus would vanish and Modal would record <body> as
  // the opener. Move focus to the always-present "Open navigation" button first, so Escape
  // returns somewhere real.
  const openMenu = useCallback(() => {
    if (mobileOpen) {
      openNavRef.current?.focus();
      setMobileOpen(false);
    }
    setMenuOpen(true);
  }, [mobileOpen]);
  const commandMenuApi = useMemo(() => ({ open: openMenu }), [openMenu]);
  useEffect(() => {
    if (!user) return;
    const onKeyDown = (e: KeyboardEvent) => {
      if (e.altKey || e.shiftKey || e.isComposing) return;
      // Match the typed letter, so Colemak/Dvorak users keep their own letters. The
      // physical KeyK position is only a fallback when the layout types no Latin letter
      // (e.g. Cyrillic), where e.key could never be "k".
      const typed = e.key ?? "";
      const isK = /^[a-z]$/i.test(typed) ? typed.toLowerCase() === "k" : e.code === "KeyK";
      if (!isK) return;
      if (isApplePlatform() ? !e.metaKey || e.ctrlKey : !e.ctrlKey || e.metaKey) return;
      if (menuOpen) {
        e.preventDefault();
        return;
      }
      // Another modal owns the keyboard: leave the key (and the browser default) alone.
      if (document.querySelector('[role="dialog"][aria-modal="true"]')) return;
      e.preventDefault();
      openMenu();
    };
    document.addEventListener("keydown", onKeyDown);
    return () => document.removeEventListener("keydown", onKeyDown);
  }, [user, menuOpen, openMenu]);
  // The node InShellHeader portals a page header into (PRD #3878); state, not a ref, so
  // the page re-renders once the node exists.
  const [headerSlot, setHeaderSlot] = useState<HTMLDivElement | null>(null);
  // Judge to-triage badge (PRD #98). Owned here — above the guest early return, so it
  // survives across routes and feeds both SidebarContent mounts — from
  // /me/judge/stats.todo — the ONE canonical to-triage number.
  //
  // Reading the same number is necessary but NOT sufficient for the badge to agree with the
  // Judge page's To-triage tab, and this comment used to claim otherwise (PRD #98 review
  // BLK-BADGE, measured: after a dispose the nav read 3 while the tab read 0). The poll
  // below fires on `[user, location.pathname]`, and a disposition changes neither — nor does
  // switching bucket tabs, which rewrites the SEARCH, not the pathname. Agreement therefore
  // needs a propagation channel as well as a shared source: JudgeTodoContext publishes this
  // setter, and the Judge page pushes the fresh canonical `triage.todo` it already has.
  const [judgeTodo, setJudgeTodo] = useState(0);
  // In-progress runs badge (PRD #239). Owned here alongside `judgeTodo`, from
  // /me/runs/in-progress-count — the caller's non-terminal, non-chat/judge run count.
  const [runsInProgress, setRunsInProgress] = useState(0);
  // Evals-in-progress badge. Stored with the owner id it was fetched for, so a user switch
  // can hide the previous owner's count in the very render that commits the new user.
  const [evalsState, setEvalsState] = useState<{ owner: string; count: number } | null>(null);
  const evalsInProgress = user && evalsState && evalsState.owner === user.id ? evalsState.count : 0;
  // Enabled-schedule badge (PRD #241 M5). Owned here alongside runsInProgress; the
  // caller's enabled schedules, from the owner-scoped listSchedules.
  const [schedulesEnabled, setSchedulesEnabled] = useState(0);
  // Parked-schedule badge (PRD #1650 D6), derived from the SAME listSchedules response
  // as schedulesEnabled: no extra request, and it clears on the next nav poll once the
  // schedule is fixed.
  const [schedulesParked, setSchedulesParked] = useState(0);
  // Workers needing attention: roll/provisioning failures, capacity blocks and outdated, minus muted,
  // counted server-side so this badge and the Workers page's badges cannot disagree.
  const [workersAttention, setWorkersAttention] = useState(0);
  // Open-findings badge (PRD #333 M7, D8). Owned here alongside the other nav counts, sourced
  // from the GET /api/findings response `open_count` meta (unfiltered → global open count).
  const [findingsOpen, setFindingsOpen] = useState(0);
  // Desktop sidebar collapse, persisted per browser. Initialised lazily from
  // localStorage so the first paint already matches the stored state — a
  // post-mount effect would flash the sidebar expanded then snap it collapsed.
  const [collapsed, setCollapsed] = useState(() => prefs.get(SIDEBAR_COLLAPSED_KEY, false));
  useEffect(() => {
    prefs.set(SIDEBAR_COLLAPSED_KEY, collapsed);
  }, [collapsed]);
  // Changelog drawer (PRD #415 M2). Owned HERE, not in SidebarContent, because the
  // sidebar is mounted twice (desktop rail + mobile drawer) and there must be a
  // single drawer instance; both footer triggers call the same setter. Read the
  // build snapshot from the shared module-scope promise so the drawer can mark the
  // running version — the memoisation makes this the same GET the footer already
  // issued, not a second request.
  const [changelogOpen, setChangelogOpen] = useState(false);
  const build = useBuildInfoSnapshot();
  // Branding for the mobile signed-in top bar's app mark (PRD #685 M3a). Shares the
  // one module-memoised GET with the two SidebarContent mounts.
  const branding = useBranding();

  // Judge to-triage poll (PRD #98): polled on navigation (no WS), reading the canonical
  // /me/judge/stats.todo. A failed fetch keeps the last known count rather than
  // blanking the badge.
  useEffect(() => {
    if (!user) {
      setJudgeTodo(0);
      return;
    }
    let alive = true;
    api
      .getJudgeStats()
      .then((stats) => {
        if (alive) setJudgeTodo(stats.todo);
      })
      .catch(() => {});
    return () => {
      alive = false;
    };
  }, [user, location.pathname]);

  // Runs-in-progress poll (PRD #239): the same on-navigation cadence as the Judge poll
  // above, reading /me/runs/in-progress-count. A failed fetch keeps the last known count
  // rather than blanking the badge.
  useEffect(() => {
    if (!user) {
      setRunsInProgress(0);
      return;
    }
    let alive = true;
    api
      .runsInProgressCount()
      .then(({ count }) => {
        if (alive) setRunsInProgress(count);
      })
      .catch(() => {});
    return () => {
      alive = false;
    };
  }, [user, location.pathname]);

  // Evals-in-progress poll: on-navigation like the Runs poll, keyed on the user id. A failed
  // fetch leaves the state unchanged (same owner keeps its last count). The api call is passive
  // and does not notify on 401, so a late response cannot sign out a newer owner.
  const userId = user?.id;
  useEffect(() => {
    if (!userId) {
      setEvalsState(null);
      return;
    }
    const owner = userId;
    // Owner transition: drop another owner's count so A -> B -> A cannot resurrect A's old one.
    setEvalsState((s) => (s && s.owner === owner ? s : null));
    // A response from a superseded owner or navigation is ignored.
    let alive = true;
    api
      .evalsInProgressCount()
      .then(({ count }) => {
        if (alive) setEvalsState({ owner, count });
      })
      .catch(() => {});
    return () => {
      alive = false;
    };
  }, [userId, location.pathname]);

  // Enabled-schedule poll (PRD #241 M5): the same on-navigation cadence as the Runs
  // poll above, reading the owner-scoped listSchedules and counting enabled rows, and
  // (PRD #1650 D6) parked rows, status "error", from the same response. A failed fetch
  // keeps the last known counts rather than blanking the badge.
  useEffect(() => {
    if (!user) {
      setSchedulesEnabled(0);
      setSchedulesParked(0);
      return;
    }
    let alive = true;
    api
      .listSchedules()
      .then((rows) => {
        if (!alive) return;
        setSchedulesEnabled(rows.filter((s) => s.enabled).length);
        setSchedulesParked(rows.filter((s) => s.status === "error").length);
      })
      .catch(() => {});
    return () => {
      alive = false;
    };
  }, [user, location.pathname]);

  // Workers-attention poll (PRD #113 M6). On navigation AND on a fixed interval, which
  // is deliberately more than the Judge badge does: a worker's roll fails while the
  // operator is doing something else entirely, and a badge that only refreshes on
  // navigation would stay clean through the whole incident if they happen not to move.
  //
  // NOT visibility-gated, for the same reason. A hidden tab is precisely when nobody is
  // watching the Workers page, and the badge is what is supposed to pull them back.
  // One indexed user-scoped query per tick, no forge or model call.
  //
  // A failed fetch keeps the last known count rather than blanking the badge: dropping to
  // zero on a transient error would read as "resolved", which is the one wrong answer.
  useEffect(() => {
    if (!user) {
      setWorkersAttention(0);
      return;
    }
    let alive = true;
    const load = () =>
      api
        .workerUpgradeSummary()
        .then((s) => {
          if (alive) setWorkersAttention(s.attention);
        })
        .catch(() => {});
    load();
    const t = window.setInterval(load, WORKERS_ATTENTION_POLL_MS);
    return () => {
      alive = false;
      window.clearInterval(t);
    };
  }, [user, location.pathname]);

  // Open-findings poll (PRD #333 M7, D8; PRD #1183 M4): the same on-navigation cadence as the
  // Judge poll, now reading the canonical GET /api/findings/stats `todo` with NO repo filter (the
  // global open count) rather than the deprecated backlog `open_count` meta — so the badge, the
  // Findings To-triage tab and the summary strip are one number, and the FindingsOpenContext below
  // lets the page keep the badge fresh after a dismiss without a navigation. A failed fetch keeps
  // the last known count rather than blanking the badge. NOTE on scope: while the Findings page is
  // mounted it re-scopes this badge to the active ?repo= filter through FindingsOpenContext (that
  // page's tabs, summary strip and this badge are one number PER repo scope, by design); this
  // on-navigation poll publishes the GLOBAL count and restores it on the next pathname change.
  useEffect(() => {
    if (!user) {
      setFindingsOpen(0);
      return;
    }
    let alive = true;
    api
      .getFindingsStats()
      .then((stats) => {
        if (alive) setFindingsOpen(stats.todo);
      })
      .catch(() => {});
    return () => {
      alive = false;
    };
  }, [user, location.pathname]);

  // Status favicon (PRD #70 M4): mounted here so it lives on every route incl.
  // guest and survives logout (enabled flips false → reset to the static mark).
  // It derives every state from its own runs poll (which fires while the tab is
  // hidden); no inbox count feeds it any more (PRD #1650 D5). Called before the
  // guest early return so the hook order stays stable. The base icon white-labels to the
  // branded app logo (issue #688) — appMarkImgSrc reuses the module-memoised
  // branding fetch, and applies signed-out too so a guest on a branded instance
  // still gets the branded base (no status dot).
  useFavicon({ enabled: !!user, appLogoSrc: appMarkImgSrc(branding) });

  // White-label the browser-tab title (issue #688): index.html carries the static
  // default for pre-hydration/unbranded; this effect swaps it to brand_company for a
  // full white-label. Placed before the guest early return so it applies to guests
  // too and the hook order stays stable. No cleanup/restore needed — AppShell is the
  // root shell, so the title it last set is always the correct one.
  useEffect(() => {
    document.title = brandTabTitle(branding);
  }, [branding]);

  if (!user) return <PublicShell>{children}</PublicShell>;

  // The board is the one screen that wants every pixel of width; text-heavy
  // pages read better on a measure.
  const fullBleed = /^\/repos\/[^/]+\/board/.test(location.pathname);

  return (
    // The ONE admin-health poll for the whole app (PRD #1484 M5). Mounted here, above both
    // the sidebar (the Admin pip) and the main pane (the danger banner + Overview HealthChip + the
    // Health page), so every consumer reads one provider and the isAdmin gate lives in one
    // place. A non-admin session never fetches the admin endpoint.
    <HealthStatusProvider>
      {/* The ONE GET /api/maintenance poll (PRD #3454), for every signed-in user: feeds the
          maintenance banner, the queue-reason labels and the admin card's reload. */}
      <MaintenanceProvider>
      {/* Width/padding are literal class strings in the ternary so Tailwind's JIT
          emits both — an interpolated `lg:pl-${n}` would never be scanned. */}
      <div className={cx("min-h-screen", collapsed ? "lg:pl-14" : "lg:pl-60")}>
      {/* App-wide screen-reader alert for rate-limit tone crossings (PRD #54,
          Decision 4): a visually-hidden aria-live region mounted once so a
          window crossing into warn/danger announces on any route, not only
          while the Settings meters are on screen. */}
      <RateLimitAnnouncer />
      {/* Desktop sidebar */}
      <aside
        className={cx(
          // `frame` (PRD #1167 M4) must sit on the element that CARRIES `bg-surface`:
          // Hall's dark-remap sets the --surface var on the framed element, and CSS
          // custom properties inherit to descendants, not ancestors. On SidebarContent
          // (a child) the remap never reaches this panel's own background. Inert off Hall.
          "frame fixed inset-y-0 left-0 z-30 hidden border-r border-edge bg-surface lg:block",
          collapsed ? "w-14" : "w-60",
        )}
      >
        <SidebarContent
          collapsed={collapsed}
          onToggleCollapse={() => setCollapsed((c) => !c)}
          judgeTodo={judgeTodo}
          runsInProgress={runsInProgress}
          evalsInProgress={evalsInProgress}
          schedulesEnabled={schedulesEnabled}
          schedulesParked={schedulesParked}
          workersAttention={workersAttention}
          findingsOpen={findingsOpen}
          onOpenChangelog={() => setChangelogOpen(true)}
        />
      </aside>

      {/* Mobile top bar + sheet */}
      {/* `frame` (PRD #1167 M4): the mobile top bar is separate from SidebarContent, so
          it carries its own frame marker to go ember-dark under Hall. Inert elsewhere. */}
      <div ref={setAppBar} className="frame sticky top-0 z-20 flex items-center gap-3 border-b border-edge bg-surface px-4 py-3 lg:hidden">
        <button
          ref={openNavRef}
          onClick={() => setMobileOpen(true)}
          aria-label="Open navigation"
          className="rounded-md p-1 text-muted hover:text-fg"
        >
          <MenuIcon />
        </button>
        {/* Reconciled to the same branded source as the other three surfaces
            (PRD #685 M3a): was the divergent iconless `uzi · dark factory`; now the
            shared app mark + the `uzi · uzinele întunecate` wording, honoring
            custom/white-label like the sidebar. An intended default-mode diff. */}
        <Link to="/dashboard" className="flex items-center gap-2 text-sm font-semibold tracking-tight">
          <AppMark branding={branding} className="h-7 w-7 rounded-lg text-lg" />
          {appMarkShowName(branding) && (
            <span>
              uzi <span className="font-normal text-faint">· uzinele întunecate</span>
            </span>
          )}
        </Link>
      </div>
      {mobileOpen && (
        <div className="fixed inset-0 z-40 lg:hidden">
          <div
            className="absolute inset-0 bg-black/60"
            onClick={() => setMobileOpen(false)}
            aria-hidden="true"
          />
          {/* `frame` (PRD #1167 M4) sits here (the drawer carries `bg-surface`), not on
              the SidebarContent child, so Hall's dark-remap reaches this panel's bg. */}
          <div className="frame absolute inset-y-0 left-0 w-64 border-r border-edge bg-surface shadow-2xl">
            <button
              onClick={() => setMobileOpen(false)}
              aria-label="Close navigation"
              className="absolute right-3 top-4 z-10 rounded-md p-1 text-muted hover:text-fg"
            >
              <XIcon />
            </button>
            <SidebarContent onNavigate={() => setMobileOpen(false)} judgeTodo={judgeTodo} runsInProgress={runsInProgress} evalsInProgress={evalsInProgress} schedulesEnabled={schedulesEnabled} schedulesParked={schedulesParked} workersAttention={workersAttention} findingsOpen={findingsOpen} onOpenChangelog={() => setChangelogOpen(true)} />
          </div>
        </div>
      )}

      <main className="min-w-0 px-4 py-6 sm:px-6 lg:py-8">
        <div data-page-content-column={fullBleed ? undefined : ""} className={cx(!fullBleed && "mx-auto w-full max-w-[68rem]")}>
          {/* Header slot (PRD #3878, promoted by #3877): the default Overview at /dashboard
              portals its header above the banners through InShellHeader. Empty on every
              other page, where `empty:hidden` leaves it out of layout. Its position, like
              the stack's, is fixed on every route, so neither remounts on navigation. */}
          <div ref={setHeaderSlot} className="empty:hidden" />
          {/* The app-wide banner stack (vault, maintenance, update escalation, health):
              one instance on every route, in the same tree position, so the health banners
              keep their snooze/dismiss state across navigation. */}
          <AppBanners />
          {/* The publisher for the one canonical to-triage number (PRD #98): how the Judge
              page keeps the nav badge fresh after a dispose. */}
          {/* Findings' twin of the judge channel (PRD #1183 M4): the setter lets the Findings
              page keep the nav badge fresh after a dismiss without a navigation; the value lets a
              consumer read the SAME number the badge above renders. Nested inside the judge
              provider so both channels wrap `children`. */}
          <JudgeTodoContext.Provider value={setJudgeTodo}>
            <FindingsOpenContext.Provider value={setFindingsOpen}>
              <FindingsOpenValueContext.Provider value={findingsOpen}>
                <CommandMenuContext.Provider value={commandMenuApi}>
                  <PageHeaderSlotContext.Provider value={headerSlot}>{children}</PageHeaderSlotContext.Provider>
                </CommandMenuContext.Provider>
              </FindingsOpenValueContext.Provider>
            </FindingsOpenContext.Provider>
          </JudgeTodoContext.Provider>
        </div>
      </main>

      {/* The command menu (PRD #3875), mounted only while open so its repo fetch runs once
          per open. */}
      {menuOpen && <CommandMenu isAdmin={!!user.is_admin} onClose={() => setMenuOpen(false)} />}
      {/* The ONE changelog drawer instance (PRD #415 M2). Mounted at AppShell scope,
          not inside SidebarContent, because the sidebar renders twice; both footer
          triggers set the same state. `runningVersion` is the footer's own version
          coordinate, undefined until the shared /api/version fetch settles. */}
      {changelogOpen && (
        <ChangelogDrawer
          runningVersion={build?.status === "ok" ? build.info.version : undefined}
          onClose={() => setChangelogOpen(false)}
        />
      )}
      </div>
      </MaintenanceProvider>
    </HealthStatusProvider>
  );
}
