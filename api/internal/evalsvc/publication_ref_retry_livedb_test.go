package evalsvc

import (
	"errors"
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
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

func TestPublicationRetriesProvenPreSendFailureLiveDB(t *testing.T) {
	testPublicationRefDiscovery(t, http.StatusServiceUnavailable, "", false, false, 0)
}

func TestPublicationReleasesDefinitiveRefDiscoveryRefusalLiveDB(t *testing.T) {
	testPublicationRefDiscovery(t, http.StatusForbidden, "", false, false, 0)
}

func TestPublicationReleasesPreexistingRefLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, tip string
		atReceive bool
	}{
		{"prepare same tip", "neutral", false},
		{"prepare foreign tip", "base", false},
		{"receive same tip", "neutral", true},
		{"receive foreign tip", "base", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testPublicationRefDiscovery(t, 0, tc.tip, tc.atReceive, false, 0)
		})
	}
}

func TestPublicationReconcilesAmbiguousRefWithoutRepreparingLiveDB(t *testing.T) {
	testPublicationRefDiscovery(t, 0, "", false, true, 0)
}

func TestPublicationReleasesExhaustedPreparationLiveDB(t *testing.T) {
	testPublicationRefDiscovery(t, 0, "", false, false, http.StatusServiceUnavailable)
}

