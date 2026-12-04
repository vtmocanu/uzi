package kube

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/rest"
	ktesting "k8s.io/client-go/testing"

	"github.com/vtmocanu/uzi/controller/internal/apiclient"
)

func TestTrialHoldoutPodUsesTrialProtocol(t *testing.T) {
	r := HoldoutReconciler{workerImage: "fixture-worker"}
	base := apiclient.HoldoutProvision{AttemptID: "attempt", RunID: "run", WorkerID: "worker", ImageDigest: "fixture-image"}
	legacy := r.podSpec(base)
	if want := []string{"attempt", "run", "worker", "fixture-image"}; !slices.Equal(legacy.WorkerArgs, want) {
		t.Fatalf("base arguments = %v, want %v", legacy.WorkerArgs, want)
	}
	trial := base
	trial.Trial = true
	if got := r.podSpec(trial).WorkerArgs; !slices.Equal(got, append(legacy.WorkerArgs, apiclient.HoldoutTrialProfile)) {
		t.Fatalf("trial arguments = %v", got)
	}
	if sameHoldoutReservation(base, trial) {
		t.Fatal("changing the holdout mode must invalidate the reservation")
	}
}

type holdoutReconcileAPI struct {
	t                *testing.T
	p                apiclient.HoldoutProvision
	item             apiclient.HoldoutWork
	workErr          error
	deny             apiclient.HoldoutProvisionResource
	bindDenied       bool
	reservations     int
	lastEvidence     apiclient.HoldoutProfileEvidence
	cleanupAttempts  int
	dropCleanupReply bool
	cleanupCommits   bool
}

func (a *holdoutReconcileAPI) HoldoutWork(_ context.Context, after string) ([]apiclient.HoldoutWork, error) {
	if a.item.AttemptID <= after || a.p.Stopped {
		return nil, a.workErr
	}
	return []apiclient.HoldoutWork{a.item}, a.workErr
}

func (a *holdoutReconcileAPI) LoadHoldoutProvision(context.Context, string) (apiclient.HoldoutProvision, error) {
	if a.p.Revision == 0 {
		return a.p, apiclient.ErrHoldoutProvisionNotFound
	}
	return a.p, nil
}

func (a *holdoutReconcileAPI) ReserveHoldoutProvision(_ context.Context, attempt, namespace string) (apiclient.HoldoutProvision, error) {
	a.reservations++
	a.p.AttemptID, a.p.Namespace, a.p.Revision = attempt, namespace, 1
	return a.p, nil
}

func (a *holdoutReconcileAPI) update(attempt string, revision int64) {
	a.t.Helper()
	if a.item.AttemptID != attempt || a.p.Revision != revision {
		a.t.Fatalf("unexpected CAS %s/%d with provision %+v", attempt, revision, a.p)
	}
	a.p.Revision++
}

func (a *holdoutReconcileAPI) AuthorizeHoldoutCreate(_ context.Context, attempt string, revision int64, resource apiclient.HoldoutProvisionResource) (apiclient.HoldoutCreateAuthorization, error) {
	if a.deny == resource || a.p.Stopping {
		return apiclient.HoldoutCreateAuthorization{}, apiclient.ErrHoldoutProvisionConflict
	}
	a.update(attempt, revision)
	switch resource {
	case apiclient.HoldoutProvisionSecret:
		if a.p.Secret != apiclient.HoldoutCreateUnissued {
			a.t.Fatal("Secret authorization reused")
		}
		a.p.Secret = apiclient.HoldoutCreateOutstanding
		return apiclient.HoldoutCreateAuthorization{HoldoutProvision: a.p, JoinToken: "join-fixture"}, nil
	case apiclient.HoldoutProvisionPod:
		if a.p.Pod != apiclient.HoldoutCreateUnissued || a.p.Secret != apiclient.HoldoutCreateSucceeded {
			a.t.Fatal("Pod authorization reused or Secret unavailable")
		}
		a.p.Pod = apiclient.HoldoutCreateOutstanding
	}
	return apiclient.HoldoutCreateAuthorization{HoldoutProvision: a.p}, nil
}

