package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// CommitLookup is the optional read-only capability for verifying a pinned commit.
// LookupCommit takes a full 40-character lowercase hexadecimal SHA and returns it
// only if the requested repository's commit endpoint reports that exact SHA.
type CommitLookup interface {
	LookupCommit(ctx context.Context, projectID int64, sha string) (string, error)
}

// ErrCommitNotFound indicates that the commit endpoint returned HTTP 404.
var ErrCommitNotFound = errors.New("forge: commit not found")

const commitLookupOp = "lookup commit"

func (g *github) LookupCommit(ctx context.Context, projectID int64, sha string) (string, error) {
	return lookupExactCommit(ctx, projectID, sha, "github", g.githubGetBounded,
		"repositories/", "git/commits/", true)
}

func (g *gitLab) LookupCommit(ctx context.Context, projectID int64, sha string) (string, error) {
	return lookupExactCommit(ctx, projectID, sha, "gitlab", g.gitlabGetBounded,
		"", fmt.Sprintf("/projects/%d/repository/commits/", projectID), false)
}

func (f *forgejo) LookupCommit(ctx context.Context, projectID int64, sha string) (string, error) {
	return lookupExactCommit(ctx, projectID, sha, "forgejo", f.forgejoGetBounded,
		"/repositories/", "git/commits/", true)
}

func lookupExactCommit(ctx context.Context, projectID int64, sha, driver string, get boundedForgeGet, repoPrefix, commitPath string, useSHAField bool) (string, error) {
	if !isCommitSHA(sha) {
		return "", fmt.Errorf("%s: %s: expected a 40-character lowercase hexadecimal SHA", driver, commitLookupOp)
	}
	if projectID <= 0 {
		return "", fmt.Errorf("%s: %s: positive project ID required", driver, commitLookupOp)
	}
	var prefix string
	if repoPrefix != "" {
		repo, err := readRepositoryIdentity(ctx, get, commitLookupOp, fmt.Sprintf("%s%d", repoPrefix, projectID), projectID)
		if err != nil {
			return "", err
		}
		prefix, err = repo.slugPath(strings.TrimSuffix(repoPrefix, "repositories/"))
		if err != nil {
			return "", err
		}
		commitPath = prefix + "/" + commitPath
	}
	status, body, err := get(ctx, commitLookupOp, commitPath+sha, ancestryBodyLimit)
	if status == http.StatusNotFound {
		return "", ErrCommitNotFound
	}
	if err != nil {
		return "", err
	}
	var commit struct {
		SHA string `json:"sha"`
		ID  string `json:"id"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &commit) != nil {
		return "", fmt.Errorf("%s: %s: invalid commit response", driver, commitLookupOp)
	}
	got := commit.ID
	if useSHAField {
		got = commit.SHA
	}
	if got != sha {
		return "", fmt.Errorf("%s: %s: response does not identify the requested commit", driver, commitLookupOp)
	}
	if prefix != "" {
		// The slug may have been reassigned while the commit request was in flight.
		// Verify the original path still identifies the authorized numeric project.
		if _, err := readRepositoryIdentity(ctx, get, commitLookupOp, prefix, projectID); err != nil {
			return "", err
		}
	}
	return got, nil
}
