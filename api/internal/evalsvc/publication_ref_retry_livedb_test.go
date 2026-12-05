package evalsvc

import (
	"context"
	"errors"
	"io"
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
	testPublicationRefDiscovery(t, publicationRefScenario{discoveryStatus: http.StatusServiceUnavailable})
}

func TestPublicationReleasesDefinitiveRefDiscoveryRefusalLiveDB(t *testing.T) {
	testPublicationRefDiscovery(t, publicationRefScenario{discoveryStatus: http.StatusForbidden})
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
			testPublicationRefDiscovery(t, publicationRefScenario{preexisting: tc.tip, atReceive: tc.atReceive})
		})
	}
}

func TestPublicationReconcilesAmbiguousRefWithoutRepreparingLiveDB(t *testing.T) {
	testPublicationRefDiscovery(t, publicationRefScenario{loseReply: true})
}

func TestPublicationPreparationAttemptErrorPreservesObservedGuardRefusal(t *testing.T) {
	refusal := pushbroker.ErrCIConfigPathChanged
	if got := publicationPreparationAttemptError(refusal, context.DeadlineExceeded); !errors.Is(got, refusal) ||
		!errors.Is(got, pushbroker.ErrCIConfigGuard) {
		t.Fatalf("completed guard refusal at cutoff = %v", got)
	}
	incomplete := errors.Join(pushbroker.ErrCIConfigGuard, pushbroker.ErrEvalSnapshotRead)
	if got := publicationPreparationAttemptError(incomplete, context.DeadlineExceeded); !errors.Is(got, context.DeadlineExceeded) ||
		errors.Is(got, pushbroker.ErrCIConfigGuard) || errors.Is(got, pushbroker.ErrEvalSnapshotRead) {
		t.Fatalf("incomplete snapshot at cutoff = %v", got)
	}
}

func TestPublicationPreparationFailureReasonDistinguishesSnapshotRead(t *testing.T) {
	incomplete := errors.Join(pushbroker.ErrCIConfigGuard, pushbroker.ErrEvalSnapshotRead)
	if got := publicationPreparationFailureReason(incomplete); got != "ref_prepare_failed" {
		t.Fatalf("incomplete snapshot reason = %q, want ref_prepare_failed", got)
	}
	if got := publicationPreparationFailureReason(pushbroker.ErrCIConfigPathChanged); got != "ci_config_changed" {
		t.Fatalf("observed path change reason = %q, want ci_config_changed", got)
	}
}

func TestPublicationPreparationCutoffKeepsDefinitiveResults(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		err          error
	}{
		{"existing ref", "ref_already_present", pushbroker.ErrRefExists},
		{"invalid ref", "ref_prepare_failed", pushbroker.ErrInvalidRef},
		{"invalid artifact", "ref_prepare_failed", evalartifact.ErrInvalid},
		{"oversized artifact", "ref_prepare_failed", evalartifact.ErrTooLarge},
		{"oversized pack", "ref_prepare_failed", pushbroker.ErrPackTooLarge},
		{"changed CI path", "ci_config_changed", pushbroker.ErrCIConfigPathChanged},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := publicationPreparationAttemptError(tc.err, context.DeadlineExceeded)
			if !errors.Is(got, tc.err) || retryPublicationPreparation(got) ||
				publicationPreparationFailureReason(got) != tc.reason {
				t.Fatalf("preparation at cutoff: err=%v retry=%t reason=%q, want %v without retry and reason %q",
					got, retryPublicationPreparation(got), publicationPreparationFailureReason(got), tc.err, tc.reason)
			}
		})
	}
}

func TestPublicationRetriesTransientPreparationLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name string
		test publicationRefPreparation
	}{
		{"discovery", publicationRefPreparation{
			discovery:  publicationUploadFault{count: 3, status: http.StatusServiceUnavailable},
			want:       publicationRefRequests{uploadDiscoveries: 6, snapshotPosts: 1, receiveDiscoveries: 1, updates: 1},
			wantRoutes: 2,
		}},
		{"snapshot POST", publicationRefPreparation{
			snapshot:   publicationUploadFault{count: 3, status: http.StatusBadGateway},
			want:       publicationRefRequests{uploadDiscoveries: 9, snapshotPosts: 4, receiveDiscoveries: 1, updates: 1},
			wantRoutes: 2,
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testPublicationRefDiscovery(t, publicationRefScenario{preparation: &tc.test})
		})
	}
}

func TestPublicationReleasesExhaustedPreparationLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name string
		test publicationRefPreparation
	}{
		{"discovery", publicationRefPreparation{
			discovery:   publicationUploadFault{count: 4, status: http.StatusServiceUnavailable},
			want:        publicationRefRequests{uploadDiscoveries: 4},
			wantRoutes:  1,
			wantRelease: "ref_prepare_failed",
		}},
		{"snapshot POST", publicationRefPreparation{
			snapshot:    publicationUploadFault{count: 4, status: http.StatusBadGateway},
			want:        publicationRefRequests{uploadDiscoveries: 8, snapshotPosts: 4},
			wantRoutes:  1,
			wantRelease: "ref_prepare_failed",
		}},
		{"Retry-After discovery empty body", publicationRefPreparation{
			discovery:   publicationUploadFault{count: 1, status: http.StatusServiceUnavailable, retryAfter: true},
			want:        publicationRefRequests{uploadDiscoveries: 1},
			wantRoutes:  1,
			wantRelease: "ref_prepare_failed",
		}},
		{"Retry-After discovery truncated body", publicationRefPreparation{
			discovery:   publicationUploadFault{count: 1, status: http.StatusServiceUnavailable, retryAfter: true, truncated: true},
			want:        publicationRefRequests{uploadDiscoveries: 1},
			wantRoutes:  1,
			wantRelease: "ref_prepare_failed",
		}},
		{"Retry-After snapshot POST empty body", publicationRefPreparation{
			snapshot:    publicationUploadFault{count: 1, status: http.StatusServiceUnavailable, retryAfter: true},
			want:        publicationRefRequests{uploadDiscoveries: 2, snapshotPosts: 1},
			wantRoutes:  1,
			wantRelease: "ref_prepare_failed",
		}},
		{"Retry-After snapshot POST truncated body", publicationRefPreparation{
			snapshot:    publicationUploadFault{count: 1, status: http.StatusServiceUnavailable, retryAfter: true, truncated: true},
			want:        publicationRefRequests{uploadDiscoveries: 2, snapshotPosts: 1},
			wantRoutes:  1,
			wantRelease: "ref_prepare_failed",
		}},
		{"CI config guard", publicationRefPreparation{
			changeWorkflow: true,
			want:           publicationRefRequests{uploadDiscoveries: 2, snapshotPosts: 1},
			wantRoutes:     1,
			wantRelease:    "ci_config_changed",
		}},
		{"untyped server error cannot admit fourth attempt", publicationRefPreparation{
			discovery:   publicationUploadFault{count: 4, status: http.StatusInternalServerError},
			want:        publicationRefRequests{uploadDiscoveries: 3},
			wantRoutes:  1,
			wantRelease: "ref_prepare_failed",
		}},
		{"fourth snapshot POST has incomplete body", publicationRefPreparation{
			snapshot:       publicationUploadFault{count: 3, status: http.StatusBadGateway},
			fourthSnapshot: publicationUploadFault{count: 1, status: http.StatusOK, truncated: true},
			want:           publicationRefRequests{uploadDiscoveries: 8, snapshotPosts: 4},
			wantRoutes:     1,
			wantRelease:    "ref_prepare_failed",
		}},
		{"fourth snapshot POST omits requested commit", publicationRefPreparation{
			snapshot:         publicationUploadFault{count: 3, status: http.StatusBadGateway},
			omitFourthCommit: true,
			want:             publicationRefRequests{uploadDiscoveries: 8, snapshotPosts: 4},
			wantRoutes:       1,
			wantRelease:      "ref_prepare_failed",
		}},
		{"fourth attempt cannot fit", publicationRefPreparation{
			discovery:     publicationUploadFault{count: 3, status: http.StatusServiceUnavailable},
			parentTimeout: 46 * time.Second,
			want:          publicationRefRequests{uploadDiscoveries: 3},
			wantRoutes:    1,
			wantRelease:   "ref_prepare_failed",
		}},
		{"fourth snapshot POST stalls", publicationRefPreparation{
			snapshot:      publicationUploadFault{count: 3, status: http.StatusBadGateway},
			stallFourth:   true,
			parentTimeout: 48 * time.Second,
			want:          publicationRefRequests{uploadDiscoveries: 8, snapshotPosts: 4},
			wantRoutes:    1,
			wantRelease:   "ref_prepare_failed",
		}},
		{"cutoff before initial route", publicationRefPreparation{
			advanceBeforeRoute: true,
			wantRelease:        "ref_prepare_failed",
		}},
		{"cutoff after initial route", publicationRefPreparation{
			advanceDuringInitialRoute: true,
			wantRoutes:                1,
			wantRelease:               "ref_prepare_failed",
		}},
		{"ordinary preparation leaves too little send reserve", publicationRefPreparation{
			advanceDuringRebind: 30 * time.Second,
			want:                publicationRefRequests{uploadDiscoveries: 2, snapshotPosts: 1},
			wantRoutes:          2,
			wantRelease:         "ref_prepare_failed",
		}},
		{"ordinary preparation leaves enough time to send after rebind", publicationRefPreparation{
			advanceDuringRebind: 20 * time.Second,
			want:                publicationRefRequests{uploadDiscoveries: 3, snapshotPosts: 1, receiveDiscoveries: 1, updates: 1},
			wantRoutes:          2,
		}},
		{"insufficient reserve after successful rebind", publicationRefPreparation{
			discovery:           publicationUploadFault{count: 3, status: http.StatusServiceUnavailable},
			advanceDuringRebind: 30 * time.Second,
			want:                publicationRefRequests{uploadDiscoveries: 5, snapshotPosts: 1},
			wantRoutes:          2,
			wantRelease:         "ref_prepare_failed",
		}},
		{"insufficient reserve after transient rebind", publicationRefPreparation{
			discovery:           publicationUploadFault{count: 3, status: http.StatusServiceUnavailable},
			advanceDuringRebind: 30 * time.Second,
			transientRoute:      true,
			want:                publicationRefRequests{uploadDiscoveries: 5, snapshotPosts: 1},
			wantRoutes:          2,
			wantRelease:         "ref_prepare_failed",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			testPublicationRefDiscovery(t, publicationRefScenario{preparation: &tc.test})
		})
	}
}

