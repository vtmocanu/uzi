package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"

	"github.com/vtmocanu/uzi/api/internal/uzicli"
)

const (
	evalPatchLimit = 2 << 20
	evalJSONLimit  = 32 << 20
)

// evalRequest reuses the configured CLI client's transport and redirect policy.
// The eval routes need a local request adapter because uzicli's request helpers
// are private.
func evalRequest(ctx context.Context, env Env, gf *globalFlags, method, path string, payload any, patch bool) ([]byte, error) {
	return evalHTTP(ctx, env, gf, method, path, payload, patch, false)
}

// evalHTTP omits server-provided diagnostics for requests involving private holdouts.
func evalHTTP(ctx context.Context, env Env, gf *globalFlags, method, path string, payload any, patch, private bool) ([]byte, error) {
	client, err := env.client(gf)
	if err != nil {
		return nil, err
	}
	c, ok := client.(*uzicli.HTTPClient)
	if !ok {
		return nil, uzicli.Exitf(uzicli.ExitGeneric, "eval requires the HTTP API client")
	}
	base, err := evalBaseURL(c.BaseURL)
	if err != nil {
		return nil, err
	}
	req, err := newEvalRequest(ctx, method, base+path, payload, patch)
	if err != nil {
		return nil, err
	}
	if c.Token != "" {
		req.Header.Set("Authorization", "Bearer "+c.Token)
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		if private {
			return nil, uzicli.Exitf(uzicli.ExitUnreachable, "holdout request failed")
		}
		return nil, uzicli.Exitf(uzicli.ExitUnreachable, "eval request failed: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	confirmConflict := !private && resp.StatusCode == http.StatusConflict && method == http.MethodPost &&
		strings.HasPrefix(path, evalPath+"/") && strings.HasSuffix(path, "/confirm")
	if resp.StatusCode/100 != 2 && !confirmConflict {
		if private {
			if resp.StatusCode == http.StatusConflict {
				var failure struct {
					Reason string `json:"reason"`
				}
				if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&failure) == nil {
					switch failure.Reason {
					case "holdout_teardown_pending":
						return nil, uzicli.Exitf(uzicli.ExitConflict, "holdout_teardown_pending: retry after cleanup is confirmed")
					case "holdout_verification_attempts_exhausted":
						return nil, uzicli.Exitf(uzicli.ExitConflict, "holdout_verification_attempts_exhausted: replace the attachment before retrying")
					}
				}
			}
			return nil, evalStatusError(resp.StatusCode, nil)
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return nil, evalStatusError(resp.StatusCode, body)
	}
	limit := int64(evalJSONLimit)
	if patch {
		if resp.StatusCode != http.StatusOK {
			return nil, uzicli.Exitf(uzicli.ExitGeneric, "expected the complete patch, received HTTP %d", resp.StatusCode)
		}
		limit = evalPatchLimit
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		if private {
			return nil, uzicli.Exitf(uzicli.ExitUnreachable, "reading holdout response failed")
		}
		return nil, uzicli.Exitf(uzicli.ExitUnreachable, "reading eval response: %v", err)
	}
	if int64(len(body)) > limit {
		return nil, uzicli.Exitf(uzicli.ExitGeneric, "eval response exceeds %d bytes", limit)
	}
	if confirmConflict {
		return body, evalStatusError(resp.StatusCode, body)
	}
	return body, nil
}

func newEvalRequest(ctx context.Context, method, endpoint string, payload any, patch bool) (*http.Request, error) {
	var body io.Reader
	if raw, ok := payload.(json.RawMessage); ok {
		body = bytes.NewReader(raw)
	} else if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return nil, err
	}
	accept := "application/json"
	if patch {
		accept = "application/octet-stream, text/x-diff, text/plain"
	}
	req.Header.Set("Accept", accept)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return req, nil
}

func evalBaseURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" {
		return "", uzicli.Exitf(uzicli.ExitUsage, "configure a valid uzi API base URL with --url or UZI_URL")
	}
	host := u.Hostname()
	if u.Scheme != "https" && (u.Scheme != "http" || (host != "localhost" && !net.ParseIP(host).IsLoopback())) {
		return "", uzicli.Exitf(uzicli.ExitUsage, "eval requires HTTPS or HTTP on a loopback host")
	}
	return strings.TrimRight(u.String(), "/"), nil
}

func evalStatusError(status int, body []byte) error {
	code := uzicli.ExitGeneric
	switch status {
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge, http.StatusUnprocessableEntity:
		code = uzicli.ExitUsage
	case http.StatusUnauthorized, http.StatusForbidden:
		code = uzicli.ExitAuth
	case http.StatusNotFound, http.StatusGone:
		code = uzicli.ExitNotFound
	case http.StatusConflict:
		code = uzicli.ExitConflict
	default:
		if status >= 500 || status == http.StatusTooManyRequests {
			code = uzicli.ExitUnreachable
		}
	}
	var failure struct {
		Error  string `json:"error"`
		Reason string `json:"reason"`
		// LimitSeconds and RoomSeconds ride on an eval_extend_* refusal that has a limit (issue #5142).
		LimitSeconds *int64 `json:"limit_seconds"`
		RoomSeconds  *int64 `json:"room_seconds"`
	}
	_ = json.Unmarshal(body, &failure)
	if failure.Error == "" {
		failure.Error = http.StatusText(status)
	}
	if failure.Reason != "" && failure.Reason != failure.Error {
		failure.Error += " (" + failure.Reason + ")"
	}
	var limits []string
	if failure.LimitSeconds != nil {
		limits = append(limits, "limit "+evalWallDuration(*failure.LimitSeconds))
	}
	if failure.RoomSeconds != nil {
		limits = append(limits, "room left "+evalWallDuration(*failure.RoomSeconds))
	}
	if len(limits) > 0 {
		failure.Error += " [" + strings.Join(limits, ", ") + "]"
	}
	// Reason is the server's machine-readable code, so a command can branch on it instead of the message
	// (`uzi eval extend` retries eval_extend_contended, the one ambiguous 409, and an ExitUnreachable this
	// returns with no Reason: a 5xx or 429 that names none).
	return &uzicli.ExitError{Code: code, Err: fmt.Errorf("eval HTTP %d: %s", status, failure.Error), Reason: failure.Reason}
}
