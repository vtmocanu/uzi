package settings

// This file holds the run-extension cap accessor and its write-time validator
// (PRD #1189 M1). It is split from settings_health.go because its bounds differ:
// an extension cap is 0 (disabled) or [1h, 7d], NOT the health seconds range, so it
// cannot reuse validateHealthSeconds.

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// ErrRunExtensionCapUnavailable is what RunExtensionCapSecondsFromRows returns for a nil cache:
// there is no ENV overlay to resolve the rows against. Callers refuse the extend and never
// substitute a number.
var ErrRunExtensionCapUnavailable = errors.New("run_extension_cap_seconds unavailable")

// runExtensionCapSecondsMin / runExtensionCapSecondsMax bound the per-request extension maximum
// (PRD #1189 D3, #2735): a value must be 0 (extending disabled) or within [min, max]. A cap under
// an hour is noise; over a week is effectively no cap.
const (
	runExtensionCapSecondsMin = 3600   // 1h
	runExtensionCapSecondsMax = 604800 // 7d
)

// RunExtensionCapSeconds returns the PER-REQUEST maximum of extra wall-clock seconds an owner
// may grant a run in one Extend (PRD #1189, #2735); the cumulative total is not capped by it.
// 0 means extending is disabled instance-wide.
func (c *Cache) RunExtensionCapSeconds(ctx context.Context) (int, error) {
	return c.intSetting(ctx, KeyRunExtensionCapSeconds)
}

// RunExtensionCapSecondsFromRows resolves authoritative transaction rows to the per-request
// extension maximum with the same precedence and junk tolerance as RunExtensionCapSeconds: ENV
// over the DB row over the compiled-in default, and an unparseable effective value becomes the
// compiled-in default, exactly as intSetting does. The caller must read rows (ListAppSettings)
// after taking shared settings admission (store.LockSettingsAdmission) in the same transaction;
// this method never consults the cache, so a stale snapshot can never answer it. A nil receiver is
// an error, so an unwired cache behind an interface fails closed instead of panicking.
func (c *Cache) RunExtensionCapSecondsFromRows(rows []store.AppSetting) (int, error) {
	if c == nil {
		return 0, fmt.Errorf("%w: no settings cache", ErrRunExtensionCapUnavailable)
	}
	m := make(map[string]string, len(rows))
	for _, row := range rows {
		m[row.Key] = row.Value
	}
	n, err := strconv.Atoi(strings.TrimSpace(c.effective(KeyRunExtensionCapSeconds, m)))
	if err != nil {
		n, _ = strconv.Atoi(Defaults[KeyRunExtensionCapSeconds])
	}
	return n, nil
}

// validateExtensionCapSeconds is the write-time gate for the per-request extension maximum (PRD #1189 D3):
// a base-10 integer that is either 0 (disable extending) or within
// [runExtensionCapSecondsMin, runExtensionCapSecondsMax]. Negatives, non-integers, 1–3599,
// and values above 7 days are rejected. Bounds differ from validateHealthSeconds, so
// it is a separate validator by design, not a reuse.
func validateExtensionCapSeconds(value string) error {
	n, err := strconv.Atoi(strings.TrimSpace(value))
	if err != nil {
		return errors.New("must be a whole number of seconds")
	}
	if n == 0 {
		return nil
	}
	if n < runExtensionCapSecondsMin || n > runExtensionCapSecondsMax {
		return fmt.Errorf("must be 0 (disabled) or between %d and %d seconds", runExtensionCapSecondsMin, runExtensionCapSecondsMax)
	}
	return nil
}
