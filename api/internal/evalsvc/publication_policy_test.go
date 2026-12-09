package evalsvc

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/secretbox"
	"github.com/vtmocanu/uzi/api/internal/settings/settingstest"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

type admissionFixture struct {
	pool              *pgxpool.Pool
	owner, conn, repo uuid.UUID
	forgeURL          string
	exec              func(string, ...any)
}

func newPublicationAdmissionFixture(t *testing.T) admissionFixture {
	t.Helper()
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

	return admissionFixture{pool: pool, owner: owner, conn: conn, repo: repo, forgeURL: forgeURL, exec: exec}
}

func TestPublicationAdmissionAndRevocationLiveDB(t *testing.T) {
	fixture := newPublicationAdmissionFixture(t)
	pool, owner, conn, repo, exec := fixture.pool, fixture.owner, fixture.conn, fixture.repo, fixture.exec
	forgeURL := fixture.forgeURL
	ctx := t.Context()
	src := &publicationSourceFixture{sourceFixture: sourceFixture{
		base: strings.Repeat("a", 40), issue: forge.Issue{IID: 9, State: "opened"},
		draftRepo: forge.DraftRepository{ID: 42, Visibility: forge.RepositoryPrivate, Path: "g/eval", TargetRef: "refs/heads/main"},
	}}
	q := store.New(pool)
	svc := New(pool, src, workersvc.New(q, nil, workersvc.Params{}))
	create := func(mode string) View {
		t.Helper()
		view, err := svc.Create(ctx, owner, CreateRequest{
			LeadReviewer: &ReviewerRequest{Harness: "claude", Model: "sonnet"},
			RepoID:       repo, IssueIID: 9, IdempotencyKey: uuid.NewString(), Publish: mode,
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
		len(disclosure.ExpectedChecks) != 0 || !strings.Contains(disclosure.AutomationNotice, "CI and installed apps and bots") {
		t.Fatalf("default draft disclosure: %+v", disclosure)
	}
	// The forge changes independently of the cached repo metadata.
	src.draftRepo.Path = "g/moved"
	src.draftRepo.TargetRef = "refs/heads/next"
	src.base = strings.Repeat("b", 40)
	changed, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, true, false, true)
	if err != nil || changed.Revision != draft.Revision+1 || changed.Status != "draft" ||
		changed.AdmissionSummary.Publication.Repository != "g/moved" ||
		changed.AdmissionSummary.Publication.TargetRef != "refs/heads/next" ||
		changed.AdmissionSummary.BaseSHA != src.base || changed.AdmissionSummary.Publication.BaseSHA != src.base {
		t.Fatalf("repository and target drift: %+v, %v", changed, err)
	}
	assertFrozenFields(t, "refreshed-1", changed, repo, 9)
	var updatedTrials int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM eval_trials WHERE eval_id=$1 AND base_sha=$2 AND run_id IS NULL`,
		draft.ID, src.base).Scan(&updatedTrials); err != nil || updatedTrials != 2 {
		t.Fatalf("trial bases after refresh: %d, %v", updatedTrials, err)
	}
	draft = changed
	if _, err := svc.ConfigurePublicationPolicy(ctx, owner, repo, 0, false, nil); err != nil {
		t.Fatal(err)
	}
	refreshed, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, true, false, true)
	if err != nil || refreshed.Revision != draft.Revision+1 || refreshed.Status != "draft" ||
		refreshed.AdmissionSummary.Publication.Mode != "local" ||
		refreshed.AdmissionSummary.Publication.Reason != "repository_opted_out" ||
		refreshed.AdmissionSummary.Publication.PolicyRevision != 1 {
		t.Fatalf("policy drift: %+v, %v", refreshed, err)
	}
	assertFrozenFields(t, "refreshed-2", refreshed, repo, 9)
	for _, trial := range refreshed.Trials {
		if trial.RunID != nil {
			t.Fatalf("refresh admitted trial %s", trial.ID)
		}
	}
	if _, err := q.GetEvalPublicationSettings(ctx, store.GetEvalPublicationSettingsParams{EvalID: draft.ID, OwnerUserID: owner}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("local draft retained publication settings: %v", err)
	}
	if _, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, true, false, true); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("prior revision: %v", err)
	}
	local, err := svc.Confirm(ctx, owner, draft.ID, refreshed.Revision, true, false, true)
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
	if _, err := svc.ConfigurePublicationPolicy(ctx, owner, repo, 1, true, nil); err != nil {
		t.Fatal(err)
	}
	src.draftRepo.Visibility = forge.RepositoryPublic
	replay, err := svc.Confirm(ctx, owner, local.ID, local.Revision, true, false, true)
	if err != nil || replay.AdmissionSummary.Publication.Mode != "local" || replay.AdmissionSummary.Publication.PolicyRevision != 1 {
		t.Fatalf("confirmed replay must stay frozen: %+v, %v", replay, err)
	}

	// Seed settlement and a pending write at the runtime's store boundary.
	settle := func(evalID uuid.UUID) {
		t.Helper()
		exec(`UPDATE evals SET status='grading', confirmed_at=now(),
			grade_config=grade_config || '{"pairwise_confirmed":true}'::jsonb WHERE id=$1`, evalID)
		exec(`UPDATE eval_trials SET status='completed', finished_at=now(), usage_finalized_at=now(),
			usage_snapshot='{}', cost_status='unreported', artifact_receipt_id=gen_random_uuid(),
			artifact_worker_id=gen_random_uuid(), artifact_claim_generation=1, artifact_digest=repeat('d',64),
			head_sha=repeat('e',40), tree_sha=repeat('f',40), patch=decode('', 'hex'),
			patch_sha256=repeat('0',64), patch_size=0, neutral_pack=decode('00','hex') WHERE eval_id=$1`, evalID)
	}
	loadIntent := func(t *testing.T, evalID uuid.UUID) store.EvalPublication {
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
			tree_sha,neutral_sha,source_ref,target_ref,review_lifetime_seconds,slot,stage,repository_visibility,guarded_target_sha)
			SELECT e.id,t.id,e.owner_user_id,e.repo_id,s.connection_id,s.eval_revision,s.policy_revision,s.forge_origin,
			s.forge_project_id,t.artifact_receipt_id,t.artifact_digest,t.base_sha,t.head_sha,t.tree_sha,repeat('c',40),
			'refs/heads/uzi/eval/'||e.id||'/'||repeat('1',32),s.target_ref,s.review_lifetime_seconds,$2,$3,s.repository_visibility,
			CASE WHEN $3='ref_created' THEN t.base_sha END
			FROM evals e JOIN eval_trials t ON t.eval_id=e.id JOIN eval_publication_settings s ON s.eval_id=e.id
			WHERE e.id=$1 ORDER BY t.id LIMIT 1`, evalID, slot, stage)
		return loadIntent(t, evalID)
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
		if err != nil || view.Status != "cancelled" || view.Trials[0].Status != "completed" {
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

	checksDraft := create("")
	checks := []ExpectedPublicationCheck{{AppID: 12, Name: "lint, full: suite"}, {AppID: 7, Name: "unit tests"}}
	if _, err := svc.ConfigurePublicationPolicy(ctx, owner, repo, 2, true, checks); err != nil {
		t.Fatal(err)
	}
	refrozen, err := svc.Confirm(ctx, owner, checksDraft.ID, checksDraft.Revision, true, false, true)
	wantChecks := []ExpectedPublicationCheck{checks[1], checks[0]}
	if err != nil || refrozen.Status != "draft" || refrozen.Revision != checksDraft.Revision+1 ||
		refrozen.AdmissionSummary.Publication.PolicyRevision != 3 ||
		!slices.Equal(refrozen.AdmissionSummary.Publication.ExpectedChecks, wantChecks) {
		t.Fatalf("check-only policy refresh: %+v, %v", refrozen, err)
	}
	frozenKey := store.GetEvalPublicationSettingsParams{EvalID: checksDraft.ID, OwnerUserID: owner}
	frozen, err := q.GetEvalPublicationSettings(ctx, frozenKey)
	var frozenChecks []ExpectedPublicationCheck
	if err != nil || frozen.PolicyRevision != 3 || frozen.EvalRevision != refrozen.Revision ||
		json.Unmarshal(frozen.ExpectedChecks, &frozenChecks) != nil || !slices.Equal(frozenChecks, wantChecks) {
		t.Fatalf("frozen checks: %s at revision %d, %v", frozen.ExpectedChecks, frozen.PolicyRevision, err)
	}
	if _, err := svc.Confirm(ctx, owner, refrozen.ID, refrozen.Revision, true, false, true); err != nil {
		t.Fatal(err)
	}
	exec(`UPDATE evals SET status='completed', finished_at=now() WHERE id=$1`, checksDraft.ID)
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
	if _, err := svc.ConfigurePublicationPolicy(ctx, owner, repo, 3, false, nil); err != nil {
		t.Fatal(err)
	}
	stale, send, err := runtime.advance(ctx, pending, true)
	if err != nil || send || stale.ID != uuid.Nil {
		t.Fatalf("stale send was not fenced: %+v, send=%v, err=%v", stale, send, err)
	}
	if _, err := svc.ConfigurePublicationPolicy(ctx, owner, repo, 4, true, nil); err != nil {
		t.Fatal(err)
	}
	revoked := loadIntent(t, defaultDraft.ID)
	if !revoked.AuthorityRevokedAt.Valid || revoked.Stage != pubRefPending || !revoked.Slot.Valid ||
		revoked.Generation <= pending.Generation {
		t.Fatalf("re-enabling revived pending authority: %+v", revoked)
	}
	// Even a send attempt using the current generation must only reconcile.
	revokedGit := newPublicationGitFixture(t, revoked, false)
	revokedHost := &publicationForgeFixture{url: revokedGit.url, route: func(route forge.DraftRepository, origin string) error {
		if route != (forge.DraftRepository{ID: revoked.ForgeProjectID, Visibility: forge.RepositoryPrivate}) ||
			origin != revoked.ForgeOrigin {
			return forge.ErrDraftEvidence
		}
		return nil
	}}
	runtime.credential = func(store.ForgeConnection) (forge.CodeHost, string, error) {
		return revokedHost, "fixture", nil
	}
	revokedGit.uploadErrors.Store(3)
	waiting, send, err := runtime.advance(ctx, revoked, false)
	if err != nil || send || waiting.Stage != pubRefPending || waiting.Slot != revoked.Slot ||
		!waiting.NextAttemptAt.Time.After(time.Now()) || revokedGit.uploadErrors.Load() != 0 {
		t.Fatalf("exhausted ref reads: %+v, send=%v, err=%v", waiting, send, err)
	}
	heldAfterReenable, send, err := runtime.advance(ctx, waiting, true)
	if err != nil || send || heldAfterReenable.Stage != pubManual || heldAfterReenable.Reason.String != "ref_same_tip_unacknowledged" ||
		!heldAfterReenable.AuthorityRevokedAt.Valid || heldAfterReenable.Slot != revoked.Slot ||
		heldAfterReenable.Generation <= revoked.Generation || revokedGit.deletes.Load() != 0 ||
		revokedHost.creates != 0 || revokedHost.closed != 0 || revokedHost.labelled != 0 {
		t.Fatalf("current generation after re-enable: %+v, send=%v, err=%v", heldAfterReenable, send, err)
	}
	runtime.credential = func(conn store.ForgeConnection) (forge.CodeHost, string, error) {
		t.Fatalf("write reached credential loader for %v", conn.ID)
		return nil, "", nil
	}
	runtimeCases := []struct {
		name string
		slot int32
	}{
		{publicationRefusalCase, 3},
		{publicationMovedTargetCase, 3},
		{publicationCloseRollbackCase, 4},
		{publicationCloseOutageCase, 4},
		{publicationLostResponsesCase, 4},
		{publicationRenamedRecoveryCase, 4},
		{publicationUnknownDeleteCase, 4},
		{publicationMovedBeforeDraftCase, 3},
		{publicationMovedRefCase, 6},
	}
	for _, tc := range runtimeCases {
		eval := create("")
		settle(eval.ID)
		intent := seedIntent(eval.ID, tc.slot, pubRefCreated)
		t.Run(tc.name, func(t *testing.T) {
			testPublicationRuntimeRecovery(t, runtime, intent, tc.name, func() store.EvalPublication {
				return loadIntent(t, eval.ID)
			}, func() {
				if _, err := pool.Exec(ctx, `UPDATE repos SET path_with_namespace='g/renamed', web_url=$2, default_branch='new-default' WHERE id=$1`,
					repo, forgeURL+"/g/renamed"); err != nil {
					t.Fatal(err)
				}
			})
		})
		if tc.name == publicationCloseRollbackCase || tc.name == publicationCloseOutageCase {
			exec(`DELETE FROM eval_publications WHERE id=$1`, intent.ID)
		}
		exec(`UPDATE evals SET status='completed', finished_at=now() WHERE id=$1`, eval.ID)
	}
	if _, err := svc.ConfigurePublicationPolicy(ctx, owner, repo, 5, false, nil); err != nil {
		t.Fatal(err)
	}

	after, err := q.GetEvalPublicationSettings(ctx, frozenKey)
	if err != nil || after.PolicyRevision != 3 || string(after.ExpectedChecks) != string(frozen.ExpectedChecks) {
		t.Fatalf("confirmed check evidence changed: %s at revision %d, %v", after.ExpectedChecks, after.PolicyRevision, err)
	}

	optedOutOverride := create("draft-pr")
	confirmedOverride, err := svc.Confirm(ctx, owner, optedOutOverride.ID, optedOutOverride.Revision, true, false, true)
	if err != nil || confirmedOverride.Status != "running" {
		t.Fatalf("confirm override with drafts disabled: %+v, %v", confirmedOverride, err)
	}
	settle(optedOutOverride.ID)
	ref := seedIntent(optedOutOverride.ID, 5, pubRefCreated)
	updatedPolicy, err := svc.ConfigurePublicationPolicy(ctx, owner, repo, 6, false, []ExpectedPublicationCheck{})
	if err != nil || updatedPolicy.DraftPREnabled || updatedPolicy.Revision != 7 || len(updatedPolicy.ExpectedChecks) != 0 {
		t.Fatalf("check-only update: %+v, %v", updatedPolicy, err)
	}
	overrideKey := store.GetEvalPublicationSettingsParams{EvalID: optedOutOverride.ID, OwnerUserID: owner}
	frozenOverride, err := q.GetEvalPublicationSettings(ctx, overrideKey)
	overrideChecks, checksErr := readExpectedPublicationChecks(frozenOverride.ExpectedChecks)
	if err != nil || checksErr != nil || frozenOverride.CancelledAt.Valid ||
		frozenOverride.PolicyRevision != 6 || !slices.Equal(overrideChecks, wantChecks) {
		t.Fatalf("check-only update changed confirmed override settings: %+v, checks=%v, errors=%v/%v", frozenOverride, overrideChecks, err, checksErr)
	}
	replay, err = svc.Confirm(ctx, owner, optedOutOverride.ID, optedOutOverride.Revision, true, false, true)
	if err != nil || replay.Revision != optedOutOverride.Revision ||
		replay.AdmissionSummary.Publication.PolicyRevision != 6 ||
		!slices.Equal(replay.AdmissionSummary.Publication.ExpectedChecks, wantChecks) {
		t.Fatalf("check-only update changed confirmed override consent: %+v, %v", replay, err)
	}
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
	host.url = newPublicationGitFixture(t, draftPending, false).url
	exec(`UPDATE repos SET enabled=false WHERE id=$1`, repo)
	credentialLoads := 0
	runtime.credential = func(original store.ForgeConnection) (forge.CodeHost, string, error) {
		credentialLoads++
		if original.ID != conn {
			t.Fatalf("cleanup selected connection %s, want %s", original.ID, conn)
		}
		return host, "fixture", nil
	}
	disabled := loadIntent(t, optedOutOverride.ID)
	cleanup, send, err := runtime.advance(ctx, disabled, true)
	if err != nil || send || cleanup.Stage != pubCleanup || cleanup.PrID.Int64 != host.pr.ID || credentialLoads != 1 || !cleanup.Slot.Valid {
		t.Fatalf("disabled repo reconciliation: %q, %v, loads=%d, err=%v", cleanup.Stage, cleanup.Reason, credentialLoads, err)
	}
	err = runtime.process(ctx, cleanup)
	verified := loadIntent(t, optedOutOverride.ID)
	if err != nil || !verified.CleanupVerified || verified.Stage != pubCleanup || host.closed != 1 || credentialLoads != 3 {
		t.Fatalf("disabled repo cleanup: %q, %v, closed=%d, loads=%d, err=%v", verified.Stage, verified.Reason, host.closed, credentialLoads, err)
	}

	detached := loadIntent(t, override.ID)
	exec(`DELETE FROM forge_connections WHERE id=$1`, conn)
	held, send, err := runtime.advance(ctx, detached, false)
	if err != nil || send || held.Stage != pubManual || !held.Slot.Valid || credentialLoads != 3 {
		t.Fatalf("detached custody: %q, %v, loads=%d, err=%v", held.Stage, held.Reason, credentialLoads, err)
	}

}

func TestPublicationAdmissionImplicitBasePolicyLiveDB(t *testing.T) {
	fixture := newPublicationAdmissionFixture(t)
	pool, owner, repo := fixture.pool, fixture.owner, fixture.repo
	ctx := t.Context()
	localBase := strings.Repeat("a", 40)
	draftBase := strings.Repeat("b", 40)
	draftLookupErr := errors.New("draft branch lookup failed")
	src := &publicationSourceFixture{sourceFixture: sourceFixture{
		base: localBase, issue: forge.Issue{IID: 9, State: "opened"},
		draftRepo: forge.DraftRepository{ID: 42, Visibility: forge.RepositoryPrivate, Path: "g/eval", TargetRef: "refs/heads/main"},
	}}
	q := store.New(pool)
	svc := New(pool, src, workersvc.New(q, nil, workersvc.Params{}))
	setPolicy := func(revision int64, enabled bool) {
		t.Helper()
		if _, err := svc.ConfigurePublicationPolicy(ctx, owner, repo, revision, enabled, nil); err != nil {
			t.Fatal(err)
		}
	}
	req := CreateRequest{
		LeadReviewer: &ReviewerRequest{Harness: "claude", Model: "sonnet"},
		RepoID:       repo, IssueIID: 9, IdempotencyKey: uuid.NewString(),
		Candidates: []Candidate{{Label: "a", Harness: "claude", Model: "sonnet", Trials: 1}, {Label: "b", Harness: "claude", Model: "sonnet", Trials: 1}},
	}
	assertAdmission := func(view View, err error, mode, reason, base string, policyRevision int64) {
		t.Helper()
		disclosure := view.AdmissionSummary.Publication
		if err != nil || view.Status != "draft" || disclosure == nil || disclosure.Mode != mode ||
			disclosure.Reason != reason || disclosure.PolicyRevision != policyRevision || !disclosure.ImplicitBase ||
			view.AdmissionSummary.BaseSHA != base {
			t.Fatalf("admission = %+v, disclosure = %+v, err = %v", view, disclosure, err)
		}
	}

	// Advance the policy while Create is observing the draft target.
	src.draftHead = func() (string, error) {
		setPolicy(0, false)
		return draftBase, nil
	}
	if _, err := svc.Create(ctx, owner, req); !errors.Is(err, ErrAdmissionChanged) {
		t.Fatalf("Create with stale policy observation: %v", err)
	}
	src.draftHead = func() (string, error) { return "", draftLookupErr }
	local, err := svc.Create(ctx, owner, req)
	assertAdmission(local, err, publishLocal, "repository_opted_out", localBase, 1)

	override := req
	override.Publish = "draft-pr"
	override.IdempotencyKey = uuid.NewString()
	if _, err := svc.Create(ctx, owner, override); !errors.Is(err, draftLookupErr) {
		t.Fatalf("explicit override did not use draft lookup: %v", err)
	}
	src.draftHead = func() (string, error) { return draftBase, nil }
	explicit, err := svc.Create(ctx, owner, override)
	assertAdmission(explicit, err, publishDraftPR, "", draftBase, 1)

	setPolicy(1, true)
	src.draftHead = func() (string, error) {
		setPolicy(2, false)
		return draftBase, nil
	}
	if _, err := svc.Confirm(ctx, owner, local.ID, local.Revision, true, false, true); !errors.Is(err, ErrAdmissionChanged) {
		t.Fatalf("Confirm with stale policy observation: %v", err)
	}
	setPolicy(3, true)
	src.draftHead = func() (string, error) { return draftBase, nil }
	draft, err := svc.Confirm(ctx, owner, local.ID, local.Revision, true, false, true)
	assertAdmission(draft, err, publishDraftPR, "", draftBase, 4)
	if draft.Revision != local.Revision+1 || draft.AdmissionSummary.Publication.BaseSHA != draftBase {
		t.Fatalf("opt-in refresh revision or draft base: %+v", draft)
	}
	var trialCount int
	if err := pool.QueryRow(ctx, "SELECT count(*) FROM eval_trials WHERE eval_id=$1 AND base_sha=$2 AND run_id IS NULL",
		draft.ID, draftBase).Scan(&trialCount); err != nil || trialCount != 2 {
		t.Fatalf("opt-in trial bases: count = %d, err = %v", trialCount, err)
	}

	setPolicy(4, false)
	src.draftRepo.TargetRef = "refs/heads/next"
	src.draftHead = func() (string, error) { return "", draftLookupErr }
	refreshed, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, true, false, true)
	assertAdmission(refreshed, err, publishLocal, "repository_opted_out", draftBase, 5)
	if refreshed.Revision != draft.Revision+1 {
		t.Fatalf("opt-out refresh revision = %d", refreshed.Revision)
	}
	if _, err := q.GetEvalPublicationSettings(ctx, store.GetEvalPublicationSettingsParams{EvalID: draft.ID, OwnerUserID: owner}); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("opt-out retained draft settings: %v", err)
	}
}

