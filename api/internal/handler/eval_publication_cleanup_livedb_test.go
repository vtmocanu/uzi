package handler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-git/go-git/v5/plumbing/format/pktline"
	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/forge/forgetest"
	"github.com/vtmocanu/uzi/api/internal/forgesvc"
	mw "github.com/vtmocanu/uzi/api/internal/middleware"
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
)

const (
	cleanupForgeOrigin = "https://api.github.com"
	cleanupBaseSHA     = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	cleanupNeutralSHA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
)

type cleanupReadbackForge struct {
	*forgetest.Recorder
	cloneURL  string
	token     string
	sourceRef string
	projectID int64
	resolves  int
}

func (f *cleanupReadbackForge) ResolveEvalGitURL(_ context.Context, repo forge.DraftRepository, origin string) (string, error) {
	f.resolves++
	if repo.ID != f.projectID || origin != cleanupForgeOrigin {
		return "", errors.New("unexpected cleanup clone scope")
	}
	return f.cloneURL, nil
}

func (f *cleanupReadbackForge) ResolveDraftRepository(_ context.Context, id int64) (forge.DraftRepository, error) {
	if id != f.projectID {
		return forge.DraftRepository{}, errors.New("unexpected cleanup repository")
	}
	return forge.DraftRepository{ID: id, Visibility: forge.RepositoryPrivate}, nil
}

func (f *cleanupReadbackForge) ListMergeRequestsBySourceHeadBound(ctx context.Context, repo forge.DraftRepository, ref string) ([]forge.DraftMergeRequest, error) {
	return f.ListMergeRequestsBySourceHead(ctx, repo, ref)
}

func (f *cleanupReadbackForge) ReadDraftRef(ctx context.Context, repo forge.DraftRepository, ref string) (string, bool, error) {
	if repo.ID != f.projectID || ref != f.sourceRef {
		return "", false, errors.New("unexpected bound cleanup ref")
	}
	return pushbroker.ReadEvalTip(ctx, pushbroker.ListRefsOptions{
		CloneURL: f.cloneURL, Username: "x-access-token", PAT: f.token,
	}, ref)
}

type cleanupReadbackDrafts struct {
	forgetest.BaseFake
	pr    forge.DraftMergeRequest
	known bool
}

func (f *cleanupReadbackDrafts) ListMergeRequestsBySourceHead(_ context.Context, repo forge.DraftRepository, ref string) ([]forge.DraftMergeRequest, error) {
	if repo.ID != f.pr.SourceRepositoryID || ref != f.pr.SourceRef {
		return nil, errors.New("unexpected cleanup listing scope")
	}
	if f.known {
		return []forge.DraftMergeRequest{f.pr}, nil
	}
	return nil, nil
}

func (f *cleanupReadbackDrafts) GetDraftMergeRequest(_ context.Context, repo forge.DraftRepository, number int64) (forge.DraftMergeRequest, error) {
	if repo.ID != f.pr.SourceRepositoryID || number != f.pr.IID {
		return forge.DraftMergeRequest{}, errors.New("unexpected cleanup draft scope")
	}
	return f.pr, nil
}

