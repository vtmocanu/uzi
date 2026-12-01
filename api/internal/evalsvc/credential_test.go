package evalsvc

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/pgconv"
	"github.com/vtmocanu/uzi/api/internal/store"
	"github.com/vtmocanu/uzi/api/internal/workersvc"
)

type evalProviderResolver struct {
	*workersvc.Service
	allowed string
}

func (r *evalProviderResolver) EvalProviderBaseURLAllowed(baseURL string) bool {
	return baseURL == r.allowed
}

func TestProviderDraftBindingLiveDB(t *testing.T) {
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
	q := store.New(pool)
	for _, tc := range []struct {
		name, engine, protocol, modelMap string
		shared                           bool
	}{
		{name: "personal selected Claude", engine: "claude", protocol: "anthropic_messages", modelMap: `{"haiku":{"model":"gateway-haiku"},"sonnet":{"model":"gateway-sonnet"}}`},
		{name: "shared explicit Codex", engine: "codex", protocol: "openai_responses", modelMap: `{"default":{"model":"gateway-default"},"gpt-6.2-sol":{"model":"gateway-sol"}}`, shared: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := pool.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			owner, conn, repo := uuid.New(), uuid.New(), uuid.New()
			exec(`INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'x')`, owner, owner.String()+"@eval.test")
			exec(`INSERT INTO forge_connections
				(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
				VALUES ($1,$2,'gitlab','https://forge.test','bot',1,$3)`, conn, owner, []byte{1})
			exec(`INSERT INTO repos (id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
				VALUES ($1,$2,42,'g/eval','https://forge.test/g/eval','main',true)`, repo, conn)

			var provider struct{ ID uuid.UUID }
			var providerErr error
			name := "eval-" + owner.String()[:8]
			c := Candidate{Label: "a", Harness: tc.engine, Model: "sonnet", Trials: 1}
			if tc.engine == "claude" {
				c.Model = "inherit"
			}
			if tc.shared {
				row, err := q.InsertSharedModelProvider(ctx, store.InsertSharedModelProviderParams{Name: name, Engine: tc.engine})
				provider.ID, providerErr = row.ID, err
				c.ProviderID, c.Model = &provider.ID, "gpt-6.2-sol"
			} else {
				row, err := q.InsertModelProvider(ctx, store.InsertModelProviderParams{OwnerUserID: owner, Name: name, Engine: tc.engine})
				provider.ID, providerErr = row.ID, err
			}
			if providerErr != nil {
				t.Fatal(providerErr)
			}
			const baseURL = "https://gateway.test"
			addRevision := func(rev int32) {
				t.Helper()
				if err := q.InsertModelProviderRevision(ctx, store.InsertModelProviderRevisionParams{
					ProviderID: provider.ID, Revision: rev, Protocol: tc.protocol, BaseUrl: baseURL,
					AuthStyle: "bearer", ModelMap: []byte(tc.modelMap),
				}); err != nil {
					t.Fatal(err)
				}
			}
			addRevision(1)
			if !tc.shared {
				exec(`UPDATE users SET claude_provider_id=$2, claude_provider_scope_id=$1 WHERE id=$1`, owner, provider.ID)
			}
			key, err := q.InsertProviderKeySecret(ctx, store.InsertProviderKeySecretParams{
				UserID: owner, Label: provider.ID.String(), Ciphertext: []byte{1}, SealedWith: "master",
				ProviderID: pgconv.UUID(provider.ID),
			})
			if err != nil {
				t.Fatal(err)
			}
			src := &sourceFixture{base: strings.Repeat("a", 40), issue: forge.Issue{IID: 9, State: "opened"}}
			resolver := &evalProviderResolver{Service: workersvc.New(q, nil, workersvc.Params{}), allowed: baseURL}
			svc := New(pool, src, resolver)
			other := c
			other.Label = "b"
			exec(`INSERT INTO user_secrets (user_id,kind,label,ciphertext,sealed_with,is_default)
				VALUES ($1,'anthropic_token','reviewer',$2,'master',true)`, owner, []byte{1})
			req := CreateRequest{RepoID: repo, IssueIID: 9, IdempotencyKey: "frozen", Candidates: []Candidate{c, other},
				LeadReviewer: &ReviewerRequest{Harness: "claude", Model: "opus"}}
			draft, err := svc.Create(ctx, owner, req)
			if err != nil {
				t.Fatal(err)
			}
			if a := draft.AdmissionSummary.Candidates[0]; a.ProviderRevision == nil || *a.ProviderRevision != 1 ||
				a.ProviderID == nil || *a.ProviderID != provider.ID ||
				(tc.engine == "claude" && a.Model != "sonnet") {
				t.Fatalf("provider disclosure = %+v", a)
			}

			// Both prune paths must preserve the draft's old revision and
			// release a different revision without any reference.
			for _, rev := range []int32{2, 3} {
				exec(`UPDATE model_providers SET current_revision=$2 WHERE id=$1`, provider.ID, rev)
				addRevision(rev)
			}
			var pruned int64
			if tc.shared {
				pruned, err = q.PruneSharedModelProviderRevisions(ctx, provider.ID)
			} else {
				pruned, err = q.PruneModelProviderRevisions(ctx, store.PruneModelProviderRevisionsParams{
					ProviderID: provider.ID, OwnerUserID: owner,
				})
			}
			if err != nil || pruned != 1 {
				t.Fatalf("pruned %d revisions, err=%v; want only revision 2 deleted", pruned, err)
			}
			if _, err := q.GetModelProviderRevision(ctx, store.GetModelProviderRevisionParams{ProviderID: provider.ID, Revision: 2}); !errors.Is(err, pgx.ErrNoRows) {
				t.Fatalf("unreferenced revision lookup = %v, want no rows", err)
			}
			if !tc.shared {
				exec(`UPDATE users SET claude_provider_id=NULL, claude_provider_scope_id=NULL WHERE id=$1`, owner)
			}
			resolver.allowed = ""
			if _, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, true, false, true); !errors.Is(err, ErrCredentialUnavailable) {
				t.Fatalf("confirm after destination removed: %v", err)
			}
			resolver.allowed = baseURL
			confirmed, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, true, false, true)
			if err != nil || len(confirmed.Trials) != 2 {
				t.Fatalf("confirm frozen revision: trial=%v err=%v", confirmed.TrialID, err)
			}
			var runProvider, runKey uuid.UUID
			var runRev int32
			var runKeyRev int64
			err = pool.QueryRow(ctx, `SELECT r.model_provider_id,r.model_provider_revision,
				r.model_provider_key_secret_id,r.model_provider_key_rev
				FROM runs r JOIN eval_trials t ON t.run_id=r.id WHERE t.id=$1`, confirmed.Trials[0].ID).
				Scan(&runProvider, &runRev, &runKey, &runKeyRev)
			if err != nil || runProvider != provider.ID || runRev != 1 || runKey != key.ID || runKeyRev != 0 {
				t.Fatalf("run binding = %s/%d %s/%d, err=%v", runProvider, runRev, runKey, runKeyRev, err)
			}

			req.IdempotencyKey = "stale"
			req.Candidates[0].ProviderID = &provider.ID
			req.Candidates[1].ProviderID = &provider.ID
			stale, err := svc.Create(ctx, owner, req)
			if err != nil {
				t.Fatal(err)
			}
			exec(`UPDATE user_secrets SET enablement_rev=enablement_rev+1 WHERE id=$1`, key.ID)
			if _, err := svc.Confirm(ctx, owner, stale.ID, stale.Revision, true, false, true); !errors.Is(err, ErrAdmissionChanged) {
				t.Fatalf("confirm after key rotation: %v", err)
			}
			view, err := svc.Get(ctx, owner, stale.ID)
			if err != nil || view.Status != "draft" || view.TrialID != nil {
				t.Fatalf("stale admission left side effects: status=%s trial=%v err=%v", view.Status, view.TrialID, err)
			}
			var runs int
			if err := pool.QueryRow(ctx, `SELECT count(*) FROM runs WHERE user_id=$1`, owner).Scan(&runs); err != nil || runs != 1 {
				t.Fatalf("owner runs = %d, err=%v; want only the original trial", runs, err)
			}
		})
	}
}

