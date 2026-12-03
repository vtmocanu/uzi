package workersvc

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

// Issue #4910 D4, the database-backed half of broker_scratch_test.go: a scratch refusal of a held or
// terminal preparation creates no row and no invoke marker, and a prepared pack keeps its scratch
// request open through the send and gives it back after it. Skipped unless UZI_TEST_DATABASE_URL
// points at a throwaway Postgres (./e2e/run-store-it.sh).

func heldRowCounts(t *testing.T, f *heldFix) (rows, markers int) {
	t.Helper()
	if err := f.e.pool.QueryRow(f.e.ctx, `SELECT count(*), count(create_invoked_at) FROM run_held_publications WHERE run_id=$1`,
		f.run).Scan(&rows, &markers); err != nil {
		t.Fatal(err)
	}
	return rows, markers
}

func termRowCounts(t *testing.T, f *termFix) (preservations, contributions int) {
	t.Helper()
	if err := f.e.pool.QueryRow(f.e.ctx, `SELECT (SELECT count(*) FROM run_terminal_preservations WHERE run_id=$1),
		(SELECT count(*) FROM run_terminal_contributions WHERE run_id=$1)`, f.run).Scan(&preservations, &contributions); err != nil {
		t.Fatal(err)
	}
	return preservations, contributions
}

// A scratch busy refusal is answered before the invoke marker is written, and a disk error is the
// retryable forge_unavailable refusal; neither leaves a publication row, so nothing is stored for
// what is a transient condition. The control at the end proves the counts can move.
func TestHeldScratchRefusalsCreateNoRowAndNoMarkerLiveDB(t *testing.T) {
	f := newHeldFix(t)
	for _, tc := range scratchBusyCases() {
		f.fake.prepareFn = func(pushbroker.HeldPackOptions) error { return tc.err }
		if _, err := f.publish(f.req()); !errors.Is(err, ErrBrokerScratchBusy) {
			t.Fatalf("%s: publish err = %v, want ErrBrokerScratchBusy", tc.name, err)
		}
		if rows, markers := heldRowCounts(t, f); rows != 0 || markers != 0 {
			t.Fatalf("%s: rows=%d markers=%d, want none", tc.name, rows, markers)
		}
	}
	for _, tc := range scratchIOCases() {
		f.fake.prepareFn = func(pushbroker.HeldPackOptions) error { return tc.err }
		if _, err := f.publish(f.req()); heldReason(t, err) != HeldReasonForgeUnavailable {
			t.Fatalf("%s: publish err = %v, want forge_unavailable", tc.name, err)
		}
		if rows, markers := heldRowCounts(t, f); rows != 0 || markers != 0 {
			t.Fatalf("%s: rows=%d markers=%d, want none: a transient fault must store no refusal", tc.name, rows, markers)
		}
	}
	if _, sends, _ := f.fake.counts(); sends != 0 {
		t.Fatalf("sends = %d, want 0", sends)
	}

	f.fake.prepareFn = nil
	if res, err := f.publish(f.req()); err != nil || res.State != "created" {
		t.Fatalf("control publish = %+v, %v", res, err)
	}
	if rows, markers := heldRowCounts(t, f); rows != 1 || markers != 1 {
		t.Fatalf("control: rows=%d markers=%d, want the row and its invoke marker", rows, markers)
	}
}

