package config

import (
	"fmt"
	"os"
	"strconv"
	"strings"
)

// The push broker's disk scratch settings (issue #4910, D4): UZI_BROKER_SCRATCH_DIR,
// UZI_BROKER_SCRATCH_BYTES and UZI_BROKER_SCRATCH_REQUEST_BYTES.
//
// The two budgets are plain base-10 byte counts with no suffix, the form docs/configuration.md
// documents. A malformed value (a suffix, a sign, a fraction, a space inside the digits), a zero, an
// overflowing value or one above maxBrokerScratchBytes is an error naming the key: a budget the
// operator did not mean must refuse to boot, not silently fall back to a default the way parseInt64
// does. The request budget must not exceed the total; pushbroker.NewScratch repeats that check, but
// Load is where an operator sees it first.

const (
	// defaultBrokerScratchBytes and defaultBrokerScratchRequestBytes are the budgets of an api run
	// without the chart (docker compose sets none): 2 GiB in total, 1 GiB for one request.
	defaultBrokerScratchBytes        int64 = 2 << 30
	defaultBrokerScratchRequestBytes int64 = 1 << 30

	// maxBrokerScratchBytes (1 PiB) is the ceiling of either budget. No node has that much scratch;
	// the cap keeps the broker's reservation arithmetic (sums of a request's charge, the total and
	// one allocation unit) far from int64 overflow.
	maxBrokerScratchBytes int64 = 1 << 50
)

// loadBrokerScratch reads the three variables into cfg.
func loadBrokerScratch(cfg *Config) error {
	cfg.BrokerScratchDir = strings.TrimSpace(os.Getenv("UZI_BROKER_SCRATCH_DIR"))
	if cfg.BrokerScratchDir == "" {
		cfg.BrokerScratchDir = os.TempDir()
	}
	total, err := parseBrokerScratchBytes("UZI_BROKER_SCRATCH_BYTES", defaultBrokerScratchBytes)
	if err != nil {
		return err
	}
	request, err := parseBrokerScratchBytes("UZI_BROKER_SCRATCH_REQUEST_BYTES", defaultBrokerScratchRequestBytes)
	if err != nil {
		return err
	}
	if request > total {
		return fmt.Errorf("UZI_BROKER_SCRATCH_REQUEST_BYTES (%d) must not exceed UZI_BROKER_SCRATCH_BYTES (%d)", request, total)
	}
	cfg.BrokerScratchBytes, cfg.BrokerScratchRequestBytes = total, request
	return nil
}

// parseBrokerScratchBytes is the strict parser of one scratch budget: unset or empty is def, and
// anything that is not a positive plain decimal integer of at most maxBrokerScratchBytes is an error
// naming the key.
func parseBrokerScratchBytes(key string, def int64) (int64, error) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def, nil
	}
	for _, c := range raw {
		if c < '0' || c > '9' {
			return 0, fmt.Errorf("%s: %q is not a plain decimal byte count (digits only, no sign and no suffix such as Gi)", key, raw)
		}
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("%s: %q is out of range (at most %d)", key, raw, maxBrokerScratchBytes)
	}
	if n <= 0 {
		return 0, fmt.Errorf("%s: %q must be positive", key, raw)
	}
	if n > maxBrokerScratchBytes {
		return 0, fmt.Errorf("%s: %q exceeds the maximum of %d bytes", key, raw, maxBrokerScratchBytes)
	}
	return n, nil
}
