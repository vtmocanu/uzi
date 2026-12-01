package pushbroker

// A real-git origin for the tests that run Publish and the Prepare functions on the disk
// scratch (issue #4910 D4). It lives in the internal test package because those tests reach the
// scratch's seams. The api image has no git binary but a test may: the fixture builds origins and
// worker packs with the real git, and a test that needs git (or git http-backend) FAILS when it
// is missing, so the regression suite can never go quietly green without running.

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/cgi" //nolint:gosec // G504: test-only CGI host for git http-backend on a fixed modern Go toolchain; httpoxy (CVE-2016-5386) affects Go < 1.6.3 only.
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/transport/client"
	gitfile "github.com/go-git/go-git/v5/plumbing/transport/file"
)

// requireGit fails the test when the git binary is missing.
func requireGit(t testing.TB) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Fatalf("this test needs the git binary and does not skip without it: %v", err)
	}
}

// requireHTTPBackend fails the test when git http-backend is missing and returns its path.
func requireHTTPBackend(t testing.TB) string {
	t.Helper()
	requireGit(t)
	execPath := strings.TrimSpace(pubGit(t, "", "--exec-path"))
	path := filepath.Join(execPath, "git-http-backend")
	fi, err := os.Stat(path)
	if err != nil || !fi.Mode().IsRegular() || fi.Mode().Perm()&0o111 == 0 {
		t.Fatalf("git http-backend is required at %s and this test does not skip without it (Alpine: apk add git-daemon): %v", path, err)
	}
	return path
}

// pubGitEnv isolates fixture git from worker checkout and configuration variables.
func pubGitEnv() []string {
	var env []string
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") || strings.HasPrefix(entry, "GIT_EXEC_PATH=") {
			env = append(env, entry)
		}
	}
	return append(env,
		"GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0",
		"GIT_CONFIG_COUNT=2",
		"GIT_CONFIG_KEY_0=maintenance.auto", "GIT_CONFIG_VALUE_0=false",
		"GIT_CONFIG_KEY_1=gc.auto", "GIT_CONFIG_VALUE_1=0",
	)
}

// pubGit runs git (in dir when set) and returns stdout.
func pubGit(t testing.TB, dir string, args ...string) string {
	t.Helper()
	return pubGitIn(t, dir, nil, args...)
}

func pubGitIn(t testing.TB, dir string, stdin []byte, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...) //nolint:gosec // G204: test helper; the arguments are test-controlled constants.
	cmd.Env = pubGitEnv()
	cmd.Dir = dir
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %s: %v\n%s", strings.Join(args, " "), err, errb.String())
	}
	return out.String()
}

// pubFix is a bare "origin" and a working clone the test commits into.
type pubFix struct {
	t    *testing.T
	bare string
	work string
}

func newPubFix(t *testing.T) *pubFix {
	t.Helper()
	requireGit(t)
	root := t.TempDir()
	f := &pubFix{t: t, bare: filepath.Join(root, "origin.git"), work: filepath.Join(root, "work")}
	pubGit(t, "", "init", "--bare", "--initial-branch=main", f.bare)
	pubGit(t, "", "init", "--initial-branch=main", f.work)
	f.git("config", "user.email", "t@example.com")
	f.git("config", "user.name", "t")
	f.git("config", "commit.gpgsign", "false")
	f.git("remote", "add", "origin", f.bare)
	return f
}

func (f *pubFix) git(args ...string) string {
	f.t.Helper()
	return strings.TrimRight(pubGit(f.t, f.work, args...), "\n")
}

