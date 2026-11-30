package kube

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// HoldoutNodeEvidence reads evidence from the control-plane namespace assigned
// to trusted node evidence writers. Worker pod identities must have no write
// access to this namespace. A missing, stale or mismatched record proves nothing.
type HoldoutNodeEvidence struct {
	Client    kubernetes.Interface
	Namespace string
}

type holdoutNodeRecord struct {
	Runtime          HoldoutRuntimeEvidence
	ProcessesStopped bool
	VolumesRemoved   bool
}

func (s HoldoutNodeEvidence) current(ctx context.Context, pod HoldoutPodIdentity) (*holdoutNodeRecord, error) {
	if s.Client == nil || s.Namespace == "" || s.Namespace == pod.Namespace || pod.UID == "" ||
		!strings.HasPrefix(pod.Name, holdoutNamePrefix) {
		return nil, errors.New("trusted holdout node evidence source unavailable")
	}
	obj, err := s.Client.CoreV1().ConfigMaps(s.Namespace).Get(ctx, "evidence-"+pod.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, errors.New("read trusted holdout node evidence")
	}
	raw := obj.Data["evidence.json"]
	if raw == "" || len(raw) > 16<<10 {
		return nil, errors.New("invalid holdout node evidence record")
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.DisallowUnknownFields()
	var record holdoutNodeRecord
	if err := decoder.Decode(&record); err != nil {
		return nil, errors.New("invalid holdout node evidence record")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, errors.New("invalid holdout node evidence record")
	}
	identity := record.Runtime.Identity
	now := time.Now()
	if identity.Namespace != pod.Namespace || identity.Name != pod.Name || identity.UID != pod.UID ||
		identity.NodeName == "" || (pod.NodeName != "" && identity.NodeName != pod.NodeName) ||
		record.Runtime.ObservedAt.After(now) || now.Sub(record.Runtime.ObservedAt) > 30*time.Second {
		return nil, nil
	}
	return &record, nil
}

func (s HoldoutNodeEvidence) ObserveHoldoutRuntime(ctx context.Context, pod HoldoutPodIdentity, digest string) (HoldoutRuntimeEvidence, error) {
	record, err := s.current(ctx, pod)
	if err != nil {
		return HoldoutRuntimeEvidence{}, err
	}
	if record != nil && record.ProcessesStopped {
		return HoldoutRuntimeEvidence{}, errHoldoutDaemonLost
	}
	if record == nil || record.Runtime.ImageDigest != digest {
		return HoldoutRuntimeEvidence{}, errors.New("no current prepared holdout runtime evidence")
	}
	return record.Runtime, nil
}

func (s HoldoutNodeEvidence) HoldoutPodFenced(ctx context.Context, pod HoldoutPodIdentity) (bool, error) {
	record, err := s.current(ctx, pod)
	return record != nil && record.ProcessesStopped, err
}

func (s HoldoutNodeEvidence) HoldoutVolumesRemoved(ctx context.Context, pod HoldoutPodIdentity) (bool, error) {
	record, err := s.current(ctx, pod)
	return record != nil && record.ProcessesStopped && record.VolumesRemoved, err
}