func TestVendorDraftBindingLiveDB(t *testing.T) {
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
	q := store.New(pool)
	for _, tc := range []struct{ harness, kind, mode, model string }{
		{"claude", store.KindAnthropicToken, "oauth", "sonnet"},
		{"codex", store.KindOpenAIAPIKey, "api_key", "gpt-6-sol"},
	} {
		t.Run(tc.harness, func(t *testing.T) {
			ctx := t.Context()
			exec := func(sql string, args ...any) {
				t.Helper()
				if _, err := pool.Exec(ctx, sql, args...); err != nil {
					t.Fatal(err)
				}
			}
			owner, conn, repo := uuid.New(), uuid.New(), uuid.New()
			exec(`INSERT INTO users (id,email,password_hash) VALUES ($1,$2,'x')`, owner, owner.String()+"@eval.test")
			exec(`INSERT INTO forge_connections
				(id,user_id,forge_type,base_url,bot_username,bot_forge_user_id,token_ciphertext)
				VALUES ($1,$2,'gitlab','https://forge.test','bot',1,$3)`, conn, owner, []byte{1})
			exec(`INSERT INTO repos (id,connection_id,forge_project_id,path_with_namespace,web_url,default_branch,enabled)
				VALUES ($1,$2,42,'g/eval','https://forge.test/g/eval','main',true)`, repo, conn)
			addAlias := func(label string, primary bool) uuid.UUID {
				t.Helper()
				id := uuid.New()
				exec(`INSERT INTO user_secrets (id,user_id,kind,label,ciphertext,sealed_with,is_default)
					VALUES ($1,$2,$3,$4,$5,'master',$6)`, id, owner, tc.kind, label, []byte{1}, primary)
				if tc.harness == "codex" {
					if _, err := q.InsertCodexCredentialState(ctx, store.InsertCodexCredentialStateParams{
						UserSecretID: id, UserID: owner, Status: "static",
					}); err != nil {
						t.Fatal(err)
					}
				}
				return id
			}
			original, replacement := addAlias("original", true), addAlias("replacement", false)
			src := &sourceFixture{base: strings.Repeat("a", 40), issue: forge.Issue{IID: 9, State: "opened"}}
			svc := New(pool, src, workersvc.New(q, nil, workersvc.Params{}))
			req := CreateRequest{RepoID: repo, IssueIID: 9, IdempotencyKey: "frozen",
				Candidates:   []Candidate{{Label: "a", Harness: tc.harness, Model: tc.model, Trials: 1}, {Label: "b", Harness: tc.harness, Model: tc.model, Trials: 1}},
				LeadReviewer: &ReviewerRequest{Harness: tc.harness, Model: tc.model}}
			draft, err := svc.Create(ctx, owner, req)
			if err != nil {
				t.Fatal(err)
			}
			req.IdempotencyKey = "stale"
			stale, err := svc.Create(ctx, owner, req)
			if err != nil {
				t.Fatal(err)
			}
			candidates, err := q.ListEvalCandidates(ctx, draft.ID)
			if err != nil || len(candidates) != 2 {
				t.Fatalf("candidates = %d, err=%v", len(candidates), err)
			}
			c := candidates[0]
			if c.VendorSecretID != pgconv.UUID(original) || c.VendorAuthMode != pgconv.TextOrNull(tc.mode) ||
				!c.VendorEnablementRev.Valid || c.VendorEnablementRev.Int64 != 0 {
				t.Fatalf("draft vendor binding = %v / %v / %v", c.VendorSecretID, c.VendorAuthMode, c.VendorEnablementRev)
			}
			exec(`UPDATE user_secrets SET is_default=false WHERE id=$1`, original)
			exec(`UPDATE user_secrets SET is_default=true WHERE id=$1`, replacement)
			confirmed, err := svc.Confirm(ctx, owner, draft.ID, draft.Revision, true, false, true)
			if err != nil || len(confirmed.Trials) != 2 {
				t.Fatalf("confirm after moving default: trial=%v err=%v", confirmed.TrialID, err)
			}
			var runID uuid.UUID
			if err := pool.QueryRow(ctx, "SELECT run_id FROM eval_trials WHERE id=$1", confirmed.Trials[0].ID).Scan(&runID); err != nil {
				t.Fatal(err)
			}
			run, err := q.GetRunByID(ctx, runID)
			if err != nil {
				t.Fatal(err)
			}
			if tc.harness == "claude" && (run.CredentialOverrideMode.String != "pinned" || run.CredentialOverrideSecretID != pgconv.UUID(original)) ||
				tc.harness == "codex" && (run.CodexAuthMode.String != tc.mode || run.CodexSecretID != pgconv.UUID(original)) {
				t.Fatal("confirmation did not bind the original alias")
			}
			exec(`UPDATE user_secrets SET disabled_at=now(), enablement_rev=enablement_rev+1 WHERE id=$1`, original)
			exec(`UPDATE user_secrets SET disabled_at=NULL, enablement_rev=enablement_rev+1 WHERE id=$1`, original)
			if _, err := svc.Confirm(ctx, owner, stale.ID, stale.Revision, true, false, true); !errors.Is(err, ErrAdmissionChanged) {
				t.Fatalf("confirm after disable and re-enable: %v", err)
			}
			view, err := svc.Get(ctx, owner, stale.ID)
			if err != nil || view.Status != "draft" || view.TrialID != nil {
				t.Fatalf("stale eval = %+v, err=%v", view, err)
			}
		})
	}
}
