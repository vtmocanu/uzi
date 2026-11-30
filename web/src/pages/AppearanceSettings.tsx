// Settings → Appearance: the per-user theme/mode/typeface control (PRD #1167
// "Lights on") and the per-device Demo-mode card. Split out of the old
// "Account & tokens" tab (Settings.tsx), which had grown to carry credentials
// AND appearance in one scroll; the discriminator mirrors the Run-defaults
// split — Account is who you are and what you hold, this tab is how uzi looks.
// Lives inside SettingsShell so it sits beside Account & tokens / Run defaults.

import { useState, useSyncExternalStore } from "react";
import { useAuth } from "../auth/AuthContext";
import { api, type UserSettingsPatch } from "../lib/api";
import { errorMessage } from "../lib/apiError";
import { Alert, Button, Card, cx, SectionTitle, Toggle } from "../components/ui";
import { SettingsShell } from "../components/SettingsShell";
import {
  applyAppearance,
  DEFAULT_SIDEBAR_MOTION,
  isTheme,
  THEME_LABELS,
  LIGHT_THEMES,
  DARK_THEMES,
  type Theme,
} from "../lib/theme";
import { useDemoMode, setDemoMode } from "../lib/demoMode";
import { useDemoShowModules, setDemoShowModules } from "../lib/demoShowModules";

// TYPEFACE_ENABLED gates the typeface control. The IBM Plex family is now bundled
// (PRD #1167 m6, @fontsource/ibm-plex-{sans,mono} imported in main.tsx), so the
// picker is live. Kept as the single on/off switch the m6 flip turned on.
const TYPEFACE_ENABLED = true;

// Appearance-mode choices: the polarity switch. "system" follows the OS, the other
// two pin a polarity ("Lights on" = light, "Lights off" = dark).
const MODE_OPTIONS: { value: string; label: string }[] = [
  { value: "system", label: "System" },
  { value: "light", label: "Lights on" },
  { value: "dark", label: "Lights off" },
];

// Typeface choices (PRD #1167 m6): the platform default or the bundled IBM Plex.
const TYPEFACE_OPTIONS: { value: string; label: string }[] = [
  { value: "system", label: "System" },
  { value: "plex", label: "IBM Plex" },
];

// Keyboard-focus ring on the appearance option cards (WCAG 2.4.7). Every card is a
// <label> wrapping an sr-only radio, so the global input:focus-visible ring lands on
// the clipped input and is invisible; project it onto the card with :has(:focus-visible).
// Same utility the AgentPicker cards use, kept identical for one focus language.
const CARD_FOCUS_RING =
  "has-[:focus-visible]:outline has-[:focus-visible]:outline-2 has-[:focus-visible]:outline-brand has-[:focus-visible]:outline-offset-2";

// prefersDarkSnapshot / subscribe back a useSyncExternalStore so the Appearance UI
// tracks the OS colour-scheme LIVE. Under "system" mode the painted theme already
// re-stamps on an OS flip (theme.ts applyAppearance's matchMedia listener); this
// keeps the Settings UI (which polarity paints, the picker dimming, the "Showing…"
// line) in step instead of stale until the next render. No-matchMedia / SSR reads false.
function prefersDarkSnapshot(): boolean {
  return typeof window !== "undefined" && !!window.matchMedia
    ? window.matchMedia("(prefers-color-scheme: dark)").matches
    : false;
}

function subscribePrefersDark(onChange: () => void): () => void {
  if (typeof window === "undefined" || !window.matchMedia) return () => {};
  const mql = window.matchMedia("(prefers-color-scheme: dark)");
  mql.addEventListener("change", onChange);
  return () => mql.removeEventListener("change", onChange);
}

function usePrefersDark(): boolean {
  return useSyncExternalStore(subscribePrefersDark, prefersDarkSnapshot, () => false);
}

