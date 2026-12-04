package forge

import "testing"

// SetGitHubAppAPIForTesting points GitHub App token exchange at a fixture server for one test and
// drops every cached provider when the test ends. Production always talks to api.github.com.
func SetGitHubAppAPIForTesting(tb testing.TB, apiURL string) {
	if !testing.Testing() || tb == nil {
		panic("the GitHub App API override requires a test")
	}
	tb.Helper()
	githubAppCache.Lock()
	githubAppAPIBase = apiURL
	clear(githubAppCache.entries)
	githubAppCache.Unlock()
	tb.Cleanup(func() {
		githubAppCache.Lock()
		githubAppAPIBase = defaultGitHubAppAPIBase
		clear(githubAppCache.entries)
		githubAppCache.Unlock()
	})
}
