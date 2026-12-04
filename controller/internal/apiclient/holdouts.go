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
const HoldoutTrialProfile = "eval_holdout_v2"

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
	Trial       bool      `json:"trial,omitempty"`
}

// EnableHoldoutTrials starts discovery with the V2 profile. Older APIs may
// fall back to V1 for the remainder of a sweep.
func (c *Client) EnableHoldoutTrials() {
	c.holdoutTrialsEnabled.Store(true)
	c.holdoutTrialProfile.Store(true)
}

func (c *Client) HoldoutWork(ctx context.Context, after string) ([]HoldoutWork, error) {
	path := "/holdouts"
	if after == "" && c.holdoutTrialsEnabled.Load() {
		c.holdoutTrialProfile.Store(true)
	}
	if after != "" {
		if !holdoutUUID.MatchString(after) {
			return nil, errors.New("invalid holdout work cursor")
		}
		path += "?after=" + after
	}
	var work []HoldoutWork
	err := c.holdoutRequest(ctx, http.MethodGet, path, nil, &work, false)
	if errors.Is(err, ErrHoldoutProtocolUnavailable) && c.holdoutTrialProfile.Swap(false) {
		err = c.holdoutRequest(ctx, http.MethodGet, path, nil, &work, false)
	}
	if err != nil {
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
	err := c.holdoutRequest(ctx, http.MethodPost, "/holdouts/"+attemptID+"/reserve", nil, &placed, false)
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
// Error responses are classified using their status and headers.
func (c *Client) holdoutRequest(ctx context.Context, method, path string, payload, value any, provision bool) error {
	const maxBody = 16 << 10
	var requestBody io.Reader
	if payload != nil {
		body, err := json.Marshal(payload)
		if err != nil || len(body) > maxBody {
			return errors.New("invalid or oversized holdout controller request")
		}
		requestBody = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.baseURL+"/api/controller"+path, requestBody)
	if err != nil {
		return errors.New("build holdout controller request")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	profile := holdoutProfile
	if c.holdoutTrialProfile.Load() {
		profile = HoldoutTrialProfile
	}
	req.Header.Set("X-Uzi-Holdout-Profile", profile)
	req.Header.Set("Accept-Encoding", "identity")
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
		req.GetBody = nil
	}
	if provision {
		req.Header.Set("Cache-Control", "no-store")
	}
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	res, err := client.Do(req)
	if err != nil {
		return errors.New("send holdout controller request")
	}
	defer func() { _ = res.Body.Close() }()
	noStore := res.Header.Get("Cache-Control") == "no-store"
	if res.StatusCode == http.StatusNotFound {
		// The provision handler sets no-store after accepting the capability
		// and before looking up the attempt or provision.
		if provision && noStore {
			return ErrHoldoutProvisionNotFound
		}
		return ErrHoldoutProtocolUnavailable
	}
	if res.StatusCode != http.StatusOK {
		return &HoldoutHTTPError{StatusCode: res.StatusCode}
	}
	if provision && !noStore {
		return errors.New("holdout provision response missing no-store")
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxBody+1))
	if err != nil || len(body) > maxBody {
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

// HoldoutHTTPError carries only the status code of a rejected request.
type HoldoutHTTPError struct {
	StatusCode int
}

func (e *HoldoutHTTPError) Error() string {
	return fmt.Sprintf("holdout controller API returned %d", e.StatusCode)
}
