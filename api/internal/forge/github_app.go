package forge

// GitHub App keys remain in the API's encrypted connection credential. Only
// downscoped, expiring installation tokens may cross the worker boundary.
import (
	"bytes"
	"context"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
)

// GitHubAppCredential is sealed using the existing connection secretbox. It is
// accepted only for GitHub connections and is never returned by a read endpoint.
type GitHubAppCredential struct {
	AuthType       string   `json:"auth_type"`
	AppID          string   `json:"app_id"`
	InstallationID int64    `json:"installation_id"`
	PrivateKey     string   `json:"private_key"`
	Repositories   []string `json:"repositories"`
}

var appRepoName = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,100}$`)

func IsGitHubAppCredential(credential string) bool {
	return strings.HasPrefix(strings.TrimSpace(credential), "{")
}

// ConnectionSecretValues lets API-side evidence scrubbers cover App keys and minted tokens without
// returning plaintext credentials to their callers. For an App connection it covers the stored
// document, its PEM key and key lines, and the recent JWTs and held tokens of every provider for
// this connection still in the provider cache: the connection-wide provider and each
// repository-scoped one. When the cache passes githubAppCacheLimit entries it drops providers with
// no live token first. Only if every entry still holds a live token is the cache cleared, and a
// token minted by a provider dropped then is no longer listed, though it stays valid until expiry.
func ConnectionSecretValues(credential string) []string {
	values := []string{credential}
	if IsGitHubAppCredential(credential) {
		if provider, err := githubAppProvider(credential, 15*time.Second); err == nil {
			values = append(values, provider.secretValues()...)
			for _, line := range strings.Split(provider.config.PrivateKey, "\n") {
				if len(line) >= 16 {
					values = append(values, line)
				}
			}
		}
		for _, provider := range repoProvidersFor(credential) {
			values = append(values, provider.secretValues()...)
		}
	}
	return values
}

// repoProvidersFor returns the cached repository-scoped providers minted from one stored credential.
func repoProvidersFor(credential string) []*githubAppAuth {
	base := githubAppCacheKey(credential)
	githubAppCache.Lock()
	defer githubAppCache.Unlock()
	var providers []*githubAppAuth
	for _, p := range githubAppCache.entries {
		if p.repoID > 0 && p.baseKey == base {
			providers = append(providers, p)
		}
	}
	return providers
}

func parseGitHubAppCredential(value string) (GitHubAppCredential, *rsa.PrivateKey, error) {
	var c GitHubAppCredential
	d := json.NewDecoder(strings.NewReader(value))
	d.DisallowUnknownFields()
	if len(value) > 64<<10 || d.Decode(&c) != nil || d.Decode(new(any)) != io.EOF {
		return c, nil, errors.New("github app: invalid credential document")
	}
	id, err := strconv.ParseInt(c.AppID, 10, 64)
	if err != nil || id <= 0 || c.AuthType != "github_app" || c.InstallationID <= 0 || len(c.Repositories) == 0 || len(c.Repositories) > 100 {
		return c, nil, errors.New("github app: positive App and installation IDs and explicit repositories are required")
	}
	seen := map[string]bool{}
	for _, name := range c.Repositories {
		if !appRepoName.MatchString(name) || name == "." || name == ".." || seen[strings.ToLower(name)] {
			return c, nil, errors.New("github app: invalid or duplicate repository name")
		}
		seen[strings.ToLower(name)] = true
	}
	block, rest := pem.Decode([]byte(c.PrivateKey))
	if block == nil || len(bytes.TrimSpace(rest)) != 0 {
		return c, nil, errors.New("github app: an RSA PEM private key is required")
	}
	var key *rsa.PrivateKey
	switch block.Type {
	case "RSA PRIVATE KEY":
		key, err = x509.ParsePKCS1PrivateKey(block.Bytes)
	case "PRIVATE KEY":
		var parsed any
		parsed, err = x509.ParsePKCS8PrivateKey(block.Bytes)
		key, _ = parsed.(*rsa.PrivateKey)
	}
	if err != nil || key == nil || key.N.BitLen() < 2048 || key.Validate() != nil {
		return c, nil, errors.New("github app: a valid RSA key of at least 2048 bits is required")
	}
	return c, key, nil
}

// githubAppPermissions is the exact permission map uzi requests when it mints an
// installation token, and the map the minted token must come back holding.
//
// There is no administration permission. The branch-protection check
// (github_app_access.go) reads effective rules, rulesets by ID and
// current_user_can_bypass with metadata:read alone: verified on a live private,
// organization-owned repository with a token minted without administration:read.
// bypass_actors stays withheld from an installation token either way, so the check
// decides from current_user_can_bypass and treats anything but "never" as unverified.
func githubAppPermissions() map[string]string {
	return map[string]string{"contents": "write", "issues": "write", "pull_requests": "write", "metadata": "read", "actions": "read", "checks": "read", "statuses": "read"}
}

// ErrCredentialTransient marks a credential exchange that failed for a reason that may clear by
// itself: no response from GitHub, a rate limit (429) or a server error (5xx). Callers requeue the
// work instead of treating the credential as bad. It carries no upstream body.
var ErrCredentialTransient = errors.New("github app: temporary upstream failure")

const (
	// githubAppStaticSecrets are the connection's own values (the stored credential and its PEM key).
	githubAppStaticSecrets = 2
	// githubAppDynamicSecrets bounds the rolling signed-JWT and installation-token values kept for redaction.
	githubAppDynamicSecrets = 16
)

type githubAppAuth struct {
	config  GitHubAppCredential
	key     *rsa.PrivateKey
	apiURL  string
	client  *http.Client
	baseKey string // cache key of the stored connection credential this provider was built from
	repoID  int64  // > 0 for a repository-scoped provider: mint and verify by this repository ID
	// refreshGate (capacity one) serializes token minting; a waiter gives up when its context ends.
	// Never held with mu across an upstream call.
	refreshGate chan struct{}
	mu          sync.Mutex // guards the fields below
	token       string
	expires     time.Time
	slug        string
	// fullName is the "owner/name" GitHub returned for repoID at the last mint.
	fullName      string
	permissions   map[string]string
	repositoryIDs map[int64]bool
	secrets       []string
	now           func() time.Time
}

var githubAppCache = struct {
	sync.Mutex
	entries map[string]*githubAppAuth
}{entries: map[string]*githubAppAuth{}}

// githubAppCacheLimit bounds the provider cache independently of the number of reconnect attempts
// and repositories.
const githubAppCacheLimit = 128

const defaultGitHubAppAPIBase = "https://api.github.com"

// githubAppAPIBase is guarded by githubAppCache's lock and changes only under test.
var githubAppAPIBase = defaultGitHubAppAPIBase

func githubAppCacheKey(value string) string {
	hash := sha256.Sum256([]byte(value))
	return hex.EncodeToString(hash[:])
}

// githubAppProvider is the connection-wide provider: its token covers every repository on the
// connection. Only the API's own forge client uses it, and its token never leaves the API.
func githubAppProvider(value string, timeout time.Duration) (*githubAppAuth, error) {
	return cachedGitHubAppProvider(githubAppCacheKey(value), value, value, 0, timeout)
}

// githubAppRepoProvider is the provider for one repository: scoped is the stored credential narrowed
// to that repository's name, and repoID is the repository GitHub must mint and return the token for.
func githubAppRepoProvider(stored, scoped string, repoID int64, timeout time.Duration) (*githubAppAuth, error) {
	key := githubAppCacheKey(scoped + "\x00" + strconv.FormatInt(repoID, 10))
	return cachedGitHubAppProvider(key, githubAppCacheKey(stored), scoped, repoID, timeout)
}

func cachedGitHubAppProvider(cacheKey, baseKey, value string, repoID int64, timeout time.Duration) (*githubAppAuth, error) {
	githubAppCache.Lock()
	defer githubAppCache.Unlock()
	if p := githubAppCache.entries[cacheKey]; p != nil {
		return p, nil
	}
	p, err := newGitHubAppAuth(value, githubAppAPIBase, timeout)
	if err != nil {
		return nil, err
	}
	p.baseKey, p.repoID = baseKey, repoID
	if len(githubAppCache.entries) >= githubAppCacheLimit {
		// Drop providers holding no live token first, so the tokens still valid stay listed for
		// ConnectionSecretValues. Clear everything only if that frees nothing.
		now := time.Now()
		for key, cached := range githubAppCache.entries {
			if !cached.holdsLiveToken(now) {
				delete(githubAppCache.entries, key)
			}
		}
		if len(githubAppCache.entries) >= githubAppCacheLimit {
			clear(githubAppCache.entries)
		}
	}
	githubAppCache.entries[cacheKey] = p
	return p, nil
}

func (a *githubAppAuth) holdsLiveToken(now time.Time) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.token != "" && a.expires.After(now)
}

func newGitHubAppAuth(value, apiURL string, timeout time.Duration) (*githubAppAuth, error) {
	c, key, err := parseGitHubAppCredential(value)
	if err != nil {
		return nil, err
	}
	client := timeoutClient(timeout)
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &githubAppAuth{config: c, key: key, apiURL: strings.TrimRight(apiURL, "/"), client: client, now: time.Now, secrets: []string{value, c.PrivateKey}, refreshGate: make(chan struct{}, 1)}, nil
}

// secretValues always includes the held installation token, even after failed mints have rolled it
// out of the bounded list, because it stays valid until it expires.
func (a *githubAppAuth) secretValues() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	values := slices.Clone(a.secrets)
	if a.token != "" && !slices.Contains(values, a.token) {
		values = append(values, a.token)
	}
	return values
}

func (a *githubAppAuth) appRequest(ctx context.Context, method, path string, body any, out any, bearer string) error {
	var data []byte
	if body != nil {
		var err error
		data, err = json.Marshal(body)
		if err != nil {
			return errors.New("github app: invalid request")
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, a.apiURL+path, bytes.NewReader(data))
	if err != nil {
		return errors.New("github app: invalid endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+bearer)
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	resp, err := a.client.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return errors.New("github app: authentication request canceled")
		}
		return fmt.Errorf("%w: authentication request failed", ErrCredentialTransient)
	}
	defer func() { _ = resp.Body.Close() }()
	// GitHub reports a rate limit as 429, or as 403 carrying Retry-After or an exhausted quota.
	rateLimited := resp.StatusCode == http.StatusForbidden &&
		(resp.Header.Get("Retry-After") != "" || resp.Header.Get("X-RateLimit-Remaining") == "0")
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 || rateLimited {
		return fmt.Errorf("%w: HTTP %d", ErrCredentialTransient, resp.StatusCode)
	}
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("github app: authentication refused (HTTP %d); verify installation, repository selection and App permissions", resp.StatusCode)
	}
	data, err = io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	if err != nil || len(data) > 1<<20 || json.Unmarshal(data, out) != nil {
		return errors.New("github app: invalid authentication response")
	}
	return nil
}

// cachedCredential returns the held token while it has more than five minutes left.
func (a *githubAppAuth) cachedCredential() (string, time.Time, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.token != "" && a.expires.After(a.now().Add(5*time.Minute)) {
		return a.token, a.expires, true
	}
	return "", time.Time{}, false
}

// rememberSecret records a value the redactor must scrub. Only the most recent githubAppDynamicSecrets
// signed JWTs and tokens are kept, so the list cannot grow for as long as a cached provider lives. A
// signed JWT expires within minutes. The held token can outlive its slot, so secretValues adds it back.
func (a *githubAppAuth) rememberSecret(value string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.secrets = append(a.secrets, value)
	if extra := len(a.secrets) - githubAppStaticSecrets - githubAppDynamicSecrets; extra > 0 {
		a.secrets = slices.Delete(a.secrets, githubAppStaticSecrets, githubAppStaticSecrets+extra)
	}
}

// credential returns a live installation token, minting one when the held token is within five
// minutes of expiry. Refreshes are single-flight under refreshGate and a.mu is NOT held across the
// three upstream calls, so a cached read (and every other API call on the connection) never waits
// on a refresh in progress.
func (a *githubAppAuth) credential(ctx context.Context) (string, time.Time, error) {
	if token, expires, ok := a.cachedCredential(); ok {
		return token, expires, nil
	}
	select {
	case a.refreshGate <- struct{}{}:
	case <-ctx.Done():
		return "", time.Time{}, errors.New("github app: authentication request canceled")
	}
	defer func() { <-a.refreshGate }()
	if ctx.Err() != nil {
		return "", time.Time{}, errors.New("github app: authentication request canceled")
	}
	if token, expires, ok := a.cachedCredential(); ok {
		return token, expires, nil
	}
	return a.mint(ctx)
}

func (a *githubAppAuth) mint(ctx context.Context) (string, time.Time, error) {
	now := a.now()
	claims := jwt.RegisteredClaims{Issuer: a.config.AppID, IssuedAt: jwt.NewNumericDate(now.Add(-time.Minute)), ExpiresAt: jwt.NewNumericDate(now.Add(8 * time.Minute))}
	signed, err := jwt.NewWithClaims(jwt.SigningMethodRS256, claims).SignedString(a.key)
	if err != nil {
		return "", time.Time{}, errors.New("github app: could not sign authentication")
	}
	a.rememberSecret(signed)
	var app struct {
		ID   int64  `json:"id"`
		Slug string `json:"slug"`
	}
	if err = a.appRequest(ctx, http.MethodGet, "/app", nil, &app, signed); err != nil {
		return "", time.Time{}, err
	}
	id, _ := strconv.ParseInt(a.config.AppID, 10, 64)
	if app.ID != id || app.Slug == "" {
		return "", time.Time{}, errors.New("github app: App identity does not match configured ID")
	}
	var installation struct {
		AppID       int64      `json:"app_id"`
		ID          int64      `json:"id"`
		SuspendedAt *time.Time `json:"suspended_at"`
	}
	path := "/app/installations/" + strconv.FormatInt(a.config.InstallationID, 10)
	if err = a.appRequest(ctx, http.MethodGet, path, nil, &installation, signed); err != nil {
		return "", time.Time{}, err
	}
	if installation.AppID != id || installation.ID != a.config.InstallationID || installation.SuspendedAt != nil {
		return "", time.Time{}, errors.New("github app: installation is suspended or belongs to another App")
	}
	var result struct {
		Token        string            `json:"token"`
		ExpiresAt    time.Time         `json:"expires_at"`
		Permissions  map[string]string `json:"permissions"`
		Repositories []struct {
			Name     string `json:"name"`
			FullName string `json:"full_name"`
			ID       int64  `json:"id"`
		} `json:"repositories"`
	}
	// A repository-scoped provider names its repository by ID, so a same-name repository under
	// another owner cannot be the one minted for.
	request := struct {
		Repositories  []string          `json:"repositories,omitempty"`
		RepositoryIDs []int64           `json:"repository_ids,omitempty"`
		Permissions   map[string]string `json:"permissions"`
	}{Permissions: githubAppPermissions()}
	if a.repoID > 0 {
		request.RepositoryIDs = []int64{a.repoID}
	} else {
		request.Repositories = a.config.Repositories
	}
	if err = a.appRequest(ctx, http.MethodPost, path+"/access_tokens", request, &result, signed); err != nil {
		return "", time.Time{}, err
	}
	if result.Token != "" {
		a.rememberSecret(result.Token)
	}
	if !strings.HasPrefix(result.Token, "ghs_") || !result.ExpiresAt.After(now.Add(5*time.Minute)) || result.ExpiresAt.After(now.Add(2*time.Hour)) {
		return "", time.Time{}, errors.New("github app: invalid installation token lifetime or type")
	}
	expected := githubAppPermissions()
	if len(result.Permissions) != len(expected) {
		return "", time.Time{}, errors.New("github app: installation token permissions do not match requested minimum")
	}
	for permission, level := range expected {
		if result.Permissions[permission] != level {
			return "", time.Time{}, errors.New("github app: installation token is missing required permissions")
		}
	}
	actual := map[string]bool{}
	ids := map[int64]bool{}
	for _, repo := range result.Repositories {
		if repo.ID <= 0 || ids[repo.ID] {
			return "", time.Time{}, errors.New("github app: invalid repository identity in installation scope")
		}
		ids[repo.ID] = true
		actual[strings.ToLower(repo.Name)] = true
	}
	if len(result.Repositories) != len(a.config.Repositories) || len(actual) != len(a.config.Repositories) {
		return "", time.Time{}, errors.New("github app: installation token repository scope does not match selection")
	}
	for _, name := range a.config.Repositories {
		if !actual[strings.ToLower(name)] {
			return "", time.Time{}, errors.New("github app: installation token includes an unexpected repository")
		}
	}
	var fullName string
	if a.repoID > 0 {
		// The scoped document holds exactly one name, so the checks above leave exactly one repository.
		got := result.Repositories[0]
		if got.ID != a.repoID || !validFullName(got.FullName, got.Name) {
			return "", time.Time{}, ErrRepoIdentityMismatch
		}
		fullName = got.FullName
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.repositoryIDs = ids
	a.token, a.expires, a.slug, a.permissions, a.fullName = result.Token, result.ExpiresAt, app.Slug, result.Permissions, fullName
	return a.token, a.expires, nil
}

type githubAppTransport struct {
	base http.RoundTripper
	auth *githubAppAuth
}

func (t githubAppTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	origin, err := url.Parse(t.auth.apiURL)
	if err != nil || req.URL.Scheme != origin.Scheme || req.URL.Host != origin.Host || req.URL.User != nil {
		return nil, errors.New("github app: refusing credential transmission outside API origin")
	}
	token, _, err := t.auth.credential(req.Context())
	if err != nil {
		return nil, err
	}
	clone := req.Clone(req.Context())
	clone.Header = req.Header.Clone()
	clone.Header.Set("Authorization", "Bearer "+token)
	return t.base.RoundTrip(clone)
}

// ErrRepoNotInConnection means a run's repository is not on the App connection's repository list.
var ErrRepoNotInConnection = errors.New("github app: repository is not covered by this connection")

// ScopeCredentialToRepo narrows an App credential document to the one repository named by repoPath
// ("owner/name"). A PAT, which cannot be narrowed, is returned unchanged. The credential lists bare
// repository names, so only the name is matched here. The owner is checked after the mint, when
// GitHub returns the repository ID and "owner/name" (ResolveRepoGitCredentialWithExpiry).
func ScopeCredentialToRepo(credential, repoPath string) (string, error) {
	if !IsGitHubAppCredential(credential) {
		return credential, nil
	}
	c, _, err := parseGitHubAppCredential(credential)
	if err != nil {
		return "", err
	}
	name := repoPath
	if i := strings.LastIndex(repoPath, "/"); i >= 0 {
		name = repoPath[i+1:]
	}
	for _, listed := range c.Repositories {
		if strings.EqualFold(listed, name) {
			c.Repositories = []string{listed}
			scoped, marshalErr := json.Marshal(c) //nolint:gosec // G117: re-serializes the credential just parsed, with a narrower repository list; it stays inside the API.
			if marshalErr != nil {
				return "", errors.New("github app: could not scope credential")
			}
			return string(scoped), nil
		}
	}
	return "", ErrRepoNotInConnection
}

// ErrRepoIdentityMismatch means GitHub minted for a different repository than the run's, or the Git
// destination is not the canonical URL of the repository GitHub verified.
var ErrRepoIdentityMismatch = errors.New("github app: repository identity or Git destination does not match the verified repository")

// validFullName reports whether fullName is "owner/name" for the given repository name.
func validFullName(fullName, name string) bool {
	owner, repo, ok := strings.Cut(fullName, "/")
	return ok && owner != "" && !strings.Contains(repo, "/") && strings.EqualFold(repo, name)
}

// GitRepo is the one repository a Git credential is resolved for.
type GitRepo struct {
	Path     string // "owner/name" as stored on the repository row
	ID       int64  // the forge's numeric repository ID (ForgeProjectID)
	CloneURL string // the URL the Git transport will connect to
}

// checkAppGitDestination requires the canonical HTTPS GitHub URL for the verified repository.
func checkAppGitDestination(cloneURL, fullName string) error {
	u, err := url.Parse(cloneURL)
	if err != nil || u.Scheme != "https" || !strings.EqualFold(u.Host, "github.com") || u.User != nil ||
		u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || !strings.EqualFold(u.Path, "/"+fullName+".git") {
		return ErrRepoIdentityMismatch
	}
	return nil
}

// ResolveRepoGitCredentialWithExpiry resolves a sealed connection's decrypted value for one
// repository at the last API-side handoff. App private keys must never become forge_pat. A PAT
// passes through as stored. An App connection yields an installation token minted for repo.ID
// alone, and only when GitHub returns that ID, its "owner/name" matches repo.Path and repo.CloneURL
// is that repository's canonical HTTPS URL. A renamed repository therefore fails closed until its
// row and the connection's repository list carry the new name.
func ResolveRepoGitCredentialWithExpiry(ctx context.Context, forgeType Type, baseURL, credential string, repo GitRepo, timeout time.Duration) (string, time.Time, error) {
	if !IsGitHubAppCredential(credential) {
		return credential, time.Time{}, nil
	}
	if forgeType != TypeGitHub || !isDefaultGitHubBase(baseURL) || strings.HasPrefix(baseURL, "http:") {
		return "", time.Time{}, errors.New("github app: only github.com is supported")
	}
	if repo.ID <= 0 {
		return "", time.Time{}, ErrRepoIdentityMismatch
	}
	scoped, err := ScopeCredentialToRepo(credential, repo.Path)
	if err != nil {
		return "", time.Time{}, err
	}
	provider, err := githubAppRepoProvider(credential, scoped, repo.ID, timeout)
	if err != nil {
		return "", time.Time{}, err
	}
	token, expires, err := provider.credential(ctx)
	if err != nil {
		return "", time.Time{}, err
	}
	provider.mu.Lock()
	fullName := provider.fullName
	provider.mu.Unlock()
	if !strings.EqualFold(fullName, repo.Path) || checkAppGitDestination(repo.CloneURL, fullName) != nil {
		return "", time.Time{}, ErrRepoIdentityMismatch
	}
	return token, expires, nil
}