// The terminal twin: no preservation row and no contribution row (no binding) after a scratch
// refusal, busy or disk.
func TestTerminalScratchRefusalsCreateNoBindingLiveDB(t *testing.T) {
	f := newTermFix(t, "flight")
	for _, tc := range scratchBusyCases() {
		f.fake.prepareFn = func(pushbroker.TerminalPackOptions) error { return tc.err }
		if _, err := f.publish(f.req(1, termTip1, "")); !errors.Is(err, ErrBrokerScratchBusy) {
			t.Fatalf("%s: publish err = %v, want ErrBrokerScratchBusy", tc.name, err)
		}
		if p, c := termRowCounts(t, f); p != 0 || c != 0 {
			t.Fatalf("%s: preservations=%d contributions=%d, want none", tc.name, p, c)
		}
	}
	for _, tc := range scratchIOCases() {
		f.fake.prepareFn = func(pushbroker.TerminalPackOptions) error { return tc.err }
		if _, err := f.publish(f.req(1, termTip1, "")); termReason(t, err) != apitypes.TerminalReasonForgeUnavailable {
			t.Fatalf("%s: publish err = %v, want forge_unavailable", tc.name, err)
		}
		if p, c := termRowCounts(t, f); p != 0 || c != 0 {
			t.Fatalf("%s: preservations=%d contributions=%d, want none: a transient fault must store no refusal", tc.name, p, c)
		}
	}
	if _, sends, _ := f.fake.counts(); sends != 0 {
		t.Fatalf("sends = %d, want 0", sends)
	}

	f.fake.prepareFn = nil
	if res, err := f.publish(f.req(1, termTip1, "")); err != nil || res.State != "published" {
		t.Fatalf("control publish = %+v, %v", res, err)
	}
	if p, c := termRowCounts(t, f); p != 1 || c != 1 {
		t.Fatalf("control: preservations=%d contributions=%d, want both rows", p, c)
	}
}

// scratchOrigin is a local bare origin (a file:// URL) with main at base, and the worker pack of one
// commit on top of it: what a real preparation fetches and applies.
type scratchOrigin struct {
	url, base, tip, tree string
	pack                 []byte
}

