// uzi-holdout-acquire is the worker-only executable for cold holdout acquisition.
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"

	"github.com/vtmocanu/uzi/api/internal/holdoutpack"
)

const (
	workspace  = "/var/lib/uzi-holdout/acquisition"
	gitName    = "git"
	maxInput   = 16 << 10
	maxEntries = 20_000
)

// Exit codes are the whole diagnostic interface. Child diagnostics are discarded.
type status int

const (
	success status = iota
	badRequest
	badWorkspace
	fetchFailed
	ingestFailed
	cleanupFailed
)

type request struct {
	repoURL       string
	authorization string
	sha           string
	treeSHA       string
	patch         []byte
}

var (
	sha1Pattern   = regexp.MustCompile(`^[0-9a-f]{40}$`)
	bucketPattern = regexp.MustCompile(`^[0-9a-f]{2}$`)
)

func main() {
	os.Exit(int(run()))
}

func run() status {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	trial := len(os.Args) == 2 && os.Args[1] == "--trial"
	if len(os.Args) != 1 && !trial {
		return badRequest
	}

	// The supervisor writes one request and closes stdin. The process exits
	// after run returns, even if a stalled writer leaves the reader blocked.
	type readResult struct {
		req request
		ok  bool
	}
	readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	input := make(chan readResult, 1)
	go func() {
		req, ok := readAcquisitionRequest(os.Stdin, trial)
		input <- readResult{req, ok}
	}()
	select {
	case <-readCtx.Done():
		return badRequest
	case result := <-input:
		if !result.ok || readCtx.Err() != nil {
			return badRequest
		}
		return acquire(ctx, workspace, result.req, download)
	}
}

func readAcquisitionRequest(src io.Reader, trial bool) (request, bool) {
	if !trial {
		return readRequest(src)
	}
	reader := bufio.NewReaderSize(src, maxInput+1)
	header, err := reader.ReadSlice('\n')
	if err != nil || len(header) > maxInput {
		return request{}, false
	}
	req, ok := decodeRequest(bytes.NewReader(header), true)
	if !ok {
		return request{}, false
	}
	req.patch, err = io.ReadAll(io.LimitReader(reader, maxTrialPatchBytes+1))
	return req, err == nil && len(req.patch) <= maxTrialPatchBytes
}

func readRequest(src io.Reader) (request, bool) {
	return decodeRequest(src, false)
}

