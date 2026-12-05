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
	"github.com/vtmocanu/uzi/api/internal/pushbroker"
	"github.com/vtmocanu/uzi/api/internal/store"
)

const (
	publicationRenameTestReason  = "draft_route_renamed"
	publicationRenameTestOldPath = "example/eval"
	publicationRenameTestNewPath = "example/renamed"
)

type publicationRenameUnavailable struct{}

func (publicationRenameUnavailable) Error() string           { return "fixture HTTP 503 Service Unavailable" }
func (publicationRenameUnavailable) Class() forge.ErrorClass { return forge.ErrorClassServerError }

type publicationRenameSenderForge struct {
	*publicationCIForge
	list func(forge.DraftRepository, string) ([]forge.DraftMergeRequest, error)
}

func (f *publicationRenameSenderForge) ListMergeRequestsBySourceHead(_ context.Context, repo forge.DraftRepository, ref string) ([]forge.DraftMergeRequest, error) {
	f.publicationForgeFixture.lists++
	return f.list(repo, ref)
}

type publicationRenameCleanupForge struct {
	*publicationCIForge
	resolveRepo func(int64) forge.DraftRepository
	boundList   func(forge.DraftRepository, string) ([]forge.DraftMergeRequest, error)
	boundRef    func(context.Context, forge.DraftRepository, string) (string, bool, error)
}

func (f *publicationRenameCleanupForge) ResolveDraftRepository(_ context.Context, id int64) (forge.DraftRepository, error) {
	return f.resolveRepo(id), nil
}

func (f *publicationRenameCleanupForge) ListMergeRequestsBySourceHeadBound(_ context.Context, repo forge.DraftRepository, ref string) ([]forge.DraftMergeRequest, error) {
	return f.boundList(repo, ref)
}