func TestEvalPublicationCleanupLiveDB(t *testing.T) {
	for _, tc := range []struct {
		name, stage, reason string
		knownDraft          bool
	}{
		{name: "ref_pending", stage: "ref_pending"},
		{name: "draft_pending", stage: "draft_pending"},
		{name: "manual_unresolved_create", stage: "manual_cleanup", reason: "draft_absence_unproven"},
		{name: "manual_closed_draft_release", stage: "manual_cleanup", reason: "ref_delete_unverified", knownDraft: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, _, pool := cliLiveDB(t)
			owner := cliSeedUser(t, pool, false)
			foreign := cliSeedUser(t, pool, false)
			ownerJWT := cliMintJWT(t, pool, owner)
			foreignJWT := cliMintJWT(t, pool, foreign)
			repo := cliSeedOwnedRepo(t, pool, owner)
			evalID, publication := uuid.New(), uuid.New()
			projectID := int64(481100000000) + int64(publication.ID())
			source := "refs/heads/uzi/eval/" + evalID.String() + "/" + strings.Repeat("c", 32)
			const target = "refs/heads/main"
			cleanupForgeToken := uuid.NewString()

			drafts := &cleanupReadbackDrafts{known: tc.knownDraft, pr: forge.DraftMergeRequest{
				ID: 101, IID: 4, NodeID: "cleanup-node", CreatedAt: time.Now(),
				PublicationID: publication, SourceRepositoryID: projectID, TargetRepositoryID: projectID,
				SourceRef: source, TargetRef: target, HeadSHA: cleanupNeutralSHA, BaseSHA: cleanupBaseSHA,
				Draft: true, State: forge.MRStateClosed,
			}}
			var gitReads atomic.Int32
			var sourcePresent atomic.Bool
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				user, token, ok := r.BasicAuth()
				if r.Method != http.MethodGet || r.URL.Path != "/info/refs" ||
					r.URL.Query().Get("service") != "git-upload-pack" || !ok || user != "x-access-token" || token != cleanupForgeToken {
					t.Errorf("unexpected Git cleanup request %s %s or credential", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				gitReads.Add(1)
				const service = "git-upload-pack"
				w.Header().Set("Content-Type", "application/x-"+service+"-advertisement")
				enc := pktline.NewEncoder(w)
				_ = enc.EncodeString("# service=" + service + "\n")
				_ = enc.Flush()
				_ = enc.EncodeString(cleanupBaseSHA + " " + target + "\x00report-status\n")
				if sourcePresent.Load() {
					_ = enc.EncodeString(cleanupNeutralSHA + " " + source + "\n")
				}
				_ = enc.Flush()
			}))
			t.Cleanup(server.Close)
			code := &cleanupReadbackForge{Recorder: forgetest.NewRecorder(drafts), cloneURL: server.URL, projectID: projectID, token: cleanupForgeToken, sourceRef: source}
			builds := 0
			forges := forgesvc.NewWithForgeBuilder(fixture.q, fixture.box, time.Second, nil,
				func(kind forge.Type, origin, token string, _ time.Duration) (forge.Forge, error) {
					builds++
					if string(kind) != "github" || origin != cleanupForgeOrigin || token != cleanupForgeToken {
						return nil, errors.New("unexpected cleanup forge connection")
					}
					return code, nil
				})
			sealed, err := forges.EncryptToken(cleanupForgeToken)
			if err != nil {
				t.Fatal(err)
			}
			var conn uuid.UUID
			if err := pool.QueryRow(t.Context(), "SELECT connection_id FROM repos WHERE id=$1", repo).Scan(&conn); err != nil {
				t.Fatal(err)
			}
			cliMustExec(t, pool, `UPDATE forge_connections SET forge_type='github', base_url=$2,
				last_verified_at=now() WHERE id=$1`, conn, cleanupForgeOrigin)
			cliMustExec(t, pool, `UPDATE repos SET web_url='https://github.com/example/eval',
				forge_project_id=$2, enabled=false WHERE id=$1`, repo, projectID)
			cliMustExec(t, pool, `INSERT INTO evals
				(id, owner_user_id, repo_id, idempotency_key, revision, issue_iid, issue_title,
				 issue_body, issue_digest, base_sha, max_trials, admission_summary, status, confirmed_at, finished_at)
				VALUES ($1,$2,$3,'eval-cleanup',1,42,'issue','',repeat('d',64),$4,1,'{}','completed',now(),now())`,
				evalID, owner, repo, cleanupBaseSHA)
			// Seed the durable snapshot at the selected send or cleanup boundary.
			cliMustExec(t, pool, `INSERT INTO eval_publications (
				id, eval_id, trial_id, owner_user_id, repo_id, connection_id, eval_revision, policy_revision,
				forge_origin, forge_project_id, artifact_receipt_id, artifact_digest, base_sha, original_head_sha,
				tree_sha, neutral_sha, source_ref, target_ref, review_lifetime_seconds, slot, stage, reason,
				repository_visibility, pr_id, pr_number, pr_node_id, published_base_sha, next_attempt_at
			) VALUES ($1,$2,$3,$4,$5,$6,1,0,$7,$15,gen_random_uuid(),repeat('d',64),$8,repeat('e',40),
				$9,$9,$10,$11,604800,1,$12,NULLIF($13,''),'private',
				CASE WHEN $14 THEN 101 END, CASE WHEN $14 THEN 4 END,
				CASE WHEN $14 THEN 'cleanup-node' END, CASE WHEN $14 THEN $8 END, 'infinity')`,
				publication, evalID, uuid.New(), owner, repo, conn, cleanupForgeOrigin, cleanupBaseSHA,
				cleanupNeutralSHA, source, target, tc.stage, tc.reason, tc.knownDraft, projectID)
			t.Cleanup(func() {
				if _, err := pool.Exec(context.Background(), "DELETE FROM eval_publications WHERE id=$1", publication); err != nil {
					t.Error(err)
				}
			})

			h := New(pool, fixture.q, fixture.cfg, fixture.box, forges, fixture.wsvc, nil, fixture.hub, fixture.settings)
			observer := &prerequisiteRemovalDB{DBTX: pool}
			observer.install(h)
			lim := mw.NewLimiter(100, time.Minute, nil)
			router := h.Routes(lim, lim, lim, lim, lim, lim, lim, lim, lim, lim, lim)
			request := func(method, path, jwt string, want int) *httptest.ResponseRecorder {
				t.Helper()
				rec := cookieReq(t, router, method, path, jwt, "")
				if rec.Code != want {
					t.Fatalf("%s %s = %d, want %d, body = %s", method, path, rec.Code, want, rec.Body.String())
				}
				return rec
			}
			evalPath := "/api/evals/" + evalID.String()
			paths := []string{"/api/repos/" + repo.String(), "/api/forge/connections/" + conn.String()}
			verifyPath := "/api/evals/publication/verify-cleanup/" + publication.String()
			assertBlocked := func() {
				t.Helper()
				for _, path := range paths {
					before := observer.deletes
					rec := request(http.MethodDelete, path, ownerJWT, http.StatusConflict)
					if observer.deletes != before {
						t.Fatalf("%s reached a DELETE statement while publication was held", path)
					}
					var body struct {
						Error string `json:"error"`
					}
					pair := publication.String() + " (" + source + ")"
					if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil ||
						!strings.Contains(body.Error, pair) ||
						!strings.Contains(body.Error, "uzi eval publication verify-cleanup <publication-id>") ||
						!strings.Contains(body.Error, "forge administrator or support") {
						t.Fatalf("missing owner guidance for %s: %s, decode error = %v", pair, rec.Body, err)
					}
				}
			}
			assertBlocked()
			request(http.MethodDelete, evalPath, ownerJWT, http.StatusNoContent)
			request(http.MethodGet, evalPath, ownerJWT, http.StatusNotFound)
			assertBlocked()

			for _, path := range append(paths, verifyPath) {
				method := http.MethodDelete
				if path == verifyPath {
					method = http.MethodPost
				}
				rec := request(method, path, foreignJWT, http.StatusNotFound)
				if strings.Contains(rec.Body.String(), publication.String()) || strings.Contains(rec.Body.String(), source) {
					t.Fatalf("foreign response disclosed publication custody: %s", rec.Body)
				}
			}
			// The repo fixture still has an unreadable ciphertext. A failed
			// credential must prevent even building the forge driver.
			request(http.MethodPost, verifyPath, ownerJWT, http.StatusConflict)
			if builds != 0 || code.resolves != 0 || len(code.Calls()) != 0 || gitReads.Load() != 0 {
				t.Fatal("foreign or unreadable credential request reached forge readback")
			}
			assertBlocked()
			cliMustExec(t, pool, "UPDATE forge_connections SET token_ciphertext=$2 WHERE id=$1", conn, sealed)

			if !tc.knownDraft {
				// Both readbacks are negative, but an unresolved create can still arrive.
				request(http.MethodPost, verifyPath, ownerJWT, http.StatusConflict)
				calls := code.Calls()
				if tc.stage == "manual_cleanup" {
					if len(calls) != 1 || !strings.HasPrefix(calls[0], "ListMergeRequestsBySourceHead(") ||
						code.resolves != 1 || gitReads.Load() != 0 {
						t.Fatalf("unresolved readback: calls=%v resolves=%d Git reads=%d", calls, code.resolves, gitReads.Load())
					}
				} else if len(calls) != 0 || code.resolves != 0 || gitReads.Load() != 0 {
					t.Fatalf("pending send reached forge reads: calls=%v resolves=%d Git reads=%d", calls, code.resolves, gitReads.Load())
				}
				assertBlocked()
				return
			}

			sourcePresent.Store(true)
			request(http.MethodPost, verifyPath, ownerJWT, http.StatusConflict)
			assertBlocked()
			sourcePresent.Store(false)
			rec := request(http.MethodPost, verifyPath, ownerJWT, http.StatusOK)
			var released map[string]string
			if err := json.Unmarshal(rec.Body.Bytes(), &released); err != nil || len(released) != 2 ||
				released["publication_id"] != publication.String() || released["stage"] != "released" {
				t.Fatalf("cleanup receipt = %s, decode error = %v", rec.Body, err)
			}
			calls := code.Calls()
			if len(calls) != 4 || !strings.HasPrefix(calls[0], "GetDraftMergeRequest(") ||
				!strings.HasPrefix(calls[1], "ListMergeRequestsBySourceHead(") ||
				!strings.HasPrefix(calls[2], "GetDraftMergeRequest(") ||
				!strings.HasPrefix(calls[3], "ListMergeRequestsBySourceHead(") || code.resolves != 2 || gitReads.Load() != 2 {
				t.Fatalf("closed-draft readback: calls=%v resolves=%d Git reads=%d", calls, code.resolves, gitReads.Load())
			}

			var persistedRelease bool
			if err := pool.QueryRow(t.Context(), `SELECT p.stage='released' AND p.slot IS NULL AND p.cleanup_verified
				AND NOT r.enabled AND NOT EXISTS (SELECT 1 FROM evals WHERE id=p.eval_id)
				FROM eval_publications p JOIN repos r ON r.id=p.repo_id WHERE p.id=$1`, publication).
				Scan(&persistedRelease); err != nil || !persistedRelease {
				t.Fatalf("persisted release with disabled repo and deleted eval = %v, err = %v", persistedRelease, err)
			}
			for _, path := range paths {
				before := observer.deletes
				request(http.MethodDelete, path, ownerJWT, http.StatusNoContent)
				if delta := observer.deletes - before; delta != 1 {
					t.Fatalf("%s reached %d DELETE statements, want 1", path, delta)
				}
			}
			var parentsGone bool
			if err := pool.QueryRow(t.Context(), `SELECT NOT EXISTS (SELECT 1 FROM repos WHERE id=$1)
				AND NOT EXISTS (SELECT 1 FROM forge_connections WHERE id=$2)`, repo, conn).Scan(&parentsGone); err != nil || !parentsGone {
				t.Fatalf("repo and connection removed = %v, err = %v", parentsGone, err)
			}
		})
	}
}

