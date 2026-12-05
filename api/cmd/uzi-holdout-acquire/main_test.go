package main

import (
	"bytes"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/holdoutpack"
)

func TestReadRequest(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	const good = `{"repoUrl":"https://example.test/org/repo.git","authorization":"Bearer fixture","sha":"` + sha + `"}`
	got, ok := readRequest(strings.NewReader(good))
	if !ok || got.repoURL != "https://example.test/org/repo.git" || got.authorization != "Bearer fixture" || got.sha != sha || got.treeSHA != "" || got.patch != nil {
		t.Fatal("valid request rejected or changed")
	}
	for name, input := range map[string]string{
		"unknown bundle":    strings.Replace(good, "{", `{"bundle":"fixture",`, 1),
		"duplicate":         strings.Replace(good, "{", `{"authorization":"",`, 1),
		"wrong casing":      strings.Replace(good, "repoUrl", "RepoUrl", 1),
		"wrong type":        strings.Replace(good, `"Bearer fixture"`, "123", 1),
		"null":              strings.Replace(good, `"Bearer fixture"`, "null", 1),
		"missing":           strings.Replace(good, `"authorization":"Bearer fixture",`, "", 1),
		"header control":    strings.Replace(good, "Bearer fixture", `Bearer\r\nfixture`, 1),
		"insecure URL":      strings.Replace(good, "https:", "http:", 1),
		"userinfo":          strings.Replace(good, "//example", "//user@example", 1),
		"query":             strings.Replace(good, "repo.git", "repo.git?q=1", 1),
		"fragment":          strings.Replace(good, "repo.git", "repo.git#", 1),
		"abbreviated pin":   strings.Replace(good, sha, sha[:12], 1),
		"uppercase pin":     strings.Replace(good, sha, strings.ToUpper(sha), 1),
		"zero pin":          strings.Replace(good, sha, strings.Repeat("0", 40), 1),
		"trailing document": good + "{}",
		"over budget":       good + strings.Repeat(" ", maxInput),
	} {
		t.Run(name, func(t *testing.T) {
			if _, ok := readRequest(strings.NewReader(input)); ok {
				t.Fatal("invalid request accepted")
			}
		})
	}
}

func fixtureGit(t *testing.T, dir, stdin string, args ...string) []byte {
	t.Helper()
	out, err := git(t.Context(), dir, strings.NewReader(stdin), args...).Output()
	if err != nil {
		t.Fatalf("fixture Git %s: %v", args[0], err)
	}
	return out
}

func fixturePack(t *testing.T) (pack, disconnected []byte, pin, blob, tag string) {
	t.Helper()
	dir := t.TempDir()
	fixtureGit(t, dir, "", "init", "--bare", "--object-format=sha1", "--template=")
	blob = strings.TrimSpace(string(fixtureGit(t, dir, "fixture content\n", "hash-object", "-w", "--stdin")))
	tree := strings.TrimSpace(string(fixtureGit(t, dir, "100644 blob "+blob+"\tfixture.txt\n", "mktree")))
	commit := fmt.Sprintf("tree %s\nauthor Test <test@example.test> 1 +0000\ncommitter Test <test@example.test> 1 +0000\n\nfixture\n", tree)
	pin = strings.TrimSpace(string(fixtureGit(t, dir, commit, "hash-object", "-w", "-t", "commit", "--stdin")))
	tagBody := fmt.Sprintf("object %s\ntype commit\ntag fixture\ntagger Test <test@example.test> 1 +0000\n\nfixture\n", pin)
	tag = strings.TrimSpace(string(fixtureGit(t, dir, tagBody, "mktag")))
	pack = fixtureGit(t, dir, tag+"\n", "pack-objects", "--stdout", "--revs")
	// Without --revs, Git emits only the listed objects, so this commit's
	// tree will be missing even though preflight accepts the pack framing.
	disconnected = fixtureGit(t, dir, blob+"\n"+pin+"\n", "pack-objects", "--stdout")
	return pack, disconnected, pin, blob, tag
}

