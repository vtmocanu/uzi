package pushbroker_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/vtmocanu/uzi/api/internal/evalartifact"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

const testEvalRef = "refs/heads/uzi/eval/3c1d7e52-9a4b-4f68-8d21-5e0b6a7c9d13/0123456789abcdef0123456789abcdef"

func evalFixture(t *testing.T, path, content, baseContent string) (*gitFixture, *gitHTTPRemote, pushbroker.EvalCreateOptions) {
	t.Helper()
	backend := requireGitHTTPBackend(t)
	trustLoopbackTLS(t)
	f := newGitFixture(t)
	base := f.commit("base.txt", baseContent, "base")
	f.pushMain()
	f.commitIn(path, content, "trial")
	remote := newGitHTTPRemote(t, f, backend)
	o := pushbroker.EvalCreateOptions{CloneURL: remote.cloneURL(f), Ref: testEvalRef, TargetBranch: "main", BaseSHA: base}
	buildEvalArtifact(t, f, &o)
	return f, remote, o
}

func buildEvalArtifact(t *testing.T, f *gitFixture, o *pushbroker.EvalCreateOptions) {
	t.Helper()
	o.TreeSHA = treeOf(f, "HEAD")
	o.NeutralSHA = strings.TrimSpace(string(evalGitBytes(t, f, "Eval artifact\n", "commit-tree", o.TreeSHA, "-p", o.BaseSHA)))
	o.Patch = evalGitBytes(t, f, "", "-c", "core.quotePath=true", "diff", "--binary", "--no-ext-diff", "--no-textconv", "--no-renames",
		"--no-color", "--src-prefix=a/", "--dst-prefix=b/", o.BaseSHA, o.NeutralSHA, "--")
	o.Pack = evalGitBytes(t, f, o.NeutralSHA+"\n^"+o.BaseSHA+"\n", "pack-objects", "--stdout", "--thin", "--revs",
		"--window=0", "--no-reuse-object", "--no-reuse-delta")
}

func evalGitBytes(t *testing.T, f *gitFixture, input string, args ...string) []byte {
	t.Helper()
	cmd := exec.Command("git", append([]string{"-C", f.work}, args...)...) //nolint:gosec // Test-owned Git repo and arguments.
	cmd.Env = append(cleanGitEnv(),
		"GIT_AUTHOR_NAME="+evalartifact.NeutralName, "GIT_AUTHOR_EMAIL="+evalartifact.NeutralEmail, "GIT_AUTHOR_DATE=@0 +0000",
		"GIT_COMMITTER_NAME="+evalartifact.NeutralName, "GIT_COMMITTER_EMAIL="+evalartifact.NeutralEmail, "GIT_COMMITTER_DATE=@0 +0000")
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %s: %v", args[0], err)
	}
	return out
}

