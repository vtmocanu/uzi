package workersvc

import (
	"fmt"
	"os"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

// TestMain checks the push broker's disk scratch after the suite (issue #4910, D4). A test binary
// that runs the real broker (the LiveDB suites do) uses the process default scratch, a per-process
// temporary directory. After the suite it must hold nothing: no charge, no retry entry, no
// request directory left on disk, and no request whose I/O-error latch fired. A prepared held or
// terminal pack owns its scratch request until its Close, so a test (or a production path) that
// forgets one shows up here. The check covers only the paths the suite exercises.
func TestMain(m *testing.M) {
	code := m.Run()
	if err := pushbroker.CheckDefaultScratchQuiescent(); err != nil {
		fmt.Fprintf(os.Stderr, "workersvc tests: the broker's default scratch is not quiescent after the suite:\n%v\n", err)
		code = max(code, 1)
	}
	if err := pushbroker.CloseDefaultScratch(); err != nil {
		fmt.Fprintf(os.Stderr, "workersvc tests: closing the broker's default scratch: %v\n", err)
		code = max(code, 1)
	}
	os.Exit(code)
}