func testPublicationRefDiscovery(t *testing.T, discoveryStatus int, preexisting string, atReceive, loseReply bool, prepareStatus int) {
	t.Helper()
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

	var discoveries, updates, uploadDiscoveries atomic.Int32
	var failReadback atomic.Bool
	backendPath := filepath.Join(strings.TrimSpace(string(git("", "--exec-path"))), "git-http-backend")
	if _, err := os.Stat(backendPath); err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{Path: backendPath, Dir: root, Env: []string{"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1"}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("service") == "git-receive-pack" && discoveries.Add(1) == 1 && discoveryStatus != 0 {
			w.WriteHeader(discoveryStatus)
			return
		}
		if r.URL.Query().Get("service") == "git-upload-pack" {
			uploadDiscoveries.Add(1)
			if prepareStatus != 0 {
				w.WriteHeader(prepareStatus)
				return
			}
			if failReadback.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			updates.Add(1)
			if loseReply {
				backend.ServeHTTP(httptest.NewRecorder(), r)
				failReadback.Store(true)
				w.WriteHeader(http.StatusBadGateway)
				return
			}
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
		LeadReviewer: &ReviewerRequest{Harness: "claude", Model: "sonnet"},
		RepoID:       fixture.repo, IssueIID: 9, Publish: "draft-pr", IdempotencyKey: uuid.NewString(),
		Candidates: []Candidate{{Label: "a", Harness: "claude", Model: "sonnet", Trials: 1},
			{Label: "b", Harness: "claude", Model: "sonnet", Trials: 1}},
	})
	if err != nil {
		t.Fatal(err)
	}
	fixture.exec(`UPDATE evals SET status='grading', confirmed_at=now(),
			grade_config=grade_config || '{"pairwise_confirmed":true}'::jsonb WHERE id=$1`, created.ID)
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
	wantTip := base
	if preexisting == "neutral" {
		wantTip = neutral
	}
	wantDiscoveries := int32(0)
	if preexisting != "" {
		seedRef := func() {
			t.Helper()
			inWork("", "push", remote, wantTip+":"+first.SourceRef)
		}
		if atReceive {
			wantDiscoveries = 1
			routes := 0
			code.route = func(forge.DraftRepository, string) error {
				routes++
				// The second route resolution follows successful upload preparation.
				if routes == 2 {
					seedRef()
				}
				return nil
			}
		} else {
			seedRef()
		}
	}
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
	if prepareStatus != 0 {
		if retry.Stage != pubReleased || retry.Reason.String != "ref_prepare_failed" || retry.Slot.Valid ||
			uploadDiscoveries.Load() != 3 || discoveries.Load() != 0 || updates.Load() != 0 {
			t.Fatalf("exhausted preparation: stage=%s reason=%s slot=%+v upload reads=%d receive reads=%d writes=%d",
				retry.Stage, retry.Reason.String, retry.Slot, uploadDiscoveries.Load(), discoveries.Load(), updates.Load())
		}
		return
	}
	if loseReply {
		if retry.Stage != pubRefPending || retry.Reason.String != "ref_create_unacknowledged" ||
			retry.Slot != first.Slot || updates.Load() != 1 {
			t.Fatalf("lost reply did not keep pending custody: stage=%s reason=%s updates=%d", retry.Stage, retry.Reason.String, updates.Load())
		}
		failReadback.Store(false)
		beforeReconcile := uploadDiscoveries.Load()
		fixture.exec(`UPDATE eval_publications SET next_attempt_at=clock_timestamp() WHERE id=$1`, first.ID)
		if err := r.process(ctx, read()); err != nil {
			t.Fatal(err)
		}
		if reads := uploadDiscoveries.Load() - beforeReconcile; reads != 1 {
			t.Fatalf("ambiguous generation made %d upload discoveries, want one reconciliation read", reads)
		}
		held := read()
		tip, exists, err := pushbroker.ReadEvalTip(ctx, pushbroker.ListRefsOptions{CloneURL: code.url}, first.SourceRef)
		if err != nil || !exists || tip != neutral || held.Stage != pubManual ||
			held.Reason.String != "ref_same_tip_unacknowledged" || held.Slot != first.Slot ||
			discoveries.Load() != 1 || updates.Load() != 1 {
			t.Fatalf("ambiguous generation escaped custody or replayed: stage=%s reason=%s tip=%s discoveries=%d updates=%d err=%v",
				held.Stage, held.Reason.String, tip, discoveries.Load(), updates.Load(), err)
		}
		return
	}
	if discoveryStatus != http.StatusServiceUnavailable {
		wantReason := "ref_already_present"
		if discoveryStatus == http.StatusForbidden {
			wantReason = "ref_create_refused"
			wantTip = ""
			wantDiscoveries = 1
		}
		if retry.Stage != pubReleased || retry.Reason.String != wantReason || retry.Slot.Valid ||
			retry.Generation != first.Generation+2 || retry.CleanupVerified ||
			discoveries.Load() != wantDiscoveries || updates.Load() != 0 ||
			code.creates != 0 || code.closed != 0 || code.labelled != 0 || code.lists != 0 {
			t.Fatalf("expected released ref intent with reason %s and no writes: stage=%s reason=%s slot=%+v generation=%d discoveries=%d updates=%d",
				wantReason, retry.Stage, retry.Reason.String, retry.Slot, retry.Generation, discoveries.Load(), updates.Load())
		}
		tip, exists, err := pushbroker.ReadEvalTip(ctx, pushbroker.ListRefsOptions{CloneURL: code.url}, first.SourceRef)
		if err != nil || tip != wantTip || exists != (wantTip != "") {
			t.Fatalf("source ref tip=%q exists=%v err=%v, want tip %q", tip, exists, err, wantTip)
		}
		return
	}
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
	pending, send, err := r.advance(ctx, sent, false)
	if err != nil || !send || pending.Stage != pubDraftPending {
		t.Fatalf("commit draft send permit: stage=%s send=%v err=%v", pending.Stage, send, err)
	}
	if err := svc.VerifyPublicationCleanup(ctx, pending.OwnerUserID, pending.ID, r.credential); !errors.Is(err, ErrPublicationCleanupUnverified) ||
		read() != pending || code.creates != 0 {
		t.Fatalf("verification displaced pending draft permit: err=%v creates=%d", err, code.creates)
	}
	code.create = func(repo forge.DraftRepository, in forge.DraftMergeRequestInput) (forge.DraftMergeRequest, error) {
		code.pr = forge.DraftMergeRequest{
			ID: 1, IID: 2, NodeID: "draft-node", CreatedAt: time.Now(),
			SourceRepositoryID: repo.ID, TargetRepositoryID: repo.ID,
			SourceRef: in.SourceRef, TargetRef: in.TargetRef, HeadSHA: in.HeadSHA, BaseSHA: base,
			PublicationID: in.PublicationID, Draft: true, State: forge.MRStateOpened,
		}
		return code.pr, nil
	}
	settled, send, err := r.advance(ctx, pending, true)
	if err != nil || send || settled.Stage != pubPublished || settled.Slot != pending.Slot || code.creates != 1 {
		t.Fatalf("original draft permit did not publish once: stage=%s send=%v creates=%d err=%v", settled.Stage, send, code.creates, err)
	}
	if err := r.process(ctx, pending); err != nil || code.creates != 1 || read() != settled {
		t.Fatalf("stale draft generation replayed or changed custody: creates=%d err=%v", code.creates, err)
	}
}