func (a *holdoutReconcileAPI) ObserveHoldoutCreate(_ context.Context, attempt string, revision int64, o apiclient.HoldoutCreateObservation) (apiclient.HoldoutProvision, error) {
	a.update(attempt, revision)
	if o.Resource == apiclient.HoldoutProvisionSecret {
		if a.p.Secret != apiclient.HoldoutCreateOutstanding || o.UID != "join-uid" {
			a.t.Fatalf("unexpected Secret observation %+v", o)
		}
		a.p.Secret, a.p.SecretUID = o.Outcome, o.UID
	} else {
		if (a.p.Pod != apiclient.HoldoutCreateOutstanding && a.p.Pod != apiclient.HoldoutCreateSucceeded) || o.UID != "pod-uid" {
			a.t.Fatalf("unexpected Pod observation %+v", o)
		}
		a.p.Pod, a.p.PodUID, a.p.NodeName = o.Outcome, o.UID, o.NodeName
	}
	return a.p, nil
}

func (a *holdoutReconcileAPI) BindHoldoutPod(_ context.Context, attempt string, revision int64, e apiclient.HoldoutProfileEvidence) (apiclient.HoldoutProvision, error) {
	a.lastEvidence = e
	if a.bindDenied || a.p.Stopping {
		return a.p, apiclient.ErrHoldoutProvisionConflict
	}
	if !a.p.Bound {
		a.update(attempt, revision)
	} else if a.p.AttemptID != attempt || a.p.Revision != revision {
		a.t.Fatalf("unexpected refresh CAS %s/%d", attempt, revision)
	}
	if e.PodUID != a.p.PodUID || e.NodeName != a.p.NodeName || e.ImageDigest != a.p.ImageDigest || e.ObservedAt.IsZero() {
		a.t.Fatalf("unexpected binding evidence %+v", e)
	}
	a.p.Bound = true
	return a.p, nil
}

func (a *holdoutReconcileAPI) StopHoldoutProvision(_ context.Context, attempt string, revision int64) (apiclient.HoldoutProvision, error) {
	a.update(attempt, revision)
	if revision == 0 {
		a.p.AttemptID = attempt
		a.p.WorkerID, a.p.RunID, a.p.ImageDigest = "", "", ""
	}
	a.p.Stopping = true
	return a.p, nil
}

func (a *holdoutReconcileAPI) RecordHoldoutProcessStopped(_ context.Context, attempt string, revision int64, pod, node string) (apiclient.HoldoutProvision, error) {
	a.update(attempt, revision)
	if !a.p.Stopping || pod != a.p.PodUID || node != "node-a" {
		a.t.Fatal("termination was not scoped to the stopped Pod")
	}
	a.p.NodeName, a.p.ProcessStopped = node, true
	return a.p, nil
}

func (a *holdoutReconcileAPI) AcknowledgeHoldoutCleanup(_ context.Context, attempt string, revision int64, e apiclient.HoldoutCleanupEvidence) (apiclient.HoldoutProvision, error) {
	a.cleanupAttempts++
	want := apiclient.HoldoutCleanupEvidence{
		PodUID: a.p.PodUID, NodeName: a.p.NodeName, SecretUID: a.p.SecretUID,
		PodTerminated: a.p.PodUID != "", VolumesRemoved: a.p.PodUID != "", JoinRemoved: a.p.SecretUID != "",
	}
	if a.p.AttemptID != attempt || a.p.Revision != revision || !a.p.Stopping || a.p.Stopped ||
		a.p.Secret == apiclient.HoldoutCreateOutstanding || a.p.Pod == apiclient.HoldoutCreateOutstanding ||
		e != want || (e.PodTerminated && !a.p.ProcessStopped) {
		a.t.Fatalf("unexpected cleanup acknowledgement %s/%d: %+v", attempt, revision, e)
	}
	drop := a.dropCleanupReply && a.cleanupAttempts == 1
	if !drop || a.cleanupCommits {
		a.update(attempt, revision)
		a.p.Stopped = true
	}
	if drop {
		return apiclient.HoldoutProvision{}, io.ErrUnexpectedEOF
	}
	return a.p, nil
}