type publicationRefScenario struct {
	discoveryStatus int
	preexisting     string
	atReceive       bool
	loseReply       bool
	preparation     *publicationRefPreparation
}

type publicationRefPreparation struct {
	discovery, snapshot       publicationUploadFault
	fourthSnapshot            publicationUploadFault
	omitFourthCommit          bool
	changeWorkflow            bool
	stallFourth               bool
	parentTimeout             time.Duration
	advanceBeforeRoute        bool
	advanceDuringInitialRoute bool
	advanceDuringRebind       time.Duration
	transientRoute            bool
	want                      publicationRefRequests
	wantRoutes                int
	wantRelease               string
}

type publicationRefRequests struct {
	uploadDiscoveries, snapshotPosts, receiveDiscoveries, updates int32
}

type publicationUploadFault struct {
	count      int32
	status     int
	retryAfter bool
	truncated  bool
}

func (f publicationUploadFault) respond(w http.ResponseWriter, n int32) bool {
	if n > f.count {
		return false
	}
	if f.retryAfter {
		w.Header().Set("Retry-After", "120")
	}
	if f.truncated {
		w.Header().Set("Content-Length", "64")
	}
	w.WriteHeader(f.status)
	if f.truncated {
		_, _ = io.WriteString(w, "incomplete")
	}
	return true
}

