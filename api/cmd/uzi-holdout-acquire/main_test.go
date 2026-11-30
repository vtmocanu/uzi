package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/evalartifact"
)

func TestReadRequest(t *testing.T) {
	const sha = "0123456789abcdef0123456789abcdef01234567"
	const good = `{"repoUrl":"https://example.test/org/repo.git","authorization":"Bearer fixture","sha":"` + sha + `"}`
	got, ok := readRequest(strings.NewReader(good))
	if !ok || got != (request{"https://example.test/org/repo.git", "Bearer fixture", sha}) {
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
func localFetch(pack []byte) func(context.Context, request) ([]byte, error) {
	return func(ctx context.Context, _ request) ([]byte, error) {
		return evalartifact.PreflightHoldoutPack(ctx, bytes.NewReader(pack), evalartifact.HoldoutPackLimits{
			PackBytes: 1 << 20, Entries: 32, ObjectBytes: 4096, InflatedBytes: 16 << 10,
		})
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
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(root, link); err != nil {
		t.Fatal(err)
	}
	fetch := func(context.Context, request) ([]byte, error) {
		t.Error("invalid workspace reached fetch")
		return nil, errors.New("test fixture")
	}
	for _, dir := range []string{root, link, filepath.Join(root, "absent"), foreign} {
		if got := acquire(t.Context(), dir, request{sha: pin}, fetch); got != badWorkspace {
			t.Errorf("acquire status %d, want workspace failure", got)
		}
	}
	if got, err := os.ReadFile(foreign); err != nil || string(got) != "keep" {
		t.Fatal("refused workspace was changed")
	}
}

func TestAcquireReservesWorkspace(t *testing.T) {
	root := t.TempDir()
	req := request{sha: "0123456789abcdef0123456789abcdef01234567"}
	failure := errors.New("fixture fetch failed")
	got := acquire(t.Context(), root, req, func(ctx context.Context, req request) ([]byte, error) {
		got := acquire(ctx, root, req, func(context.Context, request) ([]byte, error) {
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
