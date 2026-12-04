package forge

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"testing"
)

func TestGitHubAppBranchProtection(t *testing.T) {
	const effectiveUpdate = `[{"type":"update","ruleset_id":11}]`
	// current_user_can_bypass is what the guard reads. It is returned to an
	// installation token even though bypass_actors is withheld, which is the whole
	// reason the guard no longer depends on the list.
	const safeUpdate = `{"type":"update","parameters":{"update_allows_fetch_and_merge":false}}`
	const safe = `{"id":11,"target":"branch","enforcement":"active","rules":[` + safeUpdate + `],"current_user_can_bypass":"never"}`
	unknown := BranchProtection{Protected: true, ProtectionUnverified: true}
	tests := []struct {
		name      string
		effective string
		ruleset   string
		status    int
		want      BranchProtection
	}{
		{"cannot-bypass-verified", effectiveUpdate, safe, 200, BranchProtection{Protected: true}},
		// GitHub withholds bypass_actors from an installation token entirely. The
		// guard must still reach a verdict, which is why it reads
		// current_user_can_bypass instead: the same answer, in a field GitHub
		// actually returns to this credential kind.
		{"bypass-actors-withheld-but-can-bypass-never", effectiveUpdate, strings.Replace(safe, `"current_user_can_bypass":"never"`, `"current_user_can_bypass":"never","bypass_actors_absent":true`, 1), 200, BranchProtection{Protected: true}},
		{"can-bypass-always", effectiveUpdate, strings.Replace(safe, `"never"`, `"always"`, 1), 200, unknown},
		{"can-bypass-pull-requests-only", effectiveUpdate, strings.Replace(safe, `"never"`, `"pull_requests_only"`, 1), 200, unknown},
		{"can-bypass-exempt", effectiveUpdate, strings.Replace(safe, `"never"`, `"exempt"`, 1), 200, unknown},
		{"can-bypass-absent", effectiveUpdate, strings.Replace(safe, `,"current_user_can_bypass":"never"`, "", 1), 200, unknown},
		{"can-bypass-unknown-value", effectiveUpdate, strings.Replace(safe, `"never"`, `"sometimes"`, 1), 200, unknown},
		// On a fork, update_allows_fetch_and_merge lets the branch take upstream changes through the
		// merge-upstream endpoint, which an installation token with Contents write can call.
		{"fork-fetch-and-merge-is-not-proof", effectiveUpdate, strings.Replace(safe, safeUpdate, `{"type":"update","parameters":{"update_allows_fetch_and_merge":true}}`, 1), 200, unknown},
		// On a fork (the repository handler below says so) only an explicit false is evidence that the
		// exception is off. TestGitHubAppForkFlagEvidence covers the non-fork side.
		{"fork-fetch-and-merge-parameters-missing", effectiveUpdate, strings.Replace(safe, safeUpdate, `{"type":"update"}`, 1), 200, unknown},
		{"fork-fetch-and-merge-parameters-null", effectiveUpdate, strings.Replace(safe, safeUpdate, `{"type":"update","parameters":null}`, 1), 200, unknown},
		{"fork-fetch-and-merge-flag-missing", effectiveUpdate, strings.Replace(safe, safeUpdate, `{"type":"update","parameters":{}}`, 1), 200, unknown},
		{"fork-fetch-and-merge-flag-null", effectiveUpdate, strings.Replace(safe, safeUpdate, `{"type":"update","parameters":{"update_allows_fetch_and_merge":null}}`, 1), 200, unknown},
		{"unreadable-full-ruleset", effectiveUpdate, safe, 403, unknown},
		{"classic-protection-only", `[]`, "", 200, unknown},
		{"force-push-only-is-not-update-protection", `[{"type":"non_fast_forward","ruleset_id":11}]`, safe, 200, unknown},
		{"pr-required-still-allows-approved-merge", `[{"type":"pull_request","ruleset_id":11}]`, safe, 200, unknown},
		{"missing-ruleset-id", `[{"type":"update"}]`, safe, 200, unknown},
		{"wrong-ruleset-id", effectiveUpdate, strings.Replace(safe, `"id":11`, `"id":12`, 1), 200, unknown},
		{"inactive-full-ruleset", effectiveUpdate, strings.Replace(safe, `"active"`, `"evaluate"`, 1), 200, unknown},
		{"wrong-full-target", effectiveUpdate, strings.Replace(safe, `"branch"`, `"tag"`, 1), 200, unknown},
		{"missing-full-update-rule", effectiveUpdate, strings.Replace(safe, `"update"`, `"pull_request"`, 1), 200, unknown},
		{"malformed-effective-rules", `{`, safe, 200, unknown},
		{"malformed-full-ruleset", effectiveUpdate, `{`, 200, unknown},
		{"oversize-full-ruleset", effectiveUpdate, strings.Repeat(" ", int(objectResponseBytes)+1) + safe, 200, unknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := newMockGitHub(t, map[string]http.HandlerFunc{
				"/repos/acme/widgets": func(w http.ResponseWriter, _ *http.Request) {
					_, _ = fmt.Fprint(w, `{"id":7,"fork":true}`)
				},
				"/repos/acme/widgets/branches/main": func(w http.ResponseWriter, _ *http.Request) {
					_, _ = fmt.Fprint(w, `{"name":"main","protected":true}`)
				},
				"/repos/acme/widgets/rules/branches/main": func(w http.ResponseWriter, _ *http.Request) {
					_, _ = fmt.Fprint(w, tc.effective)
				},
				"/repos/acme/widgets/rulesets/11": func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Query().Get("includes_parents") != "true" {
						t.Error("inherited rulesets must be included")
					}
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprint(w, tc.ruleset)
				},
			})
			g := newGitHubRawDriver(t, m, "test-installation-credential")
			got, err := g.githubAppBranchProtection(context.Background(), 7, "main", 42)
			if err != nil {
				t.Fatalf("githubAppBranchProtection: %v", err)
			}
			if got != tc.want {
				t.Fatalf("protection = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// GitHub applies every matching ruleset, so one ruleset that says "never" proves nothing about the
// others. The verdict must not depend on which one the loop reaches first (rulesets arrive in a map).
func TestGitHubAppProtectionChecksEveryUpdateRuleset(t *testing.T) {
	const effective = `[{"type":"update","ruleset_id":11},{"type":"update","ruleset_id":12}]`
	ruleset := func(id int, bypass string) string {
		return fmt.Sprintf(`{"id":%d,"target":"branch","enforcement":"active","rules":[{"type":"update","parameters":{"update_allows_fetch_and_merge":false}}],"current_user_can_bypass":%q}`, id, bypass)
	}
	unknown := BranchProtection{Protected: true, ProtectionUnverified: true}
	tests := []struct {
		name string
		a, b string
		want BranchProtection
	}{
		{"both-never", "never", "never", BranchProtection{Protected: true}},
		{"first-never-second-always", "never", "always", unknown},
		{"first-always-second-never", "always", "never", unknown},
		{"first-never-second-absent", "never", "", unknown},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Repeat so the map's randomized iteration order cannot hide an order-dependent verdict.
			for range 20 {
				m := newMockGitHub(t, map[string]http.HandlerFunc{
					"/repos/acme/widgets/branches/main":       func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, `{"name":"main","protected":true}`) },
					"/repos/acme/widgets/rules/branches/main": func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, effective) },
					"/repos/acme/widgets/rulesets/11":         func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, ruleset(11, tc.a)) },
					"/repos/acme/widgets/rulesets/12":         func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, ruleset(12, tc.b)) },
				})
				g := newGitHubRawDriver(t, m, "test-installation-credential")
				got, err := g.githubAppBranchProtection(context.Background(), 7, "main", 42)
				if err != nil || got != tc.want {
					t.Fatalf("protection = %+v, %v; want %+v", got, err, tc.want)
				}
			}
		})
	}
}

