package kube

import (
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"

	"github.com/vtmocanu/uzi/controller/internal/apiclient"
)

func TestTrialHoldoutReconcilerLostCreateReply(t *testing.T) {
	for _, resource := range []apiclient.HoldoutProvisionResource{apiclient.HoldoutProvisionSecret, apiclient.HoldoutProvisionPod} {
		for _, tc := range []struct {
			name       string
			committed  bool
			lateCommit bool
		}{
			{name: "committed before restart", committed: true},
			{name: "committed after stop", lateCommit: true},
			{name: "authoritatively never committed"},
		} {
			t.Run(string(resource)+"/"+tc.name, func(t *testing.T) {
				f := newHoldoutReconcileFixture(t, holdoutReconcileOptions{trial: true, dropPost: resource, commitPost: tc.committed})
				creatingPod := resource == apiclient.HoldoutProvisionPod
				wantPodPosts := int32(0)
				if creatingPod {
					f.pass(t) // Create and record the join Secret.
					wantPodPosts = 1
				}
				next, err := f.r.Reconcile(t.Context(), "")
				if err == nil || !strings.Contains(err.Error(), "create outcome is unresolved") || next != f.api.item.AttemptID {
					t.Fatalf("lost %s POST reply yielded cursor %q and error %v", resource, next, err)
				}
				pending := f.api.p
				state, uid := pending.Secret, pending.SecretUID
				if creatingPod {
					state, uid = pending.Pod, pending.PodUID
				}
				if !pending.Trial || state != apiclient.HoldoutCreateOutstanding || uid != "" {
					t.Fatalf("lost %s reply must leave a durable V2 grant without an observed UID: %+v", resource, pending)
				}
				name := holdoutNamePrefix + pending.AttemptID
				pods := f.kube.CoreV1().Pods(pending.Namespace)
				secrets := f.kube.CoreV1().Secrets(pending.Namespace)
				f.restart(t)
				f.pass(t)
				if !tc.committed {
					if f.api.p != pending {
						t.Fatalf("absence while active resolved the lost POST: %+v", f.api.p)
					}
					f.api.item.Stop = true
					f.pass(t)
					f.pass(t)
					pending.Stopping = true
					pending.Revision++
					if f.api.p != pending || f.api.cleanupAttempts != 0 {
						t.Fatalf("absence after stop resolved the lost POST: %+v", f.api.p)
					}
					for _, action := range f.kube.Actions() {
						if action.Matches("delete", "pods") || action.Matches("delete", "secrets") {
							t.Fatalf("unresolved POST allowed deletion of %s", action.GetResource().Resource)
						}
					}
				}

				wantState, wantUID := apiclient.HoldoutCreateSucceeded, "join-uid"
				if creatingPod {
					wantUID = "pod-uid"
				}
				switch {
				case tc.lateCommit:
					var object runtime.Object
					if creatingPod {
						pod := f.pendingPod.Load()
						if pod == nil {
							t.Fatal("Pod POST did not reach the fake")
						}
						object = pod
					} else {
						secret := f.pendingSecret.Load()
						if secret == nil {
							t.Fatal("Secret POST did not reach the fake")
						}
						object = secret
					}
					if err := f.kube.Tracker().Add(object); err != nil {
						t.Fatal(err)
					}
					f.pass(t) // Recover the exact UID even after stop.
				case !tc.committed:
					// Supply affirmative resolution in the API readback. The
					// controller cannot derive this from Kubernetes absence.
					wantState, wantUID = apiclient.HoldoutCreateNeverCommitted, ""
					f.api.p.Revision++
					if creatingPod {
						f.api.p.Pod = wantState
					} else {
						f.api.p.Secret = wantState
					}
				}

				p := f.api.p
				state, uid = p.Secret, p.SecretUID
				if creatingPod {
					state, uid = p.Pod, p.PodUID
				}
				if state != wantState || uid != wantUID || p.Bound || p.Stopped || p.ProcessStopped {
					t.Fatalf("incorrect %s resolution before cleanup: %+v", resource, p)
				}
				f.api.item.Stop = true
				if creatingPod && wantState == apiclient.HoldoutCreateSucceeded {
					f.pass(t) // Request Pod stop.
					f.pass(t) // Pod absence alone supplies neither termination nor volume proof.
					if _, err := pods.Get(t.Context(), name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
						t.Fatalf("expected the resolved Pod to be removed, got %v", err)
					}
					join, err := secrets.Get(t.Context(), name+"-join", metav1.GetOptions{})
					if err != nil || string(join.UID) != p.SecretUID || f.api.p.ProcessStopped || f.api.p.Stopped {
						t.Fatalf("missing Pod released its join custody before teardown evidence: %+v, %v", f.api.p, err)
					}
					f.evidence(t, HoldoutRuntimeEvidence{
						Identity:   HoldoutPodIdentity{Namespace: p.Namespace, Name: name, UID: "pod-uid", NodeName: "node-a"},
						ObservedAt: time.Now(),
					}, true, true)
					f.pass(t) // Persist process stop and recover the node from trusted evidence.
					if !f.api.p.ProcessStopped || f.api.p.NodeName != "node-a" || f.api.p.Stopped {
						t.Fatalf("expected exact process stop before final cleanup: %+v", f.api.p)
					}
				}
				if p.SecretUID != "" {
					f.pass(t) // Delete the join Secret.
				}
				f.pass(t) // Acknowledge cleanup once the authorized effects are resolved.
				if !f.api.p.Stopped || f.api.cleanupAttempts != 1 || f.api.reservations != 1 ||
					f.secretPosts.Load() != 1 || f.podPosts.Load() != wantPodPosts {
					t.Fatalf("expected one reservation and no re-POSTs, with one cleanup acknowledgement: %+v, Secret POSTs=%d, Pod POSTs=%d, cleanup attempts=%d",
						f.api.p, f.secretPosts.Load(), f.podPosts.Load(), f.api.cleanupAttempts)
				}
				if _, err := secrets.Get(t.Context(), name+"-join", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
					t.Fatalf("expected the join Secret to be absent after cleanup, got %v", err)
				}
			})
		}
	}
}

