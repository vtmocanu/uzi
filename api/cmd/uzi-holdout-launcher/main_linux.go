// uzi-holdout-launcher runs one holdout inside a provisioned Linux container.
package main

import (
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/vtmocanu/uzi/api/internal/evalholdout"
	"github.com/vtmocanu/uzi/api/internal/holdoutjunit"
	"golang.org/x/sys/unix"
)

const (
	reportName     = "junit.xml"
	executablePath = "/usr/local/bin:/usr/bin:/bin"
)

type outcomeKind string

const (
	setupFailed           outcomeKind           = "setup_failed"
	compileFailed         outcomeKind           = "compile_failed"
	dependencyUnavailable outcomeKind           = "dependency_unavailable"
	testCompleted         outcomeKind           = "test_completed"
	invalidCase           holdoutjunit.Evidence = "invalid"
)

type outcome struct {
	Kind         outcomeKind           `json:"kind"`
	ExitCode     *int                  `json:"exitCode,omitempty"`
	DeclaredCase holdoutjunit.Evidence `json:"declaredCase,omitempty"`
}

type launcher struct {
	stage     string
	scratch   string
	binPath   string
	python    pythonBuild
	namespace namespaceOps
}

type namespaceOps struct {
	pid  int
	kill func(int, unix.Signal) error
	wait func(int, *unix.WaitStatus, int, *unix.Rusage) (int, error)
}

func main() {
	if os.Getpid() != 1 {
		os.Exit(1)
	}
	// The test shares the launcher's UID. Keep its processes from opening
	// the launcher's Docker attach descriptors through /proc or ptrace.
	if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		os.Exit(1)
	}

	l := launcher{
		stage: "/stage", scratch: "/scratch", binPath: executablePath,
		python:    pythonBuild{executable: pythonExecutable, inventory: pythonInventory},
		namespace: namespaceOps{pid: os.Getpid(), kill: unix.Kill, wait: unix.Wait4},
	}
	if err := l.serve(os.Args[1:], os.Stdin, os.Stdout); err != nil {
		os.Exit(1)
	}
}

func (l launcher) serve(args []string, input io.Reader, output io.Writer) error {
	result := outcome{Kind: setupFailed}
	if len(args) == 0 {
		result = l.run(input)
	}
	return json.NewEncoder(output).Encode(result)
}

func (l launcher) run(input io.Reader) outcome {
	failure := outcome{Kind: setupFailed}
	manifest, err := evalholdout.Parse(input)
	if err != nil {
		return failure
	}

	var buildOutcome outcomeKind
	if manifest.BuildArgv[0] == pythonBuildName {
		buildOutcome = l.runPythonBuild(manifest.BuildArgv[1:])
	} else {
		build := l.command(manifest.BuildArgv)
		if build == nil || build.Run() != nil {
			return failure
		}
	}
	if !stopBuildDescendants(l.namespace.pid, l.namespace.kill, l.namespace.wait) {
		return failure
	}
	if buildOutcome != "" {
		return outcome{Kind: buildOutcome}
	}

	// Create the report directory only after the build has finished. Its
	// lifetime is the one-shot container's scratch mount.
	name := "junit-" + rand.Text()
	dir := filepath.Join(l.scratch, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return failure
	}
	dirFD, err := unix.Open(dir, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return failure
	}
	defer func() { _ = unix.Close(dirFD) }()
	var openedDir unix.Stat_t
	if unix.Fstat(dirFD, &openedDir) != nil {
		return failure
	}

	reportPath := filepath.Join(dir, reportName)
	for i, arg := range manifest.TestArgv[1:] {
		manifest.TestArgv[i+1] = strings.ReplaceAll(arg, evalholdout.ReportPathPlaceholder, reportPath)
	}
	test := l.command(manifest.TestArgv)
	if test == nil {
		return failure
	}
	err = test.Run()
	if _, exited := err.(*exec.ExitError); err != nil && !exited {
		return failure
	}
	code := test.ProcessState.ExitCode()
	if code < 0 || code > 255 {
		return failure
	}

	evidence := readCase(dirFD, manifest.Assertion)
	var namedDir unix.Stat_t
	if unix.Lstat(dir, &namedDir) != nil || namedDir.Mode&unix.S_IFMT != unix.S_IFDIR ||
		namedDir.Dev != openedDir.Dev || namedDir.Ino != openedDir.Ino {
		evidence = invalidCase
	}
	return outcome{Kind: testCompleted, ExitCode: &code, DeclaredCase: evidence}
}

// PID 1 owns the private container PID namespace and adopts orphaned children.
// Signal the namespace as a whole so setsid and process-group changes cannot
// leave a build descendant running when the test's report path is created.
func stopBuildDescendants(namespacePID int,
	kill func(int, unix.Signal) error,
	wait func(int, *unix.WaitStatus, int, *unix.Rusage) (int, error),
) bool {
	if namespacePID != 1 {
		return false
	}
	deadline := time.Now().Add(500 * time.Millisecond)
	for time.Now().Before(deadline) {
		if err := kill(-1, unix.SIGKILL); err != nil && err != unix.ESRCH {
			return false
		}
		pid, err := wait(-1, nil, unix.WNOHANG, nil)
		if err == unix.ECHILD && kill(-1, 0) == unix.ESRCH {
			return true
		}
		if err != nil && err != unix.ECHILD && err != unix.EINTR {
			return false
		}
		if pid <= 0 {
			time.Sleep(time.Millisecond)
		}
	}
	return false
}

func (l launcher) command(argv []string) *exec.Cmd {
	name := argv[0]
	if filepath.Base(name) != name || name == "." || name == ".." {
		return nil
	}
	for _, dir := range filepath.SplitList(l.binPath) {
		path, err := exec.LookPath(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		cmd := exec.Command(path, argv[1:]...) // #nosec G204 -- The holdout runs literal argv from fixed image executable directories inside the sandbox.
		cmd.Dir = l.stage
		cmd.Env = []string{"PATH=" + l.binPath, "HOME=" + l.scratch, "TMPDIR=" + l.scratch}
		// Nil stdin, stdout and stderr connect the child to /dev/null.
		return cmd
	}
	return nil
}

func readCase(dirFD int, assertion string) holdoutjunit.Evidence {
	// Open relative to the pinned directory. Nonblocking open lets us
	// reject a FIFO without waiting for a writer.
	fd, err := unix.Openat(dirFD, reportName, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return invalidCase
	}
	report := os.NewFile(uintptr(fd), reportName)
	defer func() { _ = report.Close() }()

	var before unix.Stat_t
	if err := unix.Fstat(fd, &before); err != nil || before.Mode&unix.S_IFMT != unix.S_IFREG ||
		before.Size <= 0 || before.Size > holdoutjunit.MaxReportBytes {
		return invalidCase
	}
	evidence, err := holdoutjunit.Parse(report, assertion)
	if err != nil {
		return invalidCase
	}
	// Check both the opened inode and the path. A process can modify the
	// opened inode in place or replace the directory entry while we read it.
	var after, named unix.Stat_t
	if unix.Fstat(fd, &after) != nil || unix.Fstatat(dirFD, reportName, &named, unix.AT_SYMLINK_NOFOLLOW) != nil ||
		!sameReport(before, after) || !sameReport(before, named) {
		return invalidCase
	}
	return evidence
}

func sameReport(a, b unix.Stat_t) bool {
	return a.Dev == b.Dev && a.Ino == b.Ino && a.Mode == b.Mode && a.Size == b.Size &&
		a.Mtim == b.Mtim && a.Ctim == b.Ctim
}