type holdoutReconcileFixture struct {
	r             *HoldoutReconciler
	api           *holdoutReconcileAPI
	kube          *fake.Clientset
	secretPosts   atomic.Int32
	podPosts      atomic.Int32
	pendingSecret atomic.Pointer[corev1.Secret]
	pendingPod    atomic.Pointer[corev1.Pod]
}

type holdoutReconcileOptions struct {
	trial        bool
	secretStatus int
	dropPost     apiclient.HoldoutProvisionResource
	commitPost   bool
}

func newHoldoutReconcileFixture(t *testing.T, opts holdoutReconcileOptions) *holdoutReconcileFixture {
	t.Helper()
	spec, cfg := holdoutRenderInput()
	cfg.APICAPEM = []byte("api-ca")
	a := &holdoutReconcileAPI{
		t: t, item: apiclient.HoldoutWork{AttemptID: spec.AttemptID},
		p: apiclient.HoldoutProvision{
			RunID: "3f969c76-bc69-474a-8a44-994b416b8005", WorkerID: spec.WorkerID, ImageDigest: "sha256:" + strings.Repeat("d", 64),
			Secret: apiclient.HoldoutCreateUnissued, Pod: apiclient.HoldoutCreateUnissued, Trial: opts.trial,
		},
	}
	f := &holdoutReconcileFixture{api: a, kube: fake.NewSimpleClientset()}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("unexpected Kubernetes request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		var obj runtime.Object
		var drop bool
		switch r.URL.Path {
		case "/api/v1/namespaces/" + cfg.DockerNamespace + "/secrets":
			f.secretPosts.Add(1)
			secret := &corev1.Secret{}
			if err := json.NewDecoder(r.Body).Decode(secret); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			secret.UID = "join-uid"
			if string(secret.Data[tokenKey]) != "join-fixture" || string(secret.Data[caCertKey]) != "api-ca" {
				t.Error("join material and API CA must be in the Secret")
			}
			if opts.secretStatus != 0 {
				f.pendingSecret.Store(secret)
				w.Header().Set("Location", r.URL.Path)
				w.Header().Set("Retry-After", "1")
				w.WriteHeader(opts.secretStatus)
				return
			}
			obj, drop = secret, opts.dropPost == apiclient.HoldoutProvisionSecret
			if drop && !opts.commitPost {
				f.pendingSecret.Store(secret)
			}
		case "/api/v1/namespaces/" + cfg.DockerNamespace + "/pods":
			f.podPosts.Add(1)
			pod := &corev1.Pod{}
			if err := json.NewDecoder(r.Body).Decode(pod); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if len(pod.Spec.Containers) == 0 {
				t.Error("holdout Pod omitted the worker")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			if args := pod.Spec.Containers[0].Args; opts.trial && (len(args) != 5 || args[4] != "eval_holdout_v2") {
				t.Errorf("trial worker arguments = %v, want the V2 profile", args)
			}
			// Match the API server's defaulting on downward-API field refs.
			for _, entry := range pod.Spec.Containers[0].Env {
				if entry.Name == "UZI_POD_UID" {
					entry.ValueFrom.FieldRef.APIVersion = "v1"
				}
			}
			pod.UID, pod.ResourceVersion = "pod-uid", "10"
			obj, drop = pod, opts.dropPost == apiclient.HoldoutProvisionPod
			if drop && !opts.commitPost {
				f.pendingPod.Store(pod)
			}
		default:
			t.Errorf("unexpected Kubernetes POST %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if !drop || opts.commitPost {
			if err := f.kube.Tracker().Add(obj); err != nil {
				t.Error(err)
				w.WriteHeader(http.StatusInternalServerError)
				return
			}
		}
		if drop {
			panic(http.ErrAbortHandler) // Close the connection before sending any reply.
		}
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(obj)
	}))
	t.Cleanup(server.Close)
	creator, err := NewHoldoutPodCreator(&rest.Config{Host: server.URL})
	if err != nil {
		t.Fatal(err)
	}
	f.r, err = NewHoldoutReconciler(a, f.kube, creator, cfg, spec.WorkerImage, HoldoutNodeEvidence{Client: f.kube, Namespace: "trusted"})
	if err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *holdoutReconcileFixture) restart(t *testing.T) {
	t.Helper()
	old := f.r
	r, err := NewHoldoutReconciler(f.api, f.kube, old.lifecycle.Creator, old.lifecycle.Config, old.workerImage, old.evidence)
	if err != nil {
		t.Fatal(err)
	}
	f.r = r
}