func TestConnectionDeletionBatchesEvalPublicationHoldsLiveDB(t *testing.T) {
	h, router, pool := cliLiveDB(t)
	owner := cliSeedUser(t, pool, false)
	repo := cliSeedOwnedRepo(t, pool, owner)
	jwt := cliMintJWT(t, pool, owner)
	var conn uuid.UUID
	if err := pool.QueryRow(t.Context(), "SELECT connection_id FROM repos WHERE id=$1", repo).Scan(&conn); err != nil {
		t.Fatal(err)
	}
	cliMustExec(t, pool, "UPDATE forge_connections SET forge_type='github', base_url=$2 WHERE id=$1", conn, cleanupForgeOrigin)
	observer := &prerequisiteRemovalDB{DBTX: pool}
	observer.install(h)

	// Reverse the ID order across creation times. The first two records share
	// a creation time and use ascending IDs to exercise the tie breaker.
	ids := make([]uuid.UUID, 0, 51)
	prefix := uuid.New()
	for suffix := byte(51); suffix > 0; suffix-- {
		id := prefix
		id[15] = suffix
		ids = append(ids, id)
	}
	ids[0], ids[1] = ids[1], ids[0]
	projectBase := int64(481200000000) + int64(prefix.ID())*100
	cliMustExec(t, pool, `INSERT INTO eval_publications (
		id, eval_id, trial_id, owner_user_id, repo_id, connection_id, eval_revision, policy_revision,
		forge_origin, forge_project_id, artifact_receipt_id, artifact_digest, base_sha, original_head_sha,
		tree_sha, neutral_sha, source_ref, target_ref, review_lifetime_seconds, slot, stage,
		repository_visibility, created_at)
	SELECT id, id, gen_random_uuid(), $1, gen_random_uuid(), $2, 1, 0,
		'https://api.github.com', $4::bigint + seq, gen_random_uuid(),
		repeat('d',64), repeat('b',40), repeat('e',40), repeat('a',40), repeat('a',40),
		'refs/heads/uzi/eval/' || id || '/' || repeat('c',32), 'refs/heads/main', 604800, 1,
		'manual_cleanup', 'private', TIMESTAMPTZ '2020-01-01T00:00:00Z' + greatest(seq, 2) * interval '1 second'
	FROM unnest($3::uuid[]) WITH ORDINALITY AS held(id, seq) ORDER BY seq DESC`, owner, conn, ids, projectBase)
	t.Cleanup(func() {
		if _, err := pool.Exec(context.Background(), "DELETE FROM eval_publications WHERE id=ANY($1)", ids); err != nil {
			t.Error(err)
		}
	})
	path := "/api/forge/connections/" + conn.String()
	blocked := func(want []uuid.UUID, total int64, truncated bool) {
		t.Helper()
		rec := cookieReq(t, router, http.MethodDelete, path, jwt, "")
		if rec.Code != http.StatusConflict || observer.deletes != 0 {
			t.Fatalf("held connection delete: status=%d delete attempts=%d body=%s", rec.Code, observer.deletes, rec.Body)
		}
		var body struct {
			Error     string `json:"error"`
			Count     int64  `json:"total_blocking_count"`
			Truncated *bool  `json:"truncated"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || body.Count != total ||
			body.Truncated == nil || *body.Truncated != truncated {
			t.Fatalf("wrong conflict metadata: count=%d truncated=%v decode error=%v", body.Count, body.Truncated, err)
		}
		list, guidance, found := strings.Cut(strings.TrimPrefix(body.Error, "eval publication cleanup is required for "), ". Keep")
		if !found || !strings.Contains(guidance, "uzi eval publication verify-cleanup <publication-id>") ||
			!strings.Contains(guidance, "retry the delete") {
			t.Fatal("missing cleanup and retry guidance")
		}
		pairs := strings.Split(list, ", ")
		if len(pairs) != len(want) {
			t.Fatalf("listed %d publication pairs, want %d", len(pairs), len(want))
		}
		for i, id := range want {
			wantPair := id.String() + " (refs/heads/uzi/eval/" + id.String() + "/" + strings.Repeat("c", 32) + ")"
			if pairs[i] != wantPair {
				t.Fatalf("publication pair %d = %q, want %q", i, pairs[i], wantPair)
			}
		}
	}
	release := func(ids []uuid.UUID) {
		t.Helper()
		// The existing route test covers remote proof. Move these fixtures to
		// its committed release state to drive the next removal attempt.
		cliMustExec(t, pool, `UPDATE eval_publications SET stage='released', slot=NULL,
			generation=generation+1, cleanup_verified=true WHERE id=ANY($1)`, ids)
	}
	blocked(ids[:50], 51, true)
	release(ids[:50])
	blocked(ids[50:], 1, false)
	release(ids[50:])
	rec := cookieReq(t, router, http.MethodDelete, path, jwt, "")
	if rec.Code != http.StatusNoContent || observer.deletes != 1 {
		t.Fatalf("released connection delete: status=%d delete attempts=%d body=%s", rec.Code, observer.deletes, rec.Body)
	}
}
