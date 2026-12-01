package forge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestScopeCredentialToRepoNarrowsAnAppDocumentAndLeavesAPATAlone(t *testing.T) {
	c, _ := appTestCredential(t)
	c.Repositories = []string{"widgets", "Gadgets"}
	doc := appTestDocument(t, c)

	scoped, err := ScopeCredentialToRepo(doc, "acme/gadgets")
	if err != nil {
		t.Fatal(err)
	}
	parsed, _, err := parseGitHubAppCredential(scoped)
	if err != nil {
		t.Fatalf("scoped document no longer parses: %v", err)
	}
	if !reflect.DeepEqual(parsed.Repositories, []string{"Gadgets"}) {
		t.Fatalf("scoped repositories = %v, want only the run's repository", parsed.Repositories)
	}
	if parsed.PrivateKey != c.PrivateKey || parsed.InstallationID != c.InstallationID || parsed.AppID != c.AppID {
		t.Fatal("scoping changed something other than the repository list")
	}

	if _, err = ScopeCredentialToRepo(doc, "acme/other"); !errors.Is(err, ErrRepoNotInConnection) {
		t.Fatalf("a repository off the connection's list was not refused: %v", err)
	}

	const pat = "ghp" + "_scopeFixtureNotARealToken000000000000"
	if got, err := ScopeCredentialToRepo(pat, "acme/anything"); err != nil || got != pat {
		t.Fatalf("a PAT must pass through unchanged, got %q, %v", got, err)
	}
}

// Each run's repository gets its own token, named to GitHub as a single repository, and a second run on
// the same repository reuses that token without another mint.
func TestResolveRepoGitCredentialMintsOneRepositoryPerToken(t *testing.T) {
	c, _ := appTestCredential(t)
	c.Repositories = []string{"widgets", "gadgets"}
	doc := appTestDocument(t, c)

	var mu sync.Mutex
	var requested [][]string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out any
		switch r.URL.Path {
		case "/app":
			out = map[string]any{"id": 42, "slug": "fixture-app"}
		case "/app/installations/73":
			out = map[string]any{"app_id": 42, "id": 73}
		case "/app/installations/73/access_tokens":
			var body struct {
				Repositories []string `json:"repositories"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.Repositories) != 1 {
				t.Errorf("mint body must name exactly one repository, got %v (%v)", body.Repositories, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			requested = append(requested, body.Repositories)
			n := len(requested)
			mu.Unlock()
			repos := []map[string]any{{"name": body.Repositories[0], "id": 100 + n}}
			out = map[string]any{"token": "ghs_" + body.Repositories[0] + "-fixture", "expires_at": time.Now().Add(time.Hour),
				"permissions": githubAppPermissions(), "repositories": repos}
		default:
			t.Errorf("unexpected App endpoint %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out)
	}))
	t.Cleanup(srv.Close)
	SetGitHubAppAPIForTesting(t, srv.URL)

	resolve := func(repo string) string {
		t.Helper()
		token, _, err := ResolveRepoGitCredentialWithExpiry(context.Background(), TypeGitHub, "https://github.com", doc, repo, 5*time.Second)
		if err != nil {
			t.Fatalf("resolve %s: %v", repo, err)
		}
		return token
	}
	widgets, gadgets := resolve("acme/widgets"), resolve("acme/gadgets")
	if widgets == gadgets || !strings.Contains(widgets, "widgets") || !strings.Contains(gadgets, "gadgets") {
		t.Fatalf("each repository must get its own token, got %q and %q", widgets, gadgets)
	}
	if again := resolve("acme/widgets"); again != widgets {
		t.Fatal("a second run on the same repository should reuse its token")
	}
	mu.Lock()
	defer mu.Unlock()
	if want := [][]string{{"widgets"}, {"gadgets"}}; !reflect.DeepEqual(requested, want) {
		t.Fatalf("mint requests = %v, want one per repository and no extra mint for the reuse", requested)
	}
}
