package kube

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"
)

type holdoutTestStore struct {
	intent           HoldoutIntent
	outcomeAttempts  int
	conflictOutcomes bool
}

func (s *holdoutTestStore) LoadHoldoutIntent(context.Context, string) (HoldoutIntent, error) {
	return s.intent, nil
}

func (s *holdoutTestStore) SwapHoldoutIntent(_ context.Context, next HoldoutIntent) (bool, error) {
	if next.Create == HoldoutCreateSucceeded && s.intent.Create == HoldoutCreateOutstanding {
		s.outcomeAttempts++
		if s.conflictOutcomes {
			return false, nil
		}
	}
	if next.Revision != s.intent.Revision {
		return false, nil
	}
	next.Revision++
	s.intent = next
	return true, nil
}

type holdoutTestFence func(context.Context, HoldoutPodIdentity) (bool, error)

func (fn holdoutTestFence) HoldoutPodFenced(ctx context.Context, pod HoldoutPodIdentity) (bool, error) {
	return fn(ctx, pod)
}

type holdoutTestVolumeFence func(context.Context, HoldoutPodIdentity) (bool, error)

func (fn holdoutTestVolumeFence) HoldoutVolumesRemoved(ctx context.Context, pod HoldoutPodIdentity) (bool, error) {
	return fn(ctx, pod)
}

func holdoutLifecycleFixture() (HoldoutLifecycle, *fake.Clientset, *holdoutTestStore) {
	spec, cfg := holdoutRenderInput()
	store := &holdoutTestStore{intent: HoldoutIntent{Spec: spec, Namespace: cfg.DockerNamespace, JoinSecretUID: "secret-uid"}}
	client := fake.NewSimpleClientset(&corev1.Secret{ObjectMeta: metav1.ObjectMeta{
		Name: spec.JoinSecretName, Namespace: cfg.DockerNamespace, UID: store.intent.JoinSecretUID,
	}})
	lifecycle := HoldoutLifecycle{
		Client: client, Config: cfg, Store: store,
		Volumes: holdoutTestVolumeFence(func(context.Context, HoldoutPodIdentity) (bool, error) { return true, nil }),
		createPod: func(ctx context.Context, pod *corev1.Pod) (*corev1.Pod, error) {
			pod.ResourceVersion = "1"
			return client.CoreV1().Pods(pod.Namespace).Create(ctx, pod, metav1.CreateOptions{})
		},
	}
	return lifecycle, client, store
}

func holdoutPass(t *testing.T, l HoldoutLifecycle, s *holdoutTestStore, stop bool) HoldoutProgress {
	t.Helper()
	got, err := l.Reconcile(t.Context(), s.intent.Spec.AttemptID, stop)
	if err != nil {
		t.Fatal(err)
	}
	return got
}

func requireHoldoutPending(t *testing.T, got HoldoutProgress) {
	t.Helper()
	if got != (HoldoutProgress{}) {
		t.Fatalf("expected pending progress, got %+v", got)
	}
}

func markHoldoutTerminal(pod *corev1.Pod) {
	pod.Status.Phase = corev1.PodSucceeded
	for _, c := range pod.Spec.Containers {
		pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, corev1.ContainerStatus{
			Name: c.Name, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
		})
	}
	for _, c := range pod.Spec.InitContainers {
		pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, corev1.ContainerStatus{
			Name: c.Name, State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
		})
	}
}

func TestHoldoutPodCreateDoesNotRetry(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				if r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/pods") {
					t.Error("expected a single pod create")
				}
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "1")
				w.Header().Set("Location", r.URL.Path)
				w.WriteHeader(status)
			}))
			t.Cleanup(server.Close)
			creator, err := NewHoldoutPodCreator(&rest.Config{Host: server.URL})
			if err != nil {
				t.Fatal(err)
			}
			spec, cfg := holdoutRenderInput()
			pod, err := RenderHoldoutPod(spec, cfg)
			if err != nil {
				t.Fatal(err)
			}
			l := HoldoutLifecycle{Creator: creator}
			if _, err := l.createOnce(t.Context(), pod); err == nil || requests.Load() != 1 {
				t.Fatalf("ambiguous create request count %d, error %v", requests.Load(), err)
			}
		})
	}
}

