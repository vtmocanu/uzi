package forge

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strconv"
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

// installationRepo is a repository the fixture installation holds.
type installationRepo struct {
	name, fullName string
	id             int64
}

// scopedMintServer is an App fixture that mints by repository ID. answer picks what the access-token
// response reports for a requested ID, so a test can make GitHub return the wrong repository.
type scopedMintServer struct {
	mu        sync.Mutex
	requested [][]int64
	names     [][]string
}

func newScopedMintServer(t *testing.T, answer func(id int64) installationRepo) *scopedMintServer {
	t.Helper()
	s := &scopedMintServer{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var out any
		switch r.URL.Path {
		case "/app":
			out = map[string]any{"id": 42, "slug": "fixture-app"}
		case "/app/installations/73":
			out = map[string]any{"app_id": 42, "id": 73}
		case "/app/installations/73/access_tokens":
			var body struct {
				Repositories  []string `json:"repositories"`
				RepositoryIDs []int64  `json:"repository_ids"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil || len(body.RepositoryIDs) != 1 {
				t.Errorf("mint body must name exactly one repository ID, got %v (%v)", body.RepositoryIDs, err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			s.mu.Lock()
			s.requested = append(s.requested, body.RepositoryIDs)
			s.names = append(s.names, body.Repositories)
			s.mu.Unlock()
			repo := answer(body.RepositoryIDs[0])
			out = map[string]any{"token": "ghs_" + repo.name + "-" + strconv.FormatInt(body.RepositoryIDs[0], 10), "expires_at": time.Now().Add(time.Hour),
				"permissions": githubAppPermissions(), "repositories": []map[string]any{{"name": repo.name, "full_name": repo.fullName, "id": repo.id}}}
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
	return s
}

// acmeInstallation answers like GitHub for an installation on "acme" holding widgets (1) and gadgets (2).
func acmeInstallation(id int64) installationRepo {
	switch id {
	case 1:
		return installationRepo{"widgets", "acme/widgets", 1}
	case 2:
		return installationRepo{"gadgets", "acme/gadgets", 2}
	}
	return installationRepo{"widgets", "acme/widgets", 1}
}

func appRepo(path string, id int64) GitRepo {
	return GitRepo{Path: path, ID: id, CloneURL: "https://github.com/" + path + ".git"}
}

// Each run's repository gets its own token, minted by repository ID, and a second run on the same
// repository reuses that token without another mint.
func TestResolveRepoGitCredentialMintsOneRepositoryPerToken(t *testing.T) {
	c, _ := appTestCredential(t)
	c.Repositories = []string{"widgets", "gadgets"}
	doc := appTestDocument(t, c)
	srv := newScopedMintServer(t, acmeInstallation)

	resolve := func(repo GitRepo) string {
		t.Helper()
		token, _, err := ResolveRepoGitCredentialWithExpiry(context.Background(), TypeGitHub, "https://github.com", doc, repo, 5*time.Second)
		if err != nil {
			t.Fatalf("resolve %s: %v", repo.Path, err)
		}
		return token
	}
	widgets, gadgets := resolve(appRepo("acme/widgets", 1)), resolve(appRepo("acme/gadgets", 2))
	if widgets == gadgets || !strings.Contains(widgets, "widgets") || !strings.Contains(gadgets, "gadgets") {
		t.Fatalf("each repository must get its own token, got %q and %q", widgets, gadgets)
	}
	if again := resolve(appRepo("acme/widgets", 1)); again != widgets {
		t.Fatal("a second run on the same repository should reuse its token")
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if want := [][]int64{{1}, {2}}; !reflect.DeepEqual(srv.requested, want) {
		t.Fatalf("mint requests = %v, want one per repository ID and no extra mint for the reuse", srv.requested)
	}
	for _, names := range srv.names {
		if len(names) != 0 {
			t.Fatalf("a repository-scoped mint also named repositories %v; the ID alone must select it", names)
		}
	}
}

// The token is bound to the exact repository: a same-name repository under another owner, a
// response carrying another repository's ID or owner, a missing ID and a non-canonical Git
// destination all fail closed with no token returned.
func TestResolveRepoGitCredentialRefusesAnotherRepository(t *testing.T) {
	c, _ := appTestCredential(t)
	doc := appTestDocument(t, c) // lists "widgets" only
	for name, tc := range map[string]struct {
		repo   GitRepo
		answer func(int64) installationRepo
	}{
		// "other/widgets" passes the name list. GitHub can only return the installation's own widgets.
		"same name, another owner": {appRepo("other/widgets", 99), acmeInstallation},
		"response carries the wrong id": {appRepo("acme/widgets", 1), func(int64) installationRepo {
			return installationRepo{"widgets", "acme/widgets", 7}
		}},
		"response carries another owner": {appRepo("acme/widgets", 1), func(int64) installationRepo {
			return installationRepo{"widgets", "other/widgets", 1}
		}},
		"response full name is not owner/name": {appRepo("acme/widgets", 1), func(int64) installationRepo {
			return installationRepo{"widgets", "widgets", 1}
		}},
		"no repository id":       {GitRepo{Path: "acme/widgets", CloneURL: "https://github.com/acme/widgets.git"}, acmeInstallation},
		"clone URL another repo": {GitRepo{Path: "acme/widgets", ID: 1, CloneURL: "https://github.com/acme/gadgets.git"}, acmeInstallation},
		"clone URL other host":   {GitRepo{Path: "acme/widgets", ID: 1, CloneURL: "https://google.com/acme/widgets.git"}, acmeInstallation},
		"clone URL plain http":   {GitRepo{Path: "acme/widgets", ID: 1, CloneURL: "http://github.com/acme/widgets.git"}, acmeInstallation},
		"clone URL userinfo":     {GitRepo{Path: "acme/widgets", ID: 1, CloneURL: "https://u@github.com/acme/widgets.git"}, acmeInstallation},
		"clone URL query":        {GitRepo{Path: "acme/widgets", ID: 1, CloneURL: "https://github.com/acme/widgets.git?x=1"}, acmeInstallation},
		"clone URL port":         {GitRepo{Path: "acme/widgets", ID: 1, CloneURL: "https://github.com:8443/acme/widgets.git"}, acmeInstallation},
	} {
		t.Run(name, func(t *testing.T) {
			newScopedMintServer(t, tc.answer)
			token, expires, err := ResolveRepoGitCredentialWithExpiry(context.Background(), TypeGitHub, "https://github.com", doc, tc.repo, 5*time.Second)
			if !errors.Is(err, ErrRepoIdentityMismatch) || token != "" || !expires.IsZero() {
				t.Fatalf("resolve = %q, %v; want ErrRepoIdentityMismatch and no token", token, err)
			}
		})
	}
	// The happy path through the same fixture, so the refusals above are not a broken server.
	newScopedMintServer(t, acmeInstallation)
	if _, _, err := ResolveRepoGitCredentialWithExpiry(context.Background(), TypeGitHub, "https://github.com", doc, appRepo("acme/widgets", 1), 5*time.Second); err != nil {
		t.Fatalf("the matching repository was refused: %v", err)
	}
}

// Artifact scrubbing covers the tokens minted by repository-scoped providers, not only the
// connection-wide one.
func TestConnectionSecretValuesCoverRepositoryScopedTokens(t *testing.T) {
	c, _ := appTestCredential(t)
	c.Repositories = []string{"widgets", "gadgets"}
	doc := appTestDocument(t, c)
	newScopedMintServer(t, acmeInstallation)
	var tokens []string
	for _, repo := range []GitRepo{appRepo("acme/widgets", 1), appRepo("acme/gadgets", 2)} {
		token, _, err := ResolveRepoGitCredentialWithExpiry(context.Background(), TypeGitHub, "https://github.com", doc, repo, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		tokens = append(tokens, token)
	}
	values := ConnectionSecretValues(doc)
	for _, token := range tokens {
		if !containsAppTestSecret(values, token) {
			t.Fatal("artifact scrubbing omitted a repository-scoped installation token")
		}
	}

	// Filling the cache with providers that hold no token evicts those, not the live ones.
	for i := range githubAppCacheLimit {
		filler := c
		filler.Repositories = []string{"filler" + strconv.Itoa(i)}
		if _, err := githubAppProvider(appTestDocument(t, filler), time.Second); err != nil {
			t.Fatal(err)
		}
	}
	values = ConnectionSecretValues(doc)
	for _, token := range tokens {
		if !containsAppTestSecret(values, token) {
			t.Fatal("a full cache evicted a provider whose token is still valid")
		}
	}
}
