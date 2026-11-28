package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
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

type commitBoundedGet func(context.Context, string, string, int64) (int, []byte, error)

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

func lookupExactCommit(ctx context.Context, projectID int64, sha, driver string, get commitBoundedGet, repoPrefix, commitPath string, useSHAField bool) (string, error) {
	if !isCommitSHA(sha) {
		return "", fmt.Errorf("%s: %s: expected a 40-character lowercase hexadecimal SHA", driver, commitLookupOp)
	}
	if projectID <= 0 {
		return "", fmt.Errorf("%s: %s: positive project ID required", driver, commitLookupOp)
	}
	var prefix string
	if repoPrefix != "" {
		var err error
		prefix, err = commitRepoPath(ctx, projectID, driver, get, repoPrefix)
		if err != nil {
			return "", err
		}
		commitPath = prefix + commitPath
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
		status, body, err := get(ctx, commitLookupOp+" repository identity", strings.TrimSuffix(prefix, "/"), ancestryBodyLimit)
		if err != nil {
			return "", err
		}
		var repo struct {
			ID int64 `json:"id"`
		}
		if status != http.StatusOK || json.Unmarshal(body, &repo) != nil || repo.ID != projectID {
			return "", fmt.Errorf("%s: %s: repository identity changed", driver, commitLookupOp)
		}
	}
	return got, nil
}

// commitRepoPath resolves the numeric repository ID using the same bounded,
// redirect-refusing transport as the commit read.
func commitRepoPath(ctx context.Context, projectID int64, driver string, get commitBoundedGet, repoPrefix string) (string, error) {
	status, body, err := get(ctx, commitLookupOp+" repository", fmt.Sprintf("%s%d", repoPrefix, projectID), ancestryBodyLimit)
	if err != nil {
		return "", err
	}
	var repo struct {
		ID    int64  `json:"id"`
		Name  string `json:"name"`
		Owner struct {
			Login string `json:"login"`
		} `json:"owner"`
	}
	if status != http.StatusOK || json.Unmarshal(body, &repo) != nil || repo.ID != projectID ||
		!commitRepoSegment(repo.Owner.Login) || !commitRepoSegment(repo.Name) {
		return "", fmt.Errorf("%s: %s: invalid repository identity", driver, commitLookupOp)
	}
	return strings.TrimSuffix(repoPrefix, "repositories/") + "repos/" +
		url.PathEscape(repo.Owner.Login) + "/" + url.PathEscape(repo.Name) + "/", nil
}

func commitRepoSegment(s string) bool {
	return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\%")
}
