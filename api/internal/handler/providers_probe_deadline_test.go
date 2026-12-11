package handler

import (
	"testing"
	"time"

	"github.com/vtmocanu/uzi/api/internal/providers"
)

// providerProbeWriteDeadline sizes the response write for three sequential steps plus the grace: 70 s
// with the default 20 s step timeout and 10 s grace.
func TestProviderProbeWriteDeadline(t *testing.T) {
	if got, want := providerProbeWriteDeadline(20*time.Second), 70*time.Second; got != want {
		t.Errorf("providerProbeWriteDeadline(20s) = %s, want %s with the default grace", got, want)
	}
	if got, want := providerProbeWriteDeadline(providers.DefaultProbeStepTimeout), 3*providers.DefaultProbeStepTimeout+providerProbeResponseGrace; got != want {
		t.Errorf("providerProbeWriteDeadline(default step) = %s, want %s", got, want)
	}
}
