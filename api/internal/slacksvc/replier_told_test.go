package slacksvc

import (
	"testing"
	"time"
)

// An expired coalesce entry is evicted the next time a notice is considered; a
// live one is kept.
func TestShouldTellEvictsExpiredToldEntries(t *testing.T) {
	r := NewReplier(nil, nil, &fakePoster{}, nil)
	r.mu.Lock()
	r.told["UOLD:kind"] = time.Now().Add(-2 * coalesceTTL)
	r.told["ULIVE:kind"] = time.Now()
	r.mu.Unlock()

	if !r.shouldTell("UNEW", "kind") {
		t.Fatal("a first notice must be told")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.told["UOLD:kind"]; ok {
		t.Fatal("the expired entry must be evicted")
	}
	if _, ok := r.told["ULIVE:kind"]; !ok {
		t.Fatal("a live entry must be kept")
	}
}