// Use the real preflight seam before passing exact bytes to local Git.
func localFetch(pack []byte) func(context.Context, request) (*holdoutpack.Pack, error) {
	return func(ctx context.Context, _ request) (*holdoutpack.Pack, error) {
		checked, err := holdoutpack.Preflight(ctx, bytes.NewReader(pack), holdoutpack.Limits{
			PackBytes: 1 << 20, Entries: 32, ObjectBytes: 4096, InflatedBytes: 16 << 10,
		})
		return &holdoutpack.Pack{Pack: checked}, err
	}
}

func TestAcquirePack(t *testing.T) {
	pack, disconnected, pin, blob, tag := fixturePack(t)

	ambient := t.TempDir()
	// The inherited global config, Git paths and trace destination would
	// interfere with acquisition if passed on to the subprocess.
	config := filepath.Join(ambient, "config")
	if err := os.WriteFile(config, []byte("[malformed\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	trace := filepath.Join(ambient, "trace")
	t.Setenv("GIT_CONFIG_GLOBAL", config)
	t.Setenv("GIT_DIR", filepath.Join(ambient, "repo"))
	t.Setenv("GIT_OBJECT_DIRECTORY", filepath.Join(ambient, "objects"))
	t.Setenv("GIT_TRACE", trace)
	t.Setenv("GIT_DEFAULT_HASH", "sha256")
	t.Setenv("PATH", ambient)

	for _, tt := range []struct {
		name string
		pin  string
		pack []byte
		want status
	}{
		{"valid", pin, pack, success},
		{"truncated pack", pin, pack[:len(pack)-1], fetchFailed},
		{"missing tree", pin, disconnected, ingestFailed},
		{"absent pin", strings.Repeat("a", 40), pack, ingestFailed},
		{"blob pin", blob, pack, ingestFailed},
		{"annotated tag pin", tag, pack, ingestFailed},
		{"malformed pin", pin + "^{}", pack, badRequest},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			got := acquire(t.Context(), root, request{sha: tt.pin}, localFetch(tt.pack))
			if got != tt.want {
				t.Fatalf("acquire status %d, want %d", got, tt.want)
			}
			entries, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			if got != success {
				if len(entries) != 0 {
					t.Fatal("failed acquisition left partial output")
				}
				return
			}
			if len(entries) != 1 || entries[0].Name() != "git" {
				t.Fatal("expected only the published Git directory")
			}
			dir := filepath.Join(root, "git")
			info, err := os.Stat(dir)
			if err != nil || info.Mode().Perm() != 0o700 {
				t.Fatal("published Git directory lacks private permissions")
			}
			for _, id := range []string{pin, blob, tag} {
				info, err := os.Lstat(filepath.Join(dir, "objects", id[:2], id[2:]))
				if err != nil || !info.Mode().IsRegular() {
					t.Fatal("expected a regular loose object")
				}
			}
			if got := string(fixtureGit(t, dir, "", "cat-file", "blob", pin+":fixture.txt")); got != "fixture content\n" {
				t.Fatal("unexpected pinned tree contents")
			}
			if _, err := os.Lstat(filepath.Join(dir, "hooks")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("unexpected hooks directory")
			}
		})
	}
	if _, err := os.Lstat(trace); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("ambient Git tracing ran")
	}
}

