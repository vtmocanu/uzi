package forge

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
)

// appUnverified records WHY the App protection read came back unverified. Every
// unknown return in githubAppBranchProtection means the same thing to the caller
// (fail closed), but they mean very different things to an operator reading
// "could not verify push/merge rights": a missing ruleset, an unreadable one, and
// an unparseable response each need a different fix. Logging the reason turns that
// message from a guess into a pointer.
func appUnverified(reason string, attrs ...any) {
	slog.Warn("forge: App branch protection unverified", append([]any{"reason", reason}, attrs...)...)
}

// githubAppBranchProtection keeps installation credentials out of the PAT's
// role-based protection assumptions. A PR requirement alone still permits a
// writer to merge an approved PR, and non_fast_forward only forbids force-push.
// An effective update restriction must exclude this App from its bypass list.
// Omitted bypass_actors means GitHub withheld it, not that nobody can bypass.
func (g *github) githubAppBranchProtection(ctx context.Context, projectID int64, branch string, appID int64) (BranchProtection, error) {
	unknown := BranchProtection{Protected: true, ProtectionUnverified: true}
	if appID <= 0 || branch == "" {
		return unknown, errors.New("github: invalid App branch protection identity")
	}
	slug, err := g.repoSlugFor(ctx, projectID)
	if err != nil {
		return unknown, err
	}
	b, resp, err := g.client.Repositories.GetBranch(ctx, slug.owner, slug.repo, branch, 0)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusNotFound {
			return BranchProtection{WriteRoleCanPush: true, WriteRoleCanMerge: true}, nil
		}
		return unknown, g.wrapErr("App branch protection", err)
	}
	if !b.GetProtected() {
		return BranchProtection{WriteRoleCanPush: true, WriteRoleCanMerge: true}, nil
	}
	if b.GetName() != branch {
		appUnverified("branch name mismatch", "want", branch, "got", b.GetName())
		return unknown, nil
	}

	base := fmt.Sprintf("repos/%s/%s/", url.PathEscape(slug.owner), url.PathEscape(slug.repo))
	var effective []struct {
		Type      string `json:"type"`
		RulesetID int64  `json:"ruleset_id"`
	}
	if err := g.githubAppAccessJSON(ctx, base+"rules/branches/"+url.PathEscape(branch), &effective); err != nil {
		appUnverified("effective rules unreadable", "error", err, "owner", slug.owner, "repo", slug.repo, "branch", branch)
		return unknown, nil
	}
	ids := make(map[int64]struct{})
	for _, rule := range effective {
		if rule.Type == "update" {
			if rule.RulesetID <= 0 {
				return unknown, nil
			}
			ids[rule.RulesetID] = struct{}{}
		}
	}
	// Bound the number of follow-up calls even for a malformed upstream response.
	if len(ids) == 0 || len(ids) > 64 {
		appUnverified("no usable update ruleset", "ids", len(ids), "effective_rules", len(effective))
		return unknown, nil
	}
	// notFork is read at most once, and only when an update rule leaves out the fork exception flag.
	// GitHub omits the parameter from a non-fork repository's update rule (verified on a live
	// repository), so its absence is evidence only together with an explicit "fork": false for this
	// same repository ID.
	var forkRead, notFork bool
	repoIsNotFork := func() bool {
		if !forkRead {
			forkRead = true
			var repo struct {
				ID   int64 `json:"id"`
				Fork *bool `json:"fork"`
			}
			notFork = g.githubAppAccessJSON(ctx, strings.TrimSuffix(base, "/"), &repo) == nil &&
				repo.ID == projectID && repo.Fork != nil && !*repo.Fork
		}
		return notFork
	}
	// Evaluate in a fixed order so the first unverified ruleset, and its diagnostic, is the same on every run.
	sorted := slices.Sorted(maps.Keys(ids))
	for _, id := range sorted {
		var ruleset struct {
			ID                   int64  `json:"id"`
			Target               string `json:"target"`
			Enforcement          string `json:"enforcement"`
			CurrentUserCanBypass string `json:"current_user_can_bypass"`
			Rules                []struct {
				Type       string `json:"type"`
				Parameters *struct {
					UpdateAllowsFetchAndMerge *bool `json:"update_allows_fetch_and_merge"`
				} `json:"parameters"`
			} `json:"rules"`
		}
		path := fmt.Sprintf("%srulesets/%d?includes_parents=true", base, id)
		if err := g.githubAppAccessJSON(ctx, path, &ruleset); err != nil {
			appUnverified("ruleset unreadable", "ruleset", id, "error", err)
			return unknown, nil
		}
		if ruleset.ID != id || ruleset.Target != "branch" || ruleset.Enforcement != "active" {
			appUnverified("ruleset identity or enforcement mismatch", "want_id", id, "got_id", ruleset.ID,
				"target", ruleset.Target, "enforcement", ruleset.Enforcement)
			return unknown, nil
		}
		hasUpdate := false
		for _, rule := range ruleset.Rules {
			if rule.Type != "update" {
				continue
			}
			hasUpdate = true
			// On a fork this flag lets the branch take upstream changes, and an installation token
			// with Contents write can do that through the merge-upstream endpoint, so "cannot
			// bypass" no longer means "cannot move the branch". The exception is off only on an explicit
			// false, or when the flag is missing or null on a repository GitHub confirms is not a fork.
			switch {
			case rule.Parameters != nil && rule.Parameters.UpdateAllowsFetchAndMerge != nil:
				if *rule.Parameters.UpdateAllowsFetchAndMerge {
					appUnverified("update rule allows fetch and merge", "ruleset", id)
					return unknown, nil
				}
			case !repoIsNotFork():
				appUnverified("update rule does not state update_allows_fetch_and_merge and the repository is not confirmed as a non-fork", "ruleset", id)
				return unknown, nil
			}
		}
		if !hasUpdate {
			appUnverified("ruleset has no update rule", "ruleset", id)
			return unknown, nil
		}
		// GitHub will not show an installation token the bypass_actors list: it is
		// withheld from any caller without write access to the ruleset, which an App
		// can never hold. Reading that omission as "protected, nobody can bypass"
		// cleared the guard (Can* all false is the shape BlocksRun treats as safe),
		// which is the fail-open this driver used to have.
		//
		// The question the guard actually needs answered is "can THIS credential
		// bypass", and GitHub answers it directly in current_user_can_bypass on this
		// same response. It is returned to installation tokens — verified against a
		// live App on a repo whose bypass_actors is withheld — so the list is no
		// longer load-bearing.
		//
		// Only "never" is proof. Every other value, and an absent one, means the
		// credential may reach the branch and stays unverified.
		switch ruleset.CurrentUserCanBypass {
		case "never":
			// Verified for THIS ruleset only. GitHub applies every matching ruleset, so the
			// branch counts as protected once all of them have said "never", below the loop.
			continue
		case "":
			appUnverified("current_user_can_bypass absent", "ruleset", id)
			return unknown, nil
		default:
			appUnverified("credential can bypass the ruleset", "ruleset", id, "can_bypass", ruleset.CurrentUserCanBypass)
			return unknown, nil
		}
	}
	return BranchProtection{Protected: true}, nil
}

// Use the driver's authenticated client so installation-token renewal also
// applies here. Bodies and upstream error messages never escape this helper.
func (g *github) githubAppAccessJSON(ctx context.Context, path string, out any) error {
	req, err := g.client.NewRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return errors.New("github: cannot construct App protection request")
	}
	client := *g.client.Client()
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("github: App protection request failed")
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return errors.New("github: App protection is unreadable")
	}
	body, err := readBounded(resp.Body, objectResponseBytes)
	if err != nil {
		return errors.New("github: App protection response exceeds bounds")
	}
	if err := json.Unmarshal(body, out); err != nil {
		return errors.New("github: invalid App protection response")
	}
	return nil
}