func TestTrialHoldoutReconcilerLostCleanupReply(t *testing.T) {
	for _, tc := range []struct {
		name      string
		committed bool
	}{
		{name: "committed", committed: true},
		{name: "rolled back"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldoutReconcileFixture(t, holdoutReconcileOptions{trial: true})
			_, e := f.runningPod(t)
			f.evidence(t, e, false, false)
			f.pass(t)
			if !f.api.p.Bound {
				t.Fatal("prepared V2 Pod did not bind")
			}
			f.api.dropCleanupReply, f.api.cleanupCommits = true, tc.committed
			f.api.item.Stop = true
			f.pass(t) // Revoke and request Pod stop.
			f.evidence(t, e, true, true)
			f.pass(t) // Persist process stop.
			f.pass(t) // Delete the join Secret.
			before := f.api.p
			if !before.Stopping || !before.ProcessStopped || before.Stopped || f.api.cleanupAttempts != 0 {
				t.Fatalf("expected process stop without a cleanup acknowledgement: %+v", before)
			}
			if _, err := f.kube.CoreV1().Pods(before.Namespace).Get(t.Context(), e.Identity.Name, metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Fatalf("expected Pod absence before cleanup acknowledgement, got %v", err)
			}
			if _, err := f.kube.CoreV1().Secrets(before.Namespace).Get(t.Context(), e.Identity.Name+"-join", metav1.GetOptions{}); !apierrors.IsNotFound(err) {
				t.Fatalf("expected Secret absence before cleanup acknowledgement, got %v", err)
			}

			next, err := f.r.Reconcile(t.Context(), "")
			if !errors.Is(err, io.ErrUnexpectedEOF) || next != before.AttemptID || f.api.cleanupAttempts != 1 {
				t.Fatalf("expected one cleanup submission with a lost reply, got cursor %q, attempts %d, error %v", next, f.api.cleanupAttempts, err)
			}
			cleaned := before
			cleaned.Stopped = true
			cleaned.Revision++
			want := before
			if tc.committed {
				want = cleaned
			}
			if f.api.p != want {
				t.Fatalf("unexpected durable state after dropping cleanup reply: %+v, want %+v", f.api.p, want)
			}

			f.restart(t)
			f.kube.ClearActions()
			stale := e
			stale.ObservedAt = time.Now().Add(-time.Minute)
			f.evidence(t, stale, true, true)
			f.pass(t)
			if f.api.p != want || f.api.cleanupAttempts != 1 {
				t.Fatalf("restart replayed cleanup without current evidence or after commit: %+v, attempts %d", f.api.p, f.api.cleanupAttempts)
			}
			e.ObservedAt = time.Now()
			f.evidence(t, e, true, true)
			f.pass(t)
			wantAttempts := 2
			if tc.committed {
				wantAttempts = 1
			}
			if f.api.p != cleaned || f.api.cleanupAttempts != wantAttempts || f.api.reservations != 1 ||
				f.secretPosts.Load() != 1 || f.podPosts.Load() != 1 {
				t.Fatalf("restart must converge to one commit without reprovisioning: %+v, cleanup attempts %d", f.api.p, f.api.cleanupAttempts)
			}
			for _, action := range f.kube.Actions() {
				if action.Matches("delete", "pods") || action.Matches("delete", "secrets") {
					t.Fatalf("restart repeated deletion of %s", action.GetResource().Resource)
				}
			}
		})
	}
}

func (f *holdoutReconcileFixture) runningPod(t *testing.T) (*corev1.Pod, HoldoutRuntimeEvidence) {
	t.Helper()
	f.pass(t) // Create the Secret.
	f.pass(t) // Create the Pod.
	p := f.api.p
	pods := f.kube.CoreV1().Pods(p.Namespace)
	name := holdoutNamePrefix + p.AttemptID
	pod, err := pods.Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	pod.Spec.NodeName, pod.Status.Phase = "node-a", corev1.PodRunning
	pod.Status.InitContainerStatuses = []corev1.ContainerStatus{{
		Name:  pod.Spec.InitContainers[0].Name,
		State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
	}}
	if _, err := pods.Update(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.pass(t) // Persist assignment.
	return pod, HoldoutRuntimeEvidence{
		Identity:   HoldoutPodIdentity{Namespace: p.Namespace, Name: name, UID: pod.UID, NodeName: "node-a"},
		ObservedAt: time.Now(), ImageDigest: p.ImageDigest, LocalImageID: p.ImageDigest,
		Rootless: true, Preloaded: true, OuterCgroupEnforced: true, CgroupControlsHidden: true,
		CPUMillis: 1000, MemoryBytes: 1024, PIDs: 128, ScratchBytes: 1024, StageBytes: 1024,
	}
}
