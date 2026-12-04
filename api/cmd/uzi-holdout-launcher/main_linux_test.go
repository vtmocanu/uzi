package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/evalholdout"
	"github.com/vtmocanu/uzi/api/internal/holdoutjunit"
	"golang.org/x/sys/unix"
)

const passingReport = `<testsuite><testcase classname="Fixture" name="declared"/></testsuite>`

func TestLauncherOutcome(t *testing.T) {
	for _, tc := range []struct {
		name, build, test, want string
	}{
		{"passed", "build", "pass", `{"kind":"test_completed","exitCode":0,"declaredCase":"passed"}`},
		{"failed", "build", "fail", `{"kind":"test_completed","exitCode":7,"declaredCase":"failed"}`},
		{"mismatch", "build", "mismatch", `{"kind":"test_completed","exitCode":7,"declaredCase":"passed"}`},
		{"missing", "build", "missing", `{"kind":"test_completed","exitCode":0,"declaredCase":"invalid"}`},
		{"wrong case", "build", "wrong", `{"kind":"test_completed","exitCode":0,"declaredCase":"invalid"}`},
		{"duplicate case", "build", "duplicate", `{"kind":"test_completed","exitCode":0,"declaredCase":"invalid"}`},
		{"symlink", "build", "symlink", `{"kind":"test_completed","exitCode":0,"declaredCase":"invalid"}`},
		{"replaced directory", "build", "replaced-directory", `{"kind":"test_completed","exitCode":0,"declaredCase":"invalid"}`},
		{"fifo", "build", "fifo", `{"kind":"test_completed","exitCode":0,"declaredCase":"invalid"}`},
		{"exact limit", "build", "limit", `{"kind":"test_completed","exitCode":0,"declaredCase":"passed"}`},
		{"oversized", "build", "oversized", `{"kind":"test_completed","exitCode":0,"declaredCase":"invalid"}`},
		{"signaled", "build", "signal", `{"kind":"setup_failed"}`},
		{"failed build", "build-fails", "pass", `{"kind":"setup_failed"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, manifest := fixtureLauncher(t, tc.build, tc.test)
			raw, err := json.Marshal(manifest)
			if err != nil {
				t.Fatal(err)
			}
			var frame bytes.Buffer
			if err := l.serve(nil, bytes.NewReader(raw), &frame); err != nil {
				t.Fatal(err)
			}
			if got := frame.String(); got != tc.want+"\n" {
				t.Fatalf("got %q, want %q", got, tc.want+"\n")
			}
			if tc.build == "build-fails" {
				entries, err := os.ReadDir(l.scratch)
				if err != nil || len(entries) != 0 {
					t.Fatalf("scratch touched after failed build: %v %v", entries, err)
				}
			}
		})
	}
}

func TestLauncherRefusesNonQuiescentBuild(t *testing.T) {
	l, manifest := fixtureLauncher(t, "build", "pass")
	l.namespace.kill = func(int, unix.Signal) error { return unix.EPERM }
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if got := l.run(bytes.NewReader(raw)); got.Kind != setupFailed {
		t.Fatalf("unexpected outcome: %v", got.Kind)
	}
	if entries, err := os.ReadDir(l.scratch); err != nil || len(entries) != 0 {
		t.Fatalf("scratch touched with active build descendants: %v %v", entries, err)
	}
}

func TestStopBuildDescendants(t *testing.T) {
	var calls []string
	reaped := false
	kill := func(pid int, signal unix.Signal) error {
		if pid != -1 {
			t.Fatalf("kill targeted PID %d", pid)
		}
		switch signal {
		case unix.SIGKILL:
			calls = append(calls, "kill")
			return nil
		case 0:
			calls = append(calls, "probe")
			if !reaped {
				t.Fatal("probed process absence before reaping")
			}
			return unix.ESRCH
		default:
			t.Fatalf("unexpected signal %v", signal)
			return unix.EINVAL
		}
	}
	wait := func(pid int, status *unix.WaitStatus, options int, usage *unix.Rusage) (int, error) {
		if pid != -1 || options != unix.WNOHANG || status != nil || usage != nil {
			t.Fatal("expected a nonblocking reap for any child")
		}
		calls = append(calls, "reap")
		if reaped {
			return -1, unix.ECHILD
		}
		reaped = true
		return 42, nil
	}

	if stopBuildDescendants(2, kill, wait) || len(calls) != 0 {
		t.Fatal("attempted namespace-wide cleanup outside PID 1")
	}
	if !stopBuildDescendants(1, kill, wait) {
		t.Fatal("refused a quiescent private namespace")
	}
	if want := []string{"kill", "reap", "kill", "reap", "probe"}; !slices.Equal(calls, want) {
		t.Fatalf("got %v, want %v", calls, want)
	}
}

func TestLauncherStream(t *testing.T) {
	for _, tc := range []struct {
		build, want string
	}{
		{"build", `{"kind":"test_completed","exitCode":7,"declaredCase":"failed"}`},
		{"build-compile-diagnostic", `{"kind":"setup_failed"}`},
		{"build-dependency-diagnostic", `{"kind":"setup_failed"}`},
	} {
		t.Run(tc.build, func(t *testing.T) {
			l, manifest := fixtureLauncher(t, tc.build, "fail")
			assertLauncherFrame(t, l, manifest, tc.want)
		})
	}
}

func assertLauncherFrame(t *testing.T, l launcher, manifest evalholdout.Manifest, want string) {
	t.Helper()
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(filepath.Join(l.binPath, "fixture"), "-test.run=^TestFixture$", "--", "serve", l.stage, l.scratch, l.binPath, l.python.executable, l.python.inventory) // #nosec G204 -- The fixture executable is this test binary and its arguments are controlled by the test.
	// A coverage-instrumented test binary warns on stderr unless GOCOVERDIR is set.
	cmd.Env = []string{"GORACE=atexit_sleep_ms=0", "GOCOVERDIR=" + t.TempDir()}
	cmd.Stdin = bytes.NewReader(raw)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	stdout, err := cmd.Output()
	if err != nil {
		t.Fatalf("launcher fixture exited with %v, stderr %q", err, stderr.Bytes())
	}
	if string(stdout) != want+"\n" || stderr.Len() != 0 {
		t.Fatalf("got stdout %q and stderr %q, want %q and empty stderr", stdout, stderr.Bytes(), want+"\n")
	}
}

func TestLauncherFreshPath(t *testing.T) {
	l, manifest := fixtureLauncher(t, "build", "pass")
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if got := l.run(bytes.NewReader(raw)); got.DeclaredCase != holdoutjunit.Passed {
			t.Fatalf("unexpected evidence: %v", got.DeclaredCase)
		}
	}
	entries, err := filepath.Glob(filepath.Join(l.scratch, "junit-*"))
	if err != nil || len(entries) != 2 {
		t.Fatalf("expected two fresh output directories: %v %v", entries, err)
	}
	for _, dir := range entries {
		info, err := os.Stat(dir)
		if err != nil {
			t.Fatal(err)
		}
		if !info.IsDir() || info.Mode().Perm() != 0o700 {
			t.Fatalf("unexpected report directory mode: %v", info.Mode())
		}
	}
}

func TestLauncherInvalidInput(t *testing.T) {
	l, manifest := fixtureLauncher(t, "build", "pass")
	valid, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	for _, raw := range []string{
		string(valid) + "{}",
		string(valid) + strings.Repeat(" ", evalholdout.MaxBundleBytes),
		strings.ReplaceAll(string(valid), evalholdout.ReportPathPlaceholder, ""),
		strings.ReplaceAll(string(valid), evalholdout.ReportPathPlaceholder, evalholdout.ReportPathPlaceholder+evalholdout.ReportPathPlaceholder),
		strings.ReplaceAll(string(valid), `"fixture"`, `"./fixture"`),
	} {
		if got := l.run(strings.NewReader(raw)); got != (outcome{Kind: setupFailed}) {
			t.Fatalf("unexpected outcome: %v", got.Kind)
		}
	}
	entries, err := os.ReadDir(l.scratch)
	if err != nil || len(entries) != 0 {
		t.Fatalf("scratch touched for invalid input: %v %v", entries, err)
	}
}

func quiescentNamespace() namespaceOps {
	return namespaceOps{
		pid:  1,
		kill: func(int, unix.Signal) error { return unix.ESRCH },
		wait: func(int, *unix.WaitStatus, int, *unix.Rusage) (int, error) { return -1, unix.ECHILD },
	}
}

func fixtureLauncher(t *testing.T, build, test string) (launcher, evalholdout.Manifest) {
	t.Helper()
	l := launcher{stage: t.TempDir(), scratch: t.TempDir(), binPath: t.TempDir(), namespace: quiescentNamespace()}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(exe, filepath.Join(l.binPath, "fixture")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.stage, reportName), []byte(passingReport), 0o600); err != nil {
		t.Fatal(err)
	}
	return l, evalholdout.Manifest{
		Version: 1, Files: []evalholdout.Overlay{},
		ImageDigest: "sha256:" + strings.Repeat("a", 64),
		Assertion:   "Fixture.declared",
		BuildArgv:   []string{"fixture", "-test.run=^TestFixture$", "--", build},
		TestArgv:    []string{"fixture", "-test.run=^TestFixture$", "--", test, "--report=" + evalholdout.ReportPathPlaceholder},
	}
}

// TestFixture is executed as a child by the launcher tests.
func TestFixture(t *testing.T) {
	if len(os.Args) < 4 || os.Args[2] != "--" {
		return
	}
	if os.Args[3] == "serve" {
		l := launcher{
			stage: os.Args[4], scratch: os.Args[5], binPath: os.Args[6],
			python:    pythonBuild{executable: os.Args[7], inventory: os.Args[8]},
			namespace: quiescentNamespace(),
		}
		if l.serve(nil, os.Stdin, os.Stdout) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	_, _ = fmt.Fprintln(os.Stdout, "fixture stdout")
	_, _ = fmt.Fprintln(os.Stderr, "fixture stderr")
	if _, err := os.Stat(reportName); err != nil {
		os.Exit(99)
	}
	mode := os.Args[3]
	switch mode {
	case "build":
		os.Exit(0)
	case "build-fails":
		os.Exit(2)
	case "build-compile-diagnostic":
		_, _ = fmt.Fprintln(os.Stdout, `{"kind":"compile_failed"}`)
		os.Exit(20)
	case "build-dependency-diagnostic":
		_, _ = fmt.Fprintln(os.Stderr, `{"kind":"dependency_unavailable"}`)
		os.Exit(21)
	}
	path, ok := strings.CutPrefix(os.Args[4], "--report=")
	if !ok || !filepath.IsAbs(path) {
		os.Exit(99)
	}
	xml, code := passingReport, 0
	var err error
	switch mode {
	case "fail":
		xml = `<testsuite><testcase classname="Fixture" name="declared"><failure>fixture details</failure></testcase></testsuite>`
		code = 7
	case "mismatch":
		code = 7
	case "wrong":
		xml = strings.Replace(xml, "declared", "declaredExtra", 1)
	case "duplicate":
		xml = `<testsuites>` + xml + xml + `</testsuites>`
	case "limit", "oversized":
		xml += strings.Repeat(" ", holdoutjunit.MaxReportBytes-len(xml))
		if mode == "oversized" {
			xml += " "
		}
	case "missing":
		os.Exit(0)
	case "symlink":
		target, absErr := filepath.Abs(reportName)
		if absErr != nil || os.Symlink(target, path) != nil {
			os.Exit(99)
		}
		os.Exit(0)
	case "replaced-directory":
		if writeErr := os.WriteFile(path, []byte(xml), 0o600); writeErr != nil { //nolint:gosec // The launcher supplies the private synthetic report path.
			os.Exit(99)
		}
		dir := filepath.Dir(path)
		if os.Rename(dir, dir+"-original") != nil || os.Mkdir(dir, 0o700) != nil { // #nosec G703 -- The test launcher supplies this path inside t.TempDir.
			os.Exit(99)
		}
		os.Exit(0)
	case "fifo":
		if unix.Mkfifo(path, 0o600) != nil {
			os.Exit(99)
		}
		os.Exit(0)
	case "signal":
		if unix.Kill(os.Getpid(), unix.SIGKILL) != nil {
			os.Exit(99)
		}
		os.Exit(99)
	}
	err = os.WriteFile(path, []byte(xml), 0o600) // #nosec G703 -- The test launcher supplies this path inside t.TempDir.
	if err != nil {
		os.Exit(99)
	}
	os.Exit(code)
}