func TestPublicationBaseRefreshRetiresHoldoutLiveDB(t *testing.T) {
	for _, mode := range []string{"unverified", "verified", "provisioned"} {
		t.Run(mode, func(t *testing.T) {
			f := newPublicationAdmissionFixture(t)
			ctx := t.Context()
			baseA, baseB := strings.Repeat("a", 40), strings.Repeat("b", 40)
			target := baseA
			src := &publicationSourceFixture{sourceFixture: sourceFixture{
				base: baseA, issue: forge.Issue{IID: 9, State: "opened"},
				draftRepo: forge.DraftRepository{ID: 42, Visibility: forge.RepositoryPrivate, Path: "g/eval", TargetRef: "refs/heads/main"},
			}, draftHead: func() (string, error) { return target, nil }}
			q := store.New(f.pool)
			svc := New(f.pool, src, workersvc.New(q, nil, workersvc.Params{}))
			settingstest.Set(t, f.pool, HoldoutsEnabledKey, "true")
			key := sha256.Sum256(f.repo[:])
			box, err := secretbox.New(key[:])
			if err != nil {
				t.Fatal(err)
			}
			image := fmt.Sprintf("sha256:%x", key)
			f.exec(`INSERT INTO eval_holdout_images (digest) VALUES ($1)`, image)
			t.Cleanup(func() {
				execHoldoutPlacement(t, context.Background(), f.pool,
					`DELETE FROM eval_holdout_provisions WHERE attempt_id IN
					 (SELECT a.id FROM eval_holdout_attempts a JOIN evals e ON e.id=a.eval_id WHERE e.owner_user_id=$1)`, f.owner)
				execHoldoutPlacement(t, context.Background(), f.pool,
					`DELETE FROM eval_holdout_attempts WHERE eval_id IN (SELECT id FROM evals WHERE owner_user_id=$1)`, f.owner)
				execHoldoutPlacement(t, context.Background(), f.pool, `DELETE FROM eval_holdout_images WHERE digest=$1`, image)
			})
			draft, err := svc.Create(ctx, f.owner, CreateRequest{
				RepoID: f.repo, IssueIID: 9, IdempotencyKey: uuid.NewString(), Publish: "draft-pr",
				LeadReviewer: &ReviewerRequest{Harness: "claude", Model: "sonnet"},
				Candidates:   []Candidate{{Label: "a", Harness: "claude", Model: "sonnet", Trials: 1}, {Label: "b", Harness: "claude", Model: "sonnet", Trials: 1}},
			})
			if err != nil {
				t.Fatal(err)
			}
			manifest := fmt.Sprintf(`{"version":1,"files":[],"build_argv":["build"],"test_argv":["test","{UZI_JUNIT_PATH}"],"image_digest":%q,"assertion":"Suite.Case"}`, image)
			upload := func() HoldoutMetadata {
				t.Helper()
				meta, err := svc.PutHoldout(ctx, f.owner, draft.ID, strings.NewReader(manifest), box)
				if err != nil {
					t.Fatal(err)
				}
				return meta
			}
			verifyRed := func() {
				t.Helper()
				meta, err := svc.RequestHoldoutVerification(ctx, f.owner, draft.ID)
				if err != nil || meta.AttemptID == nil {
					t.Fatalf("verification admission: %+v, %v", meta, err)
				}
				f.exec(`UPDATE eval_holdout_attempts SET state='finished' WHERE id=$1`, *meta.AttemptID)
				f.exec(`INSERT INTO eval_holdout_results (attempt_id,verdict,elapsed_ms) VALUES ($1,'red',1)`, *meta.AttemptID)
			}
			refresh := func(revision int32, wantBase string) View {
				t.Helper()
				view, err := svc.Confirm(ctx, f.owner, draft.ID, revision, true, false, true)
				if err != nil || view.Status != "draft" || view.Revision != revision+1 ||
					view.AdmissionSummary.Publication == nil || view.AdmissionSummary.Publication.BaseSHA != wantBase {
					t.Fatalf("refresh = %+v, %v, want draft on %s", view, err, wantBase)
				}
				frozen, err := q.GetEvalPublicationSettings(ctx, store.GetEvalPublicationSettingsParams{EvalID: draft.ID, OwnerUserID: f.owner})
				if err != nil || frozen.EvalRevision != view.Revision {
					t.Fatalf("publication settings not frozen to refreshed revision: %+v, %v", frozen, err)
				}
				return view
			}
			meta := upload()
			var provisioned uuid.UUID
			switch mode {
			case "verified":
				verifyRed()
			case "provisioned":
				queued, err := svc.RequestHoldoutVerification(ctx, f.owner, draft.ID)
				if err != nil || queued.AttemptID == nil {
					t.Fatalf("queue verification: %+v, %v", queued, err)
				}
				provisioned = *queued.AttemptID
				if _, err := svc.ReserveHoldoutProvision(ctx, provisioned, HoldoutPlacementProfile, "holdout-test"); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() {
					execHoldoutPlacement(t, context.Background(), f.pool,
						`DELETE FROM eval_holdout_provisions WHERE attempt_id=$1`, provisioned)
				})
			}
			target, src.draftRepo.TargetRef = baseB, "refs/heads/next"
			moved := refresh(meta.Revision, baseB)
			if provisioned != uuid.Nil {
				var state string
				err := f.pool.QueryRow(ctx, "SELECT state FROM eval_holdout_attempts WHERE id=$1", provisioned).Scan(&state)
				if err != nil || state != "revoked" {
					t.Errorf("provisioned verification state=%q err=%v, want revoked", state, err)
				}
				work, err := svc.ListHoldoutControllerWork(ctx, HoldoutPlacementProfile, uuid.Nil)
				if err != nil || !slices.Contains(work, HoldoutControllerWork{AttemptID: provisioned, Stop: true}) {
					t.Fatalf("controller did not discover revoked verification: work=%+v err=%v", work, err)
				}
				provision, err := svc.LoadHoldoutProvision(ctx, provisioned)
				if err != nil {
					t.Fatal(err)
				}
				stopping, err := svc.StopHoldoutProvision(ctx, provisioned, provision.Revision)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := svc.AcknowledgeHoldoutCleanup(ctx, provisioned, stopping.Revision, HoldoutCleanupEvidence{}); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := svc.RequestHoldoutVerification(ctx, f.owner, draft.ID); !errors.Is(err, ErrHoldoutReupload) {
				t.Fatalf("verify against changed base: %v", err)
			}
			var charged, expectedCharges int32
			if mode != "unverified" {
				expectedCharges = 1
			}
			if err := f.pool.QueryRow(ctx, `SELECT verification_attempts FROM eval_holdouts WHERE eval_id=$1 AND version=$2`,
				draft.ID, meta.Version).Scan(&charged); err != nil || charged != expectedCharges {
				t.Fatalf("stale verification charged another attempt: count=%d, err=%v", charged, err)
			}
			target, src.draftRepo.TargetRef = baseA, "refs/heads/main"
			returned := refresh(moved.Revision, baseA)
			if _, err := svc.Confirm(ctx, f.owner, draft.ID, returned.Revision, true, false, true); !errors.Is(err, ErrHoldoutReupload) {
				t.Fatalf("returning to base revived retired attachment: %v", err)
			}
			replacement := upload()
			verifyRed()
			reviewed := refresh(replacement.Revision, baseA)
			confirmed, err := svc.Confirm(ctx, f.owner, draft.ID, reviewed.Revision, true, false, true)
			if err != nil || confirmed.Status != "running" {
				t.Fatalf("revision-only refresh invalidated current receipt: %+v, %v", confirmed, err)
			}
		})
	}
}

