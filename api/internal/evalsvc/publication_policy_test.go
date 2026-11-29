package evalsvc

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

func TestPublicationAdmissionAndRevocationLiveDB(t *testing.T) {
	dsn := os.Getenv("UZI_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("UZI_TEST_DATABASE_URL is unset")
	}
	ctx := t.Context()
	if err := store.Migrate(ctx, dsn); err != nil {
		t.Fatal(err)
	}
	pool, err := store.OpenPool(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	exec := func(query string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, query, args...); err != nil {
			t.Fatal(err)
		}
	}
	owner, conn, repo := uuid.New(), uuid.New(), uuid.New()
	forgeURL := "https://eval-" + repo.String() + ".example.test"
	exec(`INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'x')`, owner, owner.String()+"@eval.test")
	exec(`INSERT INTO forge_connections
		(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext,last_verified_at)
		VALUES ($1,$2,'github',$3,'bot',1,$4,now())`, conn, owner, forgeURL, []byte{1})
	exec(`INSERT INTO repos (id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
		VALUES ($1,$2,42,'g/eval',$3,'main',true)`, repo, conn, forgeURL+"/g/eval")
	exec(`INSERT INTO user_secrets (user_id,kind,label,ciphertext,sealed_with,is_default)
		VALUES ($1,'anthropic_token','eval credential',$2,'master',true)`, owner, []byte{1})

	src := &publicationSourceFixture{sourceFixture: sourceFixture{
		base: strings.Repeat("a", 40), issue: forge.Issue{IID: 9, State: "opened"},
		draftRepo: forge.DraftRepository{ID: 42, Visibility: forge.RepositoryPrivate, Path: "g/eval", TargetRef: "refs/heads/main"},
	}}
	q := store.New(pool)
	svc := New(pool, src, workersvc.New(q, nil, workersvc.Params{}))
	create := func(mode string) View {
		t.Helper()
		view, err := svc.Create(ctx, owner, CreateRequest{
			RepoID: repo, IssueIID: 9, IdempotencyKey: uuid.NewString(), Publish: mode,
			Candidates: []Candidate{{Label: "a", Harness: "claude", Model: "sonnet", Trials: 1}, {Label: "b", Harness: "claude", Model: "sonnet", Trials: 1}},
		})
		if err != nil {
			t.Fatal(err)
		}
		return view
	}

	draft := create("")
	disclosure := draft.AdmissionSummary.Publication
	if disclosure == nil || disclosure.Mode != "draft_pr" || disclosure.MaxDrafts != 2 ||
		disclosure.Audience != forge.RepositoryPrivate || disclosure.TargetRef != "refs/heads/main" ||
		disclosure.Repository != "g/eval" || disclosure.RepoID != repo || disclosure.BaseSHA != src.base ||
		disclosure.PolicyRevision != 0 || disclosure.ReviewLifetimeSeconds != 604800 ||
		disclosure.ExpectedChecks == nil || !strings.Contains(disclosure.AutomationNotice, "CI and installed apps and bots") {
		t.Fatalf("default draft disclosure: %+v", disclosure)
	}
	// The forge changes independently of the cached repo metadata.
	src.draftRepo.Path = "g/moved"
	src.draftRepo.TargetRef = "refs/heads/next"
	src.base = strings.Repeat("b", 40)
	changed, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision)
	if err != nil || changed.Revision != draft.Revision+1 || changed.Status != "draft" ||
		changed.AdmissionSummary.Publication.Repository != "g/moved" ||
		changed.AdmissionSummary.Publication.TargetRef != "refs/heads/next" ||
		changed.AdmissionSummary.BaseSHA != src.base || changed.AdmissionSummary.Publication.BaseSHA != src.base {
		t.Fatalf("repository and target drift: %+v, %v", changed, err)
	}
	var updatedTrials int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM eval_trials WHERE eval_id=$1 AND base_sha=$2 AND run_id IS NULL`,
		draft.ID, src.base).Scan(&updatedTrials); err != nil || updatedTrials != 2 {
		t.Fatalf("trial bases after refresh: %d, %v", updatedTrials, err)
	}
	draft = changed
	if _, err := svc.ConfigurePublicationPolicy(ctx, owner, repo, 0, false); err != nil {
		t.Fatal(err)
	}
	refreshed, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision)
	if err != nil || refreshed.Revision != draft.Revision+1 || refreshed.Status != "draft" ||
		refreshed.AdmissionSummary.Publication.Mode != "local" ||
		refreshed.AdmissionSummary.Publication.Reason != "repository_opted_out" ||
		refreshed.AdmissionSummary.Publication.PolicyRevision != 1 {
		t.Fatalf("policy drift: %+v, %v", refreshed, err)
	}
	for _, trial := range refreshed.Trials {
		if trial.RunID != nil {
			t.Fatalf("refresh admitted trial %s", trial.ID)
		}
	}
	if _, err := q.GetEvalPublicationSettings(ctx, store.GetEvalPublicationSettingsParams{EvalID: draft.ID, OwnerUserID: owner}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("local draft retained publication settings: %v", err)
	}
	if _, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("prior revision: %v", err)
	}
	local, err := svc.Confirm(ctx, owner, draft.ID, refreshed.Revision)
	if err != nil || local.Status != "running" {
		t.Fatalf("confirm local: %+v, %v", local, err)
	}

	override := create("draft-pr")
	if override.AdmissionSummary.Publication.Mode != "draft_pr" {
		t.Fatalf("explicit override: %+v", override.AdmissionSummary.Publication)
	}
	settingsKey := store.GetEvalPublicationSettingsParams{EvalID: override.ID, OwnerUserID: owner}
	settings, err := q.GetEvalPublicationSettings(ctx, settingsKey)
	if err != nil || settings.RepositoryVisibility.String != "private" || settings.ConnectionID != conn ||
		settings.ForgeProjectID != 42 || settings.PolicyRevision != 1 || string(settings.ExpectedChecks) != "[]" {
		t.Fatalf("independent settings: %+v, %v", settings, err)
	}
	if _, err := svc.ConfigurePublicationPolicy(ctx, owner, repo, 1, true); err != nil {
		t.Fatal(err)
	}
	src.draftRepo.Visibility = forge.RepositoryPublic
	replay, err := svc.Confirm(ctx, owner, local.ID, local.Revision)
	if err != nil || replay.AdmissionSummary.Publication.Mode != "local" || replay.AdmissionSummary.Publication.PolicyRevision != 1 {
		t.Fatalf("confirmed replay must stay frozen: %+v, %v", replay, err)
	}

	// Seed settlement and a pending write at the runtime's store boundary.
	settle := func(evalID uuid.UUID) {
		t.Helper()
		exec(`UPDATE evals SET status='grading', confirmed_at=now() WHERE id=$1`, evalID)
		exec(`UPDATE eval_trials SET status='completed', finished_at=now(), usage_finalized_at=now(),
			usage_snapshot='{}', cost_status='unreported', artifact_receipt_id=gen_random_uuid(),
			artifact_worker_id=gen_random_uuid(), artifact_claim_generation=1, artifact_digest=repeat('d',64),
			head_sha=repeat('e',40), tree_sha=repeat('f',40), patch=decode('', 'hex'),
			patch_sha256=repeat('0',64), patch_size=0, neutral_pack=decode('00','hex') WHERE eval_id=$1`, evalID)
	}
	loadIntent := func(evalID uuid.UUID) store.EvalPublication {
		t.Helper()
		rows, err := q.ListEvalPublicationsForOwner(ctx, store.ListEvalPublicationsForOwnerParams{EvalID: evalID, OwnerUserID: owner})
		if err != nil || len(rows) != 1 {
			t.Fatalf("publication intents = %d, %v", len(rows), err)
		}
		return rows[0]
	}
	seedIntent := func(evalID uuid.UUID, slot int32, stage string) store.EvalPublication {
		t.Helper()
		exec(`INSERT INTO eval_publications (eval_id,trial_id,owner_user_id,repo_id,connection_id,eval_revision,
			policy_revision,forge_origin,forge_project_id,artifact_receipt_id,artifact_digest,base_sha,original_head_sha,
			tree_sha,neutral_sha,source_ref,target_ref,review_lifetime_seconds,slot,stage,repository_visibility)
			SELECT e.id,t.id,e.owner_user_id,e.repo_id,s.connection_id,s.eval_revision,s.policy_revision,s.forge_origin,
			s.forge_project_id,t.artifact_receipt_id,t.artifact_digest,t.base_sha,t.head_sha,t.tree_sha,repeat('c',40),
			'refs/heads/uzi/eval/'||e.id||'/'||repeat('1',32),s.target_ref,s.review_lifetime_seconds,$2,$3,s.repository_visibility
			FROM evals e JOIN eval_trials t ON t.eval_id=e.id JOIN eval_publication_settings s ON s.eval_id=e.id
			WHERE e.id=$1 ORDER BY t.id LIMIT 1`, evalID, slot, stage)
		return loadIntent(evalID)
	}

	settle(override.ID)
	exec(`UPDATE eval_trials SET publication_scan_digest=artifact_digest, publication_scanned_at=now()
		WHERE eval_id=$1`, override.ID)
	key := store.ListReadyEvalPublicationTrialsParams{EvalID: override.ID, OwnerUserID: owner}
	ready, err := q.ListReadyEvalPublicationTrials(ctx, key)
	if err != nil || len(ready) != 2 {
		t.Fatalf("ready before cancel = %d, %v", len(ready), err)
	}
	seedIntent(override.ID, 1, pubDraftPending)
	for range 2 {
		view, err := svc.Cancel(ctx, owner, override.ID)
		if err != nil || view.Status != "grading" || view.Trials[0].Status != "completed" {
			t.Fatalf("cancel while grading: %+v, %v", view, err)
		}
	}
	rows, err := q.ListEvalPublicationsForOwner(ctx, store.ListEvalPublicationsForOwnerParams(key))
	if err != nil || len(rows) != 1 || rows[0].Stage != "draft_pending" ||
		rows[0].Generation != 2 || !rows[0].AuthorityRevokedAt.Valid || !rows[0].Slot.Valid {
		t.Fatalf("revoked custody: %+v, %v", rows, err)
	}
	settings, err = q.GetEvalPublicationSettings(ctx, settingsKey)
	if err != nil || !settings.CancelledAt.Valid {
		t.Fatalf("cancel marker: %+v, %v", settings, err)
	}
	if ready, err := q.ListReadyEvalPublicationTrials(ctx, key); err != nil || len(ready) != 0 {
		t.Fatalf("ready after cancel = %d, %v", len(ready), err)
	}

	exec(`UPDATE evals SET status='completed', finished_at=now() WHERE id IN ($1,$2)`, local.ID, override.ID)
	src.draftRepo.Visibility = forge.RepositoryPrivate
	runtime := publicationRuntime{Service: svc, credential: func(conn store.ForgeConnection) (forge.CodeHost, string, error) {
		t.Fatalf("write reached credential loader for %v", conn.ID)
		return nil, "", nil
	}}
	unscanned := create("")
	settle(unscanned.ID)
	assertPublicationParentLockedFirst(t, pool, repo, unscanned.ID, func(ctx context.Context) error {
		return runtime.reserve(ctx, owner, unscanned.ID)
	})
	if err := runtime.reserve(ctx, owner, unscanned.ID); err != nil {
		t.Fatal(err)
	}
	unscannedSettings, err := q.GetEvalPublicationSettings(ctx, store.GetEvalPublicationSettingsParams{
		EvalID: unscanned.ID, OwnerUserID: owner,
	})
	if err != nil || unscannedSettings.ReservationReason.String != "publication_scan_unverified" {
		t.Fatalf("unscanned reservation reason: %v, %v", unscannedSettings.ReservationReason, err)
	}

	exec(`UPDATE evals SET status='completed', finished_at=now() WHERE id=$1`, unscanned.ID)
	defaultDraft := create("")
	settle(defaultDraft.ID)
	reserved := seedIntent(defaultDraft.ID, 2, pubReserved)
	assertPublicationParentLockedFirst(t, pool, repo, defaultDraft.ID, func(ctx context.Context) error {
		_, _, err := runtime.advance(ctx, reserved, false)
		return err
	})
	pending, send, err := runtime.advance(ctx, reserved, false)
	if err != nil || !send || pending.Stage != pubRefPending {
		t.Fatalf("enter pending ref send: %q, %v, %v", pending.Stage, send, err)
	}
	if _, err := svc.ConfigurePublicationPolicy(ctx, owner, repo, 2, false); err != nil {
		t.Fatal(err)
	}
	stale, send, err := runtime.advance(ctx, pending, true)
	if err != nil || send || stale.ID != uuid.Nil {
		t.Fatalf("stale send was not fenced: %+v, send=%v, err=%v", stale, send, err)
	}
	if _, err := svc.ConfigurePublicationPolicy(ctx, owner, repo, 3, true); err != nil {
		t.Fatal(err)
	}
	revoked := loadIntent(defaultDraft.ID)
	if !revoked.AuthorityRevokedAt.Valid || revoked.Stage != pubRefPending || !revoked.Slot.Valid ||
		revoked.Generation <= pending.Generation {
		t.Fatalf("re-enabling revived pending authority: %+v", revoked)
	}
	if _, err := svc.ConfigurePublicationPolicy(ctx, owner, repo, 4, false); err != nil {
		t.Fatal(err)
	}

	optedOutOverride := create("draft-pr")
	settle(optedOutOverride.ID)
	ref := seedIntent(optedOutOverride.ID, 5, pubRefCreated)
	draftPending, send, err := runtime.advance(ctx, ref, false)
	if err != nil || !send || draftPending.Stage != pubDraftPending {
		t.Fatalf("explicit draft override: %q, %v, %v", draftPending.Stage, send, err)
	}
	host := &publicationForgeFixture{pr: forge.DraftMergeRequest{
		ID: 42, IID: 2, NodeID: "draft-node", CreatedAt: time.Now().UTC(),
		SourceRepositoryID: draftPending.ForgeProjectID, TargetRepositoryID: draftPending.ForgeProjectID,
		SourceRef: draftPending.SourceRef, TargetRef: draftPending.TargetRef, HeadSHA: draftPending.NeutralSha,
		PublicationID: draftPending.ID, Draft: true, State: forge.MRStateOpened,
	}}
	server := publicationRefServer(t, host.pr.SourceRef, host.pr.HeadSHA)
	host.url = server.URL
	exec(`UPDATE repos SET enabled=false WHERE id=$1`, repo)
	credentialLoads := 0
	runtime.credential = func(original store.ForgeConnection) (forge.CodeHost, string, error) {
		credentialLoads++
		if original.ID != conn {
			t.Fatalf("cleanup selected connection %s, want %s", original.ID, conn)
		}
		return host, "fixture", nil
	}
	disabled := loadIntent(optedOutOverride.ID)
	cleanup, send, err := runtime.advance(ctx, disabled, true)
	if err != nil || send || cleanup.Stage != pubCleanup || cleanup.PrID.Int64 != host.pr.ID || credentialLoads != 1 || !cleanup.Slot.Valid {
		t.Fatalf("disabled repo reconciliation: %q, %v, loads=%d, err=%v", cleanup.Stage, cleanup.Reason, credentialLoads, err)
	}
	verified, send, err := runtime.advance(ctx, cleanup, false)
	if err != nil || send || !verified.CleanupVerified || verified.Stage != pubCleanup || host.closed != 1 || credentialLoads != 2 {
		t.Fatalf("disabled repo cleanup: %q, %v, closed=%d, loads=%d, err=%v", verified.Stage, verified.Reason, host.closed, credentialLoads, err)
	}

	detached := loadIntent(defaultDraft.ID)
	exec(`DELETE FROM forge_connections WHERE id=$1`, conn)
	held, send, err := runtime.advance(ctx, detached, false)
	if err != nil || send || held.Stage != pubManual || !held.Slot.Valid || credentialLoads != 2 {
		t.Fatalf("detached custody: %q, %v, loads=%d, err=%v", held.Stage, held.Reason, credentialLoads, err)
	}

}

type publicationSourceFixture struct{ sourceFixture }

func (f *publicationSourceFixture) CodeHostForRepo(context.Context, uuid.UUID, uuid.UUID) (forge.CodeHost, error) {
	return f, nil
}

func (f *publicationSourceFixture) LookupDraftTargetHead(_ context.Context, repo forge.DraftRepository) (string, error) {
	if repo != f.draftRepo {
		return "", forge.ErrDraftEvidence
	}
	return f.base, f.baseErr
}

type publicationForgeFixture struct {
	forge.CodeHost
	pr     forge.DraftMergeRequest
	url    string
	closed int
}

func (f *publicationForgeFixture) ResolveEvalGitURL(context.Context, forge.DraftRepository, string) (string, error) {
	return f.url, nil
}

func (f *publicationForgeFixture) ListMergeRequestsBySourceHead(context.Context, forge.DraftRepository, string) ([]forge.DraftMergeRequest, error) {
	return []forge.DraftMergeRequest{f.pr}, nil
}

func (f *publicationForgeFixture) GetDraftMergeRequest(context.Context, forge.DraftRepository, int64) (forge.DraftMergeRequest, error) {
	return f.pr, nil
}

func (f *publicationForgeFixture) CloseMergeRequest(context.Context, forge.DraftRepository, forge.DraftMergeRequest) (forge.DraftMergeRequest, error) {
	f.closed++
	f.pr.State = forge.MRStateClosed
	return f.pr, nil
}

func publicationRefServer(t *testing.T, ref, head string) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/info/refs" || r.URL.Query().Get("service") != "git-upload-pack" {
			t.Errorf("unexpected Git request %s %s", r.Method, r.URL)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		line := head + " " + ref + "\x00ofs-delta\n"
		_, _ = fmt.Fprintf(w, "001e# service=git-upload-pack\n0000%04x%s0000", 4+len(line), line)
	}))
	t.Cleanup(server.Close)
	return server
}

func TestPublicationInitialBaseEvidence(t *testing.T) {
	id := uuid.New()
	ref := "refs/heads/uzi/eval/" + id.String() + "/" + strings.Repeat("a", 32)
	head, createBase, changedBase := strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)
	server := publicationRefServer(t, ref, head)
	pr := forge.DraftMergeRequest{
		ID: 1, IID: 1, NodeID: "draft-node", CreatedAt: time.Now(),
		SourceRepositoryID: 42, TargetRepositoryID: 42, SourceRef: ref, TargetRef: "refs/heads/main",
		HeadSHA: head, BaseSHA: changedBase, PublicationID: id, Draft: true, State: forge.MRStateOpened,
	}
	host := &publicationForgeFixture{pr: pr, url: server.URL}
	effect := publicationEffect{
		row:  store.EvalPublication{ID: id, ForgeProjectID: 42, SourceRef: ref, TargetRef: pr.TargetRef, NeutralSha: head},
		code: host, remote: pushbroker.ListRefsOptions{CloneURL: server.URL},
	}
	ack := pr
	ack.BaseSHA = createBase
	result := effect.reconcileDraft(t.Context(), ack, true)
	if result.stage != pubCleanup || !result.baseDrift {
		t.Fatalf("changed readback: %+v", result)
	}
	ack.BaseSHA = ""
	result = effect.reconcileDraft(t.Context(), ack, true)
	if result.stage != pubCleanup || result.base != "" || result.baseDrift {
		t.Fatalf("missing create base acquired evidence: %+v", result)
	}
	effect.row.PublishedBaseSha = pgconv.TextOrNull(createBase)
	result = effect.reconcileDraft(t.Context(), forge.DraftMergeRequest{}, true)
	if result.stage != pubCleanup || !result.baseDrift {
		t.Fatalf("changed readback after restart: %+v", result)
	}
}

// Hold the repo as a concurrent disable would, then prove the blocked runtime
// has left the eval available for that transaction to lock.
func assertPublicationParentLockedFirst(t *testing.T, pool *pgxpool.Pool, repo, eval uuid.UUID, call func(context.Context) error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(t.Context()) }()
	if _, err := tx.Exec(ctx, `SELECT id FROM repos WHERE id=$1 FOR UPDATE`, repo); err != nil {
		t.Fatal(err)
	}
	var pid int32
	if err := tx.QueryRow(ctx, `SELECT pg_backend_pid()`).Scan(&pid); err != nil {
		t.Fatal(err)
	}

	result := make(chan error, 1)
	go func() { result <- call(ctx) }()
	defer func() {
		cancel()
		if err := <-result; !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("runtime result while repo lock held: %v", err)
		}
	}()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		var blocked bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (
			SELECT 1 FROM pg_locks WHERE NOT granted AND $1 = ANY(pg_blocking_pids(pid))
		)`, pid).Scan(&blocked)
		if err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
		select {
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-ticker.C:
		}
	}
	if _, err := tx.Exec(ctx, `SELECT id FROM evals WHERE id=$1 FOR UPDATE NOWAIT`, eval); err != nil {
		t.Fatalf("runtime locked eval before the repository: %v", err)
	}
}
