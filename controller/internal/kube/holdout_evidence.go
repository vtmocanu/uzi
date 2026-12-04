package kube

import (
	"context"
	"errors"
	"regexp"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

var holdoutDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

var errHoldoutDaemonLost = errors.New("holdout daemon was lost")

func holdoutDaemonLost(pod *corev1.Pod) bool {
	for _, status := range pod.Status.InitContainerStatuses {
		if status.Name == dindContainerName {
			return status.RestartCount > 0 || status.State.Terminated != nil || status.LastTerminationState.Terminated != nil
		}
	}
	return false
}

// HoldoutRuntimeEvidence is returned by a trusted node/runtime control-plane
// source. A worker advertisement or assertion cannot implement this authority.
type HoldoutRuntimeEvidence struct {
	Identity             HoldoutPodIdentity
	ObservedAt           time.Time
	ImageDigest          string
	LocalImageID         string
	Rootless             bool
	Preloaded            bool
	OuterCgroupEnforced  bool
	CgroupControlsHidden bool
	CPUMillis            int64
	MemoryBytes          int64
	PIDs                 int64
	ScratchBytes         int64
	StageBytes           int64
}

type HoldoutEvidenceSource interface {
	ObserveHoldoutRuntime(context.Context, HoldoutPodIdentity, string) (HoldoutRuntimeEvidence, error)
}

// ObservePreparedHoldout re-observes the persisted pod identity and isolated
// shape before and after consulting the trusted node/runtime source.
func (l HoldoutLifecycle) ObservePreparedHoldout(ctx context.Context, attemptID, imageDigest string, source HoldoutEvidenceSource) (HoldoutRuntimeEvidence, error) {
	if l.Client == nil || l.Store == nil || source == nil || !holdoutDigest.MatchString(imageDigest) {
		return HoldoutRuntimeEvidence{}, errors.New("holdout runtime evidence capability unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, holdoutReconcileTimeout)
	defer cancel()
	intent, expected, err := l.load(ctx, attemptID)
	if err != nil || intent.StopRequested || intent.Create != HoldoutCreateSucceeded || intent.PodUID == "" || intent.NodeName == "" {
		return HoldoutRuntimeEvidence{}, errors.New("holdout pod reservation is unavailable")
	}
	identity := HoldoutPodIdentity{Namespace: intent.Namespace, Name: expected.Name, UID: intent.PodUID, NodeName: intent.NodeName}
	verifyPod := func() error {
		pod, err := l.Client.CoreV1().Pods(identity.Namespace).Get(ctx, identity.Name, metav1.GetOptions{})
		if err != nil || pod == nil || pod.UID != identity.UID || pod.Spec.NodeName != identity.NodeName ||
			!holdoutPodShapeMatches(expected, pod) {
			return errors.New("holdout pod evidence is stale")
		}
		if holdoutDaemonLost(pod) {
			return errHoldoutDaemonLost
		}
		if pod.DeletionTimestamp != nil || pod.Status.Phase != corev1.PodRunning {
			return errors.New("holdout pod evidence is stale")
		}
		return nil
	}
	if err := verifyPod(); err != nil {
		return HoldoutRuntimeEvidence{}, err
	}
	evidence, err := source.ObserveHoldoutRuntime(ctx, identity, imageDigest)
	if errors.Is(err, errHoldoutDaemonLost) {
		return HoldoutRuntimeEvidence{}, err
	}
	if verifyErr := verifyPod(); verifyErr != nil {
		return HoldoutRuntimeEvidence{}, verifyErr
	}
	if err != nil || !holdoutEvidenceSufficient(time.Now(), identity, imageDigest, evidence) {
		return HoldoutRuntimeEvidence{}, errors.New("holdout runtime evidence is insufficient")
	}
	return evidence, nil
}

func holdoutEvidenceSufficient(now time.Time, identity HoldoutPodIdentity, imageDigest string, e HoldoutRuntimeEvidence) bool {
	const MiB = 1024 * 1024
	return e.Identity == identity && !e.ObservedAt.After(now) && now.Sub(e.ObservedAt) <= 30*time.Second &&
		e.ImageDigest == imageDigest && holdoutDigest.MatchString(e.LocalImageID) &&
		e.Rootless && e.Preloaded && e.OuterCgroupEnforced && e.CgroupControlsHidden &&
		e.CPUMillis > 0 && e.CPUMillis <= 1000 &&
		e.MemoryBytes > 0 && e.MemoryBytes <= 2048*MiB &&
		e.PIDs > 0 && e.PIDs <= 128 &&
		e.ScratchBytes > 0 && e.ScratchBytes <= 512*MiB &&
		e.StageBytes > 0 && e.StageBytes <= 256*MiB
}