// GitHub leaves update_allows_fetch_and_merge out of a non-fork repository's update rule, as on a live
// repository: `{"type":"update"}` with `"fork": false`. A missing flag is evidence only when GitHub
// confirms, for this same repository ID, that it is not a fork.
func TestGitHubAppForkFlagEvidence(t *testing.T) {
	unknown := BranchProtection{Protected: true, ProtectionUnverified: true}
	for _, tc := range []struct {
		name   string
		repo   string
		status int
		want   BranchProtection
	}{
		{"confirmed-non-fork", `{"id":7,"fork":false}`, 200, BranchProtection{Protected: true}},
		{"fork", `{"id":7,"fork":true}`, 200, unknown},
		{"fork-missing", `{"id":7}`, 200, unknown},
		{"fork-null", `{"id":7,"fork":null}`, 200, unknown},
		{"another-repository", `{"id":8,"fork":false}`, 200, unknown},
		{"repository-unreadable", `{}`, 403, unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := newMockGitHub(t, map[string]http.HandlerFunc{
				"/repos/acme/widgets": func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprint(w, tc.repo)
				},
				"/repos/acme/widgets/branches/main": func(w http.ResponseWriter, _ *http.Request) {
					_, _ = fmt.Fprint(w, `{"name":"main","protected":true}`)
				},
				"/repos/acme/widgets/rules/branches/main": func(w http.ResponseWriter, _ *http.Request) {
					_, _ = fmt.Fprint(w, `[{"type":"update","ruleset_id":11}]`)
				},
				"/repos/acme/widgets/rulesets/11": func(w http.ResponseWriter, _ *http.Request) {
					_, _ = fmt.Fprint(w, `{"id":11,"target":"branch","enforcement":"active","rules":[{"type":"update"}],"current_user_can_bypass":"never"}`)
				},
			})
			g := newGitHubRawDriver(t, m, "test-installation-credential")
			got, err := g.githubAppBranchProtection(context.Background(), 7, "main", 42)
			if err != nil || got != tc.want {
				t.Fatalf("protection = %+v, %v; want %+v", got, err, tc.want)
			}
		})
	}
}

