package kube

import (
	"encoding/json"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestHoldoutNodeEvidenceRejectsWrongScopeAndStaleAcknowledgement(t *testing.T) {
	ctx := t.Context()
	pod := HoldoutPodIdentity{Namespace: "workers-docker", Name: "uzi-holdout-attempt", UID: "original", NodeName: "node"}
	ready := holdoutNodeRecord{Runtime: HoldoutRuntimeEvidence{
		Identity: pod, ObservedAt: time.Now(), ImageDigest: "fixture-digest",
	}}
	object := func(namespace string, record holdoutNodeRecord) *corev1.ConfigMap {
		t.Helper()
		body, err := json.Marshal(record)
		if err != nil {
			t.Fatal(err)
		}
		return &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: "evidence-" + pod.Name},
			Data:       map[string]string{"evidence.json": string(body)},
		}
	}
	const trusted = "control-plane"
	untrusted := ready
	untrusted.ProcessesStopped, untrusted.VolumesRemoved = true, true
	client := fake.NewSimpleClientset(object(pod.Namespace, untrusted), object(trusted, ready))
	source := HoldoutNodeEvidence{Namespace: trusted, Client: client}
	if got, err := source.ObserveHoldoutRuntime(ctx, pod, ready.Runtime.ImageDigest); err != nil || got.Identity != pod {
		t.Fatalf("trusted current observation unavailable: %+v %v", got, err)
	}
	if complete, err := source.HoldoutVolumesRemoved(ctx, pod); err != nil || complete {
		t.Fatal("accepted untrusted namespace's cleanup acknowledgement")
	}

	wrongUID := untrusted
	wrongUID.Runtime.Identity.UID = "successor"
	old := untrusted
	old.Runtime.ObservedAt = time.Now().Add(-time.Minute)
	for _, record := range []holdoutNodeRecord{wrongUID, old, untrusted} {
		if _, err := client.CoreV1().ConfigMaps(trusted).Update(ctx, object(trusted, record), metav1.UpdateOptions{}); err != nil {
			t.Fatal(err)
		}
		got, err := source.HoldoutVolumesRemoved(ctx, pod)
		if err != nil || got != (record == untrusted) {
			t.Fatalf("invalid exact-identity receipt disposition %v, err %v", got, err)
		}
	}
	pod.NodeName = ""
	if stopped, err := source.HoldoutPodFenced(ctx, pod); err != nil || !stopped {
		t.Fatal("authoritative UID evidence could not recover unknown node assignment")
	}
}