func (f *holdoutReconcileFixture) pass(t *testing.T) {
	t.Helper()
	if _, err := f.r.Reconcile(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
}

func (f *holdoutReconcileFixture) evidence(t *testing.T, runtime HoldoutRuntimeEvidence, stopped, volumes bool) {
	t.Helper()
	cfg := f.kube.CoreV1().ConfigMaps("trusted")
	name := "evidence-" + runtime.Identity.Name
	raw, err := json.Marshal(holdoutNodeRecord{Runtime: runtime, ProcessesStopped: stopped, VolumesRemoved: volumes})
	if err != nil {
		t.Fatal(err)
	}
	obj := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "trusted"}, Data: map[string]string{"evidence.json": string(raw)}}
	if _, err := cfg.Create(t.Context(), obj, metav1.CreateOptions{}); apierrors.IsAlreadyExists(err) {
		_, err = cfg.Update(t.Context(), obj, metav1.UpdateOptions{})
		if err != nil {
			t.Fatal(err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
}

func TestHoldoutReconcilerPrepareBindTearDown(t *testing.T) {
	f := newHoldoutReconcileFixture(t, holdoutReconcileOptions{})
	f.pass(t)
	f.pass(t)
	p := f.api.p
	pods := f.kube.CoreV1().Pods(p.Namespace)
	name := holdoutNamePrefix + p.AttemptID
	pod, err := pods.Get(t.Context(), name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	worker := pod.Spec.Containers[0]
	if !slices.Equal(worker.Command, []string{"node", "--import", "tsx", "/app/src/eval-holdout-worker.ts"}) ||
		!slices.Equal(worker.Args, []string{p.AttemptID, p.RunID, p.WorkerID, p.ImageDigest}) {
		t.Fatal("Pod must use the dedicated entrypoint with exact identities")
	}
	pod.Spec.NodeName, pod.Status.Phase = "node-a", corev1.PodRunning
	if _, err := pods.Update(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	f.pass(t) // persist assignment
	f.pass(t) // absent trusted evidence
	if f.api.p.Bound || !f.api.lastEvidence.ObservedAt.IsZero() {
		t.Fatal("published binding without trusted evidence")
	}
	e := HoldoutRuntimeEvidence{
		Identity:   HoldoutPodIdentity{Namespace: p.Namespace, Name: name, UID: pod.UID, NodeName: "node-a"},
		ObservedAt: time.Now(), ImageDigest: p.ImageDigest, LocalImageID: p.ImageDigest,
		Rootless: true, Preloaded: true, OuterCgroupEnforced: true, CgroupControlsHidden: true,
		CPUMillis: 1000, MemoryBytes: 1024, PIDs: 128, ScratchBytes: 1024, StageBytes: 1024,
	}
	f.evidence(t, e, false, false)
	f.api.bindDenied = true
	if _, err := f.r.Reconcile(t.Context(), ""); !errors.Is(err, apiclient.ErrHoldoutProvisionConflict) || f.api.p.Bound {
		t.Fatalf("bind denial was not respected: %v", err)
	}
	f.api.bindDenied = false
	f.pass(t)
	if !f.api.p.Bound {
		t.Fatal("prepared Pod did not bind")
	}
	revision := f.api.p.Revision
	refreshed := e
	refreshed.ObservedAt = time.Now()
	f.evidence(t, refreshed, false, false)
	f.pass(t)
	if !f.api.lastEvidence.ObservedAt.Equal(refreshed.ObservedAt) || !f.api.p.Bound || f.api.p.Revision != revision {
		t.Fatal("bound Pod did not refresh using current trusted evidence")
	}
	// Simulate loss after binding. The first pass must revoke authority.
	if err := pods.Delete(t.Context(), name, metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	f.pass(t)
	if !f.api.p.Stopping || f.api.p.ProcessStopped || f.api.p.Stopped {
		t.Fatal("lost Pod must be revoked and held pending proof")
	}
	f.pass(t)
	f.evidence(t, e, true, false)
	f.pass(t)
	f.pass(t)
	if !f.api.p.ProcessStopped || f.api.p.Stopped {
		t.Fatal("process proof cannot substitute for volume proof")
	}
	f.evidence(t, e, true, true)
	f.pass(t) // deletes Secret
	f.pass(t) // positively observes cleanup
	if !f.api.p.Stopped || f.secretPosts.Load() != 1 || f.podPosts.Load() != 1 || f.api.reservations != 1 {
		t.Fatal("expected exactly one reservation, Secret, and Pod followed by cleanup")
	}
}

func TestTrialHoldoutReconcilerDaemonLossRevokes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		read   int
		status corev1.ContainerStatus
	}{
		{"trusted stop arrives before Pod status", 0, corev1.ContainerStatus{}},
		{"workload read sees restarted daemon", 1, corev1.ContainerStatus{
			RestartCount: 1, State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
		}},
		{"first evidence read sees terminated daemon", 3, corev1.ContainerStatus{
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
		}},
		{"second evidence read sees prior termination", 4, corev1.ContainerStatus{
			LastTerminationState: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{}},
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newHoldoutReconcileFixture(t, holdoutReconcileOptions{trial: true})
			pod, e := f.runningPod(t)
			pods := f.kube.CoreV1().Pods(pod.Namespace)
			secrets := f.kube.CoreV1().Secrets(pod.Namespace)
			joinName := pod.Name + "-join"
			f.evidence(t, e, false, false)
			f.pass(t) // bind with the seed termination present
			if !f.api.p.Bound {
				t.Fatal("completed seed prevented binding")
			}

			reads := 0
			injectLoss := true
			f.kube.PrependReactor("get", "pods", func(ktesting.Action) (bool, runtime.Object, error) {
				if !injectLoss {
					return false, nil, nil
				}
				reads++
				if tc.read == 0 || reads < tc.read {
					return false, nil, nil
				}
				lost := pod.DeepCopy()
				status := tc.status
				status.Name = dindContainerName
				lost.Status.InitContainerStatuses = append(lost.Status.InitContainerStatuses, status)
				return true, lost, nil
			})
			if tc.read == 0 {
				f.evidence(t, e, true, false)
			}
			f.kube.ClearActions()
			f.api.lastEvidence = apiclient.HoldoutProfileEvidence{}
			f.pass(t)
			if !f.api.p.Stopping || f.api.p.ProcessStopped || f.api.p.Stopped || !f.api.lastEvidence.ObservedAt.IsZero() {
				t.Fatal("daemon loss must revoke the provision without refreshing custody or claiming teardown")
			}
			if tc.read != 0 && reads != tc.read {
				t.Fatalf("daemon loss took %d Pod reads, want %d", reads, tc.read)
			}
			for _, action := range f.kube.Actions() {
				if action.Matches("delete", "pods") || action.Matches("delete", "secrets") {
					t.Fatalf("daemon loss pass deleted %s before stop reconciliation", action.GetResource().Resource)
				}
			}

			// A running replacement daemon can appear under the same Pod UID.
			injectLoss = false
			pod.ResourceVersion = "11"
			pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, corev1.ContainerStatus{
				Name: dindContainerName, RestartCount: 1,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{}},
			})
			if _, err := pods.Update(t.Context(), pod, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			deletes := 0
			f.kube.PrependReactor("delete", "pods", func(action ktesting.Action) (bool, runtime.Object, error) {
				deletePod := action.(ktesting.DeleteAction)
				pre := deletePod.GetDeleteOptions().Preconditions
				deletes++
				wantRV := "11"
				if deletes == 2 {
					wantRV = "12"
				}
				if !f.api.p.Stopping || f.api.p.ProcessStopped != (deletes == 2) ||
					deletePod.GetNamespace() != pod.Namespace || deletePod.GetName() != pod.Name ||
					pre == nil || pre.UID == nil || *pre.UID != pod.UID ||
					pre.ResourceVersion == nil || *pre.ResourceVersion != wantRV {
					t.Fatalf("Pod delete %d is out of order or has wrong scope: %s/%s %+v, provision %+v",
						deletes, deletePod.GetNamespace(), deletePod.GetName(), pre, f.api.p)
				}
				if deletes == 1 {
					terminating := pod.DeepCopy()
					now := metav1.Now()
					terminating.DeletionTimestamp, terminating.ResourceVersion = &now, "12"
					return true, nil, f.kube.Tracker().Update(action.GetResource(), terminating, pod.Namespace)
				}
				return false, nil, nil
			})
			f.restart(t)
			f.pass(t) // Request stop while the same-UID Pod is still running.
			if deletes != 1 || f.api.p.ProcessStopped || f.api.cleanupAttempts != 0 || !f.api.lastEvidence.ObservedAt.IsZero() {
				t.Fatal("restarted daemon must receive a stop request before process proof, without refreshing custody")
			}
			e.ObservedAt = time.Now()
			f.evidence(t, e, false, true)
			f.pass(t)
			if deletes != 1 || f.api.p.ProcessStopped || f.api.cleanupAttempts != 0 {
				t.Fatal("a terminating Pod and volume evidence alone cannot prove process stop")
			}
			f.evidence(t, e, true, false)
			f.pass(t) // Persist process proof while the terminating Pod is still present.
			if deletes != 1 || !f.api.p.ProcessStopped || f.api.cleanupAttempts != 0 {
				t.Fatal("process proof must be persisted before removing the terminating Pod")
			}
			f.pass(t) // Remove the stopped Pod object.
			f.pass(t) // Wait for volume evidence.
			join, err := secrets.Get(t.Context(), joinName, metav1.GetOptions{})
			if err != nil || string(join.UID) != "join-uid" || deletes != 2 || f.api.cleanupAttempts != 0 {
				t.Fatalf("join custody must survive Pod removal until volume proof: %+v, %v", f.api.p, err)
			}

			f.evidence(t, e, true, true)
			f.pass(t) // Remove the join Secret.
			var joinDeletes int
			for _, action := range f.kube.Actions() {
				if action.Matches("delete", "secrets") {
					deleted := action.(ktesting.DeleteAction)
					pre := deleted.GetDeleteOptions().Preconditions
					if deleted.GetNamespace() != pod.Namespace || deleted.GetName() != joinName ||
						pre == nil || pre.UID == nil || *pre.UID != join.UID {
						t.Fatalf("join delete has wrong scope: %s/%s %+v", deleted.GetNamespace(), deleted.GetName(), pre)
					}
					joinDeletes++
				}
			}
			if joinDeletes != 1 {
				t.Fatalf("expected one UID-scoped join delete, got %d", joinDeletes)
			}
			if _, err := secrets.Get(t.Context(), joinName, metav1.GetOptions{}); !apierrors.IsNotFound(err) || f.api.cleanupAttempts != 0 {
				t.Fatalf("cleanup acknowledgement must wait for observed Secret absence: %v", err)
			}
			f.pass(t)
			if !f.api.p.Stopped || f.api.cleanupAttempts != 1 || !f.api.lastEvidence.ObservedAt.IsZero() ||
				f.secretPosts.Load() != 1 || f.podPosts.Load() != 1 {
				t.Fatalf("expected complete cleanup of the original UID without rebinding or reprovisioning: %+v", f.api.p)
			}
		})
	}
}

func TestHoldoutReconcilerLostSecretAcknowledgement(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests, http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			f := newHoldoutReconcileFixture(t, holdoutReconcileOptions{secretStatus: status})
			next, err := f.r.Reconcile(t.Context(), "")
			if err == nil || next != f.api.item.AttemptID || f.api.p.Secret != apiclient.HoldoutCreateOutstanding {
				t.Fatalf("ambiguous create should remain outstanding and advance cursor: %s, %v", next, err)
			}
			if reset, err := f.r.Reconcile(t.Context(), next); err != nil || reset != "" {
				t.Fatalf("end of work should reset cursor: %s, %v", reset, err)
			}
			f.pass(t)
			f.api.item.Stop = true
			f.pass(t)
			if f.api.p.Stopped || f.secretPosts.Load() != 1 || f.podPosts.Load() != 0 {
				t.Fatal("absence retried a create or acknowledged unresolved cleanup")
			}
			late := f.pendingSecret.Load()
			if _, err := f.kube.CoreV1().Secrets(late.Namespace).Create(t.Context(), late, metav1.CreateOptions{}); err != nil {
				t.Fatal(err)
			}
			f.pass(t)
			f.pass(t)
			f.pass(t)
			if !f.api.p.Stopped || f.api.p.SecretUID != "join-uid" || f.secretPosts.Load() != 1 || f.podPosts.Load() != 0 {
				t.Fatal("late Secret must be observed and removed without reusing create authority")
			}
		})
	}
}

