// Settings → Notifications (PRD #25 M3): the current user's own Slack linking.
// Shows the link status (unlinked / pending confirmation / confirmed), a per-user
// enable toggle (default on), a manual member-ID override for when the email
// auto-match misses, and a self-test DM. All writes are self-scoped — a user can
// only ever touch their own mapping. Below the toggle, a per-event-class choice
// (PRD #4849) of whether uzi pings you or only updates the live run card, then
// quiet hours (PRD #4850): a daily window during which pings wait for one summary, and the
// daily digest (#4850 M2): one DM a day at a chosen time, which Automation can wait for.

import { useRef, useState } from "react";
import { api, type SlackLink, type SlackNotifyPrefs, type SlackNotifyPrefsPatch } from "../lib/api";
import { errorMessage } from "../lib/apiError";
import { useAsyncData } from "../lib/useAsyncData";
import { Alert, Badge, type BadgeTone, Button, Card, cx, Field, Input, SectionTitle, Select, Skeleton, Toggle } from "./ui";
import { DocLink } from "./DocLink";
import { DOC_SLACK } from "../lib/doclinks";

const STATE_META: Record<SlackLink["state"], { label: string; tone: BadgeTone }> = {
  unlinked: { label: "Not linked", tone: "neutral" },
  pending: { label: "Pending confirmation", tone: "warning" },
  confirmed: { label: "Linked", tone: "ok" },
};

// WORKSPACE_ALERT maps the server-derived Slack workspace state (PRD #56) to a
// non-blocking info banner that explains why the card behaves the way it does.
// "connected" carries no banner — the link-state helpers below take over. All
// three non-connected states use tone="info" (error is deliberately softer than
// tone="danger": a temporary outage, not a user-facing failure).
const WORKSPACE_ALERT: Record<Exclude<SlackLink["workspace"], "connected">, string> = {
  unconfigured:
    "Slack isn't connected on this uzi instance yet, so notifications can't be delivered. An admin can set it up under Admin Settings → Slack.",
  connecting: "Slack is reconnecting…",
  error: "Slack is temporarily unavailable — an admin can check Admin Settings → Slack.",
};

type PrefOption = { value: string; label: string };
const PING_OR_CARD: PrefOption[] = [
  { value: "ping", label: "Ping me" },
  { value: "card_only", label: "Card only" },
];

// One row per configurable event class. Decisions, owner-action holds and account notices
// have no row: the class choices never affect them (the paragraph under the rows says so,
// and what quiet hours do to them). Automation offers Off rather than Card only, plus Digest
// only when the server knows the daily digest (#4850 M2); that option needs a saved digest time.
// The class choices a row edits; the quiet-hours fields, the digest time and the read-only zone
// have their own controls.
type ClassPrefKey = "outcome" | "progress" | "health" | "automation";
// What an in-flight save is writing: one class, the quiet window (Save), clearing it (the
// switch turned off), the decision opt-in, the digest time (Save), clearing it (its switch
// turned off), or the run card's details choice. One save at a time: every preference control
// is disabled while any of them is pending.
type SavingKey = ClassPrefKey | "quiet" | "quietOff" | "decisions" | "digest" | "digestOff" | "details";

// readPrefs adapts a preferences response. A server from before quiet hours (PRD #4850)
// sends neither the quiet fields nor the zone: the quiet fields read as off, so a missing
// time is never taken for a set one, and `quietSupported` is false (a server that knows
// quiet hours always sends tz_source), which hides the quiet-hours controls. A server from
// before the daily digest (#4850 M2) omits digest_at: it reads as off and `digestSupported`
// is false, which hides the digest row and the Digest only option. A server that knows the
// digest always sends the key, null when the digest is off. Likewise a server from before the
// run-details choice (issue #4952) omits show_run_details: it reads as off, and
// `detailsSupported` is false, which hides that checkbox. The flags are read from the raw
// response, before the defaults fill the missing fields in, on the load and again on every
// successful save.
function readPrefs(raw: SlackNotifyPrefs): {
  prefs: SlackNotifyPrefs;
  quietSupported: boolean;
  digestSupported: boolean;
  detailsSupported: boolean;
} {
  const wire: Partial<SlackNotifyPrefs> = raw;
  return {
    prefs: {
      ...raw,
      quiet_start: wire.quiet_start ?? "",
      quiet_end: wire.quiet_end ?? "",
      decisions_respect_quiet: wire.decisions_respect_quiet ?? false,
      digest_at: wire.digest_at || null,
      show_run_details: wire.show_run_details ?? false,
    },
    quietSupported: wire.tz_source !== undefined,
    digestSupported: wire.digest_at !== undefined,
    detailsSupported: wire.show_run_details !== undefined,
  };
}

// saveFailure words a refused quiet-hours or run-card save: what failed, then the server's reason.
function saveFailure(what: string, err: unknown): string {
  const reason = errorMessage(err, "");
  return reason ? `${what}: ${reason}` : `${what}. Try again.`;
}

