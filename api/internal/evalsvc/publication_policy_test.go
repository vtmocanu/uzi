package evalsvc

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/forge"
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
	exec(`INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'x')`, owner, owner.String()+"@eval.test")
	exec(`INSERT INTO forge_connections
		(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext,last_verified_at)
		VALUES ($1,$2,'github','https://github.com','bot',1,$3,now())`, conn, owner, []byte{1})
	exec(`INSERT INTO repos (id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
		VALUES ($1,$2,42,'g/eval','https://github.com/g/eval','main',true)`, repo, conn)
	exec(`INSERT INTO user_secrets (user_id,kind,label,ciphertext,sealed_with,is_default)
		VALUES ($1,'anthropic_token','eval credential',$2,'master',true)`, owner, []byte{1})

	src := &sourceFixture{
		base: strings.Repeat("a", 40), issue: forge.Issue{IID: 9, State: "opened"},
		draftRepo: forge.DraftRepository{ID: 42, Visibility: forge.RepositoryPrivate},
	}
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
	if _, err := svc.ConfigurePublicationPolicy(ctx, owner, repo, 0, false); err != nil {
		t.Fatal(err)
	}
	refreshed, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision)
	if err != nil || refreshed.Revision != 2 || refreshed.Status != "draft" ||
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

	// Seed settled trial records and one ambiguous draft send at the store seam.
	exec(`UPDATE evals SET status='grading', confirmed_at=now() WHERE id=$1`, override.ID)
	exec(`UPDATE eval_trials SET status='completed', finished_at=now(), usage_finalized_at=now(),
		usage_snapshot='{}', cost_status='unreported', artifact_receipt_id=gen_random_uuid(),
		artifact_worker_id=gen_random_uuid(), artifact_claim_generation=1, artifact_digest=repeat('d',64),
		head_sha=repeat('e',40), tree_sha=repeat('f',40), patch=decode('', 'hex'),
		patch_sha256=repeat('0',64), patch_size=0, neutral_pack=decode('00','hex') WHERE eval_id=$1`, override.ID)
	key := store.ListReadyEvalPublicationTrialsParams{EvalID: override.ID, OwnerUserID: owner}
	ready, err := q.ListReadyEvalPublicationTrials(ctx, key)
	if err != nil || len(ready) != 2 {
		t.Fatalf("ready before cancel = %d, %v", len(ready), err)
	}
	exec(`INSERT INTO eval_publications (eval_id,trial_id,owner_user_id,repo_id,connection_id,eval_revision,
		policy_revision,forge_origin,forge_project_id,artifact_receipt_id,artifact_digest,base_sha,original_head_sha,
		tree_sha,neutral_sha,source_ref,target_ref,review_lifetime_seconds,slot,stage)
		SELECT e.id,t.id,e.owner_user_id,e.repo_id,s.connection_id,s.eval_revision,s.policy_revision,s.forge_origin,
		s.forge_project_id,t.artifact_receipt_id,t.artifact_digest,t.base_sha,t.head_sha,t.tree_sha,repeat('c',40),
		'refs/heads/uzi/eval/'||e.id||'/'||repeat('1',32),s.target_ref,s.review_lifetime_seconds,1,'draft_pending'
		FROM evals e JOIN eval_trials t ON t.eval_id=e.id JOIN eval_publication_settings s ON s.eval_id=e.id
		WHERE e.id=$1 AND t.id=$2`, override.ID, ready[0].ID)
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
}
