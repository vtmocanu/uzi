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

// DefaultBranchLookup resolves the current default branch head for a numeric
// repository ID. Slug-based drivers verify that the exact path used for the
// branch read identifies that repository both before and after the read.
type DefaultBranchLookup interface {
	LookupDefaultBranchHead(ctx context.Context, projectID int64) (string, error)
}

const defaultBranchLookupOp = "lookup default branch head"

type repositoryIdentity struct {
	ID            int64  `json:"id"`
	Name          string `json:"name"`
	DefaultBranch string `json:"default_branch"`
	Owner         struct {
		Login string `json:"login"`
	} `json:"owner"`
}

func readRepositoryIdentity(ctx context.Context, get boundedForgeGet, op, path string, projectID int64) (repositoryIdentity, error) {
	operation := op + " repository identity"
	status, body, err := get(ctx, operation, path, ancestryBodyLimit)
	if err != nil {
		return repositoryIdentity{}, err
	}
	var repo repositoryIdentity
	if status != http.StatusOK || json.Unmarshal(body, &repo) != nil || repo.ID != projectID {
		return repositoryIdentity{}, fmt.Errorf("forge: %s: invalid or changed repository identity", operation)
	}
	return repo, nil
}

func (r repositoryIdentity) slugPath(prefix string) (string, error) {
	valid := func(s string) bool {
		return s != "" && s != "." && s != ".." && !strings.ContainsAny(s, "/\\%")
	}
	if !valid(r.Owner.Login) || !valid(r.Name) {
		return "", errors.New("forge: invalid repository slug")
	}
	return prefix + "repos/" + url.PathEscape(r.Owner.Login) + "/" + url.PathEscape(r.Name), nil
}

func (g *github) LookupDefaultBranchHead(ctx context.Context, projectID int64) (string, error) {
	return lookupDefaultBranchAtSlug(ctx, projectID, "github", "", g.githubGetBounded, g.branchHeadAt)
}

func (f *forgejo) LookupDefaultBranchHead(ctx context.Context, projectID int64) (string, error) {
	return lookupDefaultBranchAtSlug(ctx, projectID, "forgejo", "/", f.forgejoGetBounded, f.branchHeadAt)
}

func lookupDefaultBranchAtSlug(ctx context.Context, projectID int64, driver, prefix string, get boundedForgeGet, branchHeadAt func(context.Context, string, string) (string, error)) (string, error) {
	if projectID <= 0 {
		return "", errors.New("forge: lookup default branch head: positive project ID required")
	}
	repo, err := readRepositoryIdentity(ctx, get, defaultBranchLookupOp, fmt.Sprintf("%srepositories/%d", prefix, projectID), projectID)
	if err != nil {
		return "", err
	}
	if err := validateFullRef(driver, "refs/heads/"+repo.DefaultBranch); err != nil {
		return "", errors.New("forge: lookup default branch head: invalid default branch")
	}
	slug, err := repo.slugPath(prefix)
	if err != nil {
		return "", err
	}
	if _, err := readRepositoryIdentity(ctx, get, defaultBranchLookupOp, slug, projectID); err != nil {
		return "", err
	}
	sha, err := branchHeadAt(ctx, slug, repo.DefaultBranch)
	if err != nil {
		return "", err
	}
	if _, err := readRepositoryIdentity(ctx, get, defaultBranchLookupOp, slug, projectID); err != nil {
		return "", err
	}
	return sha, nil
}

func (g *gitLab) LookupDefaultBranchHead(ctx context.Context, projectID int64) (string, error) {
	if projectID <= 0 {
		return "", errors.New("forge: lookup default branch head: positive project ID required")
	}
	repo, err := readRepositoryIdentity(ctx, g.gitlabGetBounded, defaultBranchLookupOp, fmt.Sprintf("/projects/%d", projectID), projectID)
	if err != nil {
		return "", err
	}
	if err := validateFullRef("gitlab", "refs/heads/"+repo.DefaultBranch); err != nil {
		return "", errors.New("forge: lookup default branch head: invalid default branch")
	}
	return g.BranchHead(ctx, projectID, repo.DefaultBranch)
}
