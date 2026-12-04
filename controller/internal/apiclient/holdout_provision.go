package apiclient

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"time"
)

type HoldoutProvision struct {
	AttemptID      string             `json:"attempt_id"`
	RunID          string             `json:"run_id,omitempty"`
	WorkerID       string             `json:"worker_id,omitempty"`
	ImageDigest    string             `json:"image_digest,omitempty"`
	Trial          bool               `json:"trial,omitempty"`
	Namespace      string             `json:"namespace,omitempty"`
	Revision       int64              `json:"revision"`
	Secret         HoldoutCreateState `json:"secret_create"`
	SecretUID      string             `json:"secret_uid,omitempty"`
	Pod            HoldoutCreateState `json:"pod_create"`
	PodUID         string             `json:"pod_uid,omitempty"`
	NodeName       string             `json:"node_name,omitempty"`
	Bound          bool               `json:"bound"`
	Stopping       bool               `json:"stopping"`
	ProcessStopped bool               `json:"process_stopped"`
	Stopped        bool               `json:"stopped"`
}

type HoldoutCreateState string

const (
	HoldoutCreateUnissued       HoldoutCreateState = "unissued"
	HoldoutCreateOutstanding    HoldoutCreateState = "outstanding"
	HoldoutCreateSucceeded      HoldoutCreateState = "succeeded"
	HoldoutCreateNeverCommitted HoldoutCreateState = "never_committed"
)

type HoldoutProvisionResource string

const (
	HoldoutProvisionSecret HoldoutProvisionResource = "secret"
	HoldoutProvisionPod    HoldoutProvisionResource = "pod"
)

// HoldoutCreateAuthorization may be spent once by the caller that receives the
// committed response. Readback only tells the caller what must be reconciled.
type HoldoutCreateAuthorization struct {
	HoldoutProvision
	JoinToken string `json:"join_token,omitempty"`
}

// HoldoutCreateObservation records a successful create or authoritative proof
// the single dispatch did not and can no longer commit. Object absence alone
// cannot establish NeverCommitted, even after a stop request.
type HoldoutCreateObservation struct {
	Resource HoldoutProvisionResource `json:"resource"`
	Outcome  HoldoutCreateState       `json:"outcome"`
	UID      string                   `json:"uid,omitempty"`
	NodeName string                   `json:"node_name,omitempty"`
}

type HoldoutProfileEvidence struct {
	PodUID               string    `json:"pod_uid"`
	NodeName             string    `json:"node_name"`
	ObservedAt           time.Time `json:"observed_at"`
	ImageDigest          string    `json:"image_digest"`
	LocalImageID         string    `json:"local_image_id"`
	Rootless             bool      `json:"rootless"`
	Preloaded            bool      `json:"preloaded"`
	OuterCgroupEnforced  bool      `json:"outer_cgroup_enforced"`
	CgroupControlsHidden bool      `json:"cgroup_controls_hidden"`
	CPUMillis            int64     `json:"cpu_millis"`
	MemoryBytes          int64     `json:"memory_bytes"`
	PIDs                 int64     `json:"pids"`
	ScratchBytes         int64     `json:"scratch_bytes"`
	StageBytes           int64     `json:"stage_bytes"`
}

// HoldoutCleanupEvidence attests termination and volume removal for the exact
// pod UID/node, and join material removal for the exact Secret UID.
type HoldoutCleanupEvidence struct {
	PodUID         string `json:"pod_uid,omitempty"`
	NodeName       string `json:"node_name,omitempty"`
	PodTerminated  bool   `json:"pod_terminated"`
	VolumesRemoved bool   `json:"volumes_removed"`
	SecretUID      string `json:"secret_uid,omitempty"`
	JoinRemoved    bool   `json:"join_removed"`
}