func TestEvalCreateReadDeleteRealGit(t *testing.T) {
	f, _, o := evalFixture(t, "dir/file name.txt", "candidate without newline", "base\n")
	ctx := context.Background()
	bareRefs := strings.TrimSpace(run(t, "", "git", "-C", f.bare, "for-each-ref", "--format=%(refname)"))
	if bareRefs != "refs/heads/main" {
		t.Fatalf("unexpected starting refs: %q", bareRefs)
	}
	if f.originRef(o.NeutralSHA+"^{commit}") != "" {
		t.Fatal("origin unexpectedly already has neutral commit")
	}
	p, err := pushbroker.PrepareEvalCreate(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if p.Ref() != o.Ref || p.Tip() != o.NeutralSHA || p.LiveTargetTip() != o.BaseSHA || f.originRef(o.Ref) != "" {
		t.Fatal("invalid preparation evidence")
	}
	// Mutation of the caller's slice cannot change the prepared send.
	o.Pack[0] = 0
	copyOfPrepared := *p
	if out, err := pushbroker.SendEvalCreate(ctx, p); out != pushbroker.EvalCreateAcknowledged || err != nil {
		t.Fatalf("send = %v, %v", out, err)
	}
	if out, err := pushbroker.SendEvalCreate(ctx, &copyOfPrepared); out != pushbroker.EvalCreateUnknown || !errors.Is(err, pushbroker.ErrInvalidRef) {
		t.Fatalf("second send = %v, %v", out, err)
	}
	tip, present, err := pushbroker.ReadEvalTip(ctx, pushbroker.ListRefsOptions{CloneURL: o.CloneURL}, o.Ref)
	if err != nil || !present || tip != o.NeutralSHA || f.originRef(o.Ref+"^{tree}") != o.TreeSHA {
		t.Fatalf("read = %q, %v, %v", tip, present, err)
	}
	del := pushbroker.DeleteOptions{CloneURL: o.CloneURL, Ref: o.Ref}
	if err := pushbroker.DeleteEvalRef(ctx, del); !errors.Is(err, pushbroker.ErrInvalidRef) {
		t.Fatalf("delete without expected tip = %v", err)
	}
	del.ExpectedOldTip = o.BaseSHA
	if err := pushbroker.DeleteEvalRef(ctx, del); !errors.Is(err, pushbroker.ErrEvalForeignTip) || f.originRef(o.Ref) != o.NeutralSHA {
		t.Fatalf("delete other tip = %v", err)
	}
	del.ExpectedOldTip = o.NeutralSHA
	if err := pushbroker.DeleteEvalRef(ctx, del); err != nil {
		t.Fatal(err)
	}
	if tip, present, err := pushbroker.ReadEvalTip(ctx, pushbroker.ListRefsOptions{CloneURL: o.CloneURL}, o.Ref); err != nil || present || tip != "" || f.originRef("refs/heads/main") != o.BaseSHA {
		t.Fatalf("post-delete read = %q, %v, %v", tip, present, err)
	}
}

func TestEvalPrepareWorkerPatchPaths(t *testing.T) {
	t.Run("quoted path", func(t *testing.T) {
		_, _, o := evalFixture(t, "dir/café space.txt", "candidate\n", "base\n")
		if !bytes.Contains(o.Patch, []byte(`"b/dir/caf\303\251 space.txt"`)) {
			t.Fatalf("expected Git C quoting: %s", o.Patch)
		}
		if _, err := pushbroker.PrepareEvalCreate(t.Context(), o); err != nil {
			t.Fatal(err)
		}
		for _, tt := range []struct{ name, from, to string }{
			{"different header path", `"a/dir/caf\303\251 space.txt"`, `"a/dir/caf\303\250 space.txt"`},
			{"different marker path", `+++ "b/dir/caf\303\251 space.txt"`, `+++ "b/dir/caf\303\250 space.txt"`},
			{"non-Git escape", `\303\251`, `\xc3\xa9`},
		} {
			t.Run(tt.name, func(t *testing.T) {
				bad := o
				bad.Patch = bytes.Replace(o.Patch, []byte(tt.from), []byte(tt.to), 1)
				if _, err := pushbroker.PrepareEvalCreate(t.Context(), bad); !errors.Is(err, evalartifact.ErrInvalid) {
					t.Fatalf("prepare = %v, want invalid patch", err)
				}
			})
		}
	})
	t.Run("file to symlink", func(t *testing.T) {
		f, _, o := evalFixture(t, "base.txt", "unused\n", "original\n")
		path := filepath.Join(f.work, "base.txt")
		if err := os.Remove(path); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("target", path); err != nil {
			t.Fatal(err)
		}
		f.git("add", "--", "base.txt")
		f.git("commit", "-m", "replace with symlink")
		buildEvalArtifact(t, f, &o)
		header := []byte("diff --git a/base.txt b/base.txt\n")
		split := bytes.LastIndex(o.Patch, header)
		if split <= 0 || bytes.Count(o.Patch, header) != 2 {
			t.Fatalf("expected a delete/add pair: %s", o.Patch)
		}
		if _, err := pushbroker.PrepareEvalCreate(t.Context(), o); err != nil {
			t.Fatal(err)
		}
		for _, tt := range []struct {
			name  string
			patch []byte
		}{
			{"missing add", o.Patch[:split]},
			{"missing delete", o.Patch[split:]},
			{"reversed pair", bytes.Join([][]byte{o.Patch[split:], o.Patch[:split]}, nil)},
			{"duplicate delete", bytes.Join([][]byte{o.Patch[:split], o.Patch}, nil)},
			{"duplicate add", bytes.Join([][]byte{o.Patch, o.Patch[split:]}, nil)},
			{"wrong mode", bytes.Replace(o.Patch, []byte("new file mode 120000"), []byte("new file mode 100644"), 1)},
			{"wrong bytes", bytes.Replace(o.Patch, []byte("+target\n"), []byte("+tamper\n"), 1)},
			{"wrong second path", bytes.Join([][]byte{o.Patch[:split], bytes.ReplaceAll(o.Patch[split:], []byte("base.txt"), []byte("else.txt"))}, nil)},
		} {
			t.Run(tt.name, func(t *testing.T) {
				bad := o
				bad.Patch = tt.patch
				if _, err := pushbroker.PrepareEvalCreate(t.Context(), bad); !errors.Is(err, evalartifact.ErrInvalid) {
					t.Fatalf("prepare = %v, want invalid patch", err)
				}
			})
		}
	})
}

func TestEvalPrepareOrdinaryLiveOnlyChange(t *testing.T) {
	f, _, o := evalFixture(t, "candidate", "new\n", "base\n")
	f.git("checkout", "--detach", o.BaseSHA)
	live := f.commit("elsewhere", "live\n", "live edit")
	f.git("push", "origin", live+":refs/heads/main")

	p, err := pushbroker.PrepareEvalCreate(t.Context(), o)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.LiveTargetTip(); got != live {
		t.Fatalf("prepared live target = %s, want %s", got, live)
	}
}

func TestEvalPrepareRefusals(t *testing.T) {
	tests := []struct {
		name, path, contents, baseContents string
		edit                               func(*gitFixture, *pushbroker.EvalCreateOptions)
		want                               error
	}{
		{"invalid checksum", "candidate", "new\n", "base\n", func(_ *gitFixture, o *pushbroker.EvalCreateOptions) { o.Pack[len(o.Pack)-1] ^= 1 }, evalartifact.ErrInvalid},
		{"wrong neutral hash", "candidate", "new\n", "base\n", func(_ *gitFixture, o *pushbroker.EvalCreateOptions) { o.NeutralSHA = o.BaseSHA }, evalartifact.ErrInvalid},
		{"unrelated packed object", "candidate", "new\n", "base\n", func(f *gitFixture, o *pushbroker.EvalCreateOptions) {
			revs := f.git("rev-list", o.NeutralSHA, "^"+o.BaseSHA, "--objects")
			unused := evalGitBytes(t, f, "unrelated", "hash-object", "-w", "--stdin")
			o.Pack = evalGitBytes(t, f, strings.TrimSpace(revs)+"\n"+string(unused), "pack-objects", "--stdout", "--window=0")
		}, evalartifact.ErrInvalid},
		{"missing candidate blob", "candidate", "new\n", "base\n", func(f *gitFixture, o *pushbroker.EvalCreateOptions) {
			o.Pack = objectsPack(t, f, o.NeutralSHA, o.BaseSHA, func(line string) bool { return strings.HasSuffix(line, " candidate") })
		}, evalartifact.ErrInvalid},
		{"live-only blob cannot satisfy candidate closure", "candidate", "new\n", "base\n", func(f *gitFixture, o *pushbroker.EvalCreateOptions) {
			o.Pack = objectsPack(t, f, o.NeutralSHA, o.BaseSHA, func(line string) bool { return strings.HasSuffix(line, " candidate") })
			// Serve the missing blob in the live target under a different path.
			f.git("checkout", "--detach", o.BaseSHA)
			live := f.commit("elsewhere", "new\n", "live edit")
			f.git("push", "origin", live+":refs/heads/main")
		}, evalartifact.ErrInvalid},
		{"wrong patch", "candidate", "new\n", "base\n", func(_ *gitFixture, o *pushbroker.EvalCreateOptions) {
			o.Patch = bytes.Replace(o.Patch, []byte("+new\n"), []byte("+other\n"), 1)
		}, evalartifact.ErrInvalid},
		{"binary patch", "candidate", "new\x00file\n", "base\n", nil, evalartifact.ErrInvalid},
		{"workflow", ".github/workflows/check.yml", "new\n", "base\n", nil, pushbroker.ErrCIConfigGuard},
		{"configured CI", "checks.yml", "new\n", "base\n", func(_ *gitFixture, o *pushbroker.EvalCreateOptions) {
			o.CIConfigPaths = []string{"checks.yml"}
		}, pushbroker.ErrCIConfigGuard},
		{"live-only workflow change", "candidate", "new\n", "base\n", func(f *gitFixture, o *pushbroker.EvalCreateOptions) {
			f.git("checkout", "--detach", o.BaseSHA)
			live := f.commitIn(".github/workflows/check.yml", "live\n", "live CI edit")
			f.git("push", "origin", live+":refs/heads/main")
		}, pushbroker.ErrCIConfigGuard},
		{"credential in reused blob", "candidate", "prefix-test-eval-secret-suffix\n", "prefix-test-eval-secret-suffix\n",
			func(f *gitFixture, o *pushbroker.EvalCreateOptions) {
				f.git("checkout", "--detach", o.BaseSHA)
				f.git("update-index", "--chmod=+x", "base.txt")
				f.git("commit", "-m", "mode only")
				buildEvalArtifact(t, f, o)
				o.PAT = "test-eval-secret"
				if bytes.Contains(o.Patch, []byte(o.PAT)) {
					t.Fatal("fixture must require scanning the decoded, reused blob")
				}
			}, evalartifact.ErrPublicationCredential},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f, r, o := evalFixture(t, tt.path, tt.contents, tt.baseContents)
			if tt.edit != nil {
				tt.edit(f, &o)
			}
			p, err := pushbroker.PrepareEvalCreate(context.Background(), o)
			if p != nil || !errors.Is(err, tt.want) || f.originRef(o.Ref) != "" {
				t.Fatalf("prepare = %v, %v, want %v", p != nil, err, tt.want)
			}
			if tt.name == "live-only workflow change" && !strings.Contains(err.Error(), "protected path differs from the default branch") {
				t.Fatalf("prepare = %v, want refusal for the live protected path difference", err)
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.seen["git-receive-pack"] != 0 {
				t.Fatal("prepare opened a receive session")
			}
		})
	}
}

