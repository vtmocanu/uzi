package apiclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
)

const holdoutProfile = "eval_holdout_v1"

var (
	ErrHoldoutProtocolUnavailable = errors.New("holdout controller protocol unavailable")
	holdoutUUID                   = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	holdoutDigest                 = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

type HoldoutWork struct {
	AttemptID string `json:"attempt_id"`
	Stop      bool   `json:"stop"`
}

type HoldoutPlacement struct {
	AttemptID   string    `json:"attempt_id"`
	OwnerID     string    `json:"owner_id"`
	EvalID      string    `json:"eval_id"`
	RepoID      string    `json:"repo_id"`
	Version     int32     `json:"version"`
	RunID       string    `json:"run_id"`
	WorkerID    string    `json:"worker_id"`
	ImageDigest string    `json:"image_digest"`
	DeadlineAt  time.Time `json:"deadline_at"`
}

func (c *Client) HoldoutWork(ctx context.Context, after string) ([]HoldoutWork, error) {
	path := "/holdouts"
	if after != "" {
		if !holdoutUUID.MatchString(after) {
			return nil, errors.New("invalid holdout work cursor")
		}
		path += "?after=" + after
	}
	var work []HoldoutWork
	if err := c.holdoutRequest(ctx, http.MethodGet, path, &work); err != nil {
		return nil, err
	}
	if work == nil || len(work) > 32 {
		return nil, errors.New("invalid holdout work list")
	}
	for _, item := range work {
		if item.AttemptID <= after || !holdoutUUID.MatchString(item.AttemptID) {
			return nil, errors.New("invalid holdout work identity or order")
		}
		after = item.AttemptID
	}
	return work, nil
}

func (c *Client) ReserveHoldout(ctx context.Context, attemptID string) (HoldoutPlacement, error) {
	if !holdoutUUID.MatchString(attemptID) {
		return HoldoutPlacement{}, errors.New("invalid holdout attempt identity")
	}
	var placed HoldoutPlacement
	err := c.holdoutRequest(ctx, http.MethodPost, "/holdouts/"+attemptID+"/reserve", &placed)
	if err != nil {
		return HoldoutPlacement{}, err
	}
	if placed.AttemptID != attemptID || !holdoutUUID.MatchString(placed.OwnerID) ||
		!holdoutUUID.MatchString(placed.EvalID) || !holdoutUUID.MatchString(placed.RepoID) ||
		!holdoutUUID.MatchString(placed.RunID) || !holdoutUUID.MatchString(placed.WorkerID) ||
		placed.Version < 1 || placed.DeadlineAt.IsZero() || !holdoutDigest.MatchString(placed.ImageDigest) {
		return HoldoutPlacement{}, errors.New("invalid holdout placement")
	}
	return placed, nil
}

// The capability header is sent only on the dedicated authenticated protocol.
// No response body is read on protocol or custody refusal.
func (c *Client) holdoutRequest(ctx context.Context, method, path string, value any) error {
	const maxResponse = 16 << 10
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/api/controller"+path, nil)
	if err != nil {
		return errors.New("build holdout controller request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("X-Uzi-Holdout-Profile", holdoutProfile)
	req.Header.Set("Accept-Encoding", "identity")
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		return errors.New("send holdout controller request")
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusNotFound {
		return ErrHoldoutProtocolUnavailable
	}
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("holdout controller API returned %d", res.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxResponse+1))
	if err != nil || len(body) > maxResponse {
		return errors.New("holdout controller response exceeded bounds")
	}
	decoder := json.NewDecoder(bytes.NewReader(body))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(value); err != nil {
		return errors.New("invalid holdout controller response")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return errors.New("extra data in holdout controller response")
	}
	return nil
}