// commit writes a file (creating its directory), commits it and returns the new HEAD.
func (f *pubFix) commit(name string, content []byte, msg string) string {
	f.t.Helper()
	path := filepath.Join(f.work, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(path, content, 0o600); err != nil {
		f.t.Fatal(err)
	}
	f.git("add", name)
	f.git("commit", "-m", msg)
	return f.git("rev-parse", "HEAD")
}

// commitFiles writes every file and records them in ONE commit.
func (f *pubFix) commitFiles(files map[string][]byte, msg string) string {
	f.t.Helper()
	for name, content := range files {
		path := filepath.Join(f.work, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o750); err != nil {
			f.t.Fatal(err)
		}
		if err := os.WriteFile(path, content, 0o600); err != nil {
			f.t.Fatal(err)
		}
	}
	f.git("add", "-A")
	f.git("commit", "-m", msg)
	return f.git("rev-parse", "HEAD")
}

func (f *pubFix) pushMain() { f.t.Helper(); f.git("push", "origin", "main:main") }

// pack is a self-contained (non-thin) pack of the objects reachable from tip and not from base:
// the shape a worker ships.
func (f *pubFix) pack(tip, base string) []byte {
	f.t.Helper()
	revs := pubGit(f.t, f.work, "rev-list", tip, "^"+base, "--objects")
	return []byte(pubGitIn(f.t, f.work, []byte(revs), "pack-objects", "--stdout"))
}

// originRef is the sha origin has for ref, or "" when absent.
func (f *pubFix) originRef(ref string) string {
	f.t.Helper()
	cmd := exec.Command("git", "-C", f.bare, "rev-parse", "--verify", "--quiet", ref) //nolint:gosec // G204: test helper; the arguments are test-controlled.
	cmd.Env = pubGitEnv()
	out, _ := cmd.Output() // a missing ref exits non-zero, which is the answer
	return strings.TrimSpace(string(out))
}

func (f *pubFix) url() string { return "file://" + f.bare }

var protoSeq atomic.Int64

// countingOrigin serves the fixture over a private file-transport scheme whose receive-pack is
// a wrapper script: it appends one line to a log for every invocation (the number of req-*
// directories under priv at that moment, so a test can see the scratch is open DURING a send)
// and then runs the real git receive-pack. Its upload-pack is the real one.
type countingOrigin struct {
	t   *testing.T
	url string
	log string
}

func (f *pubFix) countingOrigin(priv string) *countingOrigin {
	f.t.Helper()
	return f.installOrigin(priv, "exec git receive-pack \"$@\"\n")
}

// failingReceiveOrigin is countingOrigin whose receive-pack sends its advertisement and then dies
// with a non-zero status: the push session was opened and the update invoked, and its outcome
// is unknown.
func (f *pubFix) failingReceiveOrigin(priv string) *countingOrigin {
	f.t.Helper()
	return f.installOrigin(priv, "git receive-pack \"$@\" </dev/null\nexit 7\n")
}

func (f *pubFix) installOrigin(priv, tail string) *countingOrigin {
	f.t.Helper()
	t := f.t
	dir := t.TempDir()
	log := filepath.Join(dir, "receives")
	bin := filepath.Join(dir, "receive-pack")
	script := "#!/bin/sh\n" +
		"n=$(ls '" + priv + "' 2>/dev/null | grep -c '^req-')\n" +
		"echo \"$n\" >> '" + log + "'\n" + tail
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { //nolint:gosec // G306: the test-owned receive-pack wrapper must be runnable.
		t.Fatal(err)
	}
	proto := "uzipubfix" + strconv.FormatInt(protoSeq.Add(1), 10)
	prev := client.Protocols[proto]
	client.InstallProtocol(proto, gitfile.NewClient("git-upload-pack", bin))
	t.Cleanup(func() {
		if prev == nil {
			delete(client.Protocols, proto)
		} else {
			client.InstallProtocol(proto, prev)
		}
	})
	return &countingOrigin{t: t, url: proto + "://" + f.bare, log: log}
}

// receives returns, per receive-pack invocation, the number of req-* directories that existed
// when it started.
func (c *countingOrigin) receives() []int {
	c.t.Helper()
	b, err := os.ReadFile(c.log)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		c.t.Fatal(err)
	}
	var out []int
	for _, line := range strings.Fields(string(b)) {
		n, err := strconv.Atoi(line)
		if err != nil {
			c.t.Fatalf("receive log line %q: %v", line, err)
		}
		out = append(out, n)
	}
	return out
}

