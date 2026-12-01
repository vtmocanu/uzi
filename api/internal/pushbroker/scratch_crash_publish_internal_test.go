package pushbroker

// Crash recovery, step 3 of the plan's SIGKILL test, with a real publish (issue #4910 D4): a
// process killed mid-request leaves its request directory behind; the next boot reclaims it, and
// a publish then fits a total it could not fit while the residue stayed charged.

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestPublishFitsAfterTheReclaimOfACrashedProcess(t *testing.T) {
	if !scratchLockSupported {
		t.Skip("reclaim needs the root lock, which this platform does not provide")
	}
	const crashBytes = 8 << 20
	sc := newBigBaseScenario(t) // a publish that needs about 2 MiB of scratch
	origin := sc.f.serveHTTP(nil)

	base := t.TempDir()
	trySetgid(t, base) // the plan's setgid base when the platform keeps the bit; the scenario runs either way
	req := crashLeaveBehind(t, base, crashBytes)
	priv := filepath.Join(base, "uzi-pushbroker")
	// 8 MiB of residue and room for little else: the total is 9 MiB, the request budget 4 MiB.
	cfg := ScratchConfig{Dir: base, TotalBytes: 9 << 20, RequestBytes: 4 << 20, RetryInterval: time.Hour}

	t.Run("while the residue stays charged the publish cannot fit", func(t *testing.T) {
		cannotReclaim := cfg
		cannotReclaim.seam = &scratchOps{
			removeAll: func(*os.Root, string) error { return syscall.EIO },
			remove:    func(*os.Root, string) error { return syscall.EIO },
		}
		s, err := NewScratch(cannotReclaim)
		if err != nil {
			t.Fatalf("an unremovable leftover must not refuse boot: %v", err)
		}
		defer func() { _ = s.Close() }()
		if s.Used() < crashBytes {
			t.Fatalf("Used() = %d, want the residue (at least %d) charged", s.Used(), crashBytes)
		}
		_, err = Publish(context.Background(), sc.opts(origin.url(sc.f), s))
		if !errors.Is(err, ErrScratchExhausted) {
			t.Fatalf("Publish = %v, want ErrScratchExhausted while the residue is charged", err)
		}
		if _, err := os.Lstat(filepath.Join(priv, req)); err != nil {
			t.Fatalf("the residue must still be there: %v", err)
		}
	})

	t.Run("after the reclaim the same publish fits and sends", func(t *testing.T) {
		s, err := NewScratch(cfg)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		if _, err := os.Lstat(filepath.Join(priv, req)); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("reclaim must remove the dead process's directory: %v", err)
		}
		res, err := Publish(context.Background(), sc.opts(origin.url(sc.f), s))
		if err != nil || res.Disposition != PublishAdvanced {
			t.Fatalf("Publish = %+v, %v; want an advanced publish on the reclaimed scratch", res, err)
		}
		if got := sc.f.originRef("refs/uzi-checkpoints/agent/issue-9"); got != sc.tip {
			t.Fatalf("origin checkpoint = %q, want the declared tip %s", got, sc.tip)
		}
		requireReleased(t, s)
	})
}