// The window the switch offers when none was saved before: the PRD's example night.
const DEFAULT_QUIET_START = "22:00";
const DEFAULT_QUIET_END = "08:00";
const DAY_MINUTES = 24 * 60;

// The time the digest switch offers when none was saved before: the PRD's example morning.
const DEFAULT_DIGEST_AT = "08:30";
// The server's refusal when the digest is turned off while Automation waits for it. The client
// checks the same pairing first and words it the same way, so no doomed request is sent.
const DIGEST_ONLY_NEEDS_DIGEST = "Choose Ping me or Off for automation first";

const clockMinutes = (hhmm: string) => Number(hhmm.slice(0, 2)) * 60 + Number(hhmm.slice(3, 5));

// quietWindowError mirrors the server's check on a window being saved (both times set, and
// not the same time), so a pair the API would refuse never leaves the browser. "" = savable.
function quietWindowError(start: string, end: string): string {
  if (start === "" || end === "") return "Set both a start and an end time.";
  if (start === end) return "Start and end must be different times.";
  return "";
}

// digestTimeError mirrors the server's "HH:MM" rule for the digest time. "" = savable. A time
// input reports "" for an empty or unfinished entry, so that is the case a member meets.
function digestTimeError(at: string): string {
  if (at === "") return "Set a time for the digest.";
  if (!/^([01]\d|2[0-3]):[0-5]\d$/.test(at)) return "Enter the time as HH:MM, from 00:00 to 23:59.";
  return "";
}

// formatSpan renders a window length in minutes as "10 h", "9 h 30 min" or "45 min".
function formatSpan(minutes: number): string {
  const h = Math.floor(minutes / 60);
  const m = minutes % 60;
  if (h === 0) return `${m} min`;
  return m === 0 ? `${h} h` : `${h} h ${m} min`;
}

// quietSummary says in words what QuietDayStrip draws: how long the window is, and that it
// ends the next day when it crosses midnight. It does not repeat the times: the inputs show
// them in the browser's own clock format, which may be 12-hour.
function quietSummary(start: string, end: string): string {
  const s = clockMinutes(start);
  const e = clockMinutes(end);
  const span = formatSpan((e - s + DAY_MINUTES) % DAY_MINUTES);
  return e < s ? `Quiet for ${span} a day, ending the next day.` : `Quiet for ${span} a day.`;
}

const DAY_TICKS = ["00:00", "06:00", "12:00", "18:00", "24:00"];

// QuietDayStrip draws the quiet window on one day, midnight to midnight, so a window that
// crosses midnight reads as what it is: both ends of the day shaded. Decorative (aria-hidden);
// the sentence under it says the same in words.
function QuietDayStrip({ start, end }: { start: string; end: string }) {
  const s = clockMinutes(start);
  const e = clockMinutes(end);
  const spans = (s < e ? [[s, e]] : [[s, DAY_MINUTES], [0, e]]).filter(([a, b]) => b > a);
  const pct = (minutes: number) => `${(minutes / DAY_MINUTES) * 100}%`;
  return (
    <div aria-hidden="true" className="w-full max-w-sm">
      <div className="relative h-2 overflow-hidden rounded-full bg-raised ring-1 ring-edge">
        {spans.map(([a, b]) => (
          <span key={a} className="absolute inset-y-0 bg-brand" style={{ left: pct(a), width: pct(b - a) }} />
        ))}
      </div>
      <div className="relative mt-1 h-3.5 text-[10px] leading-none tabular-nums text-faint">
        {DAY_TICKS.map((tick, i) => (
          <span
            key={tick}
            className="absolute top-0"
            style={{
              left: pct(i * 6 * 60),
              transform: i === 0 ? undefined : i === DAY_TICKS.length - 1 ? "translateX(-100%)" : "translateX(-50%)",
            }}
          >
            {tick}
          </span>
        ))}
      </div>
    </div>
  );
}

const PREF_ROWS: { key: ClassPrefKey; label: string; hint: string; options: PrefOption[] }[] = [
  { key: "outcome", label: "Run finished", hint: "Completed, failed, cancelled", options: PING_OR_CARD },
  { key: "progress", label: "Progress", hint: "Milestone lines, usage-limit pause and resume", options: PING_OR_CARD },
  { key: "health", label: "Health", hint: "Stalled, looping, near deadline, waiting for a worker", options: PING_OR_CARD },
  {
    key: "automation",
    label: "Automation",
    hint: "Scheduled runs paused, CI auto-fix and MR rework stopped, judge reviews",
    options: [
      { value: "ping", label: "Ping me" },
      { value: "off", label: "Off" },
    ],
  },
];

// Automation's options on a server that knows the daily digest, in the order the design mock
// shows them (prds/mockups/4845-slack-live-run-card.html).
const AUTOMATION_WITH_DIGEST: PrefOption[] = [
  { value: "ping", label: "Ping me" },
  { value: "digest_only", label: "Digest only" },
  { value: "off", label: "Off" },
];

