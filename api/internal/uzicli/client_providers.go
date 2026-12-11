package uzicli

import (
	"context"
	"net/http"
	"net/url"
	"time"

	"github.com/vtmocanu/uzi/api/internal/apitypes"
)

// client_providers.go holds the model-provider verbs (PRD #4320) of the Client/HTTPClient split.
// Only the RequireUser routes are reachable here; the key and endpoint routes are cookie-only
// by design and have no client method.

func (c *HTTPClient) ListProviders(ctx context.Context) (apitypes.ProviderListDTO, error) {
	var out apitypes.ProviderListDTO
	if err := c.get(ctx, "/api/me/providers", &out); err != nil {
		return apitypes.ProviderListDTO{}, err
	}
	return out, nil
}

func (c *HTTPClient) CreateProvider(ctx context.Context, req apitypes.ProviderCreateRequest) (apitypes.ProviderDTO, error) {
	var env struct {
		Provider apitypes.ProviderDTO `json:"provider"`
	}
	if err := c.postJSON(ctx, "/api/me/providers", req, &env); err != nil {
		return apitypes.ProviderDTO{}, err
	}
	return env.Provider, nil
}

func (c *HTTPClient) EditProvider(ctx context.Context, id string, req apitypes.ProviderPatchRequest) (apitypes.ProviderDTO, error) {
	var env struct {
		Provider apitypes.ProviderDTO `json:"provider"`
	}
	if err := c.patch(ctx, "/api/me/providers/"+url.PathEscape(id), req, &env); err != nil {
		return apitypes.ProviderDTO{}, err
	}
	return env.Provider, nil
}

func (c *HTTPClient) RetireProvider(ctx context.Context, id string) (apitypes.ProviderDTO, error) {
	var env struct {
		Provider apitypes.ProviderDTO `json:"provider"`
	}
	if err := c.postJSON(ctx, "/api/me/providers/"+url.PathEscape(id)+"/retire", nil, &env); err != nil {
		return apitypes.ProviderDTO{}, err
	}
	return env.Provider, nil
}

// providerTestTimeout bounds one provider Test call. The probe is up to three sequential upstream
// requests on the server (auth, tool and effort, each up to 20 s, under a 70 s server write
// deadline), which can outlast the shared client's 30 second Timeout; TestProvider alone uses this longer bound. A package var so a test can lower it.
var providerTestTimeout = 90 * time.Second

// TestProvider runs the gateway checks and returns the 200 body: this invocation's probe result
// (which can differ from the stored row if two Tests overlap; never nil from a current server;
// nil when the server sent none), KeyShapeWarning (empty when an older
// server omits it) and EffortCheck (nil from a server that predates it). The value is returned as
// the server sent it; the command decides what it may print.
//
// A non-empty effort is sent as the JSON body {"effort": "<level>"}; an empty one sends no body,
// so the server resolves the caller's own preference. The call runs on a shallow copy of the
// shared client with Timeout = providerTestTimeout: Transport and CheckRedirect (refuseRedirect)
// are kept, so a redirect is still refused, and the shared client is not modified.
func (c *HTTPClient) TestProvider(ctx context.Context, id, effort string) (apitypes.ProviderTestResultDTO, error) {
	var reqBody any
	if effort != "" {
		reqBody = struct {
			Effort string `json:"effort"`
		}{effort}
	}
	path := "/api/me/providers/" + url.PathEscape(id) + "/test"
	hc := *c.HTTP
	hc.Timeout = providerTestTimeout
	resp, body, err := c.doJSONReadWith(ctx, &hc, http.MethodPost, path, reqBody, false)
	if err != nil {
		return apitypes.ProviderTestResultDTO{}, err
	}
	var out apitypes.ProviderTestResultDTO
	if err := decode2xx(resp, body, path, &out); err != nil {
		return apitypes.ProviderTestResultDTO{}, err
	}
	return out, nil
}

// SetClaudeProviderSource sends {"provider_id": <id>|null} and returns the selection the server
// reports back (claude_provider_id), nil when it is cleared.
func (c *HTTPClient) SetClaudeProviderSource(ctx context.Context, id *string) (*string, error) {
	var out struct {
		ClaudeProviderID *string `json:"claude_provider_id"`
	}
	body := struct {
		ProviderID *string `json:"provider_id"`
	}{id}
	if err := c.put(ctx, "/api/me/providers/claude-source", body, &out); err != nil {
		return nil, err
	}
	return out.ClaudeProviderID, nil
}

// SetCodexProviderSource sends {"provider_id": <id>|null} and returns the selection the server
// reports back (codex_provider_id), nil when it is cleared.
func (c *HTTPClient) SetCodexProviderSource(ctx context.Context, id *string) (*string, error) {
	var out struct {
		CodexProviderID *string `json:"codex_provider_id"`
	}
	body := struct {
		ProviderID *string `json:"provider_id"`
	}{id}
	if err := c.put(ctx, "/api/me/providers/codex-source", body, &out); err != nil {
		return nil, err
	}
	return out.CodexProviderID, nil
}
