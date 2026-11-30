package forge

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

func (g *github) draftNode(ctx context.Context, repo DraftRepository) (githubDraftRepo, error) {
	r, err := g.lookupDraftRepository(ctx, repo.ID)
	if err != nil {
		return githubDraftRepo{}, err
	}
	if !validDraftNodeID(r.NodeID) || !r.matchesDraftScope(repo) {
		return githubDraftRepo{}, ErrDraftEvidence
	}
	return r, nil
}

func validDraftNodeID(id string) bool {
	return id != "" && len(id) <= 256 && !strings.ContainsAny(id, " \t\n\r")
}

const draftNodePRFields = `
	id fullDatabaseId number url createdAt body state isDraft merged
	headRefName baseRefName headRefOid baseRefOid
	headRepository { id fullDatabaseId } baseRepository { id fullDatabaseId }
`

type githubDraftNodePR struct {
	ID, URL, Body, State                             string
	FullDatabaseID                                   json.Number
	Number                                           int64
	CreatedAt                                        time.Time
	IsDraft, Merged                                  *bool
	HeadRefName, BaseRefName, HeadRefOid, BaseRefOid string
	HeadRepository, BaseRepository                   *githubDraftNodeIdentity
}

type githubDraftNodeIdentity struct {
	ID             string
	FullDatabaseID json.Number
}