type publicationSourceFixture struct {
	sourceFixture
	draftHead func() (string, error)
}

func (f *publicationSourceFixture) CodeHostForRepo(context.Context, uuid.UUID, uuid.UUID) (forge.CodeHost, error) {
	return f, nil
}

func (f *publicationSourceFixture) LookupDraftTargetHead(_ context.Context, repo forge.DraftRepository) (string, error) {
	if repo != f.draftRepo {
		return "", forge.ErrDraftEvidence
	}
	if f.draftHead != nil {
		return f.draftHead()
	}
	return f.base, f.baseErr
}

type publicationForgeFixture struct {
	forge.CodeHost
	pr             forge.DraftMergeRequest
	url            string
	visibility     forge.RepositoryVisibility
	boundPRs       []forge.DraftMergeRequest
	listedPR       *forge.DraftMergeRequest
	closed         int
	creates        int
	labelled       int
	lists          int
	hideOnNextList bool
	beforeList     func(int) error
	readErrors     int
	expected       *forge.DraftMergeRequest
	labelRoute     forge.DraftRepository
	route          func(forge.DraftRepository, string) error
	create         func(forge.DraftRepository, forge.DraftMergeRequestInput) (forge.DraftMergeRequest, error)
	close          func(forge.DraftRepository, forge.DraftMergeRequest) error
	closeObserved  forge.DraftMergeRequest
}

