package main

import (
	"context"
	"crypto/sha1" //nolint:gosec // G505: SHA-1 is the git pack trailer format, not a security primitive.
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/config"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

// Issue #4910 D4: main boots the broker's disk scratch before the workersvc is built, from the
// configured base directory and budgets, and refuses to boot when it cannot. configureBrokerScratch
// is that step; run() calls it once.

// resetBrokerScratch removes the process default a test installed, so the next test starts without.
func resetBrokerScratch(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		if err := pushbroker.CloseDefaultScratch(); err != nil {
			t.Errorf("close the default scratch: %v", err)
		}
	})
}

// zeroObjectPack is a minimal valid pack: the header, no objects and the SHA-1 trailer.
func zeroObjectPack() []byte {
	hdr := []byte{'P', 'A', 'C', 'K', 0, 0, 0, 2, 0, 0, 0, 0}
	sum := sha1.Sum(hdr) //nolint:gosec // G401: the pack trailer is SHA-1 by the git format, not a security primitive.
	return append(hdr, sum[:]...)
}

// publishOnDefault runs one real publish on the process default scratch, against an origin that does
// not exist: it fails at the fetch unless the scratch refused it first.
func publishOnDefault(t *testing.T) error {
	t.Helper()
	_, err := pushbroker.Publish(context.Background(), pushbroker.Options{
		CloneURL:      "file://" + filepath.Join(t.TempDir(), "missing.git"),
		WorkBranch:    "agent/issue-4910",
		CheckpointKey: "agent/issue-4910",
		DefaultBranch: "main",
		DeclaredTip:   "0123456789abcdef0123456789abcdef01234567",
		Pack:          zeroObjectPack(),
	})
	return err
}

func TestConfigureBrokerScratchBootsOnTheConfiguredBaseAndBudgets(t *testing.T) {
	resetBrokerScratch(t)
	base := t.TempDir()
	s, err := configureBrokerScratch(config.Config{BrokerScratchDir: base, BrokerScratchBytes: 8 << 20, BrokerScratchRequestBytes: 4 << 20})
	if err != nil || s == nil {
		t.Fatalf("configureBrokerScratch = %v, %v", s, err)
	}
	fi, err := os.Stat(filepath.Join(base, "uzi-pushbroker"))
	if err != nil || !fi.IsDir() || fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("private root under the configured base: %v, %v; want a private (0700) directory", fi, err)
	}

	// It is the process default: the broker publishes on it (a request that fits its budgets goes
	// on to the fetch, which fails on the missing origin), and a second boot is refused.
	if err := publishOnDefault(t); err == nil || errors.Is(err, pushbroker.ErrScratchRequestBudget) || errors.Is(err, pushbroker.ErrScratchExhausted) {
		t.Fatalf("a publish on the configured scratch = %v, want a fetch failure (the budgets admit it)", err)
	}
	if err := pushbroker.CheckDefaultScratchQuiescent(); err != nil {
		t.Fatalf("the configured scratch kept something after the publish: %v", err)
	}
	if _, err := configureBrokerScratch(config.Config{BrokerScratchDir: t.TempDir(), BrokerScratchBytes: 8 << 20, BrokerScratchRequestBytes: 4 << 20}); err == nil ||
		!strings.Contains(err.Error(), "already configured") {
		t.Fatalf("a second configureBrokerScratch = %v, want the already-configured refusal", err)
	}
}

// The budgets reach the broker: a request budget below one allocation unit refuses every publish,
// which a larger one (the test above) does not.
func TestConfigureBrokerScratchPassesTheBudgetsThrough(t *testing.T) {
	resetBrokerScratch(t)
	if _, err := configureBrokerScratch(config.Config{BrokerScratchDir: t.TempDir(), BrokerScratchBytes: 1 << 20, BrokerScratchRequestBytes: 1}); err != nil {
		t.Fatalf("configureBrokerScratch: %v", err)
	}
	if err := publishOnDefault(t); !errors.Is(err, pushbroker.ErrScratchRequestBudget) {
		t.Fatalf("a publish on a 1-byte request budget = %v, want ErrScratchRequestBudget", err)
	}
}

