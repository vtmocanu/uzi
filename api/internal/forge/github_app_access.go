package forge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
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
	for id := range ids {
		var ruleset struct {
			ID           int64           `json:"id"`
			Target       string          `json:"target"`
			Enforcement  string          `json:"enforcement"`
			BypassActors json.RawMessage `json:"bypass_actors"`
			Rules        []struct {
				Type string `json:"type"`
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
			hasUpdate = hasUpdate || rule.Type == "update"
		}
		if !hasUpdate {
			appUnverified("ruleset has no update rule", "ruleset", id)
			return unknown, nil
		}
		// An absent bypass list is NOT the same as an empty one. GitHub returns
		// bypass_actors only to a caller with write access to the ruleset, and an
		// installation token holds none, so every App credential sees the field
		// omitted. The previous reading treated that omission as "protected, and
		// nobody can bypass", which reports Can* all false — and BlocksRun passes
		// on exactly that shape. So the unknown case did not cost extra work; it
		// CLEARED the guard. The guard's job is to fail closed: an unreadable
		// bypass list is unverified, and unverified is not safe. A deployment that
		// wants to accept the risk records it explicitly, per repo, rather than
		// having the driver decide on its behalf.
		// A bypass list that IS returned is honoured below, so an App granted
		// bypass is still reported accurately.
		if trimmed := bytes.TrimSpace(ruleset.BypassActors); len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			appUnverified("bypass_actors absent or null", "ruleset", id, "raw_len", len(trimmed))
			return unknown, nil
		}
		var actors []struct {
			ID   *int64 `json:"actor_id"`
			Type string `json:"actor_type"`
			Mode string `json:"bypass_mode"`
		}
		if err := json.Unmarshal(ruleset.BypassActors, &actors); err != nil {
			appUnverified("bypass_actors unparseable", "ruleset", id, "error", err)
			return unknown, nil
		}
		for _, actor := range actors {
			switch actor.Type {
			case "Integration":
				if actor.ID == nil || *actor.ID <= 0 {
					appUnverified("Integration bypass actor with no id", "ruleset", id)
					return unknown, nil
				}
				if *actor.ID == appID {
					switch actor.Mode {
					case "always":
						return BranchProtection{Protected: true, BotCanPush: true, BotCanMerge: true}, nil
					case "pull_request":
						return BranchProtection{Protected: true, BotCanMerge: true}, nil
					default:
						appUnverified("App bypass mode unrecognized", "ruleset", id, "mode", actor.Mode)
						return unknown, nil
					}
				}
			case "OrganizationAdmin", "RepositoryRole", "Team", "DeployKey", "User", "EnterpriseOwner", "EnterpriseRole":
				// Installation tokens are an Integration, not a member, team or key.
			default:
				appUnverified("unrecognized bypass actor type", "ruleset", id, "type", actor.Type)
				return unknown, nil
			}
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
