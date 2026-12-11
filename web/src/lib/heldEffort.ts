// The effort check of a provider Test (issue #5112) is returned with the Test and never stored, so
// the row or panel that ran the Test holds it. This module decides how long that held result still
// describes what the screen would otherwise show.
//
// The row's identity tuple (revision, key state, retirement) does not change when the key is
// replaced elsewhere (another tab, `uzi provider key set`), but the stored probe then goes absent
// because the server pairs a probe with the key it tested. Holding the old Test's own probe past
// that would show the old key's results as the latest Test. The hold is therefore dropped as soon
// as a reload shows the stored probe disappear or change after the first reload that followed the
// Test. That first reload only sets the baseline, because it may legitimately bring another Test of
// the same key that finished meanwhile.

import type { ProviderEffortCheck, ProviderProbe } from "./api";

export interface HeldEffort {
  check: ProviderEffortCheck;
  // The row's identity tuple at the Test; a different tuple hides the result.
  tuple: string;
  // The Test's own probe, shown beside the check while it is held (null: the Test brought none).
  probe: ProviderProbe | null;
  // The stored probe the screen showed once the Test returned: its own probe, else the one already
  // stored. A stored probe that is no longer this exact object is a list reload.
  shown: ProviderProbe | null;
  // probed_at of the stored probe the first reload showed; null until one has.
  baseline: string | null;
}

export function heldEffort(check: ProviderEffortCheck, tuple: string, probe: ProviderProbe | null, stored: ProviderProbe | null): HeldEffort {
  return { check, tuple, probe, shown: probe ?? stored, baseline: null };
}

// reconcileHeld returns the hold as it stands against the stored probe the screen now shows: the
// same object while it still applies, a copy once the first reload sets its baseline, or null once
// the stored probe went absent or changed after that.
export function reconcileHeld(held: HeldEffort, stored: ProviderProbe | null): HeldEffort | null {
  if (held.baseline === null) {
    // Still what the Test left on screen: no reload yet.
    if (stored === held.shown) return held;
    // A reload shows no stored probe at all: what the Test tested is gone.
    if (!stored) return null;
    return { ...held, baseline: stored.probed_at };
  }
  return stored?.probed_at === held.baseline ? held : null;
}