var (
	// ErrHoldoutProvisionNotFound indicates a 404 from a mounted provision handler.
	ErrHoldoutProvisionNotFound = errors.New("holdout provision or attempt not found")
	// ErrHoldoutProvisionConflict indicates a 409. Reload before deciding what to do next.
	ErrHoldoutProvisionConflict = errors.New("holdout provision conflict")
	holdoutNamespace            = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
	holdoutObjectIdentity       = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,252}$`)
	holdoutJoinToken            = regexp.MustCompile(`^uzw_[a-zA-Z0-9_-]{43}$`)
)

func (e *HoldoutHTTPError) Is(target error) bool {
	return e.StatusCode == http.StatusConflict && target == ErrHoldoutProvisionConflict
}

type holdoutTransition struct {
	Action      string                    `json:"action"`
	Revision    int64                     `json:"revision"`
	Resource    HoldoutProvisionResource  `json:"resource,omitempty"`
	Observation *HoldoutCreateObservation `json:"observation,omitempty"`
	Profile     *HoldoutProfileEvidence   `json:"profile,omitempty"`
	Cleanup     *HoldoutCleanupEvidence   `json:"cleanup,omitempty"`
	PodUID      string                    `json:"pod_uid,omitempty"`
	NodeName    string                    `json:"node_name,omitempty"`
}

func (c *Client) LoadHoldoutProvision(ctx context.Context, attemptID string) (HoldoutProvision, error) {
	return c.readHoldoutProvision(ctx, http.MethodGet, attemptID, "/provision", nil)
}

func (c *Client) ReserveHoldoutProvision(ctx context.Context, attemptID, namespace string) (HoldoutProvision, error) {
	if !holdoutNamespace.MatchString(namespace) {
		return HoldoutProvision{}, errors.New("invalid holdout provision namespace")
	}
	payload := struct {
		Namespace string `json:"namespace"`
	}{Namespace: namespace}
	p, err := c.readHoldoutProvision(ctx, http.MethodPost, attemptID, "/provision", payload)
	if err == nil && p.Namespace != namespace {
		return HoldoutProvision{}, errors.New("unexpected holdout provision namespace")
	}
	return p, err
}

// AuthorizeHoldoutCreate issues a single create grant. After an ambiguous
// failure, reload the provision and reconcile any outstanding create.
func (c *Client) AuthorizeHoldoutCreate(ctx context.Context, attemptID string, revision int64, resource HoldoutProvisionResource) (HoldoutCreateAuthorization, error) {
	req := holdoutTransition{Action: "authorize", Revision: revision, Resource: resource}
	switch resource {
	case HoldoutProvisionSecret:
		var auth HoldoutCreateAuthorization
		err := c.requestHoldoutTransition(ctx, attemptID, req, &auth)
		if err != nil {
			return HoldoutCreateAuthorization{}, err
		}
		if !auth.valid(attemptID) || auth.Revision-1 != revision ||
			auth.Stopping || auth.Bound || auth.Secret != HoldoutCreateOutstanding || !holdoutJoinToken.MatchString(auth.JoinToken) {
			return HoldoutCreateAuthorization{}, errors.New("invalid holdout Secret create authorization")
		}
		return auth, nil
	case HoldoutProvisionPod:
		p, err := c.transitionHoldoutProvision(ctx, attemptID, req)
		if err == nil && (p.Revision-1 != revision || p.Stopping || p.Bound || p.Pod != HoldoutCreateOutstanding) {
			return HoldoutCreateAuthorization{}, errors.New("invalid holdout Pod create authorization")
		}
		return HoldoutCreateAuthorization{HoldoutProvision: p}, err
	default:
		return HoldoutCreateAuthorization{}, errors.New("invalid holdout create resource")
	}
}

func (c *Client) ObserveHoldoutCreate(ctx context.Context, attemptID string, revision int64, observation HoldoutCreateObservation) (HoldoutProvision, error) {
	return c.transitionHoldoutProvision(ctx, attemptID, holdoutTransition{Action: "observe", Revision: revision, Observation: &observation})
}

func (c *Client) BindHoldoutPod(ctx context.Context, attemptID string, revision int64, evidence HoldoutProfileEvidence) (HoldoutProvision, error) {
	return c.transitionHoldoutProvision(ctx, attemptID, holdoutTransition{Action: "bind", Revision: revision, Profile: &evidence})
}

func (c *Client) StopHoldoutProvision(ctx context.Context, attemptID string, revision int64) (HoldoutProvision, error) {
	return c.transitionHoldoutProvision(ctx, attemptID, holdoutTransition{Action: "stop", Revision: revision})
}

func (c *Client) RecordHoldoutProcessStopped(ctx context.Context, attemptID string, revision int64, podUID, nodeName string) (HoldoutProvision, error) {
	return c.transitionHoldoutProvision(ctx, attemptID, holdoutTransition{Action: "process_stopped", Revision: revision, PodUID: podUID, NodeName: nodeName})
}

func (c *Client) AcknowledgeHoldoutCleanup(ctx context.Context, attemptID string, revision int64, evidence HoldoutCleanupEvidence) (HoldoutProvision, error) {
	return c.transitionHoldoutProvision(ctx, attemptID, holdoutTransition{Action: "cleanup", Revision: revision, Cleanup: &evidence})
}

func (c *Client) transitionHoldoutProvision(ctx context.Context, attemptID string, req holdoutTransition) (HoldoutProvision, error) {
	var p HoldoutProvision
	if err := c.requestHoldoutTransition(ctx, attemptID, req, &p); err != nil {
		return HoldoutProvision{}, err
	}
	if !p.valid(attemptID) || (p.Revision != req.Revision && p.Revision-1 != req.Revision) {
		return HoldoutProvision{}, errors.New("invalid holdout provision transition response")
	}
	return p, nil
}

func (c *Client) requestHoldoutTransition(ctx context.Context, attemptID string, req holdoutTransition, out any) error {
	if req.Revision < 0 || (req.Revision == 0 && req.Action != "stop") {
		return errors.New("invalid holdout provision revision")
	}
	return c.requestHoldoutProvision(ctx, http.MethodPost, attemptID, "/transition", req, out)
}

func (c *Client) readHoldoutProvision(ctx context.Context, method, attemptID, route string, payload any) (HoldoutProvision, error) {
	var p HoldoutProvision
	if err := c.requestHoldoutProvision(ctx, method, attemptID, route, payload, &p); err != nil {
		return HoldoutProvision{}, err
	}
	if !p.valid(attemptID) {
		return HoldoutProvision{}, errors.New("invalid holdout provision response")
	}
	return p, nil
}

func (c *Client) requestHoldoutProvision(ctx context.Context, method, attemptID, route string, payload, out any) error {
	if !holdoutUUID.MatchString(attemptID) || attemptID == "00000000-0000-0000-0000-000000000000" {
		return errors.New("invalid holdout attempt identity")
	}
	return c.holdoutRequest(ctx, method, "/holdouts/"+attemptID+route, payload, out, true)
}

func (p HoldoutProvision) valid(attemptID string) bool {
	if p.AttemptID != attemptID || p.Revision <= 0 ||
		!p.Secret.valid(p.SecretUID) || !p.Pod.valid(p.PodUID) ||
		(p.Pod != HoldoutCreateUnissued && p.Secret != HoldoutCreateSucceeded) ||
		(p.NodeName != "" && (p.PodUID == "" || !holdoutObjectIdentity.MatchString(p.NodeName))) ||
		(p.Bound && p.NodeName == "") ||
		(p.ProcessStopped && (!p.Stopping || p.PodUID == "")) ||
		(p.Stopped && (!p.Stopping || p.Secret == HoldoutCreateOutstanding || p.Pod == HoldoutCreateOutstanding)) {
		return false
	}
	if p.Namespace == "" {
		return p.RunID == "" && p.WorkerID == "" && p.ImageDigest == "" &&
			p.Stopping && p.Secret == HoldoutCreateUnissued && p.Pod == HoldoutCreateUnissued
	}
	return holdoutNamespace.MatchString(p.Namespace) && holdoutUUID.MatchString(p.RunID) &&
		holdoutUUID.MatchString(p.WorkerID) && holdoutDigest.MatchString(p.ImageDigest)
}

func (s HoldoutCreateState) valid(uid string) bool {
	switch s {
	case HoldoutCreateUnissued, HoldoutCreateOutstanding, HoldoutCreateNeverCommitted:
		return uid == ""
	case HoldoutCreateSucceeded:
		return len(uid) <= 128 && holdoutObjectIdentity.MatchString(uid)
	default:
		return false
	}
}
