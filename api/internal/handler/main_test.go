package handler

import (
	"fmt"
	"os"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

// TestMain checks the push broker's disk scratch after the suite (issue #4910, D4). The LiveDB
// end-to-end suites run the real pushbroker.Publish, which uses the process default scratch (a
// per-process temporary directory the suite must not leave behind). After the suite that scratch
// must hold nothing: no charge, no retry entry, no request directory on disk, and no request whose
// I/O-error latch fired. Tests that build their own *pushbroker.Scratch close it themselves. The
// check covers only the paths the suite exercises.
func TestMain(m *testing.M) {
	code := m.Run()
	if err := pushbroker.CheckDefaultScratchQuiescent(); err != nil {
		fmt.Fprintf(os.Stderr, "handler tests: the broker's default scratch is not quiescent after the suite:\n%v\n", err)
		code = max(code, 1)
	}
	if err := pushbroker.CloseDefaultScratch(); err != nil {
		fmt.Fprintf(os.Stderr, "handler tests: closing the broker's default scratch: %v\n", err)
		code = max(code, 1)
	}
	os.Exit(code)
}
