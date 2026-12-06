package store_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/store"
)

// proCheckRunEndFlag checks the with_run_end flag on two complete PR outcomes documents: with the
// flag off the run_end member is the empty aggregate, with it on the fixture measured something.
// Both documents go through store.DecodeAnalyticsPROutcomesDoc, which refuses a null or missing
// member, so a null run_end can never pass as the zero value.
func proCheckRunEndFlag(offRaw, onRaw []byte) error {
	off, err := store.DecodeAnalyticsPROutcomesDoc(offRaw)
	if err != nil {
		return fmt.Errorf("document without the run end: %w", err)
	}
	on, err := store.DecodeAnalyticsPROutcomesDoc(onRaw)
	if err != nil {
		return fmt.Errorf("document with the run end: %w", err)
	}
	if re := off.RunEnd; re.Measured != 0 || re.NoRunEnd != 0 || re.P50 != nil || re.P90 != nil || re.Provider != 0 || re.ObservationFallback != 0 {
		return fmt.Errorf("run_end without the run end = %+v, want measured 0, no_run_end 0, null percentiles", re)
	}
	if re := on.RunEnd; re.Measured+re.NoRunEnd == 0 || re.P50 == nil {
		return fmt.Errorf("run_end with the run end = %+v; the fixture must measure something for the comparison to mean anything", re)
	}
	return nil
}

func TestPROCheckRunEndFlag(t *testing.T) {
	const (
		off = `{"history_start": null, "buckets": [], "merge_days": 0, "run_end": {"measured": 0, "no_run_end": 0, "p50": null, "p90": null, "provider": 0, "observation_fallback": 0}}`
		on  = `{"history_start": null, "buckets": [], "merge_days": 0, "run_end": {"measured": 2, "no_run_end": 1, "p50": 200.5, "p90": 840, "provider": 1, "observation_fallback": 1}}`
	)
	if err := proCheckRunEndFlag([]byte(off), []byte(on)); err != nil {
		t.Fatalf("valid pair refused: %v", err)
	}
	nullOff := strings.Replace(off, `"run_end": {"measured": 0, "no_run_end": 0, "p50": null, "p90": null, "provider": 0, "observation_fallback": 0}`, `"run_end": null`, 1)
	if nullOff == off {
		t.Fatal("fixture: the run_end replacement did not apply")
	}
	if err := proCheckRunEndFlag([]byte(nullOff), []byte(on)); err == nil || !strings.Contains(err.Error(), "run_end") {
		t.Errorf("off document with run_end null: err = %v, want an error naming run_end", err)
	}
	// The flag-off aggregate must be empty, and the flag-on one must have measured something.
	if err := proCheckRunEndFlag([]byte(on), []byte(on)); err == nil {
		t.Error("an off document that measured merges was accepted")
	}
	if err := proCheckRunEndFlag([]byte(off), []byte(off)); err == nil {
		t.Error("an on document that measured nothing was accepted")
	}
}
