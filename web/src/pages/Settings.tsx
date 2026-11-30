// Settings → Account & tokens: the account card (moved here from the old
// dashboard), the Anthropic token lifecycle, and the vault. Lives inside
// SettingsShell so tokens/forge/access are one discoverable area. The token
// LIST itself is AnthropicTokens (PRD #104 M6) — this page owns the fetch so the
// list and the rate-limit meters refresh together. Run-behavior defaults
// (autopilot, usage-limit park, judge, CI autofix, MR review rework) moved to the
// Run defaults tab (RunDefaults.tsx), model choices to the Models tab
// (ModelsSettings.tsx), and appearance +
// demo-mode moved to the Appearance tab (AppearanceSettings.tsx): this tab is
// who you are and what you hold, those are how your runs behave and how uzi looks.

import { useMemo, useState } from "react";
import { useAuth } from "../auth/AuthContext";
import { api } from "../lib/api";
import { errorMessage } from "../lib/apiError";
import { useAsyncData } from "../lib/useAsyncData";
import { Alert, Card, SectionTitle } from "../components/ui";
import { AnthropicTokens } from "../components/AnthropicTokens";
import { CodexCredentials } from "../components/CodexCredentials";
import { Providers } from "../components/Providers";
import { SettingsShell } from "../components/SettingsShell";
import { RateLimitCard } from "../components/RateLimitMeters";
import { CodexRateLimitCard } from "../components/CodexRateLimitMeters";
import { VaultSettings, VaultIntroduction } from "../components/VaultSettings";
import { RunEnvPanel } from "../components/RepoEnvPanel";
import { SlackNotifications } from "../components/SlackNotifications";
import { prefs } from "../lib/prefs";
import { emitSidebarTokensChanged } from "../lib/sidebarTokens";
import { useDemoMode } from "../lib/demoMode";
import { maskEmail, maskName } from "../lib/demoMask";

// One-time dismissal (per browser) of the rotate-your-legacy-token reminder.
const ROTATE_NOTICE_KEY = "uzi.vault.rotateNoticeDismissed";