func (n githubDraftNodeIdentity) databaseID() int64 {
	id, err := n.FullDatabaseID.Int64()
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

func (p githubDraftNodePR) evidence() (DraftMergeRequest, error) {
	id, err := p.FullDatabaseID.Int64()
	if err != nil || !validDraftNodeID(p.ID) || p.BaseRepository == nil || p.HeadRepository == nil ||
		!validDraftNodeID(p.BaseRepository.ID) || !validDraftNodeID(p.HeadRepository.ID) || p.Merged == nil ||
		(p.State == "MERGED") != *p.Merged {
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	sourceID, targetID := p.HeadRepository.databaseID(), p.BaseRepository.databaseID()
	if sourceID == 0 || targetID == 0 {
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	state := strings.ToLower(p.State)
	if state == "merged" {
		state = "closed"
	}
	row := githubDraftPR{
		ID: id, Number: p.Number, NodeID: p.ID, HTMLURL: p.URL, State: state,
		Draft: p.IsDraft, Merged: p.Merged, CreatedAt: p.CreatedAt, Body: &p.Body,
		Head: &githubDraftSide{Ref: p.HeadRefName, SHA: p.HeadRefOid, Repo: &struct{ ID int64 }{sourceID}},
		Base: &githubDraftSide{Ref: p.BaseRefName, SHA: p.BaseRefOid, Repo: &struct{ ID int64 }{targetID}},
	}
	return row.evidence(DraftRepository{ID: targetID})
}

func (g *github) createDraftByNode(ctx context.Context, repo DraftRepository, r githubDraftRepo, in DraftMergeRequestInput, head, base string) (DraftMergeRequest, error) {
	const mutation = `mutation($repository: ID!, $headRepository: ID!, $head: String!, $base: String!, $title: String!, $body: String!) {
		createPullRequest(input: {repositoryId: $repository, headRepositoryId: $headRepository,
			headRefName: $head, baseRefName: $base, title: $title, body: $body, draft: true}) {
			pullRequest { ` + draftNodePRFields + ` }
		}
	}`
	envelope, err := g.draftGraphQLEnvelope(ctx, mutation, map[string]string{
		"repository": r.NodeID, "headRepository": r.NodeID, "head": head, "base": base,
		"title": evaluationDraftNotice, "body": evaluationDraftNotice + "\n\n" + draftMarker(in.PublicationID),
	}, objectResponseBytes)
	if err != nil {
		return DraftMergeRequest{}, err
	}
	var data struct {
		CreatePullRequest *struct{ PullRequest *githubDraftNodePR }
	}
	rawData := strings.TrimSpace(string(envelope.Data))
	if rawData != "" && json.Unmarshal(envelope.Data, &data) != nil {
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	if data.CreatePullRequest == nil {
		if definitiveDraftGraphQLRefusal(envelope.Errors) {
			return DraftMergeRequest{}, ErrDraftRefused
		}
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	if data.CreatePullRequest.PullRequest == nil {
		return DraftMergeRequest{}, ErrDraftEvidence
	}
	pr := data.CreatePullRequest.PullRequest
	got, err := pr.evidence()
	if err != nil {
		return DraftMergeRequest{}, err
	}
	if pr.HeadRepository.ID != r.NodeID || pr.BaseRepository.ID != r.NodeID ||
		got.SourceRepositoryID != repo.ID || got.TargetRepositoryID != repo.ID ||
		got.SourceRef != in.SourceRef || got.TargetRef != in.TargetRef || got.HeadSHA != in.HeadSHA ||
		got.PublicationID != in.PublicationID || !got.Draft || got.State != MRStateOpened {
		return got, errors.Join(ErrDraftEvidence, ErrDraftEvidenceConflict)
	}
	if len(envelope.Errors) != 0 {
		return got, ErrDraftEvidence
	}
	return got, nil
}

func definitiveDraftGraphQLRefusal(errs []graphqlError) bool {
	if len(errs) != 1 {
		return false
	}
	e := errs[0]
	return (e.Type == "FORBIDDEN" || e.Type == "UNPROCESSABLE") &&
		e.Message == "Draft pull requests are not supported in this repository."
}

const draftRepositoryNodeFields = `id fullDatabaseId nameWithOwner visibility defaultBranchRef { name }`

type githubDraftRepositoryNode struct {
	githubDraftNodeIdentity
	NameWithOwner, Visibility string
	DefaultBranchRef          *struct{ Name string }
}

func (n *githubDraftRepositoryNode) matches(repo DraftRepository, r githubDraftRepo) bool {
	return n != nil && n.ID == r.NodeID && n.databaseID() == repo.ID &&
		strings.EqualFold(n.Visibility, string(repo.Visibility)) &&
		(repo.Path == "" || n.NameWithOwner == repo.Path) &&
		(repo.TargetRef == "" || n.DefaultBranchRef != nil && "refs/heads/"+n.DefaultBranchRef.Name == repo.TargetRef)
}

func (g *github) ListMergeRequestsBySourceHeadBound(ctx context.Context, repo DraftRepository, sourceRef string) ([]DraftMergeRequest, error) {
	head, ok := draftBranch(sourceRef)
	if !ok {
		return nil, ErrDraftEvidence
	}
	r, err := g.draftNode(ctx, repo)
	if err != nil {
		return nil, err
	}
	const query = `query($repository: ID!, $head: String!, $after: String) {
		node(id: $repository) { ... on Repository {
			` + draftRepositoryNodeFields + `
			pullRequests(headRefName: $head, first: 100, after: $after) {
				nodes { ` + draftNodePRFields + ` }
				pageInfo { hasNextPage endCursor }
			}
		} }
	}`
	var after *string
	cursors := make(map[string]bool)
	seen := make(map[int64]bool)
	seenIDs := make(map[int64]bool)
	seenNodes := make(map[string]bool)
	var out []DraftMergeRequest
	for range draftPageLimit {
		var data struct {
			Node *struct {
				githubDraftRepositoryNode
				PullRequests *struct {
					Nodes    []*githubDraftNodePR
					PageInfo struct {
						HasNextPage *bool
						EndCursor   *string
					}
				}
			}
		}
		envelope, err := g.draftGraphQLEnvelope(ctx, query, map[string]any{"repository": r.NodeID, "head": head, "after": after}, draftPageBytes)
		if err != nil {
			return nil, err
		}
		if len(envelope.Errors) != 0 || json.Unmarshal(envelope.Data, &data) != nil ||
			data.Node == nil || !data.Node.matches(repo, r) || data.Node.PullRequests == nil {
			return nil, ErrDraftEvidence
		}
		page := data.Node.PullRequests
		if page.Nodes == nil || len(page.Nodes) > githubPerPage || page.PageInfo.HasNextPage == nil {
			return nil, ErrDraftEvidence
		}
		for _, p := range page.Nodes {
			if p == nil {
				return nil, ErrDraftEvidence
			}
			pr, err := p.evidence()
			if err != nil || p.BaseRepository.ID != r.NodeID || pr.TargetRepositoryID != repo.ID ||
				pr.SourceRef != sourceRef || seen[pr.IID] || seenIDs[pr.ID] || seenNodes[pr.NodeID] {
				return nil, ErrDraftEvidence
			}
			seen[pr.IID], seenIDs[pr.ID], seenNodes[pr.NodeID] = true, true, true
			sameNode, sameID := p.HeadRepository.ID == r.NodeID, pr.SourceRepositoryID == repo.ID
			if sameNode != sameID {
				return nil, ErrDraftEvidence
			}
			if sameNode {
				out = append(out, pr)
			}
		}
		if !*page.PageInfo.HasNextPage {
			return out, nil
		}
		after = page.PageInfo.EndCursor
		if len(page.Nodes) == 0 || after == nil || *after == "" || len(*after) > 4096 || cursors[*after] {
			return nil, ErrDraftEvidence
		}
		cursors[*after] = true
	}
	return nil, ErrDraftEvidence
}

func (g *github) ReadDraftRef(ctx context.Context, repo DraftRepository, ref string) (string, bool, error) {
	if _, ok := draftBranch(ref); !ok {
		return "", false, ErrDraftEvidence
	}
	r, err := g.draftNode(ctx, repo)
	if err != nil {
		return "", false, err
	}
	const query = `query($repository: ID!, $ref: String!) {
		node(id: $repository) { ... on Repository {
			` + draftRepositoryNodeFields + `
			ref(qualifiedName: $ref) { name prefix target { __typename oid } }
		} }
	}`
	var data struct {
		Node *struct {
			githubDraftRepositoryNode
			Ref json.RawMessage
		}
	}
	if err := g.draftGraphQL(ctx, query, map[string]string{"repository": r.NodeID, "ref": ref}, &data); err != nil {
		return "", false, err
	}
	if data.Node == nil || !data.Node.matches(repo, r) || len(data.Node.Ref) == 0 {
		return "", false, ErrDraftEvidence
	}
	if string(data.Node.Ref) == "null" {
		return "", false, nil
	}
	var observation struct {
		Name, Prefix string
		Target       struct {
			Type string `json:"__typename"`
			OID  string
		}
	}
	if json.Unmarshal(data.Node.Ref, &observation) != nil || observation.Prefix != "refs/heads/" ||
		observation.Prefix+observation.Name != ref || observation.Target.Type != "Commit" || !isCommitSHA(observation.Target.OID) {
		return "", false, ErrDraftEvidence
	}
	return observation.Target.OID, true, nil
}

var _ DraftEvidenceReader = (*github)(nil)