// httpOrigin serves the fixture over plain smart HTTP through git http-backend, with every
// request first offered to an optional interceptor and counted by service.
type httpOrigin struct {
	t           *testing.T
	srv         *httptest.Server
	uploadPOSTs atomic.Int64
	recvPOSTs   atomic.Int64
}

// serveHTTP starts the origin. intercept, when it returns true, has answered the request.
func (f *pubFix) serveHTTP(intercept func(w http.ResponseWriter, r *http.Request, inner http.Handler) bool) *httpOrigin {
	f.t.Helper()
	t := f.t
	backend := requireHTTPBackend(t)
	pubGit(t, "", "-C", f.bare, "config", "http.receivepack", "true")
	inner := &cgi.Handler{
		Path: backend,
		Env:  []string{"GIT_PROJECT_ROOT=" + filepath.Dir(f.bare), "GIT_HTTP_EXPORT_ALL=1"},
	}
	o := &httpOrigin{t: t}
	o.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			switch {
			case strings.HasSuffix(r.URL.Path, "/git-receive-pack"):
				o.recvPOSTs.Add(1)
			case strings.HasSuffix(r.URL.Path, "/git-upload-pack"):
				o.uploadPOSTs.Add(1)
			}
		}
		if intercept != nil && intercept(w, r, inner) {
			return
		}
		inner.ServeHTTP(w, r)
	}))
	t.Cleanup(o.srv.Close)
	return o
}

func (o *httpOrigin) url(f *pubFix) string { return o.srv.URL + "/" + filepath.Base(f.bare) }

// recorded runs inner on r and returns what it answered.
func recorded(inner http.Handler, r *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	inner.ServeHTTP(rec, r)
	return rec
}

// replay writes a recorded response, with body replacing the recorded one when non-nil.
func replay(w http.ResponseWriter, rec *httptest.ResponseRecorder, body []byte) {
	for k, v := range rec.Header() {
		w.Header()[k] = v
	}
	w.Header().Del("Content-Length")
	w.WriteHeader(rec.Code)
	if body == nil {
		body = rec.Body.Bytes()
	}
	_, _ = w.Write(body)
}

// splitPktLines splits a pkt-line stream into its packets (header included); a flush packet is
// "0000".
func splitPktLines(t testing.TB, b []byte) [][]byte {
	t.Helper()
	var out [][]byte
	for len(b) > 0 {
		if len(b) < 4 {
			t.Fatalf("truncated pkt-line header: %q", b)
		}
		n, err := strconv.ParseUint(string(b[:4]), 16, 32)
		if err != nil {
			t.Fatalf("pkt-line length %q: %v", b[:4], err)
		}
		if n == 0 {
			out = append(out, b[:4])
			b = b[4:]
			continue
		}
		if int(n) > len(b) || n < 4 {
			t.Fatalf("pkt-line length %d does not fit %d bytes", n, len(b))
		}
		out = append(out, b[:n])
		b = b[n:]
	}
	return out
}

// rewriteServedPack takes an upload-pack response, hands the pack it carries (the sideband
// channel 1 payloads, joined) to mutate, and returns the response with the mutated pack in
// its place: every packet before the first pack packet is kept, progress packets are dropped,
// and the pack goes out as channel-1 packets followed by a flush.
func rewriteServedPack(t testing.TB, body []byte, mutate func(pack []byte) []byte) []byte {
	t.Helper()
	var head, pack bytes.Buffer
	seenPack := false
	for _, pkt := range splitPktLines(t, body) {
		if len(pkt) == 4 { // flush
			if !seenPack {
				head.Write(pkt)
			}
			continue
		}
		switch pkt[4] {
		case 1:
			seenPack = true
			pack.Write(pkt[5:])
		case 2, 3:
		default:
			if !seenPack {
				head.Write(pkt)
			}
		}
	}
	if !seenPack {
		t.Fatalf("the response carries no pack: %q", body)
	}
	out := head.Bytes()
	data := mutate(pack.Bytes())
	for len(data) > 0 {
		n := min(len(data), 60000)
		out = append(out, fmt.Sprintf("%04x", n+5)...)
		out = append(out, 1)
		out = append(out, data[:n]...)
		data = data[n:]
	}
	return append(out, "0000"...)
}