// Rulesets are evaluated in ID order, so the first unverified one, and the diagnostic it logs, is the
// same on every run: here ruleset 11 is unverified and ruleset 12 is never read.
func TestGitHubAppProtectionEvaluatesRulesetsInIDOrder(t *testing.T) {
	const effective = `[{"type":"update","ruleset_id":12},{"type":"update","ruleset_id":11}]`
	for range 20 {
		var read []string
		m := newMockGitHub(t, map[string]http.HandlerFunc{
			"/repos/acme/widgets/branches/main":       func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, `{"name":"main","protected":true}`) },
			"/repos/acme/widgets/rules/branches/main": func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, effective) },
			"/repos/acme/widgets/rulesets/11": func(w http.ResponseWriter, _ *http.Request) {
				read = append(read, "11")
				_, _ = fmt.Fprint(w, `{"id":11,"target":"branch","enforcement":"active","rules":[{"type":"update","parameters":{"update_allows_fetch_and_merge":false}}],"current_user_can_bypass":"always"}`)
			},
			"/repos/acme/widgets/rulesets/12": func(w http.ResponseWriter, _ *http.Request) {
				read = append(read, "12")
				_, _ = fmt.Fprint(w, `{"id":12,"target":"branch","enforcement":"active","rules":[{"type":"update","parameters":{"update_allows_fetch_and_merge":false}}],"current_user_can_bypass":"never"}`)
			},
		})
		g := newGitHubRawDriver(t, m, "test-installation-credential")
		got, err := g.githubAppBranchProtection(context.Background(), 7, "main", 42)
		if err != nil || !got.ProtectionUnverified || strings.Join(read, ",") != "11" {
			t.Fatalf("protection = %+v, %v after reading rulesets %v; want unverified after reading only 11", got, err, read)
		}
	}
}

func TestGitHubAppUnprotectedBranchIsUnsafe(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusNotFound} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			m := newMockGitHub(t, map[string]http.HandlerFunc{
				"/repos/acme/widgets/branches/main": func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(status)
					_, _ = fmt.Fprint(w, `{"name":"main","protected":false}`)
				},
			})
			g := newGitHubRawDriver(t, m, "test-installation-credential")
			got, err := g.githubAppBranchProtection(context.Background(), 7, "main", 42)
			if err != nil || got.Protected || !got.WriteRoleCanPush || !got.WriteRoleCanMerge || got.ProtectionUnverified {
				t.Fatalf("an unprotected or absent branch must be unsafe: %+v, %v", got, err)
			}
		})
	}
}

func TestGitHubAppProtectionRefusesRulesRedirect(t *testing.T) {
	redirected := false
	m := newMockGitHub(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/branches/main": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"name":"main","protected":true}`)
		},
		"/repos/acme/widgets/rules/branches/main": func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, "/api/v3/other-branch", http.StatusFound)
		},
		"/other-branch": func(w http.ResponseWriter, _ *http.Request) {
			redirected = true
			_, _ = fmt.Fprint(w, `[]`)
		},
	})
	g := newGitHubRawDriver(t, m, "test-installation-credential")
	got, err := g.githubAppBranchProtection(context.Background(), 7, "main", 42)
	if err != nil || !got.ProtectionUnverified || redirected {
		t.Fatalf("redirected protection evidence must be refused: %+v, %v, followed=%v", got, err, redirected)
	}
}

func TestGitHubAppProtectionRejectsDifferentBranch(t *testing.T) {
	m := newMockGitHub(t, map[string]http.HandlerFunc{
		"/repos/acme/widgets/branches/main": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprint(w, `{"name":"renamed-main","protected":true}`)
		},
	})
	g := newGitHubRawDriver(t, m, "test-installation-credential")
	got, err := g.githubAppBranchProtection(context.Background(), 7, "main", 42)
	if err != nil || !got.ProtectionUnverified {
		t.Fatalf("another branch must not be accepted as protection evidence: %+v, %v", got, err)
	}
}
