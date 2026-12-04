package kube

import (
	"context"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ktesting "k8s.io/client-go/testing"
)

type holdoutTestEvidence func(context.Context, HoldoutPodIdentity, string) (HoldoutRuntimeEvidence, error)

func (f holdoutTestEvidence) ObserveHoldoutRuntime(ctx context.Context, identity HoldoutPodIdentity, digest string) (HoldoutRuntimeEvidence, error) {
	return f(ctx, identity, digest)
}

func TestHoldoutPreparedRuntimeRefusesWeakerEvidence(t *testing.T) {
	l, client, store := holdoutLifecycleFixture()
	client.PrependReactor("create", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		pod := action.(ktesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
		pod.UID = "exact-uid"
		pod.Spec.NodeName = "eligible-node"
		pod.Status.Phase = corev1.PodRunning
		return true, pod, client.Tracker().Add(pod)
	})
	requireHoldoutPending(t, holdoutPass(t, l, store, false))
	attempt := store.intent.Spec.AttemptID
	digest := "sha256:" + strings.Repeat("a", 64)
	if _, err := l.ObservePreparedHoldout(t.Context(), attempt, digest, nil); err == nil {
		t.Fatal("legacy/unknown evidence provider allowed custody")
	}
	for _, tc := range []struct {
		name   string
		change func(*HoldoutRuntimeEvidence)
	}{
		{"current", nil},
		{"rootful", func(e *HoldoutRuntimeEvidence) { e.Rootless = false }},
		{"cold image", func(e *HoldoutRuntimeEvidence) { e.Preloaded = false }},
		{"wrong digest", func(e *HoldoutRuntimeEvidence) { e.ImageDigest = "" }},
		{"unresolved image ID", func(e *HoldoutRuntimeEvidence) { e.LocalImageID = "" }},
		{"wrong UID", func(e *HoldoutRuntimeEvidence) { e.Identity.UID = "replacement" }},
		{"wrong node", func(e *HoldoutRuntimeEvidence) { e.Identity.NodeName = "replacement" }},
		{"expired", func(e *HoldoutRuntimeEvidence) { e.ObservedAt = e.ObservedAt.Add(-time.Minute) }},
		{"future", func(e *HoldoutRuntimeEvidence) { e.ObservedAt = e.ObservedAt.Add(time.Minute) }},
		{"unknown descendant cgroup", func(e *HoldoutRuntimeEvidence) { e.OuterCgroupEnforced = false }},
		{"exposed cgroup controls", func(e *HoldoutRuntimeEvidence) { e.CgroupControlsHidden = false }},
		{"unlimited CPU", func(e *HoldoutRuntimeEvidence) { e.CPUMillis = 0 }},
		{"weak CPU", func(e *HoldoutRuntimeEvidence) { e.CPUMillis++ }},
		{"weak memory", func(e *HoldoutRuntimeEvidence) { e.MemoryBytes++ }},
		{"weak PIDs", func(e *HoldoutRuntimeEvidence) { e.PIDs++ }},
		{"weak scratch", func(e *HoldoutRuntimeEvidence) { e.ScratchBytes++ }},
		{"weak stage", func(e *HoldoutRuntimeEvidence) { e.StageBytes++ }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source := holdoutTestEvidence(func(_ context.Context, id HoldoutPodIdentity, image string) (HoldoutRuntimeEvidence, error) {
				e := HoldoutRuntimeEvidence{
					Identity: id, ObservedAt: time.Now(), ImageDigest: image,
					LocalImageID: "sha256:" + strings.Repeat("b", 64),
					Rootless:     true, Preloaded: true, OuterCgroupEnforced: true, CgroupControlsHidden: true,
					CPUMillis: 1000, MemoryBytes: 2 << 30, PIDs: 128, ScratchBytes: 512 << 20, StageBytes: 256 << 20,
				}
				if tc.change != nil {
					tc.change(&e)
				}
				return e, nil
			})
			got, err := l.ObservePreparedHoldout(t.Context(), attempt, digest, source)
			if tc.change == nil {
				if err != nil || got.ImageDigest != digest || got.Identity.UID != "exact-uid" {
					t.Fatalf("current evidence refused: %+v %v", got, err)
				}
			} else if err == nil || got != (HoldoutRuntimeEvidence{}) {
				t.Fatalf("insufficient evidence granted custody: %+v %v", got, err)
			}
		})
	}
}
