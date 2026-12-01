package forge

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestGitHubGHECloudDraftGraphQLEndpoint(t *testing.T) {
	const api = "https://api.tenant.ghe.com"
	g, err := newGitHub(api, "fixture", time.Second)
	if err != nil {
		t.Fatal(err)
	}
	g.ancClient.Transport = ciRoundTripper(func(req *http.Request) (*http.Response, error) {
		if got, want := req.URL.String(), api+"/graphql"; got != want {
			t.Fatalf("draft GraphQL endpoint = %q, want %q", got, want)
		}
		if req.Method != http.MethodPost || req.Header.Get("Authorization") != "Bearer fixture" {
			t.Fatal("draft GraphQL request must be an authenticated POST")
		}
		return &http.Response{
			StatusCode: http.StatusOK,
			Body:       io.NopCloser(strings.NewReader(`{"data":{"closePullRequest":{"pullRequest":{"id":"PR_fixture","state":"CLOSED"}}}}`)),
			Request:    req,
		}, nil
	})
	if err := g.closeDraftByID(t.Context(), "PR_fixture"); err != nil {
		t.Fatal(err)
	}
}

func TestGitHubGHECloudGraphQLEndpointHostMatching(t *testing.T) {
	for _, tc := range []struct{ restBase, want string }{
		{"https://API.Tenant.GHE.COM:443/", "https://API.Tenant.GHE.COM:443/graphql"},
		{"https://api.tenant.ghe.com/api/v3/", "https://api.tenant.ghe.com/graphql"},
		{"https://tenant.ghe.com/api/v3/", "https://tenant.ghe.com/api/graphql"},
		{"https://api.ghe.com/api/v3/", "https://api.ghe.com/api/graphql"},
		{"https://api.tenant.ghe.com.example.org/api/v3/", "https://api.tenant.ghe.com.example.org/api/graphql"},
	} {
		if got := graphqlEndpoint(tc.restBase); got != tc.want {
			t.Errorf("graphqlEndpoint(%q) = %q, want %q", tc.restBase, got, tc.want)
		}
	}
}