func TestHoldoutLifecycleLostReplyAndLateCreate(t *testing.T) {
	l, client, store := holdoutLifecycleFixture()
	var late *corev1.Pod
	client.PrependReactor("create", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		if store.intent.Create != HoldoutCreateOutstanding {
			t.Fatal("POST preceded durable create intent")
		}
		if late != nil {
			t.Fatal("duplicate POST after unknown outcome")
		}
		late = action.(ktesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
		late.UID = "late-uid"
		return true, nil, errors.New("upstream response includes sensitive material")
	})
	got, err := l.Reconcile(t.Context(), store.intent.Spec.AttemptID, false)
	requireHoldoutPending(t, got)
	if err == nil || strings.Contains(err.Error(), "sensitive material") {
		t.Fatalf("expected a redacted unresolved outcome, got %v", err)
	}

	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	if store.intent.PodUID != "" || store.intent.Stopped {
		t.Fatal("absence supplied pod identity or stop proof")
	}
	for _, action := range client.Actions() {
		if action.Matches("delete", "pods") || action.GetResource().Resource == "secrets" {
			t.Fatalf("absence crossed unresolved create barrier: %s %s", action.GetVerb(), action.GetResource().Resource)
		}
	}

	markHoldoutTerminal(late)
	if err := client.Tracker().Add(late); err != nil {
		t.Fatal(err)
	}
	requireHoldoutPending(t, holdoutPass(t, l, store, false))
	if store.intent.PodUID != late.UID || store.intent.Create != HoldoutCreateSucceeded {
		t.Fatalf("observed exact late pod did not resolve its single create: %+v", store.intent)
	}
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	if !holdoutPass(t, l, store, true).Cleaned {
		t.Fatal("late pod and join secret survived cleanup")
	}
	if !store.intent.Stopped {
		t.Fatal("late pod was removed before its stop was confirmed")
	}

}

func TestHoldoutLifecycleTerminalUIDAndCleanup(t *testing.T) {
	l, client, store := holdoutLifecycleFixture()
	var created *corev1.Pod
	client.PrependReactor("create", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		created = action.(ktesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
		created.UID = "server-uid"
		return true, created, client.Tracker().Add(created)
	})
	requireHoldoutPending(t, holdoutPass(t, l, store, false))
	if store.intent.Create != HoldoutCreateSucceeded || holdoutPass(t, l, store, false).PodUID != "server-uid" {
		t.Fatal("controller-observed UID was unavailable after durable create outcome")
	}

	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	terminal := created.DeepCopy()
	markHoldoutTerminal(terminal)
	terminal.UID = "replacement"
	gvr := corev1.SchemeGroupVersion.WithResource("pods")
	if err := client.Tracker().Update(gvr, terminal, created.Namespace); err != nil {
		t.Fatal(err)
	}
	progress, err := l.Reconcile(t.Context(), store.intent.Spec.AttemptID, true)
	requireHoldoutPending(t, progress)
	if err == nil || store.intent.Stopped {
		t.Fatal("replacement UID supplied stop proof")
	}

	terminal.UID = created.UID
	// Phase and worker termination alone leave the daemon's stop unproven.
	partial := terminal.DeepCopy()
	partial.Status.InitContainerStatuses = nil
	if err := client.Tracker().Update(gvr, partial, created.Namespace); err != nil {
		t.Fatal(err)
	}
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	if store.intent.Stopped {
		t.Fatal("incomplete terminal status supplied stop proof")
	}
	if err := client.Tracker().Update(gvr, terminal, created.Namespace); err != nil {
		t.Fatal(err)
	}
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	if !store.intent.Stopped {
		t.Fatal("exact terminal pod did not produce durable stop proof")
	}
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	if !holdoutPass(t, l, store, true).Cleaned {
		t.Fatal("expected cleanup after both objects were removed")
	}
	var deleted []types.UID
	for _, action := range client.Actions() {
		if action.GetVerb() == "delete" {
			opts := action.(ktesting.DeleteAction).GetDeleteOptions()
			if opts.Preconditions == nil || opts.Preconditions.UID == nil {
				t.Fatal("delete lacked UID precondition")
			}
			deleted = append(deleted, *opts.Preconditions.UID)
		}
	}
	if len(deleted) != 2 || deleted[0] != created.UID || deleted[1] != store.intent.JoinSecretUID {
		t.Fatalf("unexpected cleanup targets: %v", deleted)
	}
}

