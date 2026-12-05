// @vitest-environment jsdom
import { afterEach, describe, it, expect, vi } from "vitest";

// #4850 M2: the mock's PUT /api/me/slack/prefs mirrors the handler's digest rules, so mock
// mode can drive the Settings → Notifications digest row with the server's own refusals. Each
// test reloads the module so the in-memory preferences start from the default (no digest).

async function reload() {
  vi.resetModules();
  return (await import("./mockApi")).mockApi;
}

// refusal returns the message of a 400 the call rejects with. It reads the shape rather than
// instanceof ApiError: resetModules gives every reload its own ApiError class.
async function refusal(p: Promise<unknown>): Promise<string> {
  const err = (await p.then(
    () => null,
    (e: unknown) => e,
  )) as { status?: number; message?: string } | null;
  expect(err?.status).toBe(400);
  return err?.message ?? "";
}

afterEach(() => vi.resetModules());

describe("mockApi — Slack daily digest preferences (#4850 M2)", () => {
  it("reports the digest off as null by default", async () => {
    const api = await reload();
    const prefs = await api.getMySlackPrefs();
    expect(prefs.digest_at).toBeNull();
    expect("digest_at" in prefs).toBe(true);
  });

  it("sets, keeps and clears the digest time", async () => {
    const api = await reload();
    expect((await api.setMySlackPrefs({ digest_at: "08:30" })).digest_at).toBe("08:30");
    // An absent key keeps the stored time.
    expect((await api.setMySlackPrefs({ progress: "card_only" })).digest_at).toBe("08:30");
    expect((await api.setMySlackPrefs({ digest_at: null })).digest_at).toBeNull();
    await api.setMySlackPrefs({ digest_at: "09:00" });
    expect((await api.setMySlackPrefs({ digest_at: "" })).digest_at).toBeNull();
    // digest_at alone satisfies the at-least-one rule, null included.
    expect((await api.setMySlackPrefs({ digest_at: null })).digest_at).toBeNull();
  });

  it("refuses a digest time that is not HH:MM, keeping the stored one", async () => {
    const api = await reload();
    await api.setMySlackPrefs({ digest_at: "08:30" });
    for (const bad of ["8:30", "24:00", "08:30:00", "soon"]) {
      expect(await refusal(api.setMySlackPrefs({ digest_at: bad }))).toBe(
        "digest_at must be a time as HH:MM, from 00:00 to 23:59, or null to turn the daily digest off",
      );
    }
    expect((await api.getMySlackPrefs()).digest_at).toBe("08:30");
  });

  it("refuses Digest only without a digest time", async () => {
    const api = await reload();
    expect(await refusal(api.setMySlackPrefs({ automation: "digest_only" }))).toBe(
      "Set a daily digest time before choosing Digest only for automation",
    );
    expect((await api.getMySlackPrefs()).automation).toBe("ping");
  });

  it("accepts Digest only together with a digest time in one PUT", async () => {
    const api = await reload();
    const saved = await api.setMySlackPrefs({ automation: "digest_only", digest_at: "07:15" });
    expect(saved.automation).toBe("digest_only");
    expect(saved.digest_at).toBe("07:15");
  });

  it("refuses turning the digest off while Automation is Digest only, writing nothing", async () => {
    const api = await reload();
    await api.setMySlackPrefs({ automation: "digest_only", digest_at: "07:15" });
    expect(await refusal(api.setMySlackPrefs({ digest_at: null }))).toBe("Choose Ping me or Off for automation first");
    expect(await refusal(api.setMySlackPrefs({ digest_at: null, progress: "card_only" }))).toBe(
      "Choose Ping me or Off for automation first",
    );
    const kept = await api.getMySlackPrefs();
    expect(kept).toMatchObject({ automation: "digest_only", digest_at: "07:15", progress: "ping" });
    // Choosing Off and turning the digest off in one PUT is fine.
    expect(await api.setMySlackPrefs({ automation: "off", digest_at: null })).toMatchObject({
      automation: "off",
      digest_at: null,
    });
  });

  it("names digest_at in the empty-body refusal", async () => {
    const api = await reload();
    expect(await refusal(api.setMySlackPrefs({}))).toBe(
      "at least one of outcome, progress, health, automation, quiet_start with quiet_end, decisions_respect_quiet, digest_at, or show_run_details is required",
    );
  });
});
