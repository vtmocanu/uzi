package forge

// github_graphql.go holds the GitHub GraphQL transport shared by github_mr.go's
// review-thread lookups and projectsync.go's ProjectBoardSyncer methods.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// --- Raw GraphQL client for Projects v2 (PRD #364 M1) ----------------------
//
// Projects v2 has NO REST surface (F1), so the driver POSTs raw GraphQL to the
// forge's /graphql endpoint. Two transport preconditions are load-bearing and
// both are satisfied here:
//
//   - AUTH: the POST goes through g.client.Client(), the go-github *http.Client
//     whose transport injects "Authorization: Bearer <token>" (built in newGitHub) and
//     carries the per-call timeout. The struct's logClient is deliberately no-auth
//     and redirect-refusing and is NEVER used for Projects v2.
//   - ENDPOINT: derived from g.client.BaseURL() (never a hardcoded
//     api.github.com/graphql), so the httptest harness — which reaches the driver
//     via WithEnterpriseURLs and thus serves under <srv>/api/v3 — can mount and
//     intercept the GraphQL route. See graphqlEndpoint.

// graphqlEndpoint maps go-github's REST base URL onto the matching GraphQL
// endpoint. GitHub Cloud serves /graphql on api.github.com and on the tenant
// API host (api.<tenant>.ghe.com) for data residency. GitHub Enterprise Server
// and its test mocks map <host>/api/v3/ to <host>/api/graphql.
func graphqlEndpoint(restBase string) string {
	base := strings.TrimRight(strings.TrimSpace(restBase), "/")
	if base == "" || base == "https://api.github.com" {
		return "https://api.github.com/graphql"
	}
	if restURL, err := url.Parse(base); err == nil {
		if isGHECloudAPIHost(restURL) {
			return restURL.Scheme + "://" + restURL.Host + "/graphql"
		}
	}
	base = strings.TrimSuffix(base, "/api/v3")
	return base + "/api/graphql"
}

// graphqlURL is the driver's GraphQL POST target, derived from the authenticated
// client's configured REST base so tests can intercept it.
func (g *github) graphqlURL() string {
	return graphqlEndpoint(g.client.BaseURL())
}

// graphqlError is one entry of a GraphQL response's top-level errors array. A
// non-empty array means the operation failed even on an HTTP 200 (GraphQL's
// error model), so graphqlDo surfaces these as a redacted Go error.
type graphqlError struct {
	Message string `json:"message"`
	// Type is GitHub's machine-readable error classification (e.g. "NOT_FOUND",
	// "FORBIDDEN"). graphqlDo inspects it so a caller can distinguish a
	// non-existent login (NOT_FOUND) from a permission/transient failure without
	// parsing the redacted message; see ErrGitHubUserNotFound in projectsync.go.
	Type string `json:"type"`
}

// graphqlResponse is the standard GraphQL envelope: data plus an optional
// top-level errors array.
type graphqlResponse struct {
	Data   json.RawMessage `json:"data"`
	Errors []graphqlError  `json:"errors"`
}