func decodeRequest(src io.Reader, trial bool) (request, bool) {
	var req request
	raw, err := io.ReadAll(io.LimitReader(src, maxInput+1))
	if err != nil || len(raw) > maxInput {
		return req, false
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	if token, err := dec.Token(); err != nil || token != json.Delim('{') {
		return req, false
	}
	fields := map[string]*string{"repoUrl": &req.repoURL, "authorization": &req.authorization, "sha": &req.sha}
	if trial {
		fields["treeSha"] = &req.treeSHA
	}
	for dec.More() {
		key, err := dec.Token()
		name, _ := key.(string)
		field := fields[name]
		if err != nil || field == nil {
			return req, false
		}
		delete(fields, name)
		token, err := dec.Token()
		value, ok := token.(string)
		if err != nil || !ok || strings.ContainsFunc(value, func(r rune) bool { return r < ' ' || r > '~' }) {
			return req, false
		}
		*field = value
	}
	if token, err := dec.Token(); err != nil || token != json.Delim('}') {
		return req, false
	}
	if _, err := dec.Token(); err != io.EOF || len(fields) != 0 {
		return req, false
	}

	repo, err := url.Parse(req.repoURL)
	return req, err == nil && repo.Scheme == "https" && repo.Hostname() != "" &&
		repo.User == nil && repo.Opaque == "" && !repo.ForceQuery && repo.RawQuery == "" &&
		!strings.Contains(req.repoURL, "#") && validPin(req.sha) && (!trial || validPin(req.treeSHA))
}

func validPin(sha string) bool {
	return sha1Pattern.MatchString(sha) && sha != strings.Repeat("0", 40)
}

func download(ctx context.Context, req request) (*holdoutpack.Pack, error) {
	return holdoutpack.Fetch(ctx, req.repoURL, req.authorization, req.sha, nil, 192<<20,
		holdoutpack.Limits{
			PackBytes:     128 << 20,
			Entries:       maxEntries,
			ObjectBytes:   256 << 20,
			InflatedBytes: 272 << 20,
		})
}

func acquire(ctx context.Context, root string, req request, fetch func(context.Context, request) (*holdoutpack.Pack, error)) (result status) {
	if !validPin(req.sha) {
		return badRequest
	}
	canonical, err := filepath.EvalSymlinks(root)
	if err != nil || !filepath.IsAbs(root) || canonical != root {
		return badWorkspace
	}
	rootFS, err := os.OpenRoot(root)
	if err != nil {
		return badWorkspace
	}
	defer func() { _ = rootFS.Close() }()
	if !directoryContainsOnly(rootFS, ".", "") {
		return badWorkspace
	}
	// A fixed reservation excludes simultaneous writers. The second check
	// catches publication between the first check and Mkdir.
	const pendingName = ".pending"
	pending := filepath.Join(root, pendingName)
	if err := rootFS.Mkdir(pendingName, 0o700); err != nil {
		return badWorkspace
	}
	defer func() {
		if result != success && rootFS.RemoveAll(pendingName) != nil {
			result = cleanupFailed
		}
	}()
	if !directoryContainsOnly(rootFS, ".", pendingName) {
		return badWorkspace
	}

	pack, err := fetch(ctx, req)
	if err != nil || pack == nil || ctx.Err() != nil {
		return fetchFailed
	}

	ingestCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if git(ingestCtx, pending, nil, "init", "--bare", "--object-format=sha1", "--template=").Run() != nil {
		return ingestFailed
	}
	shallowFile := filepath.Join(pendingName, "shallow")
	if len(pack.Shallow) > 0 {
		if err := rootFS.WriteFile(shallowFile, []byte(strings.Join(pack.Shallow, "\n")+"\n"), 0o600); err != nil {
			return ingestFailed
		}
	}
	if git(ingestCtx, pending, bytes.NewReader(pack.Pack), "unpack-objects", "--strict").Run() != nil {
		return ingestFailed
	}
	if len(pack.Shallow) > 0 && (!checkShallowCommits(ingestCtx, pending, pack.Shallow) || rootFS.Remove(shallowFile) != nil) {
		return ingestFailed
	}
	if req.treeSHA != "" && !reconstructTrial(ingestCtx, pending, req) {
		return ingestFailed
	}
	if !checkLooseObjects(ingestCtx, rootFS, pendingName, req.sha) {
		return ingestFailed
	}
	// A type lookup on the exact OID does not peel tags pointing at commits.
	kind, err := git(ingestCtx, pending, nil, "cat-file", "-t", req.sha).Output()
	if err != nil || string(kind) != "commit\n" || ingestCtx.Err() != nil {
		return ingestFailed
	}
	if err := rootFS.Rename(pendingName, gitName); err != nil {
		return ingestFailed
	}
	return success
}

func checkShallowCommits(ctx context.Context, dir string, ids []string) bool {
	input := strings.NewReader(strings.Join(ids, "\n") + "\n")
	out, err := git(ctx, dir, input, "cat-file", "--batch-check=%(objectname) %(objecttype)").Output()
	return err == nil && string(out) == strings.Join(ids, " commit\n")+" commit\n"
}

func directoryContainsOnly(root *os.Root, dir, name string) bool {
	info, err := root.Lstat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	d, err := root.Open(dir)
	if err != nil {
		return false
	}
	defer func() { _ = d.Close() }()
	names, err := d.Readdirnames(2)
	if err != nil && err != io.EOF {
		return false
	}
	if name == "" {
		return len(names) == 0
	}
	return len(names) == 1 && names[0] == name
}

func git(ctx context.Context, dir string, stdin io.Reader, args ...string) *exec.Cmd {
	// The script is fixed. Git receives each argument literally. exec replaces
	// Bash so CommandContext terminates the Git process itself.
	argv := []string{"--noprofile", "--norc", "-c",
		`ulimit -v 393216 && ulimit -c 0 && umask 077 && exec /usr/bin/git "$@"`,
		"uzi-holdout-git", "--no-replace-objects", "--git-dir=.", "-c", "core.hooksPath=/dev/null"}
	cmd := exec.CommandContext(ctx, "/bin/bash", append(argv, args...)...) //nolint:gosec // Fixed executable and script, with literal Git arguments.
	cmd.Dir = dir
	cmd.Stdin = stdin
	cmd.Env = []string{
		"LC_ALL=C",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_ATTR_NOSYSTEM=1",
		"GIT_NO_LAZY_FETCH=1",
		"GIT_ALLOW_PROTOCOL=",
		"GIT_TERMINAL_PROMPT=0",
	}
	cmd.WaitDelay = time.Second
	return cmd
}

func checkLooseObjects(ctx context.Context, root *os.Root, dir, pin string) bool {
	objects := path.Join(dir, "objects")
	info, err := root.Lstat(objects)
	if err != nil || !info.IsDir() {
		return false
	}
	// Bare init creates these empty directories. Require that they stayed empty
	// and remove them, leaving only loose objects for the stager.
	for _, name := range []string{"info", "pack"} {
		subdir := path.Join(objects, name)
		if !directoryContainsOnly(root, subdir, "") || root.Remove(subdir) != nil {
			return false
		}
	}
	count := 0
	found := false
	err = fs.WalkDir(root.FS(), objects, func(name string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if name == objects && entry.IsDir() {
			return nil
		}
		bucket := path.Dir(name)
		if bucket == objects && entry.IsDir() && bucketPattern.MatchString(entry.Name()) {
			return nil
		}
		oid := path.Base(bucket) + entry.Name()
		count++
		if count > maxEntries || !entry.Type().IsRegular() || path.Dir(bucket) != objects ||
			!sha1Pattern.MatchString(oid) {
			return os.ErrInvalid
		}
		found = found || oid == pin
		return nil
	})
	return err == nil && found
}