func TestHoldoutReconcilerRequestsNoCreateWhenDenied(t *testing.T) {
	t.Run("legacy protocol", func(t *testing.T) {
		f := newHoldoutReconcileFixture(t, holdoutReconcileOptions{})
		f.api.workErr = apiclient.ErrHoldoutProtocolUnavailable
		if _, err := f.r.Reconcile(t.Context(), ""); !errors.Is(err, apiclient.ErrHoldoutProtocolUnavailable) || f.api.reservations != 0 {
			t.Fatalf("legacy API must leave holdouts unavailable: %v", err)
		}
	})
	t.Run("stop before reservation", func(t *testing.T) {
		f := newHoldoutReconcileFixture(t, holdoutReconcileOptions{})
		f.api.item.Stop = true
		f.pass(t)
		if !f.api.p.Stopped || f.api.reservations != 0 || f.secretPosts.Load() != 0 || f.podPosts.Load() != 0 {
			t.Fatal("stop-before-create should acknowledge the empty provision without dispatch")
		}
	})
	t.Run("admission denied", func(t *testing.T) {
		f := newHoldoutReconcileFixture(t, holdoutReconcileOptions{})
		f.api.deny = apiclient.HoldoutProvisionSecret
		if _, err := f.r.Reconcile(t.Context(), ""); !errors.Is(err, apiclient.ErrHoldoutProvisionConflict) || f.secretPosts.Load() != 0 {
			t.Fatalf("denied Secret grant must prevent dispatch: %v", err)
		}
		f.api.deny = apiclient.HoldoutProvisionPod
		f.pass(t)
		f.pass(t)
		if f.podPosts.Load() != 0 || f.api.p.Pod != apiclient.HoldoutCreateUnissued {
			t.Fatal("denied Pod grant must prevent dispatch")
		}
	})
}