func testPublicationRefDiscovery(t *testing.T, scenario publicationRefScenario) {
	t.Helper()
	fixture := newPublicationAdmissionFixture(t)
	ctx := t.Context()
	preparation := scenario.preparation
	root := t.TempDir()
	work := filepath.Join(root, "work")
	remote := filepath.Join(root, "upstream.git")
	git := func(input string, args ...string) []byte {
		t.Helper()
		cmd := exec.CommandContext(ctx, "git", args...) //nolint:gosec // All Git state and arguments belong to the test fixture.
		cmd.Dir = root
		for _, entry := range os.Environ() {
			if !strings.HasPrefix(entry, "GIT_") || strings.HasPrefix(entry, "GIT_EXEC_PATH=") {
				cmd.Env = append(cmd.Env, entry)
			}
		}
		cmd.Env = append(cmd.Env, "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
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
	if preparation != nil && preparation.changeWorkflow {
		workflow := ".github/workflows/check.yml"
		if err := os.MkdirAll(filepath.Dir(filepath.Join(work, workflow)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, workflow), []byte("name: changed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		inWork("", "add", workflow)
	}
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

	var emptySnapshotPack []byte
	if preparation != nil && preparation.omitFourthCommit {
		emptySnapshotPack = inWork("", "pack-objects", "--stdout")
	}
	var discoveries, updates, uploadDiscoveries, snapshotPosts atomic.Int32
	var failReadback atomic.Bool
	stallCanceled := make(chan time.Time, 1)
	requests := func() publicationRefRequests {
		return publicationRefRequests{
			uploadDiscoveries:  uploadDiscoveries.Load(),
			snapshotPosts:      snapshotPosts.Load(),
			receiveDiscoveries: discoveries.Load(),
			updates:            updates.Load(),
		}
	}
	backendPath := filepath.Join(strings.TrimSpace(string(git("", "--exec-path"))), "git-http-backend")
	if _, err := os.Stat(backendPath); err != nil {
		t.Fatal(err)
	}
	backend := &cgi.Handler{Path: backendPath, Dir: root, Env: []string{
		"GIT_PROJECT_ROOT=" + root, "GIT_HTTP_EXPORT_ALL=1",
		"GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null",
	}}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("service") == "git-receive-pack" && discoveries.Add(1) == 1 && scenario.discoveryStatus != 0 {
			w.WriteHeader(scenario.discoveryStatus)
			return
		}
		if r.URL.Query().Get("service") == "git-upload-pack" {
			n := uploadDiscoveries.Add(1)
			if preparation != nil && preparation.discovery.respond(w, n) {
				return
			}
			if failReadback.Load() {
				w.WriteHeader(http.StatusBadGateway)
				return
			}
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-upload-pack") {
			n := snapshotPosts.Add(1)
			if preparation != nil {
				if preparation.snapshot.respond(w, n) {
					return
				}
				if n == 4 && preparation.fourthSnapshot.respond(w, 1) {
					return
				}
				if n == 4 && preparation.omitFourthCommit {
					w.Header().Set("Content-Type", "application/x-git-upload-pack-result")
					// Empty shallow update, NAK, then a valid pack with zero objects.
					_, _ = io.WriteString(w, "00000008NAK\n")
					_, _ = w.Write(emptySnapshotPack)
					return
				}
				if preparation.stallFourth && n == 4 {
					// Drain the upload-pack request so the HTTP server observes the
					// client's disconnect while the handler is waiting for cancellation.
					if _, err := io.Copy(io.Discard, r.Body); err != nil {
						t.Errorf("drain fourth snapshot request: %v", err)
						return
					}
					<-r.Context().Done()
					stallCanceled <- time.Now()
					return
				}
			}
		}
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/git-receive-pack") {
			updates.Add(1)
			if scenario.loseReply {
				backend.ServeHTTP(httptest.NewRecorder(), r)
				failReadback.Store(true)
				w.WriteHeader(http.StatusBadGateway)
				return
			}
		}
		backend.ServeHTTP(w, r)
	}))
	defer server.Close()
	if preparation != nil && preparation.stallFourth {
		defer server.CloseClientConnections()
	}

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
	var routeBudgetAdvance time.Duration
	r := publicationRuntime{Service: svc, credential: func(conn store.ForgeConnection) (forge.CodeHost, string, error) {
		if conn.ID != fixture.conn || conn.UserID != fixture.owner {
			t.Fatalf("unexpected connection: %v / %v", conn.ID, conn.UserID)
		}
		if preparation != nil && preparation.advanceBeforeRoute {
			// Spend the preparation budget before the initial resolver can run.
			routeBudgetAdvance = 56 * time.Second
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
	if scenario.preexisting == "neutral" {
		wantTip = neutral
	}
	wantDiscoveries := int32(0)
	if scenario.preexisting != "" {
		seedRef := func() {
			t.Helper()
			inWork("", "push", remote, wantTip+":"+first.SourceRef)
		}
		if scenario.atReceive {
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
	var routes int
	processCtx := ctx
	if preparation != nil {
		code.route = func(forge.DraftRepository, string) error {
			routes++
			if routes == 2 && preparation.wantRelease == "" {
				// Rebind follows the last successful preparation. The additional
				// upload discovery in the final count is post-update readback.
				want := publicationRefRequests{
					uploadDiscoveries: preparation.want.uploadDiscoveries - 1,
					snapshotPosts:     preparation.want.snapshotPosts,
				}
				if got := requests(); got != want {
					t.Errorf("requests before rebind = %+v, want %+v", got, want)
				}
			}
			if routes == 1 && preparation.advanceDuringInitialRoute {
				routeBudgetAdvance = 56 * time.Second
			}
			if routes == 2 && preparation.advanceDuringRebind != 0 {
				routeBudgetAdvance = preparation.advanceDuringRebind
				if preparation.transientRoute {
					return context.DeadlineExceeded
				}
			}
			return nil
		}
		timeout := 60 * time.Second
		if preparation.parentTimeout != 0 {
			timeout = preparation.parentTimeout
		}
		var cancel context.CancelFunc
		processCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
		if preparation.advanceBeforeRoute || preparation.advanceDuringInitialRoute || preparation.advanceDuringRebind != 0 {
			// Spend budget during route resolution without delaying the resolver
			// or expiring the real database transaction context.
			r.refClock = func() time.Time { return time.Now().Add(routeBudgetAdvance) }
		}
	}
	if err := r.process(processCtx, first); err != nil {
		t.Fatal(err)
	}
	retry := read()
	if preparation != nil {
		if got := requests(); got != preparation.want || routes != preparation.wantRoutes {
			t.Fatalf("preparation requests=%+v routes=%d, want %+v routes=%d (stage=%s reason=%s)",
				got, routes, preparation.want, preparation.wantRoutes, retry.Stage, retry.Reason.String)
		}
		if code.creates != 0 || code.closed != 0 || code.labelled != 0 || code.lists != 0 {
			t.Fatalf("preparation touched drafts: creates=%d closes=%d labels=%d lists=%d",
				code.creates, code.closed, code.labelled, code.lists)
		}
		tip := strings.TrimSpace(string(git("", "-C", remote, "for-each-ref", "--format=%(objectname)", first.SourceRef)))
		if preparation.wantRelease != "" {
			if retry.Stage != pubReleased || retry.Reason.String != preparation.wantRelease || retry.Slot.Valid ||
				retry.Generation != first.Generation+2 || retry.CleanupVerified || tip != "" {
				t.Fatalf("preparation did not release: stage=%s reason=%s slot=%+v generation=%d cleanup=%v tip=%q",
					retry.Stage, retry.Reason.String, retry.Slot, retry.Generation, retry.CleanupVerified, tip)
			}
		} else if retry.Stage != pubRefCreated || retry.Reason.Valid || retry.Slot != first.Slot ||
			retry.Generation != first.Generation+2 || retry.GuardedTargetSha.String != base || tip != neutral {
			t.Fatalf("preparation did not publish the prepared ref: stage=%s reason=%s slot=%+v generation=%d target=%q tip=%q",
				retry.Stage, retry.Reason.String, retry.Slot, retry.Generation, retry.GuardedTargetSha.String, tip)
		}
		if preparation.stallFourth {
			select {
			case canceledAt := <-stallCanceled:
				deadline, _ := processCtx.Deadline()
				// The 48s parent must still have its send and settlement
				// budget when cancellation reaches the HTTP server.
				const minRemaining = 44 * time.Second
				if remaining := deadline.Sub(canceledAt); remaining < minRemaining {
					t.Errorf("fourth POST cancellation left %v of the parent budget, want at least %v", remaining, minRemaining)
				}
			case <-processCtx.Done():
				t.Fatal("fourth POST did not observe cancellation before the parent deadline")
			}
		}
		return
	}
	if scenario.loseReply {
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
	if scenario.discoveryStatus != http.StatusServiceUnavailable {
		wantReason := "ref_already_present"
		if scenario.discoveryStatus == http.StatusForbidden {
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
