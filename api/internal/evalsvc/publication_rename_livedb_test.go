package evalsvc

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/vtmocanu/uzi/api/internal/forge"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	publicationRenameTestReason  = "draft_route_renamed"
	publicationRenameTestOldPath = "example/eval"
	publicationRenameTestNewPath = "example/renamed"
)

type publicationRenameForge struct {
	*publicationCIForge
	resolvedRepo forge.DraftRepository
	boundList    func(forge.DraftRepository, string) ([]forge.DraftMergeRequest, error)
	boundRef     func(forge.DraftRepository, string) (string, bool, error)
}

func (f *publicationRenameForge) ResolveDraftRepository(ctx context.Context, id int64) (forge.DraftRepository, error) {
	if f.resolvedRepo.ID != 0 && id == f.pr.TargetRepositoryID {
		return f.resolvedRepo, nil
	}
	return f.publicationCIForge.ResolveDraftRepository(ctx, id)
}

func (f *publicationRenameForge) ListMergeRequestsBySourceHeadBound(_ context.Context, repo forge.DraftRepository, ref string) ([]forge.DraftMergeRequest, error) {
	return f.boundList(repo, ref)
}

func (f *publicationRenameForge) ReadDraftRef(_ context.Context, repo forge.DraftRepository, ref string) (string, bool, error) {
	return f.boundRef(repo, ref)
}

func publicationRenameCredential(t *testing.T, row store.EvalPublication, code forge.CodeHost) PublicationCredential {
	t.Helper()
	return func(conn store.ForgeConnection) (forge.CodeHost, string, error) {
		if conn.ID != row.ConnectionID || conn.UserID != row.OwnerUserID {
			t.Fatalf("credential bound to connection %s, owner %s", conn.ID, conn.UserID)
		}
		return code, "fixture", nil
	}
}

func readPublicationRename(t *testing.T, f publicationCIFixture) store.EvalPublication {
	t.Helper()
	row, err := f.q.GetEvalPublicationForOwner(t.Context(), store.GetEvalPublicationForOwnerParams{
		ID: f.draft.ID, OwnerUserID: f.draft.OwnerUserID,
	})
	if err != nil {
		t.Fatal(err)
	}
	return row
}

func seedPublicationWithoutDraft(t *testing.T, f publicationCIFixture, stage, reason string) store.EvalPublication {
	t.Helper()
	f.exec(t, `DELETE FROM eval_trial_checks WHERE publication_id=$1`, f.draft.ID)
	f.exec(t, `UPDATE eval_publications SET stage=$2, reason=NULLIF($3,''), guarded_target_sha=base_sha,
		pr_id=NULL, pr_number=NULL, pr_node_id=NULL, pr_url=NULL, published_base_sha=NULL,
		review_expires_at=NULL, ci_next_poll_at=NULL, ci_deadline_at=NULL, next_attempt_at=clock_timestamp()
		WHERE id=$1`, f.draft.ID, stage, reason)
	return readPublicationRename(t, f)
}