func TestHoldoutLifecycleRefusesModifiedPodShape(t *testing.T) {
	for _, tc := range []struct {
		name   string
		modify func(*corev1.Pod)
	}{
		{"rootful daemon", func(p *corev1.Pod) {
			p.Spec.InitContainers[2].SecurityContext.RunAsUser = ptr(int64(0))
			p.Spec.InitContainers[2].SecurityContext.RunAsNonRoot = ptr(false)
		}},
		{"node profile", func(p *corev1.Pod) {
			p.Spec.NodeSelector = map[string]string{"profile": "different"}
		}},
		{"host PID namespace", func(p *corev1.Pod) { p.Spec.HostPID = true }},
		{"unexpected writable volume", func(p *corev1.Pod) {
			p.Spec.Containers[0].VolumeMounts = append(p.Spec.Containers[0].VolumeMounts,
				corev1.VolumeMount{Name: "unexpected", MountPath: "/extra"})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, client, store := holdoutLifecycleFixture()
			client.PrependReactor("create", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
				created := action.(ktesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
				created.UID = "modified-uid"
				tc.modify(created)
				return true, created, client.Tracker().Add(created)
			})
			requireHoldoutPending(t, holdoutPass(t, l, store, false))
			got, err := l.Reconcile(t.Context(), store.intent.Spec.AttemptID, false)
			requireHoldoutPending(t, got)
			if err == nil {
				t.Fatal("modified pod shape did not fail closed")
			}
			requireHoldoutPending(t, holdoutPass(t, l, store, true))
			if !store.intent.StopRequested {
				t.Fatal("modified pod shape prevented recording stop intent")
			}
		})
	}
}

func TestHoldoutLifecycleAbsentKnownPodNeedsFence(t *testing.T) {
	l, _, store := holdoutLifecycleFixture()
	store.intent.Create = HoldoutCreateSucceeded
	store.intent.PodUID = "missing-uid"
	store.intent.NodeName = "trusted-node"
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	if store.intent.Stopped {
		t.Fatal("absence of a known pod supplied stop proof")
	}
	l.Fence = holdoutTestFence(func(ctx context.Context, got HoldoutPodIdentity) (bool, error) {
		want := HoldoutPodIdentity{
			Namespace: store.intent.Namespace, Name: "uzi-holdout-" + store.intent.Spec.AttemptID,
			UID: "missing-uid", NodeName: "trusted-node",
		}
		if got != want {
			t.Fatalf("fence got %+v, want %+v", got, want)
		}
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("fence had no deadline")
		}
		return true, nil
	})
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	if !holdoutPass(t, l, store, true).Cleaned {
		t.Fatal("trusted fence did not allow cleanup")
	}
}

func TestHoldoutLifecycleBoundsOutcomeCAS(t *testing.T) {
	l, client, store := holdoutLifecycleFixture()
	store.conflictOutcomes = true
	client.PrependReactor("create", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		pod := action.(ktesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
		pod.UID = "server-uid"
		return true, pod, client.Tracker().Add(pod)
	})
	got, err := l.Reconcile(t.Context(), store.intent.Spec.AttemptID, false)
	requireHoldoutPending(t, got)
	if err == nil || store.outcomeAttempts != 3 || store.intent.Create != HoldoutCreateOutstanding {
		t.Fatalf("expected bounded CAS with unresolved outcome, attempts=%d err=%v", store.outcomeAttempts, err)
	}
	requireHoldoutPending(t, holdoutPass(t, l, store, false))
	requireHoldoutPending(t, holdoutPass(t, l, store, false))
	for _, action := range client.Actions()[1:] {
		if !action.Matches("get", "pods") {
			t.Fatalf("unexpected action after failed outcome write: %s", action.GetVerb())
		}
	}
}

