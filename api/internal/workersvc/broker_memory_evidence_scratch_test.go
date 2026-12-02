//go:build brokermemevidence

package workersvc

import (
	"github.com/vtmocanu/uzi/api/internal/memevidence"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

// The candidate half of the evidence harness's scratch-budget option (issue #4910 m5): the service
// evidence binary's registration of the call that boots the broker's scratch with the budgets a run
// asked for (--scratch-total, --scratch-request) before the case runs. It is a file of its own
// because broker_memory_evidence_test.go is compiled unchanged against the base tree, whose broker
// has no pushbroker.ConfigureScratch; the script's overlay for the base does not copy this one. The
// pushbroker and handler evidence binaries have the same registration in their own packages.
func init() {
	memevidence.RegisterScratchConfigurer(func(dir string, totalBytes, requestBytes int64) error {
		_, err := pushbroker.ConfigureScratch(pushbroker.ScratchConfig{Dir: dir, TotalBytes: totalBytes, RequestBytes: requestBytes})
		return err
	})
}
