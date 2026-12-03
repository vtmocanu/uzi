package pushbroker

import (
	"fmt"
	"os"
	"testing"
)

// TestMain is the suites' leak check (issue #4910 D4). After every test has run, the process
// default scratch, which every test that does not bring its own Scratch publishes through, must
// hold nothing: no charge, no retry entry, no req-* directory, and no request whose I/O-error
// latch fired. A missed Close on a prepared pack, a release that never ran or a disk error the
// normal paths should never see turns the whole run red here, with the reason on stderr.
// Tests that latch on purpose pass their own Options.Scratch, so this check never trips on them.
func TestMain(m *testing.M) {
	code := m.Run()
	if err := CheckDefaultScratchQuiescent(); err != nil {
		fmt.Fprintf(os.Stderr, "pushbroker tests: the default scratch is not quiescent after the suite:\n%v\n", err)
		code = max(code, 1)
	}
	if err := CloseDefaultScratch(); err != nil {
		fmt.Fprintf(os.Stderr, "pushbroker tests: closing the default scratch: %v\n", err)
		code = max(code, 1)
	}
	os.Exit(code)
}