func TestHoldoutLifecycleRequestsStopAndWaitsForVolumeEvidence(t *testing.T) {
	l, client, store := holdoutLifecycleFixture()
	client.PrependReactor("create", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		pod := action.(ktesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
		pod.UID = "live-uid"
		pod.Spec.NodeName = "trusted-node"
		pod.Status.Phase = corev1.PodRunning
		return true, pod, client.Tracker().Add(pod)
	})
	requireHoldoutPending(t, holdoutPass(t, l, store, false))
	l.Fence = holdoutTestFence(func(context.Context, HoldoutPodIdentity) (bool, error) {
		return false, errors.New("trusted evidence temporarily unavailable")
	})
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	requested := false
	for _, action := range client.Actions() {
		if action.Matches("delete", "pods") {
			opts := action.(ktesting.DeleteAction).GetDeleteOptions()
			requested = opts.Preconditions != nil && opts.Preconditions.UID != nil && *opts.Preconditions.UID == "live-uid" &&
				opts.Preconditions.ResourceVersion != nil && *opts.Preconditions.ResourceVersion == "1"
		}
	}
	if !requested || store.intent.Stopped {
		t.Fatal("expected a UID-scoped stop request without proof")
	}
	got, err := l.Reconcile(t.Context(), store.intent.Spec.AttemptID, true)
	requireHoldoutPending(t, got)
	if err == nil || store.intent.Stopped {
		t.Fatal("pod object disappearance counted as a node stop")
	}
	l.Fence = holdoutTestFence(func(_ context.Context, id HoldoutPodIdentity) (bool, error) {
		return id.UID == "live-uid" && id.NodeName == "trusted-node", nil
	})
	l.Volumes = holdoutTestVolumeFence(func(context.Context, HoldoutPodIdentity) (bool, error) { return false, nil })
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	for _, action := range client.Actions() {
		if action.Matches("delete", "secrets") {
			t.Fatal("cleanup retired the join Secret before volume evidence")
		}
	}
	l.Volumes = holdoutTestVolumeFence(func(_ context.Context, id HoldoutPodIdentity) (bool, error) {
		return id.UID == "live-uid" && id.NodeName == "trusted-node", nil
	})
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	if !holdoutPass(t, l, store, true).Cleaned {
		t.Fatal("complete exact evidence did not permit cleanup")
	}
}

func TestHoldoutLifecycleRetainsAssignmentBeforeStop(t *testing.T) {
	l, client, store := holdoutLifecycleFixture()
	var pending *corev1.Pod
	client.PrependReactor("create", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		pending = action.(ktesting.CreateAction).GetObject().(*corev1.Pod).DeepCopy()
		pending.UID = "pending-uid"
		return true, pending, client.Tracker().Add(pending)
	})
	assigned := false
	client.PrependReactor("delete", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
		opts := action.(ktesting.DeleteAction).GetDeleteOptions()
		if opts.Preconditions == nil || opts.Preconditions.ResourceVersion == nil {
			t.Fatal("stop request lacked version precondition")
		}
		if !assigned {
			assigned = true
			current := pending.DeepCopy()
			current.Spec.NodeName = "newly-assigned-node"
			current.ResourceVersion = "2"
			if err := client.Tracker().Update(corev1.SchemeGroupVersion.WithResource("pods"), current, current.Namespace); err != nil {
				t.Fatal(err)
			}
			return true, nil, apierrors.NewConflict(corev1.Resource("pods"), current.Name, errors.New("pod changed"))
		}
		if *opts.Preconditions.ResourceVersion != "2" || store.intent.NodeName != "newly-assigned-node" {
			t.Fatal("stop retried before the new binding was retained")
		}
		return false, nil, nil
	})
	requireHoldoutPending(t, holdoutPass(t, l, store, false))
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	requireHoldoutPending(t, holdoutPass(t, l, store, true))
	if !assigned || store.intent.NodeName != "newly-assigned-node" || store.intent.Stopped {
		t.Fatal("binding was lost or cleanup was confirmed without stop proof")
	}
}