func TestEvalSendReceiveDiscoveryFailure(t *testing.T) {
	f, remote, o := evalFixture(t, "candidate", "new\n", "base\n")
	var failDiscovery atomic.Bool
	failDiscovery.Store(true)
	var receivePosts atomic.Int32
	front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/info/refs") &&
			req.URL.Query().Get("service") == "git-receive-pack" && failDiscovery.Swap(false) {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		if req.Method == http.MethodPost && strings.HasSuffix(req.URL.Path, "/git-receive-pack") {
			receivePosts.Add(1)
		}
		remote.srv.Config.Handler.ServeHTTP(w, req)
	}))
	defer front.Close()
	o.CloneURL = front.URL + strings.TrimPrefix(o.CloneURL, remote.srv.URL)

	ctx := t.Context()
	prepared, err := pushbroker.PrepareEvalCreate(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if !failDiscovery.Load() {
		t.Fatal("prepare attempted receive discovery")
	}
	if out, err := pushbroker.SendEvalCreate(ctx, prepared); out != pushbroker.EvalCreatePreSend || err == nil {
		t.Fatalf("send = %v, %v, want EvalCreatePreSend and a discovery error", out, err)
	}
	if failDiscovery.Load() {
		t.Fatal("send did not hit the receive discovery failure")
	}
	if posts, tip := receivePosts.Load(), f.originRef(o.Ref); posts != 0 || tip != "" {
		t.Fatalf("failed discovery left %d receive POSTs and ref %q, want zero POSTs and no ref", posts, tip)
	}

	retry, err := pushbroker.PrepareEvalCreate(ctx, o)
	if err != nil {
		t.Fatal(err)
	}
	if out, err := pushbroker.SendEvalCreate(ctx, retry); out != pushbroker.EvalCreateAcknowledged || err != nil {
		t.Fatalf("retry = %v, %v, want EvalCreateAcknowledged", out, err)
	}
	if posts, tip := receivePosts.Load(), f.originRef(o.Ref); posts != 1 || tip != o.NeutralSHA {
		t.Fatalf("retry left %d receive POSTs and ref %q, want one POST and %q", posts, tip, o.NeutralSHA)
	}
}