// The three light themes (dawn/hall/shadow) share ONE token set in index.css
// ([data-theme="dawn"],[data-theme="hall"],[data-theme="shadow"]): the cool-steel
// ground #F2F4F7 and the rust brand #B93C0B. They differ only in WHERE the dark
// factory shows through — the console pane (dawn), the sidebar frame (hall), or
// live-run cards (shadow). DARK_FACTORY is the ember dark the factory reveals
// (index.css sets --bg to that dark ground — 8 10 15 = #080a0f, the live ember
// --bg — on .console/.frame/[data-live]), so the swatch chip matches what ships.
const LIGHT_GROUND = "#f2f4f7";
const LIGHT_BRAND = "#b93c0b";
const DARK_FACTORY = "#080a0f";

// Representative swatch colours per theme id: the ground (page background) and the
// brand accent, so each theme card previews at a glance without loading its CSS.
// Hardcoded on purpose (the live tokens live in index.css and are not readable as
// values here); a new theme adds one row alongside its theme.ts entry. `accent`
// (light themes only) names WHERE the shared light palette reveals the dark
// factory, so the three otherwise-identical light swatches read distinctly — the
// ThemePicker markup places a small dark chip accordingly.
const THEME_SWATCH: Record<
  Theme,
  { ground: string; brand: string; accent?: "console" | "frame" | "live" }
> = {
  ember: { ground: "#080a0f", brand: "#fb923c" },
  mission: { ground: "#05080f", brand: "#22d3ee" },
  dawn: { ground: LIGHT_GROUND, brand: LIGHT_BRAND, accent: "console" },
  hall: { ground: LIGHT_GROUND, brand: LIGHT_BRAND, accent: "frame" },
  shadow: { ground: LIGHT_GROUND, brand: LIGHT_BRAND, accent: "live" },
};

// ThemePicker renders a radio group of theme cards (a swatch + label each) for one
// polarity. `dimmed` reduces opacity for the polarity that cannot currently apply
// (the user can still change it — it is neither hidden nor disabled); `disabled`
// (the in-flight busy flag) actually blocks input while a save is pending.
function ThemePicker({
  groupLabel,
  themes,
  selected,
  dimmed,
  disabled,
  onPick,
}: {
  groupLabel: string;
  themes: readonly Theme[];
  selected: string;
  dimmed: boolean;
  disabled: boolean;
  onPick: (t: Theme) => void;
}) {
  return (
    <div
      role="radiogroup"
      aria-label={groupLabel}
      className={cx("grid grid-cols-2 gap-2 sm:grid-cols-3", dimmed && "opacity-60")}
    >
      {themes.map((t) => {
        const sw = THEME_SWATCH[t];
        const active = selected === t;
        return (
          <label
            key={t}
            className={cx(
              "flex items-center gap-2 rounded-lg border px-3 py-2 text-sm transition-colors",
              CARD_FOCUS_RING,
              active ? "border-brand bg-raised" : "border-edge hover:border-edge-strong",
              disabled ? "cursor-not-allowed" : "cursor-pointer",
            )}
          >
            <input
              type="radio"
              name={groupLabel}
              value={t}
              checked={active}
              disabled={disabled}
              onChange={() => onPick(t)}
              className="sr-only"
            />
            <span
              aria-hidden="true"
              className="relative flex h-5 w-8 shrink-0 overflow-hidden rounded border border-edge"
            >
              {/* Ground + brand: accurate for every theme (the three light themes
                  share one palette, so these are identical across dawn/hall/shadow). */}
              <span className="h-full w-1/2" style={{ backgroundColor: sw.ground }} />
              <span className="h-full w-1/2" style={{ backgroundColor: sw.brand }} />
              {/* Light themes only: a small dark chip placed to signal WHERE this
                  theme reveals the dark factory, so the shared palette still reads as
                  three distinct themes. Dawn = a dark console-pane block; Hall = a
                  dark sidebar strip down the left edge; Shadow = a dark live-run pill. */}
              {sw.accent === "console" && (
                <span
                  className="absolute left-1 top-1 h-2.5 w-3 rounded-sm"
                  style={{ backgroundColor: DARK_FACTORY }}
                />
              )}
              {sw.accent === "frame" && (
                <span
                  className="absolute inset-y-0 left-0 w-1.5"
                  style={{ backgroundColor: DARK_FACTORY }}
                />
              )}
              {sw.accent === "live" && (
                <span
                  className="absolute bottom-0.5 right-0.5 h-2 w-2.5 rounded-full"
                  style={{ backgroundColor: DARK_FACTORY }}
                />
              )}
            </span>
            <span className="text-fg">{THEME_LABELS[t]}</span>
          </label>
        );
      })}
    </div>
  );
}

