package evalsvc

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

type sourceFixture struct {
	forge.IssueTracker
	forge.CodeHost
	issue     forge.Issue
	issueErr  error
	base      string
	baseErr   error
	draftRepo forge.DraftRepository
	draftErr  error
}

func (f *sourceFixture) IssueTrackerForRepo(context.Context, uuid.UUID, uuid.UUID) (forge.IssueTracker, error) {
	return f, nil
}

func (f *sourceFixture) CodeHostForRepo(context.Context, uuid.UUID, uuid.UUID) (forge.CodeHost, error) {
	return f, nil
}

func (f *sourceFixture) GetIssue(context.Context, int64, int64) (forge.Issue, error) {
	return f.issue, f.issueErr
}

func (f *sourceFixture) LookupDefaultBranchHead(_ context.Context, projectID int64) (string, error) {
	if projectID != 7 && projectID != 42 {
		return "", fmt.Errorf("unexpected project ID %d", projectID)
	}
	return f.base, f.baseErr
}

func (f *sourceFixture) ResolveDraftRepository(context.Context, int64) (forge.DraftRepository, error) {
	return f.draftRepo, f.draftErr
}

type commitFixture struct {
	forge.CodeHost
	sha string
	err error
}

func (f commitFixture) LookupCommit(context.Context, int64, string) (string, error) {
	return f.sha, f.err
}

func TestSourceAdmission(t *testing.T) {
	ctx := t.Context()
	base := strings.Repeat("a", 40)
	f := &sourceFixture{base: base, issue: forge.Issue{IID: 8, State: "opened", Description: "body"}}
	svc := New(nil, f, nil)
	req := CreateRequest{IssueIID: 8}
	row := store.GetRepoForUserRow{ForgeProjectID: 7}
	issue, sha, err := svc.freezeSource(ctx, uuid.New(), row, req)
	if err != nil || sha != base || issue.Description != "body" {
		t.Fatalf("freeze source = %q, %q, %v", issue.Description, sha, err)
	}
	f.issue.Description = strings.Repeat("x", 256*1024+1)
	if _, _, err := svc.freezeSource(ctx, uuid.New(), row, req); !errors.Is(err, ErrIssueTooLarge) {
		t.Fatalf("oversized issue: %v", err)
	}
	f.issue = forge.Issue{IID: 8, State: "closed"}
	if _, _, err := svc.freezeSource(ctx, uuid.New(), row, req); !errors.Is(err, ErrIssueNotOpen) {
		t.Fatalf("closed issue: %v", err)
	}
	f.issueErr = &forge.IssueNotFoundError{Err: errors.New("missing issue")}
	if _, _, err := svc.freezeSource(ctx, uuid.New(), row, req); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing issue: %v", err)
	}

	identityErr := errors.New("repository identity changed")
	f.issue, f.issueErr, f.baseErr = forge.Issue{IID: 8, State: "opened"}, nil, identityErr
	if _, sha, err := svc.freezeSource(ctx, uuid.New(), row, req); sha != "" || !errors.Is(err, identityErr) {
		t.Fatalf("unverified default branch: %q, %v", sha, err)
	}
	if sha, err := resolveBase(ctx, commitFixture{}, 7, ""); sha != "" || !errors.Is(err, ErrBaseLookupUnavailable) {
		t.Fatalf("default branch without identity lookup: %q, %v", sha, err)
	}
	f.baseErr = forge.ErrRefNotFound
	if _, sha, err := svc.freezeSource(ctx, uuid.New(), row, req); sha != "" || !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing default branch: %q, %v", sha, err)
	}

	for _, tc := range []struct {
		name string
		code forge.CodeHost
		want error
	}{
		{name: "no capability", code: f, want: ErrBaseLookupUnavailable},
		{name: "verified", code: commitFixture{sha: base}},
		{name: "wrong commit", code: commitFixture{sha: strings.Repeat("b", 40)}, want: ErrBaseLookupUnavailable},
		{name: "missing commit", code: commitFixture{err: forge.ErrCommitNotFound}, want: ErrNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveBase(ctx, tc.code, 7, base)
			if !errors.Is(err, tc.want) || (err == nil && got != base) {
				t.Fatalf("resolveBase = %q, %v, want %v", got, err, tc.want)
			}
		})
	}
}

// A miss at the optimistic lookup models a legacy insert becoming visible
// just before Create takes the owner lock and searches again.
type firstEvalLookupMiss struct {
	DB
}