func commitPublicationRenameSend(t *testing.T, f publicationCIFixture) store.EvalPublication {
	t.Helper()
	ready := seedPublicationWithoutDraft(t, f, pubRefCreated, "")
	raw, err := json.Marshal(storedAdmission{
		RequestedPublication: publishDraftPR,
		AdmissionSummary: AdmissionSummary{Publication: &PublicationDisclosure{
			Mode: publishDraftPR, RepoID: ready.RepoID, Repository: publicationRenameTestOldPath,
			PolicyRevision: ready.PolicyRevision, Audience: forge.RepositoryPrivate, TargetRef: ready.TargetRef,
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	f.exec(t, `UPDATE repos SET path_with_namespace=$2 WHERE id=$1`, ready.RepoID, publicationRenameTestOldPath)
	f.exec(t, `UPDATE evals SET admission_summary=$2 WHERE id=$1`, ready.EvalID, raw)
	pending, send, err := f.runtime.advance(t.Context(), ready, false)
	if err != nil || !send || pending.Stage != pubDraftPending || pending.Generation != ready.Generation+1 ||
		pending.AuthorityRevokedAt.Valid || !pending.Slot.Valid || pending.Slot != ready.Slot {
		t.Fatalf("commit authorized draft permit: row=%+v send=%v err=%v", pending, send, err)
	}
	if got := readPublicationRename(t, f); got != pending {
		t.Fatalf("send permit is missing from committed state: %+v", got)
	}
	return pending
}

func TestPublicationRenameBeforeDraftSendLiveDB(t *testing.T) {
	renamed := errors.Join(forge.ErrDraftRouteRenamed, forge.ErrDraftEvidence)
	for _, tc := range []struct {
		name       string
		check      string
		wantLists  int
		wantCalls  int
		wantReason string
	}{
		{name: "initial resolver", check: "resolve"},
		{name: "preflight listing", check: "list", wantLists: 1},
		{name: "driver pre-send with same-ref same-SHA replacement", check: "create", wantLists: 1, wantCalls: 1},
		{name: "observed draft then post-page rename", check: "matched rename", wantLists: 1, wantReason: "draft_preexisting_or_unverified"},
		{name: "observed draft then post-page 503", check: "matched transient", wantLists: 1, wantReason: "draft_preexisting_or_unverified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublicationCIFixture(t, time.Minute)
			pending := commitPublicationRenameSend(t, f)
			git := newPublicationGitFixture(t, pending, false)
			host := &f.code.publicationForgeFixture
			host.pr = forge.DraftMergeRequest{}
			host.url = git.url
			consented := forge.DraftRepository{
				ID: pending.ForgeProjectID, Visibility: forge.RepositoryPrivate,
				Path: publicationRenameTestOldPath, TargetRef: pending.TargetRef,
			}
			reached := false
			slugRepoID := pending.ForgeProjectID
			host.route = func(repo forge.DraftRepository, origin string) error {
				if repo != consented || origin != pending.ForgeOrigin {
					t.Fatalf("sender resolved %+v at %s, want %+v at %s", repo, origin, consented, pending.ForgeOrigin)
				}
				if tc.check == "resolve" {
					reached = true
					return renamed
				}
				return nil
			}
			host.beforeList = func(attempt int) error {
				if tc.check == "matched rename" || tc.check == "matched transient" {
					reached = true
					if tc.check == "matched rename" || attempt > 1 {
						return errors.Join(forge.ErrDraftListObservedMatch, renamed)
					}
					return errors.Join(forge.ErrDraftListObservedMatch, errors.New("fixture post-page route unavailable"))
				}
				if tc.check == "list" {
					reached = true
					return renamed
				}
				if tc.check == "create" {
					slugRepoID = pending.ForgeProjectID + 1
				}
				return nil
			}
			host.create = func(repo forge.DraftRepository, in forge.DraftMergeRequestInput) (forge.DraftMergeRequest, error) {
				if tc.check != "create" {
					t.Fatal("sender reached create after the rename check")
				}
				want := forge.DraftMergeRequestInput{
					PublicationID: pending.ID, SourceRef: pending.SourceRef, TargetRef: pending.TargetRef, HeadSHA: pending.NeutralSha,
				}
				if repo != consented || in != want {
					t.Fatalf("create routed to %+v with input %+v, want %+v with %+v", repo, in, consented, want)
				}
				// The old slug now belongs to a different repository. Its local
				// Git advertisement still contains the exact source and target tips.
				// The driver's identity check refuses before sending a mutation.
				if slugRepoID == repo.ID {
					t.Fatal("driver reached create before the fixture reassigned the consented slug")
				}
				reached = true
				return forge.DraftMergeRequest{}, errors.Join(forge.ErrDraftPreSend, renamed)
			}
			next, send, err := f.runtime.advance(t.Context(), pending, true)
			got := readPublicationRename(t, f)
			wantReason := tc.wantReason
			if wantReason == "" {
				wantReason = publicationRenameTestReason
			}
			if err != nil || send || !reached || next != got || got.Stage != pubManual || got.Reason.String != wantReason ||
				got.Generation != pending.Generation+1 || got.Slot != pending.Slot || got.AuthorityRevokedAt.Valid ||
				got.CleanupVerified || got.PrID.Valid || got.PrNumber.Valid || got.PrNodeID.Valid {
				t.Fatalf("sender did not park renamed draft with unverified custody: row=%+v send=%v reached=%v err=%v", got, send, reached, err)
			}
			if host.lists != tc.wantLists || host.creates != tc.wantCalls || host.pr.ID != 0 || host.labelled != 0 ||
				host.closed != 0 || git.deleteAttempts.Load() != 0 || git.tip.Load() != pending.NeutralSha {
				t.Fatalf("rename crossed an effect boundary: lists=%d create calls=%d pr=%+v labels=%d closes=%d deletes=%d tip=%v",
					host.lists, host.creates, host.pr, host.labelled, host.closed, git.deleteAttempts.Load(), git.tip.Load())
			}
			assertRenamedPublicationNotDue(t, f, got)
			if tc.check == "create" {
				assertPublicationRenameReport(t, f, got)
			}
		})
	}
}

func assertRenamedPublicationNotDue(t *testing.T, f publicationCIFixture, row store.EvalPublication) {
	t.Helper()
	due, err := f.q.ListDueEvalPublications(t.Context(), store.ListDueEvalPublicationsParams{
		DueAt: publicationTime(row.NextAttemptAt.Time.Add(time.Second)), BatchLimit: 2147483647,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range due {
		if entry.ID == row.ID {
			t.Fatalf("rename hold entered the due queue: %+v", entry)
		}
	}
}

func assertPublicationRenameReport(t *testing.T, f publicationCIFixture, row store.EvalPublication) {
	t.Helper()
	const secondOrigin = "https://enterprise.example.test"
	secondID, secondTrial, otherTrial := uuid.New(), uuid.New(), uuid.New()
	insert := `INSERT INTO eval_publications (
		id, eval_id, trial_id, owner_user_id, repo_id, connection_id, eval_revision, policy_revision,
		forge_origin, forge_project_id, artifact_receipt_id, artifact_digest, base_sha, original_head_sha,
		tree_sha, neutral_sha, source_ref, target_ref, review_lifetime_seconds, slot, stage, reason, repository_visibility
	)
	SELECT $2, eval_id, $3, owner_user_id, repo_id, connection_id, eval_revision, policy_revision,
		$4, forge_project_id, gen_random_uuid(), artifact_digest, base_sha, original_head_sha,
		tree_sha, neutral_sha, $5, target_ref, review_lifetime_seconds, $6, stage, $7, repository_visibility
	FROM eval_publications WHERE id=$1`
	// Keep the numeric ID, slot and ref identical across origins. Both held
	// publications must expose their own frozen coordinates.
	f.exec(t, insert, row.ID, secondID, secondTrial, secondOrigin, row.SourceRef, row.Slot, publicationRenameTestReason)
	otherRef := row.SourceRef[:len(row.SourceRef)-32] + "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	otherReason := publicationRenameTestReason + "_other"
	f.exec(t, insert, row.ID, uuid.New(), otherTrial, row.ForgeOrigin, otherRef, 2, otherReason)

	report, err := f.svc.Report(t.Context(), row.OwnerUserID, row.EvalID)
	if err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(report)
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Publications []struct {
			TrialID       uuid.UUID       `json:"trial_id"`
			Reason        string          `json:"reason"`
			RenameCleanup json.RawMessage `json:"rename_cleanup"`
		} `json:"publications"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		t.Fatal(err)
	}
	want := map[uuid.UUID]map[string]string{
		row.TrialID: {
			"publication_id": row.ID.String(), "source_ref": row.SourceRef,
			"repository_id": strconv.FormatInt(row.ForgeProjectID, 10), "forge_origin": row.ForgeOrigin,
		},
		secondTrial: {
			"publication_id": secondID.String(), "source_ref": row.SourceRef,
			"repository_id": strconv.FormatInt(row.ForgeProjectID, 10), "forge_origin": secondOrigin,
		},
		otherTrial: nil,
	}
	for _, entry := range wire.Publications {
		expected, ok := want[entry.TrialID]
		if !ok {
			t.Fatalf("unexpected or repeated report trial %s", entry.TrialID)
		}
		delete(want, entry.TrialID)
		if expected == nil {
			if entry.Reason != otherReason || len(entry.RenameCleanup) != 0 {
				t.Fatalf("unrelated reason exposed rename coordinates: %+v", entry)
			}
			continue
		}
		var coords map[string]string
		err := json.Unmarshal(entry.RenameCleanup, &coords)
		if entry.Reason != publicationRenameTestReason || err != nil || !maps.Equal(coords, expected) {
			t.Fatalf("trial %s rename_cleanup=%s reason=%q, want %v: %v", entry.TrialID, entry.RenameCleanup, entry.Reason, expected, err)
		}
	}
	if len(want) != 0 {
		t.Fatalf("report omitted publications: %v", want)
	}
}

func TestPublicationVerifyRenamedCleanupLiveDB(t *testing.T) {
	transient := errors.New("fixture transport unavailable")
	for _, tc := range []struct {
		name      string
		wantReads []string
		release   bool
	}{
		{name: "empty bound listing then absent ref", wantReads: []string{"list", "ref"}, release: true},
		{name: "present ref", wantReads: []string{"list", "ref"}},
		{name: "nonempty listing", wantReads: []string{"list"}},
		{name: "incomplete listing", wantReads: []string{"list"}},
		{name: "wrong repository ID"},
		{name: "changed visibility"},
		{name: "transient list no retry", wantReads: []string{"list"}},
		{name: "transient ref no retry", wantReads: []string{"list", "ref"}},
		{name: "missing bound capability"},
		{name: "other reason"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublicationCIFixture(t, time.Minute)
			reason := publicationRenameTestReason
			if tc.name == "other reason" {
				reason += "_other"
			}
			before := seedPublicationWithoutDraft(t, f, pubManual, reason)
			git := newPublicationGitFixture(t, before, false)
			// The old address still advertises this ref at the same SHA.
			// Bound reads below answer for the original repository ID.
			f.code.url = git.url
			f.code.publicationForgeFixture.beforeList = func(int) error {
				t.Fatal("cleanup attempted an unbound listing")
				return forge.ErrDraftEvidence
			}
			f.code.create = func(forge.DraftRepository, forge.DraftMergeRequestInput) (forge.DraftMergeRequest, error) {
				t.Fatal("cleanup attempted draft create")
				return forge.DraftMergeRequest{}, forge.ErrDraftEvidence
			}
			resolved := forge.DraftRepository{
				ID: before.ForgeProjectID, Visibility: forge.RepositoryPrivate,
				Path: publicationRenameTestNewPath, TargetRef: before.TargetRef,
			}
			switch tc.name {
			case "wrong repository ID":
				resolved.ID++
			case "changed visibility":
				resolved.Visibility = forge.RepositoryPublic
			}
			var reads []string
			checkBinding := func(repo forge.DraftRepository, ref string) {
				t.Helper()
				if repo.ID != before.ForgeProjectID || repo.Visibility != forge.RepositoryPrivate ||
					(repo.Path != "" && repo.Path != publicationRenameTestNewPath) || ref != before.SourceRef {
					t.Fatalf("cleanup read used repo=%+v ref=%q", repo, ref)
				}
			}
			code := &publicationRenameForge{
				publicationCIForge: f.code, resolvedRepo: resolved,
				boundList: func(repo forge.DraftRepository, ref string) ([]forge.DraftMergeRequest, error) {
					checkBinding(repo, ref)
					reads = append(reads, "list")
					switch tc.name {
					case "nonempty listing":
						pr := f.code.pr
						pr.State = forge.MRStateClosed
						return []forge.DraftMergeRequest{pr}, nil
					case "incomplete listing":
						return nil, forge.ErrDraftEvidence
					case "transient list no retry":
						if len(reads) == 1 {
							return nil, transient
						}
					}
					return nil, nil
				},
				boundRef: func(repo forge.DraftRepository, ref string) (string, bool, error) {
					checkBinding(repo, ref)
					reads = append(reads, "ref")
					switch tc.name {
					case "present ref":
						return before.NeutralSha, true, nil
					case "transient ref no retry":
						if len(reads) == 2 {
							return "", false, transient
						}
					}
					return "", false, nil
				},
			}
			var host forge.CodeHost = code
			if tc.name == "missing bound capability" {
				host = struct {
					forge.CodeHost
					evalGitResolver
				}{CodeHost: code, evalGitResolver: code}
			}
			credential := publicationRenameCredential(t, before, host)
			ctx := t.Context()
			if tc.release {
				if err := f.svc.VerifyPublicationCleanup(ctx, uuid.New(), before.ID, credential); err == nil {
					t.Fatal("non-owner verified rename cleanup")
				}
				if got := readPublicationRename(t, f); got != before || len(reads) != 0 {
					t.Fatalf("non-owner verification changed custody or read the forge: row=%+v reads=%v", got, reads)
				}
			}

			err := f.svc.VerifyPublicationCleanup(ctx, before.OwnerUserID, before.ID, credential)
			got := readPublicationRename(t, f)
			if tc.release {
				if err != nil || got.Stage != pubReleased || got.Slot.Valid || !got.CleanupVerified ||
					got.Generation != before.Generation+1 || got.PrID.Valid || got.PrNumber.Valid || got.PrNodeID.Valid {
					t.Fatalf("empty bound listing and absent ref did not release custody: row=%+v err=%v", got, err)
				}
			} else if !errors.Is(err, ErrPublicationCleanupUnverified) || got != before {
				t.Fatalf("failed cleanup proof changed custody: row=%+v err=%v", got, err)
			}
			if tc.name == "other reason" {
				// The legacy no-PR verifier may list, but empty pages must not
				// authorize a ref proof for a different cleanup reason.
				if len(reads) > 1 || slices.Contains(reads, "ref") {
					t.Fatalf("legacy cleanup reason reached ref proof: %v", reads)
				}
			} else if !slices.Equal(reads, tc.wantReads) {
				t.Fatalf("bound read sequence = %v, want %v", reads, tc.wantReads)
			}
			if f.code.creates != 0 || f.code.reads != 0 || f.code.closed != 0 || f.code.labelled != 0 ||
				git.deleteAttempts.Load() != 0 || git.tip.Load() != before.NeutralSha {
				t.Fatalf("no-PR cleanup touched a draft or changed the replacement ref: creates=%d reads=%d closes=%d labels=%d deletes=%d tip=%v",
					f.code.creates, f.code.reads, f.code.closed, f.code.labelled, git.deleteAttempts.Load(), git.tip.Load())
			}
		})
	}
}

func TestPublicationObserverRetriesPostPageRouteFailureLiveDB(t *testing.T) {
	f := newPublicationCIFixture(t, time.Minute)
	pending := commitPublicationRenameSend(t, f)
	git := newPublicationGitFixture(t, pending, false)
	host := &f.code.publicationForgeFixture
	host.url = git.url
	host.create = func(forge.DraftRepository, forge.DraftMergeRequestInput) (forge.DraftMergeRequest, error) {
		t.Fatal("observer attempted to create a draft")
		return forge.DraftMergeRequest{}, forge.ErrDraftEvidence
	}
	host.route = func(repo forge.DraftRepository, origin string) error {
		if repo.ID != pending.ForgeProjectID || repo.Visibility != forge.RepositoryPrivate || origin != pending.ForgeOrigin {
			t.Fatalf("observer resolved %+v at %s", repo, origin)
		}
		if repo.Path == publicationRenameTestOldPath {
			return errors.Join(forge.ErrDraftRouteRenamed, forge.ErrDraftEvidence)
		}
		return nil
	}
	routeRecovered := false
	host.beforeList = func(attempt int) error {
		if !routeRecovered {
			if attempt == 1 {
				// The pages contained a matching draft, but the post-page
				// route check failed before the driver could return evidence.
				return errors.Join(forge.ErrDraftListObservedMatch, errors.New("fixture post-page route unavailable"))
			}
			return errors.New("fixture post-page route still unavailable")
		}
		return nil
	}

	observer := publicationRuntime{Service: New(f.pool, nil, nil), credential: f.runtime.credential}
	ctx := t.Context()
	retry, send, err := observer.advance(ctx, pending, false)
	if err != nil || send || retry.Stage != pubDraftPending || retry.Reason.String != "draft_create_unacknowledged" ||
		retry.Generation != pending.Generation+1 || retry.Slot != pending.Slot || retry.CleanupVerified ||
		retry.PrID.Valid || retry.PrNumber.Valid || retry.PrNodeID.Valid || !retry.NextAttemptAt.Time.After(time.Now()) ||
		host.lists != 3 || f.code.reads != 0 {
		t.Fatalf("post-page failure lost the pending observation: row=%+v send=%v lists=%d reads=%d err=%v",
			retry, send, host.lists, f.code.reads, err)
	}
	if got := readPublicationRename(t, f); got != retry {
		t.Fatalf("observer retry state was not committed: %+v", got)
	}
	if stale, send, err := f.runtime.advance(ctx, pending, true); err != nil || send || stale.ID != uuid.Nil {
		t.Fatalf("stale send permit survived observer retry: row=%+v send=%v err=%v", stale, send, err)
	}

	routeRecovered = true
	f.exec(t, `UPDATE eval_publications SET next_attempt_at=clock_timestamp() WHERE id=$1`, retry.ID)
	if err := observer.process(ctx, readPublicationRename(t, f)); err != nil {
		t.Fatal(err)
	}
	got := readPublicationRename(t, f)
	pr := f.code.pr
	if got.Stage != pubPublished || got.Generation != retry.Generation+1 || got.Slot != pending.Slot ||
		!got.PrID.Valid || got.PrID.Int64 != pr.ID || !got.PrNumber.Valid || got.PrNumber.Int64 != pr.IID ||
		!got.PrNodeID.Valid || got.PrNodeID.String != pr.NodeID || got.PublishedBaseSha.Valid || got.CleanupVerified ||
		host.lists != 4 || f.code.reads != 1 || f.code.requestedReadRepo != pending.ForgeProjectID || f.code.requestedPR != pr.IID ||
		host.creates != 0 || host.closed != 0 || host.labelled != 0 || git.deleteAttempts.Load() != 0 {
		t.Fatalf("observer failed to adopt the existing draft without writes: row=%+v lists=%d reads=%d creates=%d closes=%d labels=%d deletes=%d",
			got, host.lists, f.code.reads, host.creates, host.closed, host.labelled, git.deleteAttempts.Load())
	}
}