func newScratchOrigin(t *testing.T) scratchOrigin {
	t.Helper()
	dir := t.TempDir()
	origin, work := filepath.Join(dir, "origin.git"), filepath.Join(dir, "work")
	taskHeldGit(t, dir, "init", "--bare", origin)
	taskHeldGit(t, dir, "init", "-b", "main", work)
	taskHeldGit(t, work, "config", "user.name", "fixture")
	taskHeldGit(t, work, "config", "user.email", "fixture@example.test")
	taskHeldGit(t, work, "remote", "add", "origin", origin)
	commit := func(name, content, message string) string {
		t.Helper()
		if err := os.WriteFile(filepath.Join(work, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		taskHeldGit(t, work, "add", "--", name)
		taskHeldGit(t, work, "commit", "-m", message)
		return taskHeldGit(t, work, "rev-parse", "HEAD")
	}
	o := scratchOrigin{url: "file://" + origin}
	o.base = commit("base.txt", "base\n", "base")
	taskHeldGit(t, work, "push", "origin", "HEAD:refs/heads/main")
	o.tip = commit("work.txt", "worker commit\n", "worker commit")
	o.tree = taskHeldGit(t, work, "rev-parse", o.tip+"^{tree}")
	o.pack = taskHeldGitOutput(t, work, o.tip+"\n^"+o.base+"\n", "pack-objects", "--stdout", "--revs")
	if len(o.pack) == 0 {
		t.Fatal("git produced no pack")
	}
	return o
}

// newTestScratch is a scratch of the test's own on a fresh directory, closed with the test.
func newTestScratch(t *testing.T) (*pushbroker.Scratch, string) {
	t.Helper()
	dir := t.TempDir()
	s, err := pushbroker.NewScratch(pushbroker.ScratchConfig{Dir: dir, TotalBytes: 256 << 20, RequestBytes: 128 << 20})
	if err != nil {
		t.Fatalf("NewScratch: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, dir
}

// scratchReqDirs counts the request directories under the scratch's private root.
func scratchReqDirs(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(dir, "uzi-pushbroker"))
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "req-") {
			n++
		}
	}
	return n
}

// requireScratchHeld fails unless the scratch holds exactly one request: charged and on disk.
func requireScratchHeld(t *testing.T, s *pushbroker.Scratch, dir, when string) {
	t.Helper()
	if used, dirs := s.Used(), scratchReqDirs(t, dir); used == 0 || dirs != 1 {
		t.Fatalf("%s: scratch charges %d bytes over %d request directories, want one request still open", when, used, dirs)
	}
}

// requireScratchEmpty fails unless the scratch holds nothing: no charge and no request directory.
func requireScratchEmpty(t *testing.T, s *pushbroker.Scratch, dir, when string) {
	t.Helper()
	if used, dirs := s.Used(), scratchReqDirs(t, dir); used != 0 || dirs != 0 {
		t.Fatalf("%s: scratch charges %d bytes over %d request directories, want none", when, used, dirs)
	}
}

// A held preparation owns its scratch request until after the send: the request is open (charged,
// its directory on disk) while the send runs, and given back once PublishHeld returns, and also
// when the publication goes no further than the prepare (a request that loses the invoke race).
func TestHeldPublishKeepsTheScratchOpenThroughTheSendLiveDB(t *testing.T) {
	setup := func(t *testing.T) (*heldFix, scratchOrigin, *pushbroker.Scratch, string) {
		f := newHeldFix(t)
		origin := newScratchOrigin(t)
		scratch, dir := newTestScratch(t)
		f.svc.heldPrepareFn = func(ctx context.Context, o pushbroker.HeldPackOptions) (*pushbroker.PreparedHeldPack, error) {
			o.CloneURL, o.DefaultBranch, o.Scratch = origin.url, "main", scratch
			return pushbroker.PrepareHeldPack(ctx, o)
		}
		return f, origin, scratch, dir
	}

	t.Run("send", func(t *testing.T) {
		f, origin, scratch, dir := setup(t)
		sends := 0
		f.svc.heldSendFn = func(context.Context, *pushbroker.PreparedHeldPack) (pushbroker.HeldCreateOutcome, error) {
			sends++
			requireScratchHeld(t, scratch, dir, "during the send")
			return pushbroker.HeldCreateCreated, nil
		}
		req := HeldPublishRequest{Tip: origin.tip, Generation: 1, Coverage: heldTestCov}
		res, err := f.svc.PublishHeld(f.e.ctx, f.worker, f.run, req, origin.pack)
		if err != nil || res.State != "created" || sends != 1 {
			t.Fatalf("PublishHeld = %+v, %v after %d sends", res, err, sends)
		}
		requireScratchEmpty(t, scratch, dir, "after PublishHeld")
	})

	t.Run("lost invoke race", func(t *testing.T) {
		f, origin, scratch, dir := setup(t)
		prepare := f.svc.heldPrepareFn
		f.svc.heldPrepareFn = func(ctx context.Context, o pushbroker.HeldPackOptions) (*pushbroker.PreparedHeldPack, error) {
			// A concurrent request recorded the SAME publication and won its invoke marker while this
			// one was preparing.
			f.e.exec(t, `INSERT INTO run_held_publications
				(id,run_id,generation,hold_id,user_id,repo_id,worker_id,live_run_id,ref,tip,coverage_digest,state)
				VALUES (gen_random_uuid(),$1,1,$2,$3,$4,$5,$1,$6,$7,$8,'prepared')`,
				f.run, f.hold, f.e.userID, f.e.repoID, f.worker.ID, f.ref(), origin.tip, heldTestCov)
			f.e.exec(t, `UPDATE run_held_publications SET state='invoked', create_invoked_at=now() WHERE run_id=$1`, f.run)
			return prepare(ctx, o)
		}
		f.svc.heldSendFn = func(context.Context, *pushbroker.PreparedHeldPack) (pushbroker.HeldCreateOutcome, error) {
			t.Fatal("the request that lost the invoke race sent")
			return pushbroker.HeldCreateUnknown, nil
		}
		req := HeldPublishRequest{Tip: origin.tip, Generation: 1, Coverage: heldTestCov}
		res, err := f.svc.PublishHeld(f.e.ctx, f.worker, f.run, req, origin.pack)
		if err != nil || res.State != "invoked" {
			t.Fatalf("PublishHeld = %+v, %v, want the reconciled invoked row", res, err)
		}
		requireScratchEmpty(t, scratch, dir, "after a request that did not send")
	})
}

// The terminal twin: open during the send, given back after it, after a send the hold's settlement
// suppressed, and after a crash between the bind and the send (the injected panic unwinds).
func TestTerminalPublishKeepsTheScratchOpenThroughTheSendLiveDB(t *testing.T) {
	prepare := func(f *termFix, origin scratchOrigin, scratch *pushbroker.Scratch) {
		f.svc.terminal.prepare = func(ctx context.Context, o pushbroker.TerminalPackOptions) (*pushbroker.PreparedTerminalPack, error) {
			o.CloneURL, o.DefaultBranch, o.Scratch = origin.url, "main", scratch
			return pushbroker.PrepareTerminalPack(ctx, o)
		}
	}
	request := func(f *termFix, origin scratchOrigin) TerminalPublishRequest {
		req := f.req(1, origin.tip, "")
		req.Pack = origin.pack
		req.Manifest.Roots[0].Commit, req.Manifest.Roots[0].Tree = origin.tip, origin.tree
		return req
	}

	t.Run("send", func(t *testing.T) {
		f := newTermFix(t, "flight")
		origin := newScratchOrigin(t)
		scratch, dir := newTestScratch(t)
		prepare(f, origin, scratch)
		sends := 0
		f.svc.terminal.sendCreate = func(context.Context, *pushbroker.PreparedTerminalPack) (pushbroker.TerminalOutcome, error) {
			sends++
			requireScratchHeld(t, scratch, dir, "during the send")
			f.fake.setRef(f.run, origin.tip)
			return pushbroker.TerminalApplied, nil
		}
		res, err := f.publish(request(f, origin))
		if err != nil || res.State != "published" || sends != 1 {
			t.Fatalf("PublishTerminal = %+v, %v after %d sends", res, err, sends)
		}
		requireScratchEmpty(t, scratch, dir, "after PublishTerminal")
	})

	t.Run("suppressed send", func(t *testing.T) {
		f := newTermFix(t, "hold")
		origin := newScratchOrigin(t)
		scratch, dir := newTestScratch(t)
		prepare(f, origin, scratch)
		f.svc.terminal.sendCreate = func(context.Context, *pushbroker.PreparedTerminalPack) (pushbroker.TerminalOutcome, error) {
			t.Fatal("a send was made after the hold settled")
			return pushbroker.TerminalUnknown, nil
		}
		f.svc.terminal.beforeSend = func() {
			requireScratchHeld(t, scratch, dir, "after the bind, before the send")
			f.rawHold(`UPDATE recovery_custody_holds SET state='released', live_worker_id=NULL, live_run_id=NULL, released_at=now() WHERE id=$1`)
		}
		res, err := f.publish(request(f, origin))
		if err != nil || res.State != "refused" || res.Reason != apitypes.TerminalReasonSendSuppressed {
			t.Fatalf("PublishTerminal = %+v, %v, want the send_suppressed refusal", res, err)
		}
		requireScratchEmpty(t, scratch, dir, "after a suppressed send")
	})

	t.Run("crash before the send", func(t *testing.T) {
		f := newTermFix(t, "flight")
		origin := newScratchOrigin(t)
		scratch, dir := newTestScratch(t)
		prepare(f, origin, scratch)
		f.svc.terminal.beforeSend = func() {
			requireScratchHeld(t, scratch, dir, "after the bind, before the send")
			panic("crash after tx1")
		}
		func() {
			defer func() {
				if recover() == nil {
					t.Fatal("want the injected crash")
				}
			}()
			_, _ = f.publish(request(f, origin))
		}()
		requireScratchEmpty(t, scratch, dir, "after a panic")
	})
}