func (f *publicationForgeFixture) ResolveDraftRepository(_ context.Context, id int64) (forge.DraftRepository, error) {
	visibility := f.visibility
	if visibility == "" {
		visibility = forge.RepositoryPrivate
	}
	return forge.DraftRepository{ID: id, Visibility: visibility}, nil
}

func (f *publicationForgeFixture) ListMergeRequestsBySourceHeadBound(ctx context.Context, repo forge.DraftRepository, ref string) ([]forge.DraftMergeRequest, error) {
	prs, err := f.ListMergeRequestsBySourceHead(ctx, repo, ref)
	if err == nil && f.boundPRs != nil {
		return f.boundPRs, nil
	}
	return prs, err
}

func (f *publicationForgeFixture) ReadDraftRef(ctx context.Context, _ forge.DraftRepository, ref string) (string, bool, error) {
	return pushbroker.ReadEvalTip(ctx, pushbroker.ListRefsOptions{CloneURL: f.url}, ref)
}

func (f *publicationForgeFixture) ResolveEvalGitURL(_ context.Context, repo forge.DraftRepository, origin string) (string, error) {
	if f.route != nil {
		if err := f.route(repo, origin); err != nil {
			return "", err
		}
	}
	return f.url, nil
}

func (f *publicationForgeFixture) CreateDraftMergeRequest(_ context.Context, repo forge.DraftRepository, input forge.DraftMergeRequestInput) (forge.DraftMergeRequest, error) {
	f.creates++
	return f.create(repo, input)
}

func (f *publicationForgeFixture) AddEvaluationLabel(_ context.Context, repo forge.DraftRepository, pr forge.DraftMergeRequest) error {
	if f.expected != nil && (repo != f.labelRoute || pr != *f.expected) {
		return forge.ErrDraftEvidence
	}
	f.labelled++
	return nil
}

func (f *publicationForgeFixture) ListMergeRequestsBySourceHead(_ context.Context, repo forge.DraftRepository, ref string) ([]forge.DraftMergeRequest, error) {
	f.lists++
	if f.beforeList != nil {
		if err := f.beforeList(f.lists); err != nil {
			return nil, err
		}
	}
	if f.expected != nil && (repo.ID != f.expected.SourceRepositoryID || ref != f.expected.SourceRef) {
		return nil, forge.ErrDraftEvidence
	}
	if f.hideOnNextList {
		f.hideOnNextList = false
		return nil, nil
	}
	if f.listedPR != nil {
		return []forge.DraftMergeRequest{*f.listedPR}, nil
	}
	if f.pr.ID == 0 {
		return nil, nil
	}
	return []forge.DraftMergeRequest{f.pr}, nil
}

func (f *publicationForgeFixture) GetDraftMergeRequest(_ context.Context, repo forge.DraftRepository, iid int64) (forge.DraftMergeRequest, error) {
	if f.expected != nil && (repo.ID != f.expected.TargetRepositoryID || iid != f.expected.IID) {
		return forge.DraftMergeRequest{}, forge.ErrDraftEvidence
	}
	if f.readErrors > 0 {
		f.readErrors--
		return forge.DraftMergeRequest{}, errors.New("fixture read unavailable")
	}
	return f.pr, nil
}

func (f *publicationForgeFixture) CloseMergeRequest(_ context.Context, repo forge.DraftRepository, pr forge.DraftMergeRequest) (forge.DraftMergeRequest, error) {
	f.closed++
	if f.close != nil {
		return f.closeObserved, f.close(repo, pr)
	}
	f.pr.State = forge.MRStateClosed
	return f.pr, nil
}

const (
	publicationCloseOutageCase      = "unresolved close enters manual custody after readback outage"
	publicationCloseRollbackCase    = "ambiguous close with rolled-back result is not replayed"
	publicationRefusalCase          = "definitive draft refusal"
	publicationLostResponsesCase    = "lost draft create and expiry close responses after route change"
	publicationRenamedRecoveryCase  = "lost draft create after consented route changes"
	publicationMovedBeforeDraftCase = "ref moved during pre-create draft listing"
	publicationMovedTargetCase      = "target moved after ref acknowledgment"
	publicationUnknownDeleteCase    = "ambiguous delete is reconciled without a second send"
	publicationMovedRefCase         = "ref moved after verified close"
)