export function Settings() {
  const { user, vaultMode, vaultUnlocked } = useAuth();
  const [rotateDismissed, setRotateDismissed] = useState(() => prefs.get(ROTATE_NOTICE_KEY, false));
  const dismissRotate = () => {
    prefs.set(ROTATE_NOTICE_KEY, true);
    setRotateDismissed(true);
  };
  // busy is the page-level guard the token card also respects, so two token
  // mutations cannot race each other's reloads.
  const [busy] = useState(false);
  // `error` is the load error (from the hook, as `loadError`) OR an error set by a
  // mutation handler / the token card here — the two share the one Alert slot below.
  const [error, setError] = useState("");
  const [notice, setNotice] = useState("");

  // Which non-default tokens also show on the sidebar rail (the default always
  // does). Owned here beside `secrets` so the checkbox column and the token list
  // load and reload together.
  const [sidebarTokenIds, setSidebarTokenIds] = useState<string[]>([]);
  // The Codex sibling (PRD #1209 M3): which non-default LINKED Codex accounts also
  // ride the sidebar/TUI. Owned here so the "Codex limits" card's checkboxes and the
  // one getMySettings read stay in lockstep.
  const [sidebarCodexAccountIds, setSidebarCodexAccountIds] = useState<string[]>([]);
  // Issue #3719: how a new Codex run chooses its login, from the same getMySettings read.
  // Undefined until loaded (and on a server that predates it), which hides the picker.
  const [codexAccountMode, setCodexAccountMode] = useState<string | undefined>(undefined);

  const { data, loading, error: loadError, reload } = useAsyncData(
    async ({ isCurrent }) => {
      const [{ secrets: rows }, { settings }] = await Promise.all([
        api.listSecrets(),
        api.getMySettings(),
      ]);
      if (isCurrent()) {
        setSidebarTokenIds(settings.sidebar_token_ids ?? []);
        setSidebarCodexAccountIds(settings.sidebar_codex_account_ids ?? []);
        setCodexAccountMode(settings.codex_account_mode);
      }
      // ONE listSecrets() call feeds both cards: the Anthropic slice is unchanged,
      // and the Codex slice is the union of the two Codex kinds (they share one
      // card and one default across both).
      return {
        settings,
        userId: user?.id,
        secrets: rows.filter((s) => s.kind === "anthropic_token"),
        codexSecrets: rows.filter(
          (s) => s.kind === "codex_auth" || s.kind === "openai_api_key",
        ),
      };
    },
    [user?.id],
    { fallback: "Failed to load settings", skeleton: "deps" },
  );
  const secrets = useMemo(() => data?.secrets ?? [], [data]);
  const codexSecrets = useMemo(() => data?.codexSecrets ?? [], [data]);

  // Whole-set replace over PUT /me/settings, then tell the sidebar rail (a
  // separate mount) to refetch now rather than on its next poll.
  const toggleSidebarToken = async (id: string, shown: boolean) => {
    setError("");
    const next = shown
      ? [...new Set([...sidebarTokenIds, id])]
      : sidebarTokenIds.filter((x) => x !== id);
    try {
      const { settings } = await api.putMySettings({ sidebar_token_ids: next });
      setSidebarTokenIds(settings.sidebar_token_ids ?? next);
      emitSidebarTokensChanged();
    } catch (err) {
      setError(errorMessage(err, "Failed to update the sidebar meters"));
    }
  };

  // The Codex sibling of toggleSidebarToken: a whole-set replace over PUT /me/settings
  // keyed on account_id, then the shared changed-event so the sidebar rail (a separate
  // mount) refetches now rather than on its next poll.
  const toggleSidebarCodexAccount = async (id: string, shown: boolean) => {
    setError("");
    const next = shown
      ? [...new Set([...sidebarCodexAccountIds, id])]
      : sidebarCodexAccountIds.filter((x) => x !== id);
    try {
      const { settings } = await api.putMySettings({ sidebar_codex_account_ids: next });
      setSidebarCodexAccountIds(settings.sidebar_codex_account_ids ?? next);
      emitSidebarTokensChanged();
    } catch (err) {
      setError(errorMessage(err, "Failed to update the Codex sidebar meters"));
    }
  };

  // Demo mode: per-device localStorage flag, read here so the account status card
  // below can mask the email/display name for screenshots (the toggle that sets it
  // lives on the Appearance tab). Live via useDemoMode().
  const demoMode = useDemoMode();

  return (
    <SettingsShell description="Your Anthropic tokens, OpenAI / Codex credentials, custom providers, vault, and account.">
      {(loadError || error) && <Alert message={loadError || error} />}
      {notice && <Alert tone="success" message={notice} />}

      <VaultIntroduction key={user?.id} />

      <AnthropicTokens
        secrets={secrets}
        loading={loading}
        busy={busy}
        reload={reload}
        onError={setError}
        onNotice={setNotice}
        judgeSecretId={user?.judge_anthropic_secret_id ?? null}
        sidebarTokenIds={sidebarTokenIds}
        onToggleSidebarToken={toggleSidebarToken}
      />

      {/* OpenAI / Codex credentials (PRD #1147 M3). Fed by the SAME listSecrets()
          call above; shares this page's error/notice slots and reload. */}
      <CodexCredentials
        secrets={codexSecrets}
        loading={loading}
        busy={busy}
        reload={reload}
        onError={setError}
        onNotice={setNotice}
        accountMode={codexAccountMode}
        onAccountModeChange={setCodexAccountMode}
      />

      {/* Custom providers (PRD #4320 M3). Self-contained: loads its own list and
          reports into its own alert slots. */}
      <Providers />

      {/* Codex per-account rate-limit meters (PRD #1209 M3). Self-gates: hidden when
          no subscription account is linked (an API-key-only default supplies none). The
          "Show in sidebar and TUI" checkboxes write sidebar_codex_account_ids. */}
      <CodexRateLimitCard
        vaultMode={vaultMode}
        sidebarAccountIds={sidebarCodexAccountIds}
        onToggleSidebarAccount={toggleSidebarCodexAccount}
        busy={busy}
      />

      {/* The rotate-your-legacy-token reminder (PRD #32): password protection
          applies from the save forward, never retroactively. */}
      {vaultMode !== "unprotected" && secrets.length > 0 && !rotateDismissed && (
        <div className="rounded-lg border border-info/40 bg-info/10 px-4 py-3 text-sm text-info">
          <p className="text-fg">
            <strong className="font-semibold">Protecting an older token?</strong> If you first saved
            a token before password-protection was enabled, an operator could have read it. The
            protection applies from the moment you save, not retroactively — for full protection,
            rotate the token in the Anthropic console and replace its value above.
          </p>
          <button
            type="button"
            onClick={dismissRotate}
            className="mt-2 text-xs font-medium text-brand hover:text-brand-hover"
          >
            Got it, dismiss
          </button>
        </div>
      )}

      {/* Claude rate-limit meters (PRD #53). Self-gates: hidden when no token is
          set, greyed on "unavailable", live meters once a reading lands. */}
      <RateLimitCard allDisabled={secrets.length > 0 && secrets.every((s) => s.enabled === false)} />

      <VaultSettings key={`vault-${user?.id}`} onChanged={reload} settings={data?.userId === user?.id ? data?.settings : undefined} settingsLoading={loading} settingsError={loadError} />

      {/* User-level run environment variables (PRD #4416 M4), after the vault card: plain values are withheld while it is locked. */}
      {user && (
        <Card>
          <RunEnvPanel key={`env-${user.id}`} scope={{ kind: "user" }} vaultUnlocked={vaultUnlocked} />
        </Card>
      )}

      <SlackNotifications />

      {user && (
        <Card>
          <SectionTitle>Your account</SectionTitle>
          <dl className="mt-3 divide-y divide-edge">
            {(
              [
                ["Email", maskEmail(user.email, demoMode)],
                ["Display name", user.display_name !== null ? maskName(user.display_name, demoMode) : "—"],
                ["Role", user.is_admin ? "Administrator" : "User"],
                ["Account status", user.is_active ? "Active" : "Deactivated"],
                ["Joined", new Date(user.created_at).toLocaleString()],
                ["Last login", user.last_login ? new Date(user.last_login).toLocaleString() : "—"],
              ] as [string, string][]
            ).map(([k, v]) => (
              <div key={k} className="flex justify-between py-2 text-sm">
                <dt className="text-muted">{k}</dt>
                <dd className="text-fg">{v}</dd>
              </div>
            ))}
          </dl>
        </Card>
      )}
    </SettingsShell>
  );
}