func TestEvalSendOutcomes(t *testing.T) {
	cases := []struct {
		name string
		want pushbroker.EvalCreateOutcome
		err  error
	}{
		{"foreign", pushbroker.EvalCreatePreexistingForeignTip, pushbroker.ErrEvalForeignTip},
		{"already present", pushbroker.EvalCreatePreexistingSameTip, nil},
		{"refused", pushbroker.EvalCreateRefused, pushbroker.ErrEvalCreateRefused},
		{"lost acknowledgement", pushbroker.EvalCreateAmbiguousSameTip, nil},
		{"unknown", pushbroker.EvalCreateUnknown, pushbroker.ErrEvalCreateUnknown},
		{"target moved", pushbroker.EvalCreateRefused, pushbroker.ErrEvalTargetMoved},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f, remote, o := evalFixture(t, "candidate", "new\n", "base\n")
			ctx := context.Background()
			if tc.name == "lost acknowledgement" || tc.name == "unknown" {
				front := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
					if req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/git-receive-pack") {
						remote.srv.Config.Handler.ServeHTTP(w, req)
						return
					}
					if tc.name == "lost acknowledgement" {
						remote.srv.Config.Handler.ServeHTTP(httptest.NewRecorder(), req)
					}
					w.WriteHeader(http.StatusBadGateway)
				}))
				defer front.Close()
				o.CloneURL = front.URL + strings.TrimPrefix(o.CloneURL, remote.srv.URL)
			}
			p, err := pushbroker.PrepareEvalCreate(ctx, o)
			if err != nil {
				t.Fatal(err)
			}
			var priorPreparation *pushbroker.PreparedEvalCreate
			if tc.name == "already present" {
				priorPreparation, err = pushbroker.PrepareEvalCreate(ctx, o)
				if err != nil {
					t.Fatal(err)
				}
			}
			switch tc.name {
			case "foreign":
				f.git("push", "origin", o.BaseSHA+":"+o.Ref)
			case "already present":
				if out, err := pushbroker.SendEvalCreate(ctx, p); out != pushbroker.EvalCreateAcknowledged || err != nil {
					t.Fatalf("seed ref = %v, %v", out, err)
				}
				p = priorPreparation
			case "refused":
				installPreReceive(t, f, "#!/bin/sh\nexit 1\n")
			case "target moved":
				f.pushMain()
			}
			if out, err := pushbroker.SendEvalCreate(ctx, p); out != tc.want || !errors.Is(err, tc.err) {
				t.Fatalf("send = %v, %v, want %v, %v", out, err, tc.want, tc.err)
			}
			wantTip := ""
			switch tc.want {
			case pushbroker.EvalCreatePreexistingForeignTip:
				wantTip = o.BaseSHA
			case pushbroker.EvalCreateAmbiguousSameTip, pushbroker.EvalCreatePreexistingSameTip:
				wantTip = o.NeutralSHA
			}
			if got := f.originRef(o.Ref); got != wantTip {
				t.Fatalf("origin ref = %s, want %s", got, wantTip)
			}
		})
	}
}