func TestAcquireRequiresEmptyWorkspace(t *testing.T) {
	root := t.TempDir()
	const pin = "0123456789abcdef0123456789abcdef01234567"
	foreign := filepath.Join(root, "foreign")
	if err := os.WriteFile(foreign, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	empty := t.TempDir()
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(empty, link); err != nil {
		t.Fatal(err)
	}
	fetch := func(context.Context, request) (*holdoutpack.Pack, error) {
		t.Error("invalid workspace reached fetch")
		return nil, errors.New("test fixture")
	}
	for _, dir := range []string{root, link, empty + "/.", filepath.Join(root, "absent"), foreign} {
		if got := acquire(t.Context(), dir, request{sha: pin}, fetch); got != badWorkspace {
			t.Errorf("acquire status %d, want workspace failure", got)
		}
	}
	if entries, err := os.ReadDir(empty); err != nil || len(entries) != 0 {
		t.Fatal("refused alias left output in its target")
	}
	if got, err := os.ReadFile(foreign); err != nil || string(got) != "keep" { //nolint:gosec // Fixed file under the test workspace.
		t.Fatal("refused workspace was changed")
	}
}

func TestAcquireReservesWorkspace(t *testing.T) {
	root := t.TempDir()
	req := request{sha: "0123456789abcdef0123456789abcdef01234567"}
	failure := errors.New("fixture fetch failed")
	got := acquire(t.Context(), root, req, func(ctx context.Context, req request) (*holdoutpack.Pack, error) {
		got := acquire(ctx, root, req, func(context.Context, request) (*holdoutpack.Pack, error) {
			t.Error("second acquisition reached fetch")
			return nil, failure
		})
		if got != badWorkspace {
			t.Errorf("second acquisition status %d, want workspace failure", got)
		}
		return nil, failure
	})
	if got != fetchFailed {
		t.Fatalf("first acquisition status %d, want fetch failure", got)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal("fetch failure left partial output")
	}
}

func TestCheckLooseObjectsRefusesSymlink(t *testing.T) {
	dir := t.TempDir()
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = root.Close() }()
	const pin = "0123456789abcdef0123456789abcdef01234567"
	for _, name := range []string{"alternate/info", "alternate/pack", "alternate/" + pin[:2]} {
		if err := root.MkdirAll(name, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if err := root.WriteFile("alternate/"+pin[:2]+"/"+pin[2:], []byte("loose object fixture"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := root.Symlink("alternate", "objects"); err != nil {
		t.Fatal(err)
	}
	if checkLooseObjects(t.Context(), root, ".", pin) {
		t.Fatal("loose-object inventory followed an objects symlink")
	}
	for _, name := range []string{"alternate/info", "alternate/pack"} {
		if info, err := root.Lstat(name); err != nil || !info.IsDir() {
			t.Fatal("refused inventory removed data behind the symlink")
		}
	}
}

func TestAcquireShallowGitHistory(t *testing.T) {
	dir := t.TempDir()
	fixtureGit(t, dir, "", "init", "--bare", "--initial-branch=main", "--object-format=sha1", "--template=")
	var commits []string
	var parent string
	for i := range 35 {
		if i == 34 {
			parent = "" // Hidden tip on a history independent of main.
		}
		blob := strings.TrimSpace(string(fixtureGit(t, dir, fmt.Sprintf("version %d\n", i), "hash-object", "-w", "--stdin")))
		tree := strings.TrimSpace(string(fixtureGit(t, dir, "100644 blob "+blob+"\tfixture.txt\n", "mktree")))
		body := fmt.Sprintf("tree %s\n%sauthor Test <test@example.test> 1 +0000\ncommitter Test <test@example.test> 1 +0000\n\nfixture\n", tree, parent)
		id := strings.TrimSpace(string(fixtureGit(t, dir, body, "hash-object", "-w", "-t", "commit", "--stdin")))
		commits = append(commits, id)
		parent = "parent " + id + "\n"
	}

	fixtureGit(t, dir, "", "update-ref", "refs/heads/hidden", commits[34])
	fixtureGit(t, dir, "", "config", "uploadpack.hideRefs", "refs/heads/hidden")

	for _, tc := range []struct {
		name         string
		pin, head    int
		entries      uint32
		reachable    bool
		tip          bool
		posts        int32
		omitBoundary bool
		want         status
	}{
		{"advertised pin with history", 33, 33, 3, false, false, 1, false, success},
		{"undeclared missing parent", 33, 33, 3, false, false, 1, true, ingestFailed},
		{"advanced HEAD at depth boundary", 2, 33, 100, false, false, 1, false, success},
		{"advanced HEAD beyond depth boundary", 1, 33, 100, false, false, 1, false, ingestFailed},
		{"reachable SHA capability", 1, 33, 3, true, false, 1, false, success},
		{"hidden tip outside HEAD history", 34, 33, 3, false, true, 1, false, success},
		{"refused tip with pin in advanced HEAD history", 2, 33, 100, false, true, 2, false, success},
		{"refused tip with pin beyond fallback depth", 1, 33, 100, false, true, 2, false, ingestFailed},
		{"pack entry bound", 2, 33, 3, false, false, 1, false, fetchFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixtureGit(t, dir, "", "update-ref", "refs/heads/main", commits[tc.head])
			fixtureGit(t, dir, "", "config", "uploadpack.allowReachableSHA1InWant", fmt.Sprint(tc.reachable))
			fixtureGit(t, dir, "", "config", "uploadpack.allowTipSHA1InWant", fmt.Sprint(tc.tip))
			var posts atomic.Int32
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.Method + " " + r.URL.RequestURI() {
				case "GET /info/refs?service=git-upload-pack":
					w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
					out, err := git(r.Context(), dir, nil, "upload-pack", "--stateless-rpc", "--advertise-refs", ".").Output()
					if err != nil {
						t.Errorf("advertise Git fixture: %v", err)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					_, _ = io.WriteString(w, "001e# service=git-upload-pack\n0000")
					_, _ = w.Write(out)
				case "POST /git-upload-pack":
					step := posts.Add(1)
					w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
					// Stateless Git can accept an ancestor even with tip-only
					// capabilities. Move main during the first POST so Git itself
					// refuses the now-unreachable pin, then restore advertised HEAD.
					refuse := tc.posts == 2 && step == 1
					if refuse {
						if err := git(r.Context(), dir, nil, "update-ref", "refs/heads/main", commits[34]).Run(); err != nil {
							t.Errorf("move fixture HEAD: %v", err)
							w.WriteHeader(http.StatusInternalServerError)
							return
						}
					}
					out, err := git(r.Context(), dir, r.Body, "upload-pack", "--stateless-rpc", ".").Output()
					if refuse {
						if restoreErr := git(r.Context(), dir, nil, "update-ref", "refs/heads/main", commits[tc.head]).Run(); restoreErr != nil {
							t.Errorf("restore fixture HEAD: %v", restoreErr)
						}
						if err == nil || !bytes.Contains(out, []byte("ERR upload-pack: not our ref "+commits[tc.pin])) {
							t.Errorf("expected Git to refuse the exact pin, got %q (%v)", out, err)
						}
					} else if err != nil {
						t.Errorf("serve Git fixture: %v", err)
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					_, _ = w.Write(out)
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			t.Cleanup(server.Close)
			roots := x509.NewCertPool()
			roots.AddCert(server.Certificate())
			root := t.TempDir()
			req := request{repoURL: server.URL, sha: commits[tc.pin]}
			got := acquire(t.Context(), root, req, func(ctx context.Context, req request) (*holdoutpack.Pack, error) {
				fetched, err := holdoutpack.Fetch(ctx, req.repoURL, req.authorization, req.sha, roots, 1<<20,
					holdoutpack.Limits{PackBytes: 1 << 20, Entries: tc.entries, ObjectBytes: 4096, InflatedBytes: 64 << 10})
				if err == nil && tc.omitBoundary {
					fetched.Shallow = nil
				}
				return fetched, err
			})
			if got != tc.want {
				t.Fatalf("acquire status %d, want %d", got, tc.want)
			}
			if count := posts.Load(); count != tc.posts {
				t.Fatalf("upload-pack POSTs = %d, want %d", count, tc.posts)
			}
			if got != success {
				if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
					t.Fatal("failed acquisition left partial output")
				}
				return
			}
			published := filepath.Join(root, "git")
			if _, err := os.Lstat(filepath.Join(published, "shallow")); !errors.Is(err, os.ErrNotExist) {
				t.Fatal("shallow file should be transient")
			}
			gotFile := fixtureGit(t, published, "", "cat-file", "blob", req.sha+":fixture.txt")
			if string(gotFile) != fmt.Sprintf("version %d\n", tc.pin) {
				t.Fatal("acquisition did not publish the pinned tree")
			}
		})
	}
}
