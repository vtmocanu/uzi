//go:build brokermemevidence

package pushbroker_test

import (
	"github.com/vtmocanu/uzi/api/internal/memevidence"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

// The candidate half of the evidence harness's scratch-budget option (issue #4910 m5). A run that
// passes --scratch-total and --scratch-request to scripts/broker-mem-evidence.sh asks the case child
// to boot the broker's scratch with those budgets before the case runs: this registers the call that
// does it (pushbroker.ConfigureScratch, which the base tree's broker, 6e8d7ab5d, does not have).
//
// It is a file of its own, and the script's harness overlay for the base tree does not copy it, because
// memory_evidence_test.go is compiled unchanged against both trees and so cannot name ConfigureScratch.
// The handler and workersvc evidence binaries have the same registration, each in its own package.
func init() {
	memevidence.RegisterScratchConfigurer(func(dir string, totalBytes, requestBytes int64) error {
		_, err := pushbroker.ConfigureScratch(pushbroker.ScratchConfig{Dir: dir, TotalBytes: totalBytes, RequestBytes: requestBytes})
		return err
	})
}