func testPublicationRuntimeRecovery(t *testing.T, runtime publicationRuntime, intent store.EvalPublication, scenario string,
	load func() store.EvalPublication, changeRoute func(),
) {
	t.Helper()
	ctx := t.Context()
	git := newPublicationGitFixture(t, intent, scenario != publicationMovedRefCase && scenario != publicationMovedBeforeDraftCase)
	stableRoute := forge.DraftRepository{ID: intent.ForgeProjectID, Visibility: forge.RepositoryPrivate}
	createRoute := stableRoute
	createRoute.Path, createRoute.TargetRef = "g/moved", intent.TargetRef
	routeChanged := false
	routeErrors := 0
	lostCreate := scenario == publicationLostResponsesCase || scenario == publicationRenamedRecoveryCase
	foreign := strings.Repeat("9", 40)
	lostResponse := errors.New("fixture response lost")
	// Give the draft an already elapsed lifetime so cleanup requires no timer.
	createdAt := time.Now().UTC().Truncate(time.Second).Add(-time.Duration(intent.ReviewLifetimeSeconds+60) * time.Second)
	expectedPR := forge.DraftMergeRequest{
		ID: 101, IID: 7, NodeID: "expected-draft-node", CreatedAt: createdAt,
		SourceRepositoryID: intent.ForgeProjectID, TargetRepositoryID: intent.ForgeProjectID,
		SourceRef: intent.SourceRef, TargetRef: intent.TargetRef, HeadSHA: intent.NeutralSha, BaseSHA: intent.BaseSha,
		PublicationID: intent.ID, Draft: true, State: forge.MRStateOpened,
	}
	host := &publicationForgeFixture{url: git.url, route: func(repo forge.DraftRepository, origin string) error {
		if routeErrors > 0 {
			routeErrors--
			return errors.New("fixture route unavailable")
		}
		if origin != intent.ForgeOrigin || (repo != stableRoute && (routeChanged || repo != createRoute)) {
			return forge.ErrDraftEvidence
		}
		return nil
	}}
	host.create = func(repo forge.DraftRepository, input forge.DraftMergeRequestInput) (forge.DraftMergeRequest, error) {
		if repo != createRoute || input.SourceRef != intent.SourceRef || input.TargetRef != intent.TargetRef ||
			input.HeadSHA != intent.NeutralSha || input.PublicationID != intent.ID {
			t.Fatalf("create routed to %+v with input %+v", repo, input)
		}
		if scenario == publicationRefusalCase {
			return forge.DraftMergeRequest{}, forge.ErrDraftRefused
		}
		host.pr = expectedPR
		if lostCreate {
			host.hideOnNextList = true
			return forge.DraftMergeRequest{}, lostResponse
		}
		return host.pr, nil
	}
	var cancelClose context.CancelFunc
	host.close = func(repo forge.DraftRepository, pr forge.DraftMergeRequest) error {
		if repo != stableRoute || pr != expectedPR {
			t.Fatalf("close routed to %+v for draft %+v, want %+v", repo, pr, expectedPR)
		}
		if cancelClose != nil {
			cancelClose()
			return lostResponse
		}
		host.pr.State = forge.MRStateClosed
		host.readErrors = 3
		return lostResponse
	}
	host.expected = &expectedPR
	host.labelRoute = createRoute
	if scenario == publicationRefusalCase {
		git.uploadErrors.Store(1)
		git.discoveryErrors.Store(1)
	}
	host.beforeList = func(attempt int) error {
		if attempt == 1 && scenario == publicationRefusalCase {
			return errors.New("fixture list unavailable")
		}
		if scenario == publicationMovedBeforeDraftCase {
			git.tip.Store(foreign)
		}
		if scenario == publicationMovedTargetCase {
			git.targetTip.Store(foreign)
		}
		return nil
	}
	runtime.credential = func(conn store.ForgeConnection) (forge.CodeHost, string, error) {
		if conn.ID != intent.ConnectionID {
			t.Fatalf("credential lookup for %s, want %s", conn.ID, intent.ConnectionID)
		}
		return host, "fixture", nil
	}
	advance := func(row store.EvalPublication, stage string, verified bool) store.EvalPublication {
		t.Helper()
		next, send, err := runtime.advance(ctx, row, false)
		if err != nil || send || next.ID != intent.ID || next.Generation <= row.Generation ||
			next.AuthorityRevokedAt.Valid || next.Stage != stage || next.CleanupVerified != verified {
			t.Fatalf("advance %s to %s: %+v, send=%v, err=%v", row.Stage, stage, next, send, err)
		}
		if stage == pubReleased && next.Slot.Valid || stage != pubReleased && next.Slot != intent.Slot {
			t.Fatalf("%s slot = %+v, original %+v", stage, next.Slot, intent.Slot)
		}
		return next
	}
	assertDraft := func(row store.EvalPublication) {
		t.Helper()
		if !row.PrID.Valid || row.PrID.Int64 != expectedPR.ID || !row.PrNumber.Valid ||
			row.PrNumber.Int64 != expectedPR.IID || !row.PrNodeID.Valid || row.PrNodeID.String != expectedPR.NodeID ||
			row.SourceRef != expectedPR.SourceRef || row.TargetRef != expectedPR.TargetRef || row.NeutralSha != expectedPR.HeadSHA {
			t.Fatalf("persisted draft identity: %+v", row)
		}
	}

	// process commits draft_pending and uses the resulting generation to send.
	if err := runtime.process(ctx, intent); err != nil {
		t.Fatal(err)
	}
	row := load()
	if scenario == publicationMovedTargetCase {
		if row.Stage != pubCleanup || row.Reason.String != "draft_target_changed" || host.creates != 0 ||
			row.PrID.Valid || git.tip.Load() != intent.NeutralSha || git.deletes.Load() != 0 || row.Slot != intent.Slot {
			t.Fatalf("moved target did not skip draft creation and keep ref custody: %+v, creates=%d", row, host.creates)
		}
		verified := advance(row, pubCleanup, true)
		if err := runtime.process(ctx, verified); err != nil {
			t.Fatal(err)
		}
		released := load()
		if released.Stage != pubReleased || released.Slot.Valid || released.Reason.String != "draft_target_changed" ||
			host.creates != 0 || host.closed != 0 || git.deletes.Load() != 1 || git.tip.Load() != "" {
			t.Fatalf("moved target cleanup: %+v, creates=%d, closes=%d, deletes=%d", released, host.creates, host.closed, git.deletes.Load())
		}
		return
	}
	if scenario == publicationMovedBeforeDraftCase {
		if row.Stage != pubManual || row.Reason.String != "draft_ref_unverified" ||
			host.creates != 0 || host.closed != 0 || host.labelled != 0 ||
			git.tip.Load() != foreign || git.deletes.Load() != 0 || row.Slot != intent.Slot {
			t.Fatalf("moved source was not held before create: %+v, creates=%d", row, host.creates)
		}
		return
	}
	if host.creates != 1 || host.closed != 0 || row.Slot != intent.Slot || row.AuthorityRevokedAt.Valid {
		t.Fatalf("draft attempt: %+v, creates=%d closes=%d", row, host.creates, host.closed)
	}
	if scenario == publicationRefusalCase {
		if row.Stage != pubCleanup || row.Reason.String != "draft_unavailable" || row.PrID.Valid ||
			row.PrNumber.Valid || row.PrNodeID.Valid || host.lists != 3 || host.labelled != 0 {
			t.Fatalf("definitive refusal: %+v, source searches=%d", row, host.lists)
		}
	} else {
		if lostCreate {
			if row.Stage != pubDraftPending || row.PrID.Valid || host.labelled != 0 {
				t.Fatalf("lost create before readback: %+v", row)
			}
			if scenario == publicationRenamedRecoveryCase {
				routeChanged = true
			}
			host.readErrors = 3
			row = advance(row, pubDraftPending, false)
			if !row.NextAttemptAt.Time.After(time.Now()) || host.readErrors != 0 || host.creates != 1 {
				t.Fatalf("exhausted draft reads: %+v, reads remaining=%d, creates=%d", row, host.readErrors, host.creates)
			}
			row = advance(row, pubPublished, false)
			if row.PublishedBaseSha.Valid {
				t.Fatalf("lost create invented an acknowledged base: %+v", row.PublishedBaseSha)
			}
			changeRoute()
			routeChanged = true
		}
		assertDraft(row)
		expiry := createdAt.Add(time.Duration(intent.ReviewLifetimeSeconds) * time.Second)
		wantLabels := 1
		if scenario == publicationRenamedRecoveryCase {
			wantLabels = 0
		}
		if row.Stage != pubPublished || !row.ReviewExpiresAt.Valid || !row.ReviewExpiresAt.Time.Equal(expiry) ||
			!row.NextAttemptAt.Time.Equal(expiry) || !expiry.Before(time.Now()) || host.labelled != wantLabels {
			t.Fatalf("published draft expiry or label: %+v, labels=%d", row, host.labelled)
		}
		row = advance(row, pubCleanup, false)
	}

	if scenario == publicationRefusalCase {
		git.uploadErrors.Store(1)
	}
	if scenario != publicationRefusalCase {
		beginClose := func(row store.EvalPublication) store.EvalPublication {
			t.Helper()
			pending, send, err := runtime.advance(ctx, row, false)
			if err != nil || !send || pending.Reason.String != closePending+row.Reason.String || host.closed != 0 {
				t.Fatalf("commit close attempt: %+v, send=%v, closes=%d, err=%v", pending, send, host.closed, err)
			}
			return pending
		}
		priorReason := row.Reason.String
		pending := beginClose(row)
		if scenario == publicationLostResponsesCase {
			host.readErrors = 3
			retry, send, err := runtime.advance(ctx, pending, true)
			if err != nil || send || retry.Stage != pubCleanup || retry.Reason.String != priorReason ||
				!retry.NextAttemptAt.Time.After(time.Now()) || host.closed != 0 || host.readErrors != 0 {
				t.Fatalf("pre-close PR read exhaustion: %+v, send=%v, closes=%d, err=%v", retry, send, host.closed, err)
			}
			pending = beginClose(retry)
		}
		if scenario == publicationCloseRollbackCase {
			sendCtx, cancel := context.WithCancel(ctx)
			defer cancel()
			cancelClose = cancel
			if _, _, err := runtime.advance(sendCtx, pending, true); err == nil || host.closed != 1 {
				t.Fatalf("close must run before transaction failure: closes=%d, err=%v", host.closed, err)
			}
			persisted := load()
			if persisted.Generation != pending.Generation || persisted.Reason.String != pending.Reason.String {
				t.Fatalf("close attempt marker changed after rollback: %+v", persisted)
			}
			held := advance(persisted, pubManual, false)
			if held.Reason.String != "cleanup_close_unverified" || host.closed != 1 || git.deleteAttempts.Load() != 0 {
				t.Fatalf("ambiguous close replayed or lost custody: %+v, closes=%d, deletes=%d", held, host.closed, git.deleteAttempts.Load())
			}
			return
		}
		next, send, err := runtime.advance(ctx, pending, true)
		if err != nil || send || next.Stage != pubCleanup || next.Reason.String != pending.Reason.String ||
			next.CleanupVerified || !next.NextAttemptAt.Time.After(time.Now()) || host.closed != 1 || host.readErrors != 0 {
			t.Fatalf("exhausted post-close read: %+v, send=%v, closes=%d, err=%v", next, send, host.closed, err)
		}
		row = next
		if scenario == publicationCloseOutageCase {
			host.readErrors = 3
			held := advance(row, pubManual, false)
			if held.Reason.String != "cleanup_close_unverified" || host.closed != 1 || host.readErrors != 0 ||
				git.deleteAttempts.Load() != 0 {
				t.Fatalf("unresolved close did not enter manual custody: %+v, closes=%d, deletes=%d",
					held, host.closed, git.deleteAttempts.Load())
			}
			return
		}
	}
	verified := advance(row, pubCleanup, true)
	if git.deletes.Load() != 0 || git.tip.Load() != intent.NeutralSha || host.creates != 1 {
		t.Fatalf("ref changed before verified cleanup committed: tip=%v deletes=%d creates=%d",
			git.tip.Load(), git.deletes.Load(), host.creates)
	}
	if scenario == publicationRefusalCase {
		if host.closed != 0 || host.lists != 4 {
			t.Fatalf("cleanup after refusal: closes=%d source searches=%d", host.closed, host.lists)
		}
	} else {
		assertDraft(verified)
		if host.closed != 1 || host.pr.State != forge.MRStateClosed {
			t.Fatalf("close readback: closes=%d draft=%+v", host.closed, host.pr)
		}
	}
	if scenario == publicationMovedRefCase {
		foreign := strings.Repeat("9", 40)
		git.tip.Store(foreign)
		held := advance(verified, pubManual, true)
		assertDraft(held)
		if held.Stage != pubManual || !held.Slot.Valid || git.tip.Load() != foreign ||
			git.deletes.Load() != 0 || host.closed != 1 {
			t.Fatalf("moved ref custody: %+v, tip=%v deletes=%d closes=%d", held, git.tip.Load(), git.deletes.Load(), host.closed)
		}
		return
	}
	if scenario == publicationUnknownDeleteCase {
		git.unknownDelete.Store(true)
	}
	if scenario == publicationLostResponsesCase {
		pending, send, err := runtime.advance(ctx, verified, false)
		if err != nil || !send || pending.Reason.String != deletePending+verified.Reason.String {
			t.Fatalf("commit delete attempt: %+v, send=%v, err=%v", pending, send, err)
		}
		routeErrors = 3
		retry, send, err := runtime.advance(ctx, pending, true)
		if err != nil || send || retry.Stage != pubCleanup || retry.Reason.String != verified.Reason.String ||
			!retry.NextAttemptAt.Time.After(time.Now()) || git.deleteAttempts.Load() != 0 || routeErrors != 0 {
			t.Fatalf("pre-delete routing exhaustion: %+v, send=%v, deletes=%d, err=%v", retry, send, git.deleteAttempts.Load(), err)
		}
		verified = retry
	}
	if err := runtime.process(ctx, verified); err != nil {
		t.Fatal(err)
	}
	released := load()
	if scenario == publicationUnknownDeleteCase {
		if released.Stage != pubCleanup || git.deleteAttempts.Load() != 1 ||
			!released.NextAttemptAt.Time.After(time.Now()) {
			t.Fatalf("unresolved delete was not scheduled for readback: %+v, sends=%d", released, git.deleteAttempts.Load())
		}
		git.uploadErrors.Store(3)
		held := advance(released, pubManual, true)
		if held.Reason.String != "cleanup_delete_unverified" || git.deleteAttempts.Load() != 1 ||
			git.uploadErrors.Load() != 0 || git.tip.Load() != intent.NeutralSha {
			t.Fatalf("unresolved delete was replayed or lost custody: %+v, sends=%d", held, git.deleteAttempts.Load())
		}
		return
	}
	if released.Stage != pubReleased || released.Slot.Valid || !released.CleanupVerified {
		t.Fatalf("delete did not release verified custody: %+v", released)
	}
	wantReason := "draft_unavailable"
	if scenario != publicationRefusalCase {
		assertDraft(released)
		wantReason = "review_ended"
	}
	if released.Reason.String != wantReason ||
		git.deletes.Load() != 1 || git.tip.Load() != "" || host.creates != 1 {
		t.Fatalf("cleanup release: %+v, deletes=%d tip=%v creates=%d", released, git.deletes.Load(), git.tip.Load(), host.creates)
	}
}