// graphqlDo POSTs {"query":…, "variables":…} to the driver's GraphQL endpoint
// using the authenticated client's transport (auth header + timeout), then
// decodes the JSON "data" object into out. It returns a REDACTED error on a
// transport failure, a non-2xx status, an undecodable body, OR a non-empty
// GraphQL errors array (whose messages it surfaces, redacted so a reflected PAT
// never escapes). out may be nil when the caller does not need the data.
func (g *github) graphqlDo(ctx context.Context, query string, vars map[string]any, out any) error {
	payload, err := json.Marshal(map[string]any{"query": query, "variables": vars})
	if err != nil {
		return g.wrapErr("graphql: encode request", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.graphqlURL(), bytes.NewReader(payload))
	if err != nil {
		return g.wrapErr("graphql: build request", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	// g.client.Client() carries the Bearer-token transport and the per-call
	// timeout; NEVER g.logClient (no auth, refuses redirects).
	resp, err := g.client.Client().Do(req)
	if err != nil {
		return g.wrapErr("graphql", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxTraceBytes+1))
	if err != nil {
		return g.wrapErr("graphql: read response", err)
	}
	if resp.StatusCode/100 != 2 {
		return g.wrapErr("graphql", fmt.Errorf("status %d: %s", resp.StatusCode, string(body)))
	}
	var envelope graphqlResponse
	if err := json.Unmarshal(body, &envelope); err != nil {
		return g.wrapErr("graphql: decode response", err)
	}
	if len(envelope.Errors) > 0 {
		msgs := make([]string, 0, len(envelope.Errors))
		notFound := false
		for _, e := range envelope.Errors {
			msgs = append(msgs, e.Message)
			if e.Type == "NOT_FOUND" {
				notFound = true
			}
		}
		// The joined message is still redacted so a reflected PAT never escapes.
		redactedErr := g.wrapErr("graphql", fmt.Errorf("%s", strings.Join(msgs, "; ")))
		if notFound {
			// Wrap the (already redacted) error so errors.Is(err,
			// ErrGitHubUserNotFound) is true for the caller while the scrubbed
			// message stays authoritative. Only a NOT_FOUND type is wrapped, so a
			// permission/transient error stays a plain redacted error and maps to
			// 500 rather than "bad username".
			return fmt.Errorf("%w: %w", ErrGitHubUserNotFound, redactedErr)
		}
		return redactedErr
	}
	if out != nil {
		if err := json.Unmarshal(envelope.Data, out); err != nil {
			return g.wrapErr("graphql: decode data", err)
		}
	}
	return nil
}

func (g *github) addDraftLabelByID(ctx context.Context, prID, labelID string) error {
	const mutation = `mutation($pr: ID!, $label: ID!) {
		addLabelsToLabelable(input: {labelableId: $pr, labelIds: [$label]}) {
			labelable { id }
		}
	}`
	var result struct {
		AddLabelsToLabelable struct {
			Labelable struct{ ID string }
		}
	}
	if err := g.draftGraphQL(ctx, mutation, map[string]string{"pr": prID, "label": labelID}, &result); err != nil {
		return err
	}
	if result.AddLabelsToLabelable.Labelable.ID != prID {
		return ErrDraftEvidence
	}
	return nil
}

func (g *github) closeDraftByID(ctx context.Context, prID string) error {
	const mutation = `mutation($pr: ID!) {
		closePullRequest(input: {pullRequestId: $pr}) {
			pullRequest { id state }
		}
	}`
	var result struct {
		ClosePullRequest struct {
			PullRequest struct{ ID, State string }
		}
	}
	if err := g.draftGraphQL(ctx, mutation, map[string]string{"pr": prID}, &result); err != nil {
		return err
	}
	if result.ClosePullRequest.PullRequest.ID != prID || result.ClosePullRequest.PullRequest.State != "CLOSED" {
		return ErrDraftEvidence
	}
	return nil
}

func (g *github) draftGraphQL(ctx context.Context, query string, variables map[string]string, out any) error {
	envelope, err := g.draftGraphQLEnvelope(ctx, query, variables, objectResponseBytes)
	if err != nil {
		return err
	}
	if len(envelope.Errors) != 0 || json.Unmarshal(envelope.Data, out) != nil {
		return ErrDraftEvidence
	}
	return nil
}

func (g *github) draftGraphQLEnvelope(ctx context.Context, query string, variables any, limit int64) (graphqlResponse, error) {
	var envelope graphqlResponse
	payload, err := json.Marshal(map[string]any{"query": query, "variables": variables})
	if err != nil {
		return envelope, errors.Join(ErrDraftPreSend, g.wrapErr("encode evaluation GraphQL request", err))
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.graphqlURL(), bytes.NewReader(payload))
	if err != nil {
		return envelope, errors.Join(ErrDraftPreSend, g.wrapErr("build evaluation GraphQL request", err))
	}
	if err := ctx.Err(); err != nil {
		return envelope, errors.Join(ErrDraftPreSend, err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json")
	_, err = g.draftHTTP(req, limit, &envelope)
	return envelope, err
}
