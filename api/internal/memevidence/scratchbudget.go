//go:build brokermemevidence

package memevidence

import (
	"errors"
	"fmt"
	"os"
	"strconv"
)

// The scratch budget a run can ask for (issue #4910 m5). Without it the candidate's broker runs on
// its unconfigured default (total 2 GiB, request 1 GiB: newAutoScratch in
// api/internal/pushbroker/scratch.go), which is not what the Helm chart sets. With
// --scratch-total and --scratch-request the driver passes the two budgets into the container
// (EnvScratchTotalBytes, EnvScratchRequestBytes), and the child boots the broker's scratch with them
// before the case runs.
//
// This package cannot call the broker itself: it is built unchanged against the base tree
// (6e8d7ab5d), whose broker has no pushbroker.ConfigureScratch. Each package under test therefore
// registers the call from a test file only the candidate has (the *_scratch_test.go next to its
// evidence file). A binary without one refuses a case that asks for a budget.

// ScratchConfigurer boots the broker's scratch under dir with the given budgets and installs it as
// the broker's process default (pushbroker.ConfigureScratch).
type ScratchConfigurer func(dir string, totalBytes, requestBytes int64) error

var scratchConfigurer ScratchConfigurer

// RegisterScratchConfigurer registers the configurer of the test binary. Call it from an init
// function of a test file that exists only in the candidate tree.
func RegisterScratchConfigurer(fn ScratchConfigurer) { scratchConfigurer = fn }

// ValidateScratchBudget checks a pair of budgets the way the broker does (both positive, the request
// no larger than the total) and that they are given together; both zero means none asked for.
func ValidateScratchBudget(total, request int64) error {
	switch {
	case total == 0 && request == 0:
		return nil
	case total <= 0 || request <= 0:
		return fmt.Errorf("--scratch-total and --scratch-request must both be given and positive (total %d, request %d)", total, request)
	case request > total:
		return fmt.Errorf("--scratch-request %d exceeds --scratch-total %d", request, total)
	}
	return nil
}

// requestedScratch reads the budgets the driver passed. ok is false when neither variable is set (the
// broker keeps its unconfigured default); err reports one set without the other or a value the
// broker would refuse.
func requestedScratch() (total, request int64, ok bool, err error) {
	ts, haveT := os.LookupEnv(EnvScratchTotalBytes)
	rs, haveR := os.LookupEnv(EnvScratchRequestBytes)
	if !haveT && !haveR {
		return 0, 0, false, nil
	}
	if !haveT || !haveR {
		return 0, 0, true, fmt.Errorf("%s and %s must be set together", EnvScratchTotalBytes, EnvScratchRequestBytes)
	}
	total, terr := strconv.ParseInt(ts, 10, 64)
	request, rerr := strconv.ParseInt(rs, 10, 64)
	if err := errors.Join(terr, rerr); err != nil {
		return 0, 0, true, fmt.Errorf("the requested scratch budget %q / %q is not two integers: %w", ts, rs, err)
	}
	if total <= 0 || request <= 0 || request > total {
		return 0, 0, true, fmt.Errorf("the requested scratch budget is invalid: total %d, request %d (both must be positive, the request at most the total)", total, request)
	}
	return total, request, true, nil
}

// configureScratch is the child's first step: when the run asked for a scratch budget it boots the
// broker's scratch with it under the child's TMPDIR, so what the broker logs at boot is that
// budget and the record's scratch.budget can say so. A run that asked for none leaves the broker
// to create its unconfigured default at the first publish, as before.
func configureScratch() error {
	total, request, ok, err := requestedScratch()
	if err != nil {
		return err
	}
	if !ok {
		return nil
	}
	if scratchConfigurer == nil {
		return fmt.Errorf("the run asked for a scratch budget (total %d, request %d), but this test binary registered no scratch configurer: "+
			"the option is candidate-only, because the base tree's broker has no pushbroker.ConfigureScratch", total, request)
	}
	if err := scratchConfigurer(os.TempDir(), total, request); err != nil {
		return fmt.Errorf("configure the broker scratch (total %d, request %d): %w", total, request, err)
	}
	return nil
}
