package config

import (
	"os"
	"strings"
	"testing"
)

// brokerScratchEnv sets the three broker scratch variables for one test: a key absent from env is
// really unset (not merely empty), a key present is set to its value.
func brokerScratchEnv(t *testing.T, env map[string]string) {
	t.Helper()
	autoselectEnv(t)
	for _, key := range []string{"UZI_BROKER_SCRATCH_DIR", "UZI_BROKER_SCRATCH_BYTES", "UZI_BROKER_SCRATCH_REQUEST_BYTES"} {
		// Register the restore of whatever the environment held, then set or really unset it.
		t.Setenv(key, "")
		if v, ok := env[key]; ok {
			t.Setenv(key, v)
			continue
		}
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
	}
}

// TestLoadBrokerScratch pins the push broker's scratch settings (issue #4910, D4): the defaults, each
// override, and the budgets' strict plain-decimal parsing (a malformed, non-positive or absurd value
// refuses boot, naming the key, instead of falling back to a default the operator did not choose).
func TestLoadBrokerScratch(t *testing.T) {
	const (
		dirKey     = "UZI_BROKER_SCRATCH_DIR"
		totalKey   = "UZI_BROKER_SCRATCH_BYTES"
		requestKey = "UZI_BROKER_SCRATCH_REQUEST_BYTES"

		gib      = int64(1) << 30
		maxBytes = int64(1) << 50
	)
	cases := []struct {
		name        string
		env         map[string]string
		wantDir     string
		wantTotal   int64
		wantRequest int64
	}{
		{name: "defaults", wantDir: os.TempDir(), wantTotal: 2 * gib, wantRequest: gib},
		{name: "empty values are the defaults", env: map[string]string{dirKey: "", totalKey: "", requestKey: ""},
			wantDir: os.TempDir(), wantTotal: 2 * gib, wantRequest: gib},
		{name: "blank directory is the default", env: map[string]string{dirKey: "  \t"}, wantDir: os.TempDir(), wantTotal: 2 * gib, wantRequest: gib},
		{name: "overrides", env: map[string]string{dirKey: "/var/lib/uzi/broker-scratch", totalKey: "1073741824", requestKey: "536870912"},
			wantDir: "/var/lib/uzi/broker-scratch", wantTotal: gib, wantRequest: gib / 2},
		{name: "the chart default render: request equals the total", env: map[string]string{dirKey: "/var/lib/uzi/broker-scratch", totalKey: "1073741824", requestKey: "1073741824"},
			wantDir: "/var/lib/uzi/broker-scratch", wantTotal: gib, wantRequest: gib},
		{name: "surrounding whitespace is trimmed", env: map[string]string{dirKey: " /srv/scratch ", totalKey: " 4294967296\t", requestKey: " 2147483648 "},
			wantDir: "/srv/scratch", wantTotal: 4 * gib, wantRequest: 2 * gib},
		{name: "a total alone above the default request", env: map[string]string{totalKey: "8589934592"}, wantDir: os.TempDir(), wantTotal: 8 * gib, wantRequest: gib},
		{name: "a request alone below the default total", env: map[string]string{requestKey: "1024"}, wantDir: os.TempDir(), wantTotal: 2 * gib, wantRequest: 1024},
		{name: "the largest accepted budget", env: map[string]string{totalKey: "1125899906842624", requestKey: "1125899906842624"},
			wantDir: os.TempDir(), wantTotal: maxBytes, wantRequest: maxBytes},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			brokerScratchEnv(t, tc.env)
			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load(): %v", err)
			}
			if cfg.BrokerScratchDir != tc.wantDir || cfg.BrokerScratchBytes != tc.wantTotal || cfg.BrokerScratchRequestBytes != tc.wantRequest {
				t.Fatalf("scratch = (%q, %d, %d), want (%q, %d, %d)", cfg.BrokerScratchDir, cfg.BrokerScratchBytes, cfg.BrokerScratchRequestBytes,
					tc.wantDir, tc.wantTotal, tc.wantRequest)
			}
		})
	}

	rejections := []struct {
		name    string
		env     map[string]string
		wantKey string
		wantMsg string
	}{
		{"total zero", map[string]string{totalKey: "0"}, totalKey, "must be positive"},
		{"total negative", map[string]string{totalKey: "-1"}, totalKey, "digits only"},
		{"total with a plus sign", map[string]string{totalKey: "+5"}, totalKey, "digits only"},
		{"total with a unit suffix", map[string]string{totalKey: "2Gi"}, totalKey, "digits only"},
		{"total with a byte suffix", map[string]string{totalKey: "2147483648B"}, totalKey, "digits only"},
		{"total fractional", map[string]string{totalKey: "1.5"}, totalKey, "digits only"},
		{"total hexadecimal", map[string]string{totalKey: "0x10"}, totalKey, "digits only"},
		{"total with a separator", map[string]string{totalKey: "1_000_000"}, totalKey, "digits only"},
		{"total with a space inside", map[string]string{totalKey: "1 000"}, totalKey, "digits only"},
		{"total unparsable", map[string]string{totalKey: "abc"}, totalKey, "digits only"},
		{"total overflowing int64", map[string]string{totalKey: "99999999999999999999"}, totalKey, "out of range"},
		{"total one above the maximum", map[string]string{totalKey: "1125899906842625", requestKey: "1024"}, totalKey, "exceeds the maximum"},
		{"request zero", map[string]string{requestKey: "0"}, requestKey, "must be positive"},
		{"request negative", map[string]string{requestKey: "-1"}, requestKey, "digits only"},
		{"request with a unit suffix", map[string]string{requestKey: "1Gi"}, requestKey, "digits only"},
		{"request unparsable", map[string]string{requestKey: "lots"}, requestKey, "digits only"},
		{"request overflowing int64", map[string]string{requestKey: "99999999999999999999"}, requestKey, "out of range"},
		{"request one above the maximum", map[string]string{totalKey: "1125899906842624", requestKey: "1125899906842625"}, requestKey, "exceeds the maximum"},
		{"request above the total", map[string]string{totalKey: "1048576", requestKey: "1048577"}, requestKey, "must not exceed"},
		{"default request above a small total", map[string]string{totalKey: "536870912"}, requestKey, "must not exceed"},
		{"total below an explicit request", map[string]string{totalKey: "1024", requestKey: "2048"}, totalKey, "must not exceed"},
	}
	for _, tc := range rejections {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			brokerScratchEnv(t, tc.env)
			cfg, err := Load()
			if err == nil {
				t.Fatalf("Load() succeeded with %v (total=%d request=%d); want an error", tc.env, cfg.BrokerScratchBytes, cfg.BrokerScratchRequestBytes)
			}
			if !strings.Contains(err.Error(), tc.wantKey) || !strings.Contains(err.Error(), tc.wantMsg) {
				t.Fatalf("Load() error = %v; want it to name %s and contain %q", err, tc.wantKey, tc.wantMsg)
			}
		})
	}
}
