package evalsvc

import (
	"net/http"
	"net/http/cgi" //nolint:gosec // G504: test-only CGI host for git http-backend on a fixed modern Go toolchain; httpoxy (CVE-2016-5386) affects Go < 1.6.3 only.
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/evalartifact"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

func TestPublicationRetriesProvenPreSendFailureLiveDB(t *testing.T) {
	fixture := newPublicationAdmissionFixture(t)
	ctx := t.Context()
	root := t.TempDir()
	work := filepath.Join(root, "work")
	remote := filepath.Join(root, "upstream.git")
	git := func(input string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // All Git state and arguments belong to the test fixture.
		cmd.Dir = root
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
			"GIT_AUTHOR_NAME="+evalartifact.NeutralName, "GIT_AUTHOR_EMAIL="+evalartifact.NeutralEmail, "GIT_AUTHOR_DATE=@0 +0000",
			"GIT_COMMITTER_NAME="+evalartifact.NeutralName, "GIT_COMMITTER_EMAIL="+evalartifact.NeutralEmail, "GIT_COMMITTER_DATE=@0 +0000")
		cmd.Stdin = strings.NewReader(input)
		out, err := cmd.Output()
		if err != nil {
			t.Fatalf("git %v: %v", args, err)
		}
		return out
	}
	inWork := func(input string, args ...string) []byte {
		t.Helper()
		return git(input, append([]string{"-C", work}, args...)...)
	}
	git("", "init", "--quiet", "--initial-branch=main", work)
	git("", "init", "--quiet", "--bare", "--initial-branch=main", remote)
	git("", "-C", remote, "config", "http.receivepack", "true")
	file := filepath.Join(work, "candidate.txt")
	if err := os.WriteFile(file, []byte("original\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inWork("", "add", "candidate.txt")
	inWork("", "commit", "--quiet", "-m", "base")
	base := strings.TrimSpace(string(inWork("", "rev-parse", "HEAD")))
	inWork("", "push", remote, "main")
	if err := os.WriteFile(file, []byte("updated\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inWork("", "add", "candidate.txt")
	tree := strings.TrimSpace(string(inWork("", "write-tree")))
	neutral := strings.TrimSpace(string(inWork(evalartifact.NeutralMessage, "commit-tree", tree, "-p", base)))
	patch := inWork("", "diff", "--binary", "--no-ext-diff", "--no-textconv", "--no-renames", "--no-color",
		"--src-prefix=a/", "--dst-prefix=b/", base, neutral, "--")
	pack := inWork(neutral+"\n^"+base+"\n", "pack-objects", "--stdout", "--thin", "--revs", "--window=0")
	_, digest, err := (ArtifactUpload{
		ClaimGeneration: 1, BaseSHA: base, HeadSHA: neutral, TreeSHA: tree, NeutralSHA: neutral, Patch: patch, Pack: pack,
	}).validate(ctx)
	if err != nil {
		t.Fatal(err)
	}

	var discoveries, updates atomic.Int32
	backendPath := filepath.Join(strings.TrimSpace(string(git("", "--exec-path"))), "git-http-backend")
	if _, err := os.Stat(backendPath); err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{Path: backendPath, Dir: root, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("service") == "git-receive-pack" && discoveries.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			updates.Add(1)
		}
		backend.ServeHTTP(w, r)
	}))
	defer server.Close()

	src := &publicationSourceFixture{
		sourceFixture: sourceFixture{
			base: base, issue: forge.Issue{IID: 9, State: "opened"},
			draftRepo: forge.DraftRepository{ID: 42, Visibility: forge.RepositoryPrivate, Path: "g/eval", TargetRef: "refs/heads/main"},
		},
	}
	q := store.New(fixture.pool)
	svc := New(fixture.pool, src, workersvc.New(q, nil, workersvc.Params{}))
	created, err := svc.Create(ctx, fixture.owner, CreateRequest{
		RepoID: fixture.repo, IssueIID: 9, Publish: "draft-pr", IdempotencyKey: uuid.NewString(),
		Candidates: []Candidate{{Label: "a", Harness: "claude", Model: "sonnet", Trials: 1},
			{Label: "b", Harness: "claude", Model: "sonnet", Trials: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture.exec(`UPDATE evals SET status='grading', confirmed_at=now() WHERE id=$1`, created.ID)
	fixture.exec(`UPDATE eval_trials SET status='completed', finished_at=now(), usage_finalized_at=now(),
		usage_snapshot='{}', cost_status='unreported', artifact_receipt_id=gen_random_uuid(),
		artifact_worker_id=gen_random_uuid(), artifact_claim_generation=1, artifact_digest=$2,
		head_sha=$3, tree_sha=$4, patch=$5, patch_sha256=encode(sha256($5), 'hex'), patch_size=octet_length($5),
		neutral_pack=$6, publication_scan_digest=$2, publication_scanned_at=now() WHERE eval_id=$1`,
		created.ID, digest, neutral, tree, patch, pack)
	code := &publicationForgeFixture{url: server.URL + "/upstream.git"}
	r := publicationRuntime{Service: svc, credential: func(conn store.ForgeConnection) (forge.CodeHost, string, error) {
		if conn.ID != fixture.conn || conn.UserID != fixture.owner {
			t.Fatalf("unexpected connection: %v / %v", conn.ID, conn.UserID)
		}
		return code, "disposable-fixture", nil
	}}
	if err := r.reserve(ctx, fixture.owner, created.ID); err != nil {
		t.Fatal(err)
	}
	rows, err := q.ListEvalPublicationsForOwner(ctx, store.ListEvalPublicationsForOwnerParams{
		EvalID: created.ID, OwnerUserID: fixture.owner,
	})
	if err != nil || len(rows) != 2 || rows[0].Stage != pubReserved {
		t.Fatalf("reserved publications=%+v err=%v", rows, err)
	}
	first := rows[0]
	read := func() store.EvalPublication {
		t.Helper()
		rows, err := q.ListEvalPublicationsForOwner(ctx, store.ListEvalPublicationsForOwnerParams{EvalID: created.ID, OwnerUserID: fixture.owner})
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) != 2 || rows[0].ID != first.ID {
			t.Fatalf("publication order changed: %+v", rows)
		}
		return rows[0]
	}
	if err := r.process(ctx, first); err != nil {
		t.Fatal(err)
	}
	retry := read()
	if retry.Stage != pubReserved || retry.Generation != first.Generation+2 || retry.Slot != first.Slot ||
		retry.Reason.String != "ref_receive_discovery_retry" || retry.NextAttemptAt.Time.Before(time.Now()) ||
		discoveries.Load() != 1 || updates.Load() != 0 {
		t.Fatalf("pre-send failure did not preserve retryable custody: stage=%s reason=%s generation=%d discoveries=%d updates=%d",
			retry.Stage, retry.Reason.String, retry.Generation, discoveries.Load(), updates.Load())
	}
	fixture.exec(`UPDATE eval_publications SET next_attempt_at=clock_timestamp() WHERE id=$1`, first.ID)
	if err := r.process(ctx, read()); err != nil {
		t.Fatal(err)
	}
	sent := read()
	if sent.Stage != pubRefCreated || sent.Generation != retry.Generation+2 || sent.Slot != first.Slot ||
		discoveries.Load() != 2 || updates.Load() != 1 {
		t.Fatalf("fresh generation did not send exactly once: stage=%s reason=%s generation=%d discoveries=%d updates=%d",
			sent.Stage, sent.Reason.String, sent.Generation, discoveries.Load(), updates.Load())
	}
	if got := strings.TrimSpace(string(git("", "-C", remote, "rev-parse", first.SourceRef))); got != neutral {
		t.Fatalf("created ref=%s want %s", got, neutral)
	}
}