// A base the broker cannot use refuses boot with a message naming the setting and the base, installs
// no default (a later boot on a good base works), and a request budget above the total is refused too.
func TestConfigureBrokerScratchRefusesAnUnusableBase(t *testing.T) {
	resetBrokerScratch(t)
	good := config.Config{BrokerScratchBytes: 8 << 20, BrokerScratchRequestBytes: 4 << 20}

	fileInTheWay := t.TempDir()
	if err := os.WriteFile(filepath.Join(fileInTheWay, "uzi-pushbroker"), []byte("not a directory"), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]config.Config{
		"a file where the private root belongs": {BrokerScratchDir: fileInTheWay, BrokerScratchBytes: good.BrokerScratchBytes, BrokerScratchRequestBytes: good.BrokerScratchRequestBytes},
		"a request budget above the total":      {BrokerScratchDir: t.TempDir(), BrokerScratchBytes: 1 << 20, BrokerScratchRequestBytes: 2 << 20},
	} {
		s, err := configureBrokerScratch(cfg)
		if err == nil || s != nil {
			t.Fatalf("%s: configureBrokerScratch = %v, %v; want a refusal", name, s, err)
		}
		if !strings.Contains(err.Error(), "UZI_BROKER_SCRATCH_DIR") {
			t.Fatalf("%s: error = %v, want it to name UZI_BROKER_SCRATCH_DIR", name, err)
		}
	}

	// A base reached through '..' is refused for that reason. It EXISTS once cleaned, so only the
	// '..' guard can refuse it: a missing one would fail later with ENOENT whether or not the guard
	// were there.
	viaParent := t.TempDir()
	if err := os.Mkdir(filepath.Join(viaParent, "scratch"), 0o700); err != nil {
		t.Fatal(err)
	}
	dotdot := config.Config{BrokerScratchDir: viaParent + "/scratch/../scratch", BrokerScratchBytes: good.BrokerScratchBytes, BrokerScratchRequestBytes: good.BrokerScratchRequestBytes}
	if s, err := configureBrokerScratch(dotdot); s != nil || err == nil ||
		!strings.Contains(err.Error(), "UZI_BROKER_SCRATCH_DIR") || !strings.Contains(err.Error(), "'..'") {
		t.Fatalf("a base with a parent reference: configureBrokerScratch = %v, %v; want a refusal naming UZI_BROKER_SCRATCH_DIR and the '..' rule", s, err)
	}

	// A base whose directory does not exist is refused when the broker creates its private root under
	// it: the broker creates only that root, never the base, so the cause is the missing parent.
	missingParent := config.Config{BrokerScratchDir: filepath.Join(t.TempDir(), "missing", "scratch"), BrokerScratchBytes: good.BrokerScratchBytes, BrokerScratchRequestBytes: good.BrokerScratchRequestBytes}
	if s, err := configureBrokerScratch(missingParent); s != nil || !errors.Is(err, fs.ErrNotExist) ||
		!strings.Contains(err.Error(), "create scratch root") || !strings.Contains(err.Error(), "UZI_BROKER_SCRATCH_DIR") {
		t.Fatalf("a base whose parent does not exist: configureBrokerScratch = %v, %v; want a refusal naming UZI_BROKER_SCRATCH_DIR that wraps fs.ErrNotExist from creating the scratch root", s, err)
	}

	if err := pushbroker.CheckDefaultScratchQuiescent(); err != nil {
		t.Fatalf("a refused boot left a default scratch behind: %v", err)
	}

	good.BrokerScratchDir = t.TempDir()
	if s, err := configureBrokerScratch(good); err != nil || s == nil {
		t.Fatalf("a boot on a good base after the refusals = %v, %v", s, err)
	}
}