func TestEvalRefNamespaceIsolation(t *testing.T) {
	ctx := context.Background()
	remote := pushbroker.ListRefsOptions{CloneURL: "http://127.0.0.1:1/unused"}
	for _, ref := range []string{
		strings.ToUpper(testEvalRef), testEvalRef + "/extra", testEvalRef[:len(testEvalRef)-1],
		strings.Replace(testEvalRef, "3c1d7e52-9a4b-4f68-8d21-5e0b6a7c9d13", "00000000-0000-0000-0000-000000000000", 1),
		"refs/heads/main",
	} {
		if _, _, err := pushbroker.ReadEvalTip(ctx, remote, ref); !errors.Is(err, pushbroker.ErrInvalidRef) {
			t.Fatalf("read %q = %v", ref, err)
		}
	}
	if _, err := pushbroker.ListRefTips(ctx, remote, testEvalRef); !errors.Is(err, pushbroker.ErrInvalidRef) {
		t.Fatalf("ordinary list = %v", err)
	}
	if err := pushbroker.Delete(ctx, pushbroker.DeleteOptions{CloneURL: remote.CloneURL, Ref: testEvalRef}); !errors.Is(err, pushbroker.ErrInvalidRef) {
		t.Fatalf("ordinary delete = %v", err)
	}
	err := pushbroker.CreateRef(ctx, pushbroker.CreateRefOptions{
		CloneURL: remote.CloneURL, Ref: testEvalRef, SourceRef: checkpointRef, Tip: strings.Repeat("a", 40),
	})
	if !errors.Is(err, pushbroker.ErrInvalidRef) {
		t.Fatalf("ordinary create = %v", err)
	}
}

func TestEvalReadbackRefusesRedirectAndOversizedDiscovery(t *testing.T) {
	for _, tt := range []struct {
		name     string
		redirect bool
	}{
		{"same-origin redirect", true},
		{"oversized response", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var redirected atomic.Bool
			s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				if req.URL.Path == "/redirected" {
					redirected.Store(true)
					return
				}
				if tt.redirect {
					http.Redirect(w, req, "/redirected", http.StatusFound)
					return
				}
				_, _ = io.WriteString(w, strings.Repeat("x", pushbroker.MaxRefAdvertisementBytes+1))
			}))
			defer s.Close()
			tip, present, err := pushbroker.ReadEvalTip(context.Background(), pushbroker.ListRefsOptions{CloneURL: s.URL}, testEvalRef)
			if err == nil || (!tt.redirect && !errors.Is(err, pushbroker.ErrRefAdvertisementTooLarge)) ||
				tip != "" || present || redirected.Load() {
				t.Fatalf("read = %q, %v, %v, redirected = %v", tip, present, err, redirected.Load())
			}
		})
	}
}