export function SlackNotifications() {
  const [link, setLink] = useState<SlackLink | null>(null);
  const [busy, setBusy] = useState(false);
  const [override, setOverride] = useState("");
  const [notice, setNotice] = useState("");

  // `link` is also written by the mutation handlers below (a save reflects the new
  // state without a refetch), so it stays local state and the fetcher sets it as a
  // side effect rather than being bundled into the hook's `data`.
  const { loading, error: loadError } = useAsyncData(
    async ({ isCurrent }) => {
      const { slack } = await api.getMySlack();
      if (!isCurrent()) return;
      setLink(slack);
      setOverride(slack.member_id ?? "");
    },
    [],
    { fallback: "Failed to load notification settings" },
  );
  const [error, setError] = useState("");

  const [prefs, setPrefs] = useState<SlackNotifyPrefs | null>(null);
  const [quietSupported, setQuietSupported] = useState(false);
  const [digestSupported, setDigestSupported] = useState(false);
  const [detailsSupported, setDetailsSupported] = useState(false);
  const [detailsError, setDetailsError] = useState("");
  const [saving, setSaving] = useState<SavingKey | null>(null);

  // Quiet hours are edited as a draft: the switch and the two times change locally, and only
  // Save (or turning the switch off) writes. A failed save keeps the draft. Turning the switch
  // off drops the draft; turning it back on offers the last saved window again.
  const [quietOn, setQuietOn] = useState(false);
  const [draftStart, setDraftStart] = useState("");
  const [draftEnd, setDraftEnd] = useState("");
  const [quietError, setQuietError] = useState("");
  const [quietJustSaved, setQuietJustSaved] = useState(false);
  // The last window the server confirmed, kept after the switch clears it, so turning the
  // switch on again offers it rather than whatever was being edited.
  const lastSavedWindow = useRef<{ start: string; end: string } | null>(null);

  // adoptQuiet makes the draft follow a saved window, and remembers it.
  const adoptQuiet = (p: SlackNotifyPrefs) => {
    setQuietOn(p.quiet_start !== "");
    if (p.quiet_start !== "") {
      setDraftStart(p.quiet_start);
      setDraftEnd(p.quiet_end);
      lastSavedWindow.current = { start: p.quiet_start, end: p.quiet_end };
    }
  };

  // The daily digest follows the same draft rules as quiet hours: the switch and the time
  // change locally, Save (or turning the switch off) writes, a failed save keeps the draft,
  // and turning the switch on again offers the last saved time.
  const [digestOn, setDigestOn] = useState(false);
  const [draftDigest, setDraftDigest] = useState("");
  const [digestError, setDigestError] = useState("");
  const [digestJustSaved, setDigestJustSaved] = useState(false);
  const lastSavedDigest = useRef<string | null>(null);

  // adoptDigest makes the digest draft follow a saved time, and remembers it.
  const adoptDigest = (p: SlackNotifyPrefs) => {
    const at = p.digest_at ?? null;
    setDigestOn(at !== null);
    if (at !== null) {
      setDraftDigest(at);
      lastSavedDigest.current = at;
    }
  };

  // followDigest re-adopts the digest from a save's response, because another tab may have
  // changed it since this one loaded. An unsaved digest draft stays on screen (still unsaved
  // against the new stored time); only the remembered last saved time moves. The digest
  // controls are disabled while a save is in flight, so the draft cannot change meanwhile.
  const followDigest = (saved: SlackNotifyPrefs, previous: SlackNotifyPrefs) => {
    const draftInProgress = digestOn && draftDigest !== (previous.digest_at ?? "");
    if (!draftInProgress) {
      if (saved.digest_at !== previous.digest_at) setDigestJustSaved(false);
      adoptDigest(saved);
      return;
    }
    if (saved.digest_at) lastSavedDigest.current = saved.digest_at;
  };

  const { loading: prefsLoading, error: prefsLoadError } = useAsyncData(
    async ({ isCurrent }) => {
      const loaded = readPrefs(await api.getMySlackPrefs());
      if (!isCurrent()) return;
      setPrefs(loaded.prefs);
      setQuietSupported(loaded.quietSupported);
      setDigestSupported(loaded.digestSupported);
      setDetailsSupported(loaded.detailsSupported);
      adoptQuiet(loaded.prefs);
      adoptDigest(loaded.prefs);
    },
    [],
    { fallback: "Failed to load Slack ping preferences" },
  );

  // putPrefs sends one partial update. `shown` is what the controls show while it is in
  // flight; a failure puts the previous preferences back, hands the error to `report` and
  // returns null. Returns the saved preferences on success.
  const putPrefs = async (
    key: SavingKey,
    patch: SlackNotifyPrefsPatch,
    shown: SlackNotifyPrefs,
    report: (err: unknown) => void,
  ): Promise<SlackNotifyPrefs | null> => {
    if (prefs === null) return null;
    const previous = prefs;
    setError("");
    setNotice("");
    setQuietError("");
    setDigestError("");
    setDetailsError("");
    setSaving(key);
    setPrefs(shown);
    try {
      // A save re-reads what the server supports, as the load does: a server rolled back while
      // this page is open answers without the newer fields, which hides their controls rather
      // than leaving one that sends a key the older server refuses.
      const loaded = readPrefs(await api.setMySlackPrefs(patch));
      const saved = loaded.prefs;
      setPrefs(saved);
      setQuietSupported(loaded.quietSupported);
      setDigestSupported(loaded.digestSupported);
      setDetailsSupported(loaded.detailsSupported);
      // The digest saves adopt their own result; any other save follows the stored digest too.
      if (key !== "digest" && key !== "digestOff") followDigest(saved, previous);
      return saved;
    } catch (err) {
      setPrefs(previous);
      report(err);
      return null;
    } finally {
      setSaving(null);
    }
  };

  // Saves one class (a PUT with just that key). The select shows the new value at once; a
  // failure puts the previous value back and reports the error.
  const savePref = async (key: ClassPrefKey, value: string) => {
    if (prefs === null) return;
    await putPrefs(
      key,
      { [key]: value } as SlackNotifyPrefsPatch,
      { ...prefs, [key]: value } as SlackNotifyPrefs,
      (err) => setError(errorMessage(err, "Failed to save the Slack ping preference")),
    );
  };

  // Saves the drafted window, both times in one PUT. A refusal (400, or 409 when another save
  // raced this one) says what failed and why, and keeps the draft on screen, still unsaved,
  // so the message describes the times the member can see and fix.
  const saveQuiet = async () => {
    if (prefs === null || quietWindowError(draftStart, draftEnd) !== "") return;
    const saved = await putPrefs(
      "quiet",
      { quiet_start: draftStart, quiet_end: draftEnd },
      { ...prefs, quiet_start: draftStart, quiet_end: draftEnd },
      (err) => setQuietError(saveFailure("Couldn't save quiet hours", err)),
    );
    if (saved !== null) {
      adoptQuiet(saved);
      setQuietJustSaved(true);
    }
  };

  // The switch: turning it on opens a draft of the last saved window (or the example night;
  // Save writes it); turning it off clears a saved window at once with both times "", and
  // just closes a draft that was never saved.
  const toggleQuiet = async (on: boolean) => {
    if (prefs === null) return;
    setQuietError("");
    setQuietJustSaved(false);
    if (on) {
      setQuietOn(true);
      setDraftStart(lastSavedWindow.current?.start ?? DEFAULT_QUIET_START);
      setDraftEnd(lastSavedWindow.current?.end ?? DEFAULT_QUIET_END);
      return;
    }
    setQuietOn(false);
    if (prefs.quiet_start === "") return;
    const previous = prefs;
    const saved = await putPrefs(
      "quietOff",
      { quiet_start: "", quiet_end: "" },
      { ...prefs, quiet_start: "", quiet_end: "" },
      (err) => setQuietError(saveFailure("Couldn't turn quiet hours off", err)),
    );
    adoptQuiet(saved ?? previous);
  };

  // Saves the decision opt-in at once, like the class selects.
  const saveDecisions = async (on: boolean) => {
    if (prefs === null) return;
    await putPrefs(
      "decisions",
      { decisions_respect_quiet: on },
      { ...prefs, decisions_respect_quiet: on },
      (err) => setQuietError(saveFailure("Couldn't save the decision setting", err)),
    );
  };

  // Saves the drafted digest time. A refusal says what failed and why and keeps the draft.
  const saveDigest = async () => {
    if (prefs === null || digestTimeError(draftDigest) !== "") return;
    const saved = await putPrefs(
      "digest",
      { digest_at: draftDigest },
      { ...prefs, digest_at: draftDigest },
      (err) => setDigestError(saveFailure("Couldn't save the daily digest", err)),
    );
    if (saved !== null) {
      adoptDigest(saved);
      setDigestJustSaved(true);
    }
  };

  // The digest switch: on opens a draft of the last saved time (or the example morning); off
  // clears a saved time at once with digest_at null, and just closes a never-saved draft.
  // Automation set to Digest only needs the digest, so turning it off then is refused here
  // with the server's own wording, and the switch stays on.
  const toggleDigest = async (on: boolean) => {
    if (prefs === null) return;
    setDigestError("");
    setDigestJustSaved(false);
    if (on) {
      setDigestOn(true);
      setDraftDigest(lastSavedDigest.current ?? DEFAULT_DIGEST_AT);
      return;
    }
    if (prefs.digest_at === null) {
      setDigestOn(false);
      return;
    }
    if (prefs.automation === "digest_only") {
      setDigestError(`Couldn't turn the daily digest off: ${DIGEST_ONLY_NEEDS_DIGEST}`);
      return;
    }
    setDigestOn(false);
    const previous = prefs;
    const saved = await putPrefs(
      "digestOff",
      { digest_at: null },
      { ...prefs, digest_at: null },
      (err) => setDigestError(saveFailure("Couldn't turn the daily digest off", err)),
    );
    adoptDigest(saved ?? previous);
  };

  const editDigest = (value: string) => {
    setDraftDigest(value.slice(0, 5));
    setDigestError("");
    setDigestJustSaved(false);
  };

  // Saves the run card's details choice at once, like the decision opt-in.
  const saveDetails = async (on: boolean) => {
    if (prefs === null) return;
    await putPrefs(
      "details",
      { show_run_details: on },
      { ...prefs, show_run_details: on },
      (err) => setDetailsError(saveFailure("Couldn't save the run card setting", err)),
    );
  };

  const editDraft = (which: "start" | "end", value: string) => {
    // A time input reports "HH:MM" at minute steps; a browser that adds seconds is cut back.
    const hhmm = value.slice(0, 5);
    if (which === "start") setDraftStart(hhmm);
    else setDraftEnd(hhmm);
    setQuietError("");
    setQuietJustSaved(false);
  };

  const toggleNotify = async (notify: boolean) => {
    setError("");
    setNotice("");
    setBusy(true);
    try {
      const { slack } = await api.setMySlackNotify(notify);
      setLink(slack);
    } catch (err) {
      setError(errorMessage(err, "Failed to update notifications"));
    } finally {
      setBusy(false);
    }
  };

  const saveOverride = async () => {
    setError("");
    setNotice("");
    setBusy(true);
    try {
      const { slack } = await api.setMySlackOverride(override.trim() || null);
      setLink(slack);
      setOverride(slack.member_id ?? "");
      setNotice(
        slack.member_id
          ? "Override saved. Check Slack for a confirmation DM — notifications start once you confirm it."
          : "Override cleared. uzi will fall back to matching you by email.",
      );
    } catch (err) {
      setError(errorMessage(err, "Failed to save the override"));
    } finally {
      setBusy(false);
    }
  };

  const sendTest = async () => {
    setError("");
    setNotice("");
    setBusy(true);
    try {
      await api.testMySlackDM();
      setNotice("Test DM sent. Check your Slack messages from uzi.");
    } catch (err) {
      setError(errorMessage(err, "Failed to send the test DM"));
    } finally {
      setBusy(false);
    }
  };

  const overrideDirty = link !== null && override.trim() !== (link.member_id ?? "");
  // When Slack was never configured on this instance, no control can do anything
  // useful, so every write path is disabled (the card stays visible). All other
  // workspace states leave the controls to their normal link-state rules.
  const controlsDisabled = link?.workspace === "unconfigured";
  // Every preference control follows one rule: Slack notifications on, Slack configured on
  // this instance, and no preference save in flight.
  const prefsLocked = !link?.notify || controlsDisabled;
  const prefsDisabled = prefsLocked || saving !== null;
  const quietDirty = quietOn && prefs !== null && (draftStart !== prefs.quiet_start || draftEnd !== prefs.quiet_end);
  const quietInvalid = quietOn ? quietWindowError(draftStart, draftEnd) : "";
  // Save quiet hours stays focusable while it has nothing to do or its own save is pending
  // (aria-disabled, activation ignored), so Enter on it never drops focus to the page. It is
  // natively disabled only when the whole section is locked, like the switch.
  const quietSaveBlocked = prefsDisabled || !quietDirty || quietInvalid !== "";
  // The decision opt-in follows the SAVED window, not the switch: a drafted window that was
  // never saved holds nothing back yet.
  const hasSavedWindow = prefs !== null && prefs.quiet_start !== "";
  // The digest Save follows the quiet-hours Save rules above.
  const savedDigest = prefs?.digest_at ?? null;
  const digestDirty = digestOn && draftDigest !== (savedDigest ?? "");
  const digestInvalid = digestOn ? digestTimeError(draftDigest) : "";
  const digestSaveBlocked = prefsDisabled || !digestDirty || digestInvalid !== "";
  // Digest only follows the SAVED digest time, like the decision opt-in follows the saved window.
  const hasSavedDigest = savedDigest !== null;
  // While the stored (shown) Automation is Digest only, turning the digest off is refused (toggleDigest),
  // so the digest row says so before the click rather than only after it.
  const digestLockedByAutomation = prefs?.automation === "digest_only";
  const zoneIsSlack = prefs?.tz_source === "slack";

  return (
    <Card className="space-y-5">
      <div>
        <SectionTitle>Notifications</SectionTitle>
        <p className="mt-2 text-sm text-muted">
          Get a Slack DM when a run you own starts, needs your approval, finishes with a merge
          request, or fails. uzi matches you by your account email; if that misses, set your Slack
          member ID below. Notifications only start once you confirm the link in Slack.{" "}See the{" "}
          <DocLink slug={DOC_SLACK}>Slack notifications</DocLink> guide.
        </p>
      </div>

      {(error || loadError || prefsLoadError) && <Alert message={error || loadError || prefsLoadError} />}
      {notice && <Alert tone="success" message={notice} />}

      {loading || link === null ? (
        <Skeleton className="h-24 w-full" />
      ) : (
        <>
          {link.workspace !== "connected" && (
            <Alert tone="info" message={WORKSPACE_ALERT[link.workspace]} />
          )}

          <div className="flex flex-wrap items-center gap-2 text-sm">
            <span className="text-muted">Link status</span>
            <Badge tone={STATE_META[link.state].tone} dot>
              {STATE_META[link.state].label}
            </Badge>
            {link.resolved_id && <code className="rounded bg-raised px-1 py-0.5 text-faint">{link.resolved_id}</code>}
          </div>

          {link.state === "unlinked" && (
            <p className="text-sm text-muted">
              No Slack account resolved yet. If uzi can't match your email, paste your Slack member ID
              below (Slack profile → ⋯ → Copy member ID).
            </p>
          )}

          {link.state === "pending" && link.workspace === "connected" && (
            <p className="text-sm text-muted">
              Check Slack for a confirmation DM from uzi — notifications start once you press Confirm.
            </p>
          )}

          <label className="flex items-center gap-3 text-sm">
            <input
              type="checkbox"
              className="h-4 w-4 accent-brand"
              checked={link.notify}
              disabled={busy || controlsDisabled}
              onChange={(e) => toggleNotify(e.target.checked)}
            />
            <span className="text-fg">Send me Slack notifications about my runs</span>
          </label>

          <div className="space-y-3">
            <h3 className="text-sm font-medium text-fg">Choosing what pings you</h3>
            {!link.notify && (
              <p className="text-sm text-muted">Turn on Slack notifications above to change these.</p>
            )}
            {prefsLoading ? (
              <Skeleton className="h-24 w-full" />
            ) : (
              prefs !== null && (
                <>
                  <div className="divide-y divide-edge">
                    {PREF_ROWS.map((row) => {
                      const withDigest = row.key === "automation" && digestSupported;
                      const options = withDigest ? AUTOMATION_WITH_DIGEST : row.options;
                      return (
                      <div key={row.key} className="flex flex-wrap items-center justify-between gap-3 py-2">
                        <div className="min-w-0 flex-1">
                          <label htmlFor={`slack-pref-${row.key}`} className="block text-sm font-medium text-fg">
                            {row.label}
                          </label>
                          <p id={`slack-pref-${row.key}-hint`} className="text-xs text-muted">
                            {row.hint}
                            {withDigest && !hasSavedDigest && (
                              <span className="block">Save a daily digest time below to choose Digest only.</span>
                            )}
                          </p>
                        </div>
                        <div className="flex items-center gap-2">
                          {saving === row.key && <span className="text-xs text-muted">Saving…</span>}
                          <div className="w-36">
                            <Select
                              id={`slack-pref-${row.key}`}
                              aria-describedby={`slack-pref-${row.key}-hint`}
                              value={prefs[row.key]}
                              disabled={prefsDisabled}
                              onChange={(e) => savePref(row.key, e.target.value)}
                            >
                              {options.map((o) => (
                                <option
                                  key={o.value}
                                  value={o.value}
                                  disabled={o.value === "digest_only" && !hasSavedDigest}
                                >
                                  {o.label}
                                </option>
                              ))}
                            </Select>
                          </div>
                        </div>
                      </div>
                      );
                    })}
                  </div>
                  <p className="text-sm text-muted">
                    Card only means the live run card keeps updating silently, with no thread reply.
                    {digestSupported &&
                      " Digest only means automation notices post no DM and appear in your next daily digest."}
                  </p>
                  <p className="text-sm text-muted">
                    Not affected by the choices above: decisions (plan approval, questions), holds that
                    need you, scope-capped completions, credential switches and account notices.
                    {quietSupported &&
                      " Quiet hours can hold these until the window ends, except account notices, which always post. Decisions wait only if you let them."}
                  </p>
                </>
              )
            )}
          </div>

          {!prefsLoading && prefs !== null && detailsSupported && (
            <div className="space-y-3 border-t border-edge pt-4">
              <h3 className="text-sm font-medium text-fg">Live run card</h3>
              <div className="flex items-start gap-3">
                <input
                  id="slack-run-details"
                  type="checkbox"
                  className="mt-0.5 h-4 w-4 shrink-0 accent-brand aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
                  checked={prefs.show_run_details}
                  disabled={prefsLocked}
                  aria-disabled={saving !== null || undefined}
                  aria-describedby="slack-run-details-hint"
                  onChange={(e) => {
                    // A pending save keeps this focusable but inert (see aria-disabled).
                    if (!prefsDisabled) void saveDetails(e.target.checked);
                  }}
                />
                <div className="min-w-0 flex-1">
                  <label htmlFor="slack-run-details" className={prefsLocked ? "text-sm text-faint" : "text-sm text-fg"}>
                    Show run details
                  </label>
                  <p id="slack-run-details-hint" className="max-w-prose text-xs text-muted">
                    Off: the card shows status, progress, the plan, health warnings and the deadline, the merge/pull
                    request link and controls. On: it also shows the Now note, the last activity and a details
                    line with start time, budget, harness and model, tokens and cost. Finished-run cards
                    don't change.
                  </p>
                </div>
                {saving === "details" && <span className="text-xs text-muted">Saving…</span>}
              </div>
              {detailsError && <Alert message={detailsError} />}
            </div>
          )}

          {!prefsLoading && prefs !== null && quietSupported && (
            <div className="space-y-3 border-t border-edge pt-4">
              <div className="flex items-start justify-between gap-3">
                <div className="min-w-0 flex-1">
                  <h3 className="text-sm font-medium text-fg">Quiet hours</h3>
                  <p id="slack-quiet-hint" className="mt-1 max-w-prose text-xs text-muted">
                    Pings for run outcomes, progress, health, holds that need you (including
                    scope-capped completions and credential switches) and automation set to Ping me
                    wait until the window ends, then arrive as one “While you were away” summary.
                    Account notices still post, and the live run card keeps updating.
                  </p>
                </div>
                <div className="flex items-center gap-2 pt-0.5">
                  {saving === "quietOff" && <span className="text-xs text-muted">Saving…</span>}
                  <Toggle
                    label="Quiet hours"
                    aria-describedby="slack-quiet-hint"
                    checked={quietOn}
                    disabled={prefsDisabled}
                    focusableWhenDisabled={!prefsLocked}
                    onChange={(on) => void toggleQuiet(on)}
                  />
                </div>
              </div>

              {quietOn && (
                <fieldset className="space-y-3">
                  <legend className="sr-only">Quiet hours window</legend>
                  <div className="flex flex-wrap items-end gap-3">
                    <div className="space-y-1">
                      <label htmlFor="slack-quiet-start" className="block text-xs font-medium text-muted">
                        Start
                      </label>
                      <Input
                        id="slack-quiet-start"
                        type="time"
                        step={60}
                        className="w-32 tabular-nums aria-invalid:border-danger/70 disabled:cursor-not-allowed disabled:opacity-50"
                        value={draftStart}
                        disabled={prefsDisabled}
                        aria-invalid={quietInvalid !== "" || undefined}
                        aria-describedby={quietInvalid ? "slack-quiet-invalid slack-quiet-zone" : "slack-quiet-zone"}
                        onChange={(e) => editDraft("start", e.target.value)}
                      />
                    </div>
                    <div className="space-y-1">
                      <label htmlFor="slack-quiet-end" className="block text-xs font-medium text-muted">
                        End
                      </label>
                      <Input
                        id="slack-quiet-end"
                        type="time"
                        step={60}
                        className="w-32 tabular-nums aria-invalid:border-danger/70 disabled:cursor-not-allowed disabled:opacity-50"
                        value={draftEnd}
                        disabled={prefsDisabled}
                        aria-invalid={quietInvalid !== "" || undefined}
                        aria-describedby={quietInvalid ? "slack-quiet-invalid slack-quiet-zone" : "slack-quiet-zone"}
                        onChange={(e) => editDraft("end", e.target.value)}
                      />
                    </div>
                    <div className="flex items-center gap-3">
                      <Button
                        type="button"
                        className="aria-disabled:cursor-not-allowed aria-disabled:opacity-50 aria-disabled:hover:bg-brand"
                        disabled={prefsLocked}
                        aria-disabled={(!prefsLocked && quietSaveBlocked) || undefined}
                        onClick={() => {
                          if (!quietSaveBlocked) void saveQuiet();
                        }}
                      >
                        Save quiet hours
                      </Button>
                      <span aria-live="polite" className="text-xs text-muted">
                        {saving === "quiet"
                          ? "Saving…"
                          : saving === null &&
                            quietInvalid === "" &&
                            (quietDirty ? "Not saved yet" : quietJustSaved ? "Saved" : "")}
                      </span>
                    </div>
                  </div>
                  <div>
                    {quietInvalid === "" && (
                      <div className={cx("space-y-1.5", prefsLocked && "opacity-50")}>
                        <QuietDayStrip start={draftStart} end={draftEnd} />
                        <p className="text-xs text-muted">{quietSummary(draftStart, draftEnd)}</p>
                      </div>
                    )}
                    {/* Always rendered (empty while the draft is valid), so a screen reader
                        announces the message when it appears. */}
                    <p id="slack-quiet-invalid" aria-live="polite" className="text-xs text-danger">
                      {quietInvalid}
                    </p>
                  </div>
                </fieldset>
              )}

              <p id="slack-quiet-zone" className="text-xs text-muted">
                {prefs.tz_source === "slack"
                  ? `Times use your Slack time zone: ${prefs.tz}.`
                  : "Times are using UTC: Slack did not report a time zone."}
              </p>

              {quietError && <Alert message={quietError} />}

              <div className="flex items-start gap-3">
                <input
                  id="slack-quiet-decisions"
                  type="checkbox"
                  className="mt-0.5 h-4 w-4 shrink-0 accent-brand aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
                  checked={prefs.decisions_respect_quiet}
                  disabled={prefsLocked || !hasSavedWindow}
                  aria-disabled={saving !== null || undefined}
                  aria-describedby="slack-quiet-decisions-hint"
                  onChange={(e) => {
                    // A pending save keeps this focusable but inert (see aria-disabled).
                    if (!prefsDisabled && hasSavedWindow) void saveDecisions(e.target.checked);
                  }}
                />
                <div className="min-w-0 flex-1">
                  <label
                    htmlFor="slack-quiet-decisions"
                    className={prefsLocked || !hasSavedWindow ? "text-sm text-faint" : "text-sm text-fg"}
                  >
                    Let decisions wait too
                  </label>
                  <p id="slack-quiet-decisions-hint" className="text-xs text-muted">
                    Plan approvals and questions wait too, and post to their run's thread when the window
                    ends.{!hasSavedWindow && " Save a quiet-hours window to choose this."}
                  </p>
                </div>
                {saving === "decisions" && <span className="text-xs text-muted">Saving…</span>}
              </div>
            </div>
          )}

          {!prefsLoading && prefs !== null && digestSupported && (
            <div className="space-y-3 border-t border-edge pt-4">
              <div className="flex items-start justify-between gap-3">
                <div className="min-w-0 flex-1">
                  <h3 className="text-sm font-medium text-fg">Daily digest</h3>
                  <p id="slack-digest-hint" className="mt-1 max-w-prose text-xs text-muted">
                    One DM a day: what waits on you, what finished, the latest schedule fires and
                    your usage over the last 7 days. A day with nothing to report sends none.
                    Automation set to Digest only waits for it instead of pinging.
                  </p>
                  {digestLockedByAutomation && (
                    <p id="slack-digest-locked" className="mt-1 max-w-prose text-xs text-muted">
                      Automation is set to Digest only, so the digest stays on until you change Automation.
                    </p>
                  )}
                </div>
                <div className="flex items-center gap-2 pt-0.5">
                  {saving === "digestOff" && <span className="text-xs text-muted">Saving…</span>}
                  <Toggle
                    label="Daily digest"
                    aria-describedby={
                      digestLockedByAutomation ? "slack-digest-hint slack-digest-locked" : "slack-digest-hint"
                    }
                    checked={digestOn}
                    disabled={prefsDisabled}
                    focusableWhenDisabled={!prefsLocked}
                    onChange={(on) => void toggleDigest(on)}
                  />
                </div>
              </div>

              {digestOn && (
                <fieldset className="space-y-1">
                  <legend className="sr-only">Daily digest time</legend>
                  <div className="flex flex-wrap items-end gap-3">
                    <div className="space-y-1">
                      <label htmlFor="slack-digest-at" className="block text-xs font-medium text-muted">
                        Send at
                      </label>
                      <Input
                        id="slack-digest-at"
                        type="time"
                        step={60}
                        className="w-32 tabular-nums aria-invalid:border-danger/70 disabled:cursor-not-allowed disabled:opacity-50"
                        value={draftDigest}
                        disabled={prefsDisabled}
                        aria-invalid={digestInvalid !== "" || undefined}
                        aria-describedby={digestInvalid ? "slack-digest-invalid slack-digest-zone" : "slack-digest-zone"}
                        onChange={(e) => editDigest(e.target.value)}
                      />
                    </div>
                    <div className="flex items-center gap-3">
                      <Button
                        type="button"
                        className="aria-disabled:cursor-not-allowed aria-disabled:opacity-50 aria-disabled:hover:bg-brand"
                        disabled={prefsLocked}
                        aria-disabled={(!prefsLocked && digestSaveBlocked) || undefined}
                        onClick={() => {
                          if (!digestSaveBlocked) void saveDigest();
                        }}
                      >
                        Save digest time
                      </Button>
                      <span aria-live="polite" className="text-xs text-muted">
                        {saving === "digest"
                          ? "Saving…"
                          : saving === null &&
                            digestInvalid === "" &&
                            (digestDirty ? "Not saved yet" : digestJustSaved ? "Saved" : "")}
                      </span>
                    </div>
                  </div>
                  {/* Always rendered (empty while the draft is valid), so a screen reader
                      announces the message when it appears. */}
                  <p id="slack-digest-invalid" aria-live="polite" className="text-xs text-danger">
                    {digestInvalid}
                  </p>
                </fieldset>
              )}

              <p id="slack-digest-zone" className="text-xs text-muted">
                {zoneIsSlack
                  ? `The digest time uses your Slack time zone: ${prefs.tz}.`
                  : "The digest time uses UTC: Slack did not report a time zone."}
              </p>

              {digestError && <Alert message={digestError} />}
            </div>
          )}

          <div className="space-y-3">
            <Field label="Slack member ID override" htmlFor="slack-override">
              <Input
                id="slack-override"
                placeholder="e.g. U0123ABCD — leave blank to match by email"
                value={override}
                disabled={busy || controlsDisabled}
                onChange={(e) => setOverride(e.target.value)}
              />
            </Field>
            <div className="flex flex-wrap gap-2">
              <Button type="button" disabled={busy || !overrideDirty || controlsDisabled} onClick={saveOverride}>
                Save override
              </Button>
              <Button
                type="button"
                variant="secondary"
                disabled={busy || !link.resolved_id || controlsDisabled}
                onClick={sendTest}
              >
                Send test DM
              </Button>
            </div>
            {link.state === "unlinked" && link.workspace === "connected" && (
              <p className="text-sm text-muted">
                Test DMs become available once uzi resolves your Slack account — by email match or the
                override above.
              </p>
            )}
          </div>
        </>
      )}
    </Card>
  );
}