func (f *publicationRenameCleanupForge) ReadDraftRef(ctx context.Context, repo forge.DraftRepository, ref string) (string, bool, error) {
	return f.boundRef(ctx, repo, ref)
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
	for _, tc := range []struct {
		name               string
		check              string
		wantLists          int
		wantCreateAttempts int
		wantReason         string
	}{
		{name: "initial resolver", check: "resolve"},
		{name: "preflight listing", check: "list", wantLists: 1},
		{name: "driver pre-send with same-ref same-SHA replacement", check: "create", wantLists: 1, wantCreateAttempts: 1},
		{name: "observed draft then post-page rename", check: "matched rename", wantLists: 1, wantReason: "draft_preexisting_or_unverified"},
		{name: "observed draft then post-page 503", check: "matched transient", wantLists: 1, wantReason: "draft_preexisting_or_unverified"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newPublicationCIFixture(t, time.Minute)
			pending := commitPublicationRenameSend(t, f)
			original := newPublicationGitFixture(t, pending, true)
			replacement := newPublicationGitFixture(t, pending, true)
			host := &f.code.publicationForgeFixture
			draft := host.pr
			host.pr = forge.DraftMergeRequest{}
			if tc.check == "matched rename" || tc.check == "matched transient" {
				host.listedPR = &draft
			}
			consented := forge.DraftRepository{
				ID: pending.ForgeProjectID, Visibility: forge.RepositoryPrivate,
				Path: publicationRenameTestOldPath, TargetRef: pending.TargetRef,
			}
			replacementRepo := consented
			replacementRepo.ID++
			reposByID := map[int64]forge.DraftRepository{consented.ID: consented}
			gitByPath := map[string]*publicationGitFixture{consented.Path: original}
			reached := false
			rename := func() {
				current := reposByID[consented.ID]
				current.Path = publicationRenameTestNewPath
				reposByID[current.ID] = current
				reposByID[replacementRepo.ID] = replacementRepo
				gitByPath[current.Path] = original
				gitByPath[replacementRepo.Path] = replacement
				reached = true
			}
			checkRoute := func(repo forge.DraftRepository) error {
				current, ok := reposByID[repo.ID]
				if !ok || repo.Visibility != current.Visibility || repo.TargetRef != current.TargetRef {
					return forge.ErrDraftEvidence
				}
				if repo.Path != current.Path {
					return errors.Join(forge.ErrDraftRouteRenamed, forge.ErrDraftEvidence)
				}
				return nil
			}
			host.route = func(repo forge.DraftRepository, origin string) error {
				if repo != consented || origin != pending.ForgeOrigin {
					t.Fatalf("sender resolved %+v at %s, want %+v at %s", repo, origin, consented, pending.ForgeOrigin)
				}
				if tc.check == "resolve" {
					rename()
				}
				if err := checkRoute(repo); err != nil {
					return err
				}
				host.url = gitByPath[repo.Path].url
				return nil
			}
			code := &publicationRenameSenderForge{
				publicationCIForge: f.code,
				list: func(repo forge.DraftRepository, ref string) ([]forge.DraftMergeRequest, error) {
					if repo != consented || ref != pending.SourceRef {
						t.Fatalf("sender listed repo=%+v ref=%q", repo, ref)
					}
					if tc.check == "list" {
						rename()
					}
					if err := checkRoute(repo); err != nil {
						return nil, err
					}
					if host.listedPR == nil {
						return nil, nil
					}
					if tc.check == "matched rename" {
						rename()
					}
					err := checkRoute(repo)
					if tc.check == "matched transient" && host.lists == 1 {
						reached = true
						err = publicationRenameUnavailable{}
					}
					if err != nil {
						return nil, errors.Join(forge.ErrDraftListObservedMatch, err)
					}
					return []forge.DraftMergeRequest{*host.listedPR}, nil
				},
			}
			f.runtime.credential = publicationRenameCredential(t, pending, code)
			createMutations := 0
			host.create = func(repo forge.DraftRepository, in forge.DraftMergeRequestInput) (forge.DraftMergeRequest, error) {
				want := forge.DraftMergeRequestInput{
					PublicationID: pending.ID, SourceRef: pending.SourceRef, TargetRef: pending.TargetRef, HeadSHA: pending.NeutralSha,
				}
				if repo != consented || in != want {
					t.Fatalf("create routed to %+v with input %+v, want %+v with %+v", repo, in, consented, want)
				}
				if tc.check == "create" {
					rename()
					for _, id := range []int64{consented.ID, replacementRepo.ID} {
						current := reposByID[id]
						remote := pushbroker.ListRefsOptions{CloneURL: gitByPath[current.Path].url}
						tips, err := pushbroker.ReadEvalDraftTips(t.Context(), remote, in.SourceRef, in.TargetRef)
						if err != nil || tips.Source != in.HeadSHA || tips.Target != pending.GuardedTargetSha.String {
							t.Fatalf("repo %d at %q advertises %+v, err=%v", id, current.Path, tips, err)
						}
					}
				}
				if err := checkRoute(repo); err != nil {
					return forge.DraftMergeRequest{}, errors.Join(forge.ErrDraftPreSend, err)
				}
				createMutations++
				host.pr = draft
				return host.pr, nil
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
			if host.lists != tc.wantLists || host.creates != tc.wantCreateAttempts || createMutations != 0 ||
				host.pr.ID != 0 || host.labelled != 0 || host.closed != 0 {
				t.Fatalf("rename crossed a forge effect boundary: lists=%d create attempts=%d mutations=%d pr=%+v labels=%d closes=%d",
					host.lists, host.creates, createMutations, host.pr, host.labelled, host.closed)
			}
			assertPublicationRenameGitUnchanged(t, original, "original", pending.NeutralSha)
			assertPublicationRenameGitUnchanged(t, replacement, "replacement", pending.NeutralSha)
			assertRenamedPublicationNotDue(t, f, got)
			if tc.check == "create" {
				assertPublicationRenameReport(t, f, got)
			}
		})
	}
}