type publicationGitFixture struct {
	url             string
	tip             atomic.Value // string, empty after deletion
	targetTip       atomic.Value // string
	deletes         atomic.Int32
	uploadErrors    atomic.Int32
	uploadReads     atomic.Int32
	discoveryErrors atomic.Int32
	deleteAttempts  atomic.Int32
	unknownDelete   atomic.Bool
}

func newPublicationGitFixture(t *testing.T, row store.EvalPublication, allowDelete bool) *publicationGitFixture {
	t.Helper()
	f := &publicationGitFixture{}
	f.tip.Store(row.NeutralSha)
	f.targetTip.Store(row.BaseSha)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		service := r.URL.Query().Get("service")
		enc := pktline.NewEncoder(w)
		if r.Method == http.MethodGet && r.URL.Path == "/info/refs" &&
			(service == "git-upload-pack" || allowDelete && service == "git-receive-pack") {
			if service == "git-upload-pack" {
				f.uploadReads.Add(1)
			}
			if service == "git-upload-pack" && f.uploadErrors.Load() > 0 && f.uploadErrors.Add(-1) >= 0 ||
				service == "git-receive-pack" && f.discoveryErrors.CompareAndSwap(1, 0) {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Header().Set("Content-Type", "application/x-"+service+"-advertisement")
			_ = enc.EncodeString("# service=" + service + "\n")
			_ = enc.Flush()
			_ = enc.EncodeString(f.targetTip.Load().(string) + " " + row.TargetRef + "\x00report-status delete-refs\n")
			if tip := f.tip.Load().(string); tip != "" {
				_ = enc.EncodeString(tip + " " + row.SourceRef + "\n")
			}
			_ = enc.Flush()
			return
		}
		if allowDelete && r.Method == http.MethodPost && r.URL.Path == "/git-receive-pack" {
			f.deleteAttempts.Add(1)
			if f.unknownDelete.Load() {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			scan := pktline.NewScanner(r.Body)
			want := row.NeutralSha + " " + strings.Repeat("0", 40) + " " + row.SourceRef
			if !scan.Scan() || strings.TrimSpace(strings.SplitN(string(scan.Bytes()), "\x00", 2)[0]) != want ||
				!f.tip.CompareAndSwap(row.NeutralSha, "") {
				t.Errorf("unexpected Git delete command %q, want %q", scan.Bytes(), want)
				w.WriteHeader(http.StatusConflict)
				return
			}
			f.deletes.Add(1)
			w.Header().Set("Content-Type", "application/x-git-receive-pack-result")
			_ = enc.EncodeString("unpack ok\n")
			_ = enc.EncodeString("ok " + row.SourceRef + "\n")
			_ = enc.Flush()
			return
		}
		t.Errorf("unexpected Git request %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}))
	t.Cleanup(server.Close)
	f.url = server.URL
	return f
}

func TestPublicationSkipsDraftWhenGuardedTargetMoves(t *testing.T) {
	guarded := strings.Repeat("a", 40)
	row := store.EvalPublication{
		BaseSha: guarded, GuardedTargetSha: pgconv.Text(guarded), NeutralSha: strings.Repeat("c", 40),
		SourceRef: "refs/heads/uzi/eval/" + uuid.NewString() + "/" + strings.Repeat("1", 32), TargetRef: "refs/heads/main",
	}
	git := newPublicationGitFixture(t, row, false)
	git.targetTip.Store(strings.Repeat("b", 40))
	host := &publicationForgeFixture{
		create: func(forge.DraftRepository, forge.DraftMergeRequestInput) (forge.DraftMergeRequest, error) {
			return forge.DraftMergeRequest{}, forge.ErrDraftRefused
		}}
	effect := publicationEffect{row: row, code: host, remote: pushbroker.ListRefsOptions{CloneURL: git.url}}
	if result := effect.createDraft(t.Context()); result.stage != pubCleanup || result.reason != "draft_target_changed" || host.creates != 0 {
		t.Fatalf("draft create after target moved: stage=%q reason=%q creates=%d", result.stage, result.reason, host.creates)
	}
}

func TestPublicationInitialBaseEvidence(t *testing.T) {
	id := uuid.New()
	ref := "refs/heads/uzi/eval/" + id.String() + "/" + strings.Repeat("a", 32)
	head, createBase, changedBase := strings.Repeat("b", 40), strings.Repeat("c", 40), strings.Repeat("d", 40)
	pr := forge.DraftMergeRequest{
		ID: 1, IID: 1, NodeID: "draft-node", CreatedAt: time.Now(),
		SourceRepositoryID: 42, TargetRepositoryID: 42, SourceRef: ref, TargetRef: "refs/heads/main",
		HeadSHA: head, BaseSHA: changedBase, PublicationID: id, Draft: true, State: forge.MRStateOpened,
	}
	row := store.EvalPublication{
		ID: id, ForgeProjectID: 42, SourceRef: ref, TargetRef: pr.TargetRef, NeutralSha: head, BaseSha: createBase,
	}
	git := newPublicationGitFixture(t, row, false)
	host := &publicationForgeFixture{pr: pr, url: git.url}
	effect := publicationEffect{row: row, code: host, remote: pushbroker.ListRefsOptions{CloneURL: git.url}}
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
	effect.row.PublishedBaseSha = pgconv.TextOrNull("")
	effect.row.GuardedTargetSha = pgconv.Text(createBase)
	result = effect.reconcileDraft(t.Context(), pr, true)
	if result.stage != pubCleanup || !result.baseDrift {
		t.Fatalf("create acknowledged an unguarded target: %+v", result)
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

func TestPublicationAdmissionJSONCompatibility(t *testing.T) {
	const legacy = `{"request_digest":"digest","requested_publication":"draft_pr","publication":{"mode":"draft_pr","policy_revision":3,"expected_checks":["unit"]}}`
	var admission storedAdmission
	if err := json.Unmarshal([]byte(legacy), &admission); err != nil {
		t.Fatal(err)
	}
	if admission.Publication == nil || admission.Publication.Mode != publishDraftPR ||
		admission.Publication.PolicyRevision != 3 || len(admission.Publication.ExpectedChecks) != 0 ||
		admission.RequestedPublication != publishDraftPR || admission.RequestDigest != "digest" {
		t.Fatalf("legacy admission: %+v, publication=%+v", admission, admission.Publication)
	}
	want := []ExpectedPublicationCheck{{AppID: 7, Name: "unit"}}
	admission.Publication.ExpectedChecks = want
	raw, err := json.Marshal(admission)
	if err != nil {
		t.Fatal(err)
	}

	// The M1 reader ignores the optional key it does not recognize.
	var old struct {
		RequestedPublication string `json:"requested_publication"`
		Publication          struct {
			Mode           string   `json:"mode"`
			PolicyRevision int64    `json:"policy_revision"`
			ExpectedChecks []string `json:"expected_checks"`
		} `json:"publication"`
	}
	if err := json.Unmarshal(raw, &old); err != nil {
		t.Fatal(err)
	}
	if old.RequestedPublication != publishDraftPR || old.Publication.Mode != publishDraftPR ||
		old.Publication.PolicyRevision != 3 || len(old.Publication.ExpectedChecks) != 0 {
		t.Fatalf("M1 reader: %+v", old)
	}

	var current storedAdmission
	if err := json.Unmarshal(raw, &current); err != nil || current.Publication == nil ||
		!slices.Equal(current.Publication.ExpectedChecks, want) {
		t.Fatalf("typed pairs lost on round trip: %s, %v", raw, err)
	}
	admission.Publication.ExpectedChecks = nil
	raw, err = json.Marshal(admission)
	if err != nil || strings.Contains(string(raw), "expected_check") {
		t.Fatalf("empty frozen checks were not omitted: %s, %v", raw, err)
	}
}

func TestConfigurePublicationPolicyRejectsInvalidChecks(t *testing.T) {
	// An invalid policy must be rejected before reaching storage.
	svc := &Service{}
	for _, tc := range []struct {
		name   string
		checks []ExpectedPublicationCheck
	}{
		{"app ID", []ExpectedPublicationCheck{{AppID: 0, Name: "test"}}},
		{"blank", []ExpectedPublicationCheck{{AppID: 1, Name: " "}}},
		{"newline", []ExpectedPublicationCheck{{AppID: 1, Name: "test\ncheck"}}},
		{"ANSI", []ExpectedPublicationCheck{{AppID: 1, Name: "test\x1b[2J"}}},
		{"bidi", []ExpectedPublicationCheck{{AppID: 1, Name: "test\u202e"}}},
		{"line separator", []ExpectedPublicationCheck{{AppID: 1, Name: "test\u2028check"}}},
		{"long Unicode name", []ExpectedPublicationCheck{{AppID: 1, Name: strings.Repeat("é", 128)}}},
		{"duplicate", []ExpectedPublicationCheck{{AppID: 1, Name: "test"}, {AppID: 1, Name: "test"}}},
		{"too many", make([]ExpectedPublicationCheck, 17)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := svc.ConfigurePublicationPolicy(t.Context(), uuid.New(), uuid.New(), 0, true, tc.checks); !errors.Is(err, ErrInvalidRequest) {
				t.Fatalf("error = %v, want ErrInvalidRequest", err)
			}
		})
	}
}

func TestPublicationReplicaRevocationBeforeSendLiveDB(t *testing.T) {
	for _, action := range []string{"cancel", "remove"} {
		t.Run(action, func(t *testing.T) {
			f := newPublicationCIFixture(t, time.Minute)
			ctx := t.Context()
			peer, err := store.OpenPool(ctx, os.Getenv("UZI_TEST_DATABASE_URL"))
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(peer.Close)
			peerService := New(peer, nil, nil)
			replica := publicationRuntime{Service: peerService, credential: func(store.ForgeConnection) (forge.CodeHost, string, error) {
				t.Fatal("stale replica reached forge credentials")
				return nil, "", nil
			}}
			f.exec(t, `UPDATE evals SET status='grading' WHERE id=$1`, f.evalID)
			f.exec(t, `UPDATE eval_publications SET stage='ref_created' WHERE id=$1`, f.draft.ID)
			pending, send, err := f.runtime.advance(ctx, f.currentDraft(t), false)
			if err != nil || !send || pending.Stage != pubDraftPending {
				t.Fatalf("commit draft pending: %+v, send=%v, err=%v", pending, send, err)
			}
			if action == "cancel" {
				if _, err := peerService.Cancel(ctx, pending.OwnerUserID, pending.EvalID); err != nil {
					t.Fatal(err)
				}
			} else {
				// Execute the storage seam used by repository removal under its
				// owner fence. Disable and remove before the sender reacquires it.
				f.exec(t, `UPDATE runs SET status='completed', finished_at=now() WHERE id=$1`, f.runID)
				tx, err := peer.Begin(ctx)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = tx.Rollback(ctx) }()
				q := store.New(tx)
				if err := q.LockEvalOwner(ctx, pending.OwnerUserID); err != nil {
					t.Fatal(err)
				}
				if _, err := tx.Exec(ctx, `UPDATE repos SET enabled=false WHERE id=$1`, pending.RepoID); err != nil {
					t.Fatal(err)
				}
				if n, err := q.DeleteRepoForUser(ctx, store.DeleteRepoForUserParams{ID: pending.RepoID, UserID: pending.OwnerUserID}); err != nil || n != 1 {
					t.Fatalf("remove repo: rows=%d, err=%v", n, err)
				}
				if err := tx.Commit(ctx); err != nil {
					t.Fatal(err)
				}
			}
			stale, send, err := replica.advance(ctx, pending, true)
			if err != nil || send || stale.ID != uuid.Nil {
				t.Fatalf("stale generation crossed the fence: %+v, send=%v, err=%v", stale, send, err)
			}
			rows, err := f.q.ListEvalPublicationsForOwner(ctx, store.ListEvalPublicationsForOwnerParams{
				EvalID: pending.EvalID, OwnerUserID: pending.OwnerUserID,
			})
			if err != nil || len(rows) != 1 {
				t.Fatalf("read preserved custody: %d rows, err=%v", len(rows), err)
			}
			revoked := rows[0]
			if !revoked.AuthorityRevokedAt.Valid || revoked.Generation <= pending.Generation ||
				revoked.Stage != pubDraftPending || revoked.Slot != pending.Slot {
				t.Fatalf("revocation did not preserve fenced custody: %+v", revoked)
			}
		})
	}
}

func TestPublicationDraftCreateRetryAndAcknowledgement(t *testing.T) {
	transient := errors.New("fixture transport unavailable")
	for _, tc := range []struct {
		name, stage, reason string
		createErr           error
		ack                 bool
	}{
		{"pre-send", pubRefCreated, "draft_route_retry", errors.Join(forge.ErrDraftPreSend, transient), false},
		{"definitive pre-send", pubCleanup, "draft_unavailable", errors.Join(forge.ErrDraftPreSend, forge.ErrDraftEvidence), false},
		{"ambiguous", pubDraftPending, "draft_create_unacknowledged", transient, false},
		{"acknowledged with a read error", pubDraftPending, "draft_create_unacknowledged", transient, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			effect, host := newPublicationDraftEffect(t)
			pr := host.pr
			host.pr = forge.DraftMergeRequest{}
			host.create = func(forge.DraftRepository, forge.DraftMergeRequestInput) (forge.DraftMergeRequest, error) {
				if tc.ack {
					return pr, tc.createErr
				}
				return forge.DraftMergeRequest{}, tc.createErr
			}
			result := effect.createDraft(t.Context())
			if result.stage != tc.stage || result.reason != tc.reason || host.creates != 1 {
				t.Fatalf("create outcome=%+v, attempts=%d", result, host.creates)
			}
			if !tc.ack {
				if result.pr.ID != 0 || result.base != "" {
					t.Fatalf("unacknowledged create acquired evidence: %+v", result)
				}
				if tc.stage == pubDraftPending {
					result = effect.reconcileDraft(t.Context(), forge.DraftMergeRequest{}, false)
					if result.stage != pubManual || result.reason != tc.reason || host.creates != 1 {
						t.Fatalf("ambiguous create reconciliation=%+v, attempts=%d", result, host.creates)
					}
				}
				return
			}
			if result.pr != pr || result.base != pr.BaseSHA {
				t.Fatalf("pending create lost its acknowledged identity or base: %+v", result)
			}
			effect.row.PrID = positiveID(result.pr.ID)
			effect.row.PrNumber = positiveID(result.pr.IID)
			effect.row.PrNodeID = pgconv.Text(result.pr.NodeID)
			effect.row.PublishedBaseSha = pgconv.Text(result.base)
			host.pr = pr
			host.pr.NodeID = "replacement"
			result = effect.reconcileDraft(t.Context(), forge.DraftMergeRequest{}, false)
			if result.stage != pubManual || result.reason != "draft_ack_conflict" || host.creates != 1 || host.labelled != 0 {
				t.Fatalf("reconciliation accepted a replacement draft: %+v, attempts=%d, labels=%d", result, host.creates, host.labelled)
			}
		})
	}
}

func TestPublicationDraftClosePreSendAmbiguousAndConflict(t *testing.T) {
	transient := errors.New("fixture transport unavailable")
	for _, tc := range []struct {
		name, stage, reason string
		closeErr            error
	}{
		{"pre-send", pubCleanup, "review_ended", errors.Join(forge.ErrDraftPreSend, transient)},
		{"ambiguous", pubCleanup, closePending + "review_ended", transient},
		{"conflicting evidence", pubManual, "cleanup_draft_changed", errors.Join(forge.ErrDraftEvidence, forge.ErrDraftEvidenceConflict)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			effect, host := newPublicationDraftEffect(t)
			effect.row.Stage = pubCleanup
			effect.row.Reason = pgconv.Text(closePending + "review_ended")
			effect.row.PrID = positiveID(host.pr.ID)
			effect.row.PrNumber = positiveID(host.pr.IID)
			effect.row.PrNodeID = pgconv.Text(host.pr.NodeID)
			host.close = func(forge.DraftRepository, forge.DraftMergeRequest) error { return tc.closeErr }
			result := effect.cleanup(t.Context(), true)
			if result.stage != tc.stage || result.reason != tc.reason || result.cleanupVerified || host.closed != 1 {
				t.Fatalf("close outcome=%+v, attempts=%d", result, host.closed)
			}
			if tc.name == "ambiguous" {
				result = effect.cleanup(t.Context(), false)
				if result.stage != pubManual || result.reason != "cleanup_close_unverified" || host.closed != 1 {
					t.Fatalf("ambiguous close reconciliation=%+v, attempts=%d", result, host.closed)
				}
			}
		})
	}
}

func newPublicationDraftEffect(t *testing.T) (publicationEffect, *publicationForgeFixture) {
	t.Helper()
	id := uuid.New()
	base := strings.Repeat("b", 40)
	row := store.EvalPublication{
		ID: id, ForgeProjectID: 42, Stage: pubDraftPending,
		BaseSha: base, GuardedTargetSha: pgconv.Text(base), NeutralSha: strings.Repeat("a", 40),
		SourceRef: "refs/heads/uzi/eval/" + id.String() + "/" + strings.Repeat("1", 32),
		TargetRef: "refs/heads/main",
	}
	git := newPublicationGitFixture(t, row, false)
	host := &publicationForgeFixture{url: git.url, pr: forge.DraftMergeRequest{
		ID: 101, IID: 7, NodeID: "draft-node", CreatedAt: time.Now(),
		SourceRepositoryID: row.ForgeProjectID, TargetRepositoryID: row.ForgeProjectID,
		SourceRef: row.SourceRef, TargetRef: row.TargetRef, HeadSHA: row.NeutralSha, BaseSHA: row.BaseSha,
		PublicationID: row.ID, Draft: true, State: forge.MRStateOpened,
	}}
	return publicationEffect{
		row: row, code: host, repo: forge.DraftRepository{ID: row.ForgeProjectID, Visibility: forge.RepositoryPrivate},
		remote: pushbroker.ListRefsOptions{CloneURL: git.url},
	}, host
}

func TestPublicationDraftManualReadbackKeepsAcknowledgement(t *testing.T) {
	effect, host := newPublicationDraftEffect(t)
	ack := host.pr
	ack.BaseSHA = strings.Repeat("c", 40)
	host.pr = forge.DraftMergeRequest{}
	host.create = func(forge.DraftRepository, forge.DraftMergeRequestInput) (forge.DraftMergeRequest, error) {
		return ack, nil
	}
	host.beforeList = func(attempt int) error {
		if attempt > 1 {
			return forge.ErrDraftEvidence
		}
		return nil
	}
	result := effect.createDraft(t.Context())
	if result.stage != pubManual || result.pr != ack || result.base != ack.BaseSHA || !result.baseDrift || host.labelled != 0 {
		t.Fatalf("manual readback lost custody identity or labelled a draft: %+v, labels=%d", result, host.labelled)
	}
}

func TestPublicationContradictoryDraftAcknowledgementCannotAdoptAnother(t *testing.T) {
	effect, host := newPublicationDraftEffect(t)
	replacement := host.pr
	host.pr = forge.DraftMergeRequest{}
	host.create = func(forge.DraftRepository, forge.DraftMergeRequestInput) (forge.DraftMergeRequest, error) {
		host.pr = replacement
		conflict := replacement
		conflict.SourceRepositoryID++
		return conflict, errors.Join(forge.ErrDraftEvidence, forge.ErrDraftEvidenceConflict)
	}
	result := effect.createDraft(t.Context())
	if result.stage != pubManual || result.reason != "draft_ack_conflict" || result.pr.ID != 0 || host.labelled != 0 {
		t.Fatalf("contradictory acknowledgement adopted another draft: %+v, labels=%d", result, host.labelled)
	}
}

func TestPublicationDraftRetryRechecksBothTips(t *testing.T) {
	for _, moveSource := range []bool{false, true} {
		name := "guarded target moved"
		want := pubCleanup
		if moveSource {
			name, want = "source moved", pubManual
		}
		t.Run(name, func(t *testing.T) {
			effect, host := newPublicationDraftEffect(t)
			git := newPublicationGitFixture(t, effect.row, false)
			host.pr = forge.DraftMergeRequest{}
			host.url, effect.remote.CloneURL = git.url, git.url
			host.create = func(forge.DraftRepository, forge.DraftMergeRequestInput) (forge.DraftMergeRequest, error) {
				return forge.DraftMergeRequest{}, errors.Join(forge.ErrDraftPreSend, errors.New("fixture route unavailable"))
			}
			if first := effect.createDraft(t.Context()); first.stage != pubRefCreated || host.creates != 1 {
				t.Fatalf("pre-send failure did not return to ref_created: %+v, creates=%d", first, host.creates)
			}
			if moveSource {
				git.tip.Store(strings.Repeat("c", 40))
			} else {
				git.targetTip.Store(strings.Repeat("c", 40))
			}
			if next := effect.createDraft(t.Context()); next.stage != want || host.creates != 1 {
				t.Fatalf("a changed tip did not prevent the next attempt: %+v, creates=%d", next, host.creates)
			}
		})
	}
}

func TestPublicationReconcileDraftRecordsPostSendRefFailure(t *testing.T) {
	effect, host := newPublicationDraftEffect(t)
	git := newPublicationGitFixture(t, effect.row, false)
	git.tip.Store("")
	effect.remote.CloneURL = git.url
	host.pr.State = forge.MRStateClosed
	result := effect.reconcileDraft(t.Context(), forge.DraftMergeRequest{}, false)
	if result.stage != pubManual || result.reason != "draft_create_ref_unverified" || host.creates != 0 {
		t.Fatalf("post-send readback lost its provenance: %+v, creates=%d", result, host.creates)
	}
}

func TestPublicationDraftDriftWithoutCreateBaseline(t *testing.T) {
	for _, driftAt := range []string{"listing", "detail", "both"} {
		t.Run(driftAt, func(t *testing.T) {
			effect, host := newPublicationDraftEffect(t)
			listed := host.pr
			if driftAt != "detail" {
				listed.BaseSHA = strings.Repeat("c", 40)
			}
			if driftAt != "listing" {
				host.pr.BaseSHA = strings.Repeat("d", 40)
			}
			host.listedPR = &listed
			got := effect.reconcileDraft(t.Context(), forge.DraftMergeRequest{}, false)
			if got.stage != pubPublished || !got.baseDrift || got.base != "" {
				t.Fatalf("reconciled draft should retain drift without inventing a baseline: %+v", got)
			}
		})
	}
}

func TestPublicationCleanupRechecksAbsentRefAfterDraftListing(t *testing.T) {
	for _, tc := range []struct {
		name, tip, stage       string
		pending, invalidatesCI bool
	}{
		{name: "still absent", stage: pubReleased},
		{name: "owned ref restored", tip: strings.Repeat("a", 40), stage: pubCleanup, pending: true},
		{name: "foreign ref restored", tip: strings.Repeat("c", 40), stage: pubManual, invalidatesCI: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			effect, host := newPublicationDraftEffect(t)
			effect.row.Stage = pubCleanup
			effect.row.CleanupVerified = true
			git := newPublicationGitFixture(t, effect.row, false)
			git.tip.Store("")
			host.url, effect.remote.CloneURL = git.url, git.url
			host.pr = forge.DraftMergeRequest{}
			host.beforeList = func(int) error {
				git.tip.Store(tc.tip)
				return nil
			}
			got := effect.cleanup(t.Context(), false)
			if got.stage != tc.stage || got.send != tc.pending || got.invalidateCI != tc.invalidatesCI ||
				host.lists != 1 || git.deletes.Load() != 0 {
				t.Fatalf("cleanup after ref readback: %+v, lists=%d deletes=%d", got, host.lists, git.deletes.Load())
			}
		})
	}
}