func (db firstEvalLookupMiss) QueryRow(context.Context, string, ...any) pgx.Row {
	return evalLookupMiss{}
}

type evalLookupMiss struct{}

func (evalLookupMiss) Scan(...any) error { return pgx.ErrNoRows }

// assertFrozenFields checks, non-fatally, that the marshaled view carries the eval's frozen
// repo_id and issue_iid under their wire keys. It reads the raw JSON so it needs no typed
// field for them.
func assertFrozenFields(t *testing.T, label string, view View, repo uuid.UUID, iid int64) {
	t.Helper()
	raw, err := json.Marshal(view)
	if err != nil {
		t.Errorf("frozen-fields[%s]: marshal view: %v", label, err)
		return
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Errorf("frozen-fields[%s]: view is not a JSON object: %v", label, err)
		return
	}
	if got, want := string(fields["repo_id"]), fmt.Sprintf("%q", repo.String()); got != want {
		t.Errorf("frozen-fields[%s]: repo_id = %s, want %s", label, got, want)
	}
	if got, want := string(fields["issue_iid"]), fmt.Sprint(iid); got != want {
		t.Errorf("frozen-fields[%s]: issue_iid = %s, want %s", label, got, want)
	}
}

func TestDraftConfirmAndReadPatchLiveDB(t *testing.T) {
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
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatal(err)
		}
	}
	owner, conn, repo, other := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	exec(`INSERT INTO users (id, email, password_hash) VALUES ($1,$2,'x'),($3,$4,'x')`,
		owner, owner.String()+"@eval.test", other, other.String()+"@eval.test")
	exec(`INSERT INTO forge_connections
		(id, user_id, forge_type, base_url, bot_username, bot_forge_user_id, token_ciphertext)
		VALUES ($1,$2,'gitlab','https://forge.test','bot',1,$3)`, conn, owner, []byte{1})
	exec(`INSERT INTO repos (id, connection_id, forge_project_id, path_with_namespace, web_url, default_branch, enabled)
		VALUES ($1,$2,42,'g/eval','https://forge.test/g/eval','main',true)`, repo, conn)

	src := &sourceFixture{base: strings.Repeat("a", 40), issue: forge.Issue{IID: 9, State: "opened", Title: "before", Description: "frozen body"}}
	svc := New(pool, src, workersvc.New(store.New(pool), nil, workersvc.Params{}))
	threshold := 1.25
	req := CreateRequest{RepoID: repo, IssueIID: 9, IdempotencyKey: "retry", SpendThresholdUSD: &threshold, Publish: "draft-pr",
		Candidates: []Candidate{{Label: "a", Harness: "claude", Model: "sonnet", Effort: "medium", Trials: 1}, {Label: "b", Harness: "claude", Model: "sonnet", Effort: "medium", Trials: 1}}}
	legacy := req
	legacy.Publish = ""
	legacyJSON := fmt.Sprintf(`{"repo_id":%q,"issue_iid":9,"idempotency_key":"retry","spend_threshold_usd":1.25,"candidates":[{"label":"a","harness":"claude","model":"sonnet","effort":"medium","trials":1},{"label":"b","harness":"claude","model":"sonnet","effort":"medium","trials":1}]}`, repo.String())
	legacyID := uuid.New()
	exec(`INSERT INTO evals (id, owner_user_id, repo_id, idempotency_key, issue_iid, issue_title,
		issue_body, issue_digest, base_sha, max_trials, trial_settings, admission_summary, status, confirmed_at, finished_at)
		VALUES ($1,$2,$3,'retry',9,'issue','',$4,$5,2,'{"version":1}',jsonb_build_object('request_digest', $4::text),'completed',now(),now())`,
		legacyID, owner, repo, fmt.Sprintf("%x", sha256.Sum256([]byte(legacyJSON))), src.base)
	for _, db := range []DB{pool, firstEvalLookupMiss{DB: pool}} {
		replaySvc := New(db, nil, nil)
		view, err := replaySvc.Create(ctx, owner, legacy)
		if err != nil || view.ID != legacyID || view.AdmissionSummary.Grading != nil {
			t.Fatalf("legacy replay via %T = %+v, %v", db, view, err)
		}
	}
	legacy.IdempotencyKey = "missing-reviewer"
	if _, err := New(pool, nil, nil).Create(ctx, owner, legacy); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("new request without lead reviewer: %v", err)
	}

	req.IdempotencyKey = "graded"
	req.LeadReviewer = &ReviewerRequest{Harness: "claude", Model: "opus"}
	if _, err := svc.Create(ctx, other, req); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign create: %v", err)
	}
	if _, err := svc.Create(ctx, owner, req); !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatalf("create with no owner credential: %v", err)
	}
	secretID := uuid.New()
	exec(`INSERT INTO user_secrets (id, user_id, kind, label, ciphertext, sealed_with, is_default)
		VALUES ($1,$2,'anthropic_token','eval credential',$3,'master',true)`, secretID, owner, []byte{1})
	unavailable := req
	unavailable.LeadReviewer = &ReviewerRequest{Harness: "codex", Model: "gpt-6.2-sol"}
	if _, err := svc.Create(ctx, owner, unavailable); !errors.Is(err, ErrCredentialUnavailable) {
		t.Fatalf("create with unusable reviewer credential: %v", err)
	}
	draft, err := svc.Create(ctx, owner, req)
	if err != nil || draft.Status != "draft" || draft.Revision != 1 || draft.TrialID != nil ||
		draft.AdmissionSummary.BaseSHA != src.base || draft.AdmissionSummary.HasRepoEnv ||
		draft.AdmissionSummary.Publication == nil || draft.AdmissionSummary.Publication.Mode != "local" ||
		draft.AdmissionSummary.Publication.Reason != "draft_unsupported" {
		t.Fatalf("draft = %+v, %v", draft, err)
	}
	assertFrozenFields(t, "create", draft, repo, 9)
	consent := draft.AdmissionSummary.Grading
	if consent == nil || consent.MaxRuns != 2 || consent.MaxPairwiseRuns != 2 || consent.Endpoint != "https://api.anthropic.com" ||
		consent.RubricVersion != 1 || consent.LeadReviewer.Model != "opus" || consent.LeadReviewer.Effort != "high" {
		t.Fatalf("grading consent = %+v", consent)
	}
	var frozenID uuid.UUID
	var rubricVersion int
	var admission []byte
	if err := pool.QueryRow(ctx, `SELECT grade_config->>'vendor_secret_id', (grade_config->>'rubric_version')::integer, admission_summary
		FROM evals WHERE id=$1`, draft.ID).Scan(&frozenID, &rubricVersion, &admission); err != nil ||
		frozenID != secretID || rubricVersion != 1 || bytes.Contains(admission, []byte(secretID.String())) {
		t.Fatalf("frozen grade config = %v, %d, %v, admission = %s", frozenID, rubricVersion, err, admission)
	}
	if _, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, false, false); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("confirm without grading consent: %v", err)
	}
	if _, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, true, false); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("confirm without pairwise consent: %v", err)
	}
	if _, err := store.New(pool).ConfirmEval(ctx, store.ConfirmEvalParams{ID: draft.ID, OwnerUserID: owner, Revision: draft.Revision}); err == nil {
		t.Fatal("pre-pairwise confirm query accepted a pairwise draft")
	}
	var count int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE user_id=$1`, owner).Scan(&count); err != nil || count != 0 {
		t.Fatalf("draft runs = %d, %v", count, err)
	}
	if _, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision+1, true, false); !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("wrong revision: %v", err)
	}
	if _, err := svc.Confirm(ctx, other, draft.ID, draft.Revision, true, false, true); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign confirm: %v", err)
	}
	if _, err := svc.Get(ctx, other, draft.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign get: %v", err)
	}
	varID := uuid.New()
	exec(`INSERT INTO run_env_vars (var_id,user_id,repo_id,name,secret,ciphertext,sealed_with,value_bytes,rev)
		VALUES ($1,$2,$3,'EXAMPLE',true,$4,'master_aad',1,1)`, varID, owner, repo, []byte{1})
	if _, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, true, false, true); !errors.Is(err, ErrAdmissionChanged) {
		t.Fatalf("confirm after env became effective: %v", err)
	}
	envReq := req
	envReq.IdempotencyKey = "with-env"
	withEnv, err := svc.Create(ctx, owner, envReq)
	if err != nil || !withEnv.AdmissionSummary.HasRepoEnv {
		t.Fatalf("draft env disclosure = %+v, %v", withEnv, err)
	}
	third := req
	third.IdempotencyKey = "third"
	if _, err := svc.Create(ctx, owner, third); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("create over owner cap: %v", err)
	}
	exec(`UPDATE run_env_vars SET disabled_at=now() WHERE var_id=$1`, varID)
	src.issue.Title, src.issue.Description, src.base = "after", "changed", strings.Repeat("b", 40)
	src.issueErr = errors.New("forge offline")
	replayed, err := svc.Create(ctx, owner, req)
	if err != nil || replayed.ID != draft.ID || replayed.AdmissionSummary.BaseSHA != draft.AdmissionSummary.BaseSHA {
		t.Fatalf("create replay = %+v, %v", replayed, err)
	}
	assertFrozenFields(t, "replay", replayed, repo, 9)
	changed := req
	changed.LeadReviewer = &ReviewerRequest{Harness: "claude", Model: "sonnet"}
	if _, err := svc.Create(ctx, owner, changed); !errors.Is(err, ErrIdempotencyConflict) {
		t.Fatalf("changed request replay: %v", err)
	}
	// Confirm rechecks the issue on the forge: a forge error or an issue closed after the
	// draft was created refuses confirmation and admits nothing.
	if _, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, true, false, true); err == nil {
		t.Fatal("confirm with the forge offline succeeded")
	}
	src.issueErr, src.issue.State = nil, "closed"
	if _, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, true, false, true); !errors.Is(err, ErrIssueNotOpen) {
		t.Fatalf("confirm after the issue closed: %v", err)
	}
	still, err := svc.Get(ctx, owner, draft.ID)
	if err != nil || still.Status != "draft" || still.Revision != draft.Revision {
		t.Fatalf("draft after refused confirm = %+v, %v", still, err)
	}
	for _, trial := range still.Trials {
		if trial.RunID != nil {
			t.Fatalf("refused confirm admitted trial %+v", trial)
		}
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE user_id=$1`, owner).Scan(&count); err != nil || count != 0 {
		t.Fatalf("runs after refused confirm = %d, %v", count, err)
	}
	src.issue.State = "opened"
	running, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, true, false, true)
	if err != nil || running.Status != "running" || len(running.Trials) != 2 {
		t.Fatalf("confirm = %+v, %v", running, err)
	}
	assertFrozenFields(t, "draft-confirm", running, repo, 9)
	// A confirmed eval keeps returning its result even after the issue closes.
	src.issue.State = "closed"
	again, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, true, false, true)
	if err != nil || len(again.Trials) != 2 || again.Trials[0].ID != running.Trials[0].ID {
		t.Fatalf("confirm retry = %+v, %v", again, err)
	}
	var title, body, base string
	var issueLess, restricted bool
	err = pool.QueryRow(ctx, `SELECT r.issue_title, r.issue_description, t.base_sha, r.issue_iid IS NULL,
		r.report_only AND r.auto_approve AND r.kind = 'eval_trial'
		FROM runs r JOIN eval_trials t ON t.run_id=r.id WHERE t.id=$1`, running.Trials[0].ID).
		Scan(&title, &body, &base, &issueLess, &restricted)
	if err != nil || title != "before" || body != "frozen body" || base != draft.AdmissionSummary.BaseSHA || !issueLess || !restricted {
		t.Fatalf("trial run = %q, %q, %q, %t, %t, %v", title, body, base, issueLess, restricted, err)
	}
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE user_id=$1`, owner).Scan(&count); err != nil || count != 1 {
		t.Fatalf("confirmed runs = %d, %v", count, err)
	}

	trialID := running.Trials[0].ID
	if _, err := svc.Patch(ctx, owner, draft.ID, trialID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("patch before freeze: %v", err)
	}
	patch := []byte("frozen patch\n")
	digest := fmt.Sprintf("%x", sha256.Sum256(patch))
	exec(`UPDATE eval_trials SET status='completed', finished_at=now(), artifact_receipt_id=$2,
		artifact_claim_generation=1, artifact_digest=$3, patch_sha256=$3, patch=$4, patch_size=$5,
		artifact_worker_id=$6 WHERE id=$1`,
		trialID, uuid.New(), digest, patch, len(patch), uuid.New())
	if got, err := svc.Patch(ctx, owner, draft.ID, trialID); err != nil || !bytes.Equal(got, patch) {
		t.Fatalf("patch = %q, %v", got, err)
	}
	if _, err := svc.Patch(ctx, other, draft.ID, trialID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("foreign patch: %v", err)
	}
	if _, err := svc.Patch(ctx, owner, uuid.New(), trialID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("patch with unrelated eval ID: %v", err)
	}
}