func assertPublicationRenameGitUnchanged(t *testing.T, git *publicationGitFixture, repo, wantTip string) {
	t.Helper()
	if attempts, deletes, tip := git.deleteAttempts.Load(), git.deletes.Load(), git.tip.Load(); attempts != 0 || deletes != 0 || tip != wantTip {
		t.Fatalf("%s Git fixture changed: delete attempts=%d deletes=%d tip=%v, want tip=%q", repo, attempts, deletes, tip, wantTip)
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
	for _, tc := range []struct {
		name          string
		wantReads     []string
		release       bool
		transientRead string
	}{
		{name: "empty bound listing then absent ref", wantReads: []string{"list", "ref"}, release: true},
		{name: "present ref", wantReads: []string{"list", "ref"}},
		{name: "nonempty listing", wantReads: []string{"list"}},
		{name: "incomplete listing", wantReads: []string{"list"}},
		{name: "wrong repository ID"},
		{name: "changed visibility"},
		{name: "transient list no retry", wantReads: []string{"list"}, transientRead: "list"},
		{name: "transient ref no retry", wantReads: []string{"list", "ref"}, transientRead: "ref"},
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
			if !before.Slot.Valid || before.CleanupVerified {
				t.Fatalf("fixture is missing a held, unverified slot: %+v", before)
			}
			original := newPublicationGitFixture(t, before, true)
			replacement := newPublicationGitFixture(t, before, true)
			originalTip, replacementTip := "", before.NeutralSha
			if tc.name == "present ref" {
				originalTip, replacementTip = before.NeutralSha, ""
			}
			original.tip.Store(originalTip)
			replacement.tip.Store(replacementTip)
			ctx := t.Context()
			for _, repo := range []struct {
				name string
				git  *publicationGitFixture
				tip  string
			}{
				{"original", original, originalTip},
				{"replacement", replacement, replacementTip},
			} {
				tip, present, err := pushbroker.ReadEvalTip(ctx, pushbroker.ListRefsOptions{CloneURL: repo.git.url}, before.SourceRef)
				if err != nil || tip != repo.tip || present != (repo.tip != "") {
					t.Fatalf("%s ref probe = (%q, %t, %v), want tip %q", repo.name, tip, present, err, repo.tip)
				}
			}

			f.code.url = original.url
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
			f.code.route = func(repo forge.DraftRepository, origin string) error {
				checkBinding(repo, before.SourceRef)
				if origin != before.ForgeOrigin {
					t.Fatalf("cleanup resolved forge origin %q, want %q", origin, before.ForgeOrigin)
				}
				return nil
			}
			unavailableRead := tc.transientRead
			code := &publicationRenameCleanupForge{
				publicationCIForge: f.code,
				resolveRepo: func(id int64) forge.DraftRepository {
					if id != before.ForgeProjectID {
						t.Fatalf("cleanup discovered repository ID %d, want %d", id, before.ForgeProjectID)
					}
					return resolved
				},
				boundList: func(repo forge.DraftRepository, ref string) ([]forge.DraftMergeRequest, error) {
					checkBinding(repo, ref)
					reads = append(reads, "list")
					if unavailableRead == "list" {
						unavailableRead = ""
						return nil, publicationRenameUnavailable{}
					}
					switch tc.name {
					case "nonempty listing":
						pr := f.code.pr
						pr.State = forge.MRStateClosed
						return []forge.DraftMergeRequest{pr}, nil
					case "incomplete listing":
						return nil, forge.ErrDraftEvidence
					}
					return nil, nil
				},
				boundRef: func(ctx context.Context, repo forge.DraftRepository, ref string) (string, bool, error) {
					checkBinding(repo, ref)
					reads = append(reads, "ref")
					if unavailableRead == "ref" {
						unavailableRead = ""
						return "", false, publicationRenameUnavailable{}
					}
					return pushbroker.ReadEvalTip(ctx, pushbroker.ListRefsOptions{CloneURL: original.url}, ref)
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
			if tc.release {
				if err := f.svc.VerifyPublicationCleanup(ctx, uuid.New(), before.ID, credential); err == nil {
					t.Fatal("non-owner verified rename cleanup")
				}
				if got := readPublicationRename(t, f); got != before || len(reads) != 0 {
					t.Fatalf("non-owner verification changed custody or read the forge: row=%+v reads=%v", got, reads)
				}
			}

			assertReleased := func(err error, row store.EvalPublication) {
				t.Helper()
				if err != nil || row.Stage != pubReleased || row.Slot.Valid || !row.CleanupVerified ||
					row.Generation != before.Generation+1 || row.PrID.Valid || row.PrNumber.Valid || row.PrNodeID.Valid {
					t.Fatalf("empty bound listing and absent ref did not release custody: row=%+v err=%v", row, err)
				}
			}
			err := f.svc.VerifyPublicationCleanup(ctx, before.OwnerUserID, before.ID, credential)
			got := readPublicationRename(t, f)
			if tc.release {
				assertReleased(err, got)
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
				t.Fatalf("first verification bound reads = %v, want %v", reads, tc.wantReads)
			}
			if tc.transientRead != "" {
				reads = nil
				err := f.svc.VerifyPublicationCleanup(ctx, before.OwnerUserID, before.ID, credential)
				if want := []string{"list", "ref"}; !slices.Equal(reads, want) {
					t.Fatalf("second verification bound reads = %v, want %v", reads, want)
				}
				assertReleased(err, readPublicationRename(t, f))
			}
			if f.code.creates != 0 || f.code.reads != 0 || f.code.closed != 0 || f.code.labelled != 0 {
				t.Fatalf("no-PR cleanup touched a draft: creates=%d reads=%d closes=%d labels=%d",
					f.code.creates, f.code.reads, f.code.closed, f.code.labelled)
			}
			assertPublicationRenameGitUnchanged(t, original, "original", originalTip)
			assertPublicationRenameGitUnchanged(t, replacement, "replacement", replacementTip)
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