export function AppearanceSettings() {
  const { appearance, refresh } = useAuth();

  // Appearance (PRD #1167 "Lights on"): the per-user mode + light/dark theme pair
  // + typeface, each field a tri-state override (null = inherit the instance
  // default). Every control follows one OPTIMISTIC pattern: compute the new
  // resolved appearance locally, applyAppearance immediately so the change feels
  // live, then persist and refresh; a failed save re-syncs from the server,
  // reverting the optimistic stamp. `appearanceBusy` disables the controls while a
  // request is in flight.
  const [appearanceBusy, setAppearanceBusy] = useState(false);
  const [appearanceError, setAppearanceError] = useState("");

  // Demo mode: per-device localStorage flag (NOT the server-backed appearance
  // above), so it deliberately gets its own card below Appearance rather than
  // sitting beside the "follows you across browsers" control. Live via useDemoMode().
  const demoMode = useDemoMode();
  const showModules = useDemoShowModules();

  // Optimistic local state for the sidebar-animations toggle: it flips at once and
  // clears when the save settles (success re-reads the session, failure rolls back).
  const [pendingMotion, setPendingMotion] = useState<boolean | null>(null);
  // The server-resolved sidebar_motion a successful PUT confirmed. It covers the gap
  // when the follow-up session re-read fails (refresh swallows that and leaves the
  // context stale), so the toggle, the root stamp and later saves agree with the
  // stored value. It is tied to the appearance it was confirmed against, so any new
  // session appearance supersedes it.
  const [confirmedMotion, setConfirmedMotion] = useState<{
    value: boolean;
    against: typeof appearance;
  } | null>(null);
  const confirmed = confirmedMotion?.against === appearance ? confirmedMotion.value : null;
  const defaultMotion = appearance.defaults.sidebar_motion ?? DEFAULT_SIDEBAR_MOTION;
  // An absent field from an older server follows the default, not a stored choice.
  const resolvedMotion = confirmed ?? appearance.sidebar_motion ?? defaultMotion;
  const motionChecked = pendingMotion ?? resolvedMotion;

  // The current resolved appearance as applyAppearance's argument shape; each
  // handler replaces exactly one field before stamping.
  const current = {
    mode: appearance.mode,
    light: appearance.light_theme,
    dark: appearance.dark_theme,
    typeface: appearance.typeface,
    sidebarMotion: resolvedMotion,
  };

  const saveAppearance = async (
    optimistic: {
      mode: string;
      light: string;
      dark: string;
      typeface: string;
      sidebarMotion: boolean;
    },
    patch: UserSettingsPatch,
  ) => {
    setAppearanceError("");
    // Apply immediately so the switch feels live; the server value reconciles.
    applyAppearance(optimistic);
    setAppearanceBusy(true);
    try {
      const res = await api.putMySettings(patch);
      const saved = res?.settings?.effective_sidebar_motion;
      if (typeof saved === "boolean") setConfirmedMotion({ value: saved, against: appearance });
      await refresh(); // sync overrides + re-apply the authoritative appearance
    } catch (err) {
      setAppearanceError(errorMessage(err, "Failed to save appearance"));
      // Roll the optimistic stamp (and the pre-paint cache) back locally first, so an
      // outage that also fails the session re-read cannot leave a failed choice applied
      // and cached for the next load; then reconcile with the server if it answers.
      applyAppearance(current);
      try {
        await refresh();
      } catch {
        // Session re-read failed too: the local rollback above stands.
      }
    } finally {
      setAppearanceBusy(false);
      setPendingMotion(null);
    }
  };

  const pickMode = (mode: string) =>
    saveAppearance({ ...current, mode }, { appearance_mode: mode });
  const pickLight = (light: string) =>
    saveAppearance({ ...current, light }, { light_theme: light });
  const pickDark = (dark: string) =>
    saveAppearance({ ...current, dark }, { dark_theme: dark });
  const pickTypeface = (typeface: string) =>
    saveAppearance({ ...current, typeface }, { typeface });
  const pickMotion = (sidebarMotion: boolean) => {
    setPendingMotion(sidebarMotion);
    return saveAppearance({ ...current, sidebarMotion }, { sidebar_motion: sidebarMotion });
  };
  const useInstanceDefaults = () =>
    saveAppearance(
      {
        mode: appearance.defaults.mode,
        light: appearance.defaults.light_theme,
        dark: appearance.defaults.dark_theme,
        typeface: appearance.defaults.typeface,
        // The server's compiled default, not a hardcoded off.
        sidebarMotion: defaultMotion,
      },
      {
        appearance_mode: null,
        light_theme: null,
        dark_theme: null,
        typeface: null,
        sidebar_motion: null,
      },
    );

  // Which polarity currently paints (so the other picker is dimmed). An explicit
  // mode names it; under "system" it is the OS preference, tracked reactively so an
  // OS light/dark flip re-renders this UI (not just the painted theme).
  const osDark = usePrefersDark();
  const activePolarity: "light" | "dark" =
    appearance.mode === "light"
      ? "light"
      : appearance.mode === "dark"
        ? "dark"
        : osDark
          ? "dark"
          : "light";
  const themeLabel = (id: string) => (isTheme(id) ? THEME_LABELS[id] : id);
  const activeTheme =
    activePolarity === "light" ? appearance.light_theme : appearance.dark_theme;
  const otherPolarity = activePolarity === "light" ? "dark" : "light";
  const otherTheme =
    otherPolarity === "light" ? appearance.light_theme : appearance.dark_theme;
  const otherModeLabel = otherPolarity === "light" ? "Lights on" : "Lights off";

  return (
    <SettingsShell description="How uzi looks — theme, mode, and typeface follow you across browsers; demo masking is per device.">
      <Card className="space-y-6">
        <div>
          <SectionTitle>Appearance</SectionTitle>
          <p className="mt-2 text-sm text-muted">
            How uzi looks for you. Your choices follow you across browsers. Leave
            everything untouched to track the instance defaults your admin sets, or
            use <em>Use instance defaults</em> below to clear your choices.
          </p>
        </div>

        {appearanceError && <Alert message={appearanceError} />}

        {/* MODE: the light/dark polarity switch. */}
        <div className="space-y-2">
          <p className="text-sm font-medium text-muted">Mode</p>
          <div
            role="radiogroup"
            aria-label="Appearance mode"
            className="flex flex-wrap gap-2"
          >
            {MODE_OPTIONS.map(({ value, label }) => {
              const active = appearance.mode === value;
              return (
                <label
                  key={value}
                  className={cx(
                    "rounded-lg border px-3 py-1.5 text-sm transition-colors",
                    CARD_FOCUS_RING,
                    active
                      ? "border-brand bg-raised text-fg"
                      : "border-edge text-muted hover:border-edge-strong",
                    appearanceBusy ? "cursor-not-allowed" : "cursor-pointer",
                  )}
                >
                  <input
                    type="radio"
                    name="appearance-mode"
                    value={value}
                    checked={active}
                    disabled={appearanceBusy}
                    onChange={() => pickMode(value)}
                    className="sr-only"
                  />
                  {label}
                </label>
              );
            })}
          </div>
          <p className="text-xs text-faint">
            Showing {themeLabel(activeTheme)} ({activePolarity}). {otherModeLabel}{" "}
            shows {themeLabel(otherTheme)}.
          </p>
        </div>

        {/* LIGHTS ON (light-polarity) theme picker. Dimmed when dark is painting. */}
        <div className="space-y-2">
          <p className="text-sm font-medium text-muted">Lights on theme</p>
          <ThemePicker
            groupLabel="Lights on theme"
            themes={LIGHT_THEMES}
            selected={appearance.light_theme}
            dimmed={activePolarity !== "light"}
            disabled={appearanceBusy}
            onPick={pickLight}
          />
        </div>

        {/* LIGHTS OFF (dark-polarity) theme picker. Dimmed when light is painting. */}
        <div className="space-y-2">
          <p className="text-sm font-medium text-muted">Lights off theme</p>
          <ThemePicker
            groupLabel="Lights off theme"
            themes={DARK_THEMES}
            selected={appearance.dark_theme}
            dimmed={activePolarity !== "dark"}
            disabled={appearanceBusy}
            onPick={pickDark}
          />
        </div>

        {/* TYPEFACE: live since m6 — IBM Plex is bundled (@fontsource). */}
        <div className="space-y-2">
          <p className="text-sm font-medium text-muted">Typeface</p>
          <div
            role="radiogroup"
            aria-label="Typeface"
            className={cx("flex flex-wrap gap-2", !TYPEFACE_ENABLED && "opacity-60")}
          >
            {TYPEFACE_OPTIONS.map(({ value, label }) => {
              const active = appearance.typeface === value;
              const disabled = !TYPEFACE_ENABLED || appearanceBusy;
              return (
                <label
                  key={value}
                  className={cx(
                    "rounded-lg border px-3 py-1.5 text-sm transition-colors",
                    CARD_FOCUS_RING,
                    active
                      ? "border-brand bg-raised text-fg"
                      : "border-edge text-muted",
                    disabled ? "cursor-not-allowed" : "cursor-pointer hover:border-edge-strong",
                  )}
                >
                  <input
                    type="radio"
                    name="appearance-typeface"
                    value={value}
                    checked={active}
                    disabled={disabled}
                    onChange={() => pickTypeface(value)}
                    className="sr-only"
                  />
                  {label}
                </label>
              );
            })}
          </div>
        </div>

        {/* SIDEBAR ICON ANIMATIONS: on by default, with a saved personal opt-out. */}
        <div className="flex items-center justify-between gap-4 rounded-lg border border-edge bg-raised/60 px-4 py-3">
          <div>
            <p className="text-sm font-medium text-fg">Sidebar icon animations</p>
            <p id="sidebar-motion-desc" className="mt-1 text-xs text-faint">
              Default: {defaultMotion ? "on" : "off"}. Plays a small one-shot animation when you click a sidebar icon (or press
              Enter on it). Respects your system&apos;s reduced-motion setting.
            </p>
          </div>
          <Toggle
            checked={motionChecked}
            onChange={pickMotion}
            label="Sidebar icon animations"
            disabled={appearanceBusy}
            focusableWhenDisabled
            aria-describedby="sidebar-motion-desc"
          />
        </div>

        <div className="border-t border-edge pt-4">
          <Button
            variant="secondary"
            size="sm"
            disabled={appearanceBusy}
            onClick={useInstanceDefaults}
          >
            Use instance defaults
          </Button>
        </div>
      </Card>

      {/* Demo mode (PRD #886). Deliberately its OWN card below Appearance so it is
          not confused with the server-backed theme control that "follows you across
          browsers" — this one is per-device (localStorage) and screenshot-only. */}
      <Card className="space-y-5">
        <div>
          <SectionTitle>Demo mode</SectionTitle>
          <p id="demo-mode-desc" className="mt-2 text-sm text-muted">
            This device only. Masks emails, repo names, forge host, and other
            identifying info for screenshots. Hides instance branding (logos and
            company name). Doesn&apos;t change
            your data or affect anyone else.
          </p>
        </div>

        <div className="flex items-center justify-between rounded-lg border border-edge bg-raised/60 px-4 py-3">
          <span className="text-sm font-medium text-fg">
            Demo mode: {demoMode ? "On" : "Off"}
          </span>
          <Toggle
            checked={demoMode}
            onChange={setDemoMode}
            label="Demo mode"
            aria-describedby="demo-mode-desc"
          />
        </div>

        <div className="flex items-center justify-between rounded-lg border border-edge bg-raised/60 px-4 py-3">
          <div>
            <span className="text-sm font-medium text-fg">Show modules in demo mode</span>
            <p id="demo-show-modules-desc" className="mt-1 text-xs text-muted">
              Off by default: while demo mode is on, runtime module entries are hidden from
              the sidebar and command menu. Module pages are not masked.
            </p>
          </div>
          <Toggle
            checked={showModules}
            onChange={setDemoShowModules}
            label="Show modules in demo mode"
            disabled={!demoMode}
            aria-describedby="demo-show-modules-desc"
          />
        </div>
      </Card>
    </SettingsShell>
  );
}
