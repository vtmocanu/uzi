package kube

import (
	"context"
	"errors"
	"net/http"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	coreclient "k8s.io/client-go/kubernetes/typed/core/v1"
	"k8s.io/client-go/rest"
)

const holdoutReconcileTimeout = 10 * time.Second

type HoldoutCreateOutcome uint8

const (
	HoldoutCreateUnissued HoldoutCreateOutcome = iota
	HoldoutCreateOutstanding
	HoldoutCreateSucceeded
	HoldoutCreateNeverCommitted
)

// HoldoutIntent is a durable reservation for one attempt. Spec, Namespace and
// JoinSecretUID are immutable. The caller provisions a private, immutable join
// Secret whose name is never reused and revokes API authority on stop.
type HoldoutIntent struct {
	Spec          HoldoutPodSpec
	Namespace     string
	JoinSecretUID types.UID
	Revision      uint64

	Create        HoldoutCreateOutcome
	StopRequested bool
	PodUID        types.UID
	NodeName      string
	Stopped       bool
}

// HoldoutIntentStore must provide linearizable reads and durable compare-and-swap
// writes keyed by attempt ID. A successful swap advances Revision. An ambiguous
// write returns an error. Only the caller that receives a successful transition
// to Outstanding may dispatch Create, once. NeverCommitted requires authoritative
// proof that the dispatch did not and cannot commit, including any sender that
// still holds permission to dispatch. Kubernetes absence is insufficient.
// The store must retain reservations across restarts and never recycle attempt IDs.
type HoldoutIntentStore interface {
	LoadHoldoutIntent(ctx context.Context, attemptID string) (HoldoutIntent, error)
	SwapHoldoutIntent(ctx context.Context, next HoldoutIntent) (bool, error)
}

// HoldoutPodIdentity binds stop evidence to the exact workload on its assigned node.
type HoldoutPodIdentity struct {
	Namespace string
	Name      string
	UID       types.UID
	NodeName  string
}

// HoldoutNodeFence returns true only with trusted evidence that the exact pod
// and all its processes can no longer run, including after node recovery.
// If the last NodeName was unknown, the source must resolve the exact UID
// through authoritative placement evidence or keep cleanup pending.
type HoldoutNodeFence interface {
	HoldoutPodFenced(context.Context, HoldoutPodIdentity) (bool, error)
}

// HoldoutVolumeFence reports observed removal of the scoped volumes for the
// exact pod, including the private stage, daemon state and projected join data.
type HoldoutVolumeFence interface {
	HoldoutVolumesRemoved(context.Context, HoldoutPodIdentity) (bool, error)
}

// HoldoutLifecycle uses a controller-owned namespace where only trusted
// controllers can create the reserved pod name or modify pod identity/status.
// The client must not replay an ambiguous POST. Dependencies must honor context
// cancellation. A nil Fence leaves ambiguous stop observations pending.
type HoldoutLifecycle struct {
	Client    kubernetes.Interface
	Creator   *HoldoutPodCreator
	Config    RenderConfig
	Store     HoldoutIntentStore
	Fence     HoldoutNodeFence
	Volumes   HoldoutVolumeFence
	createPod func(context.Context, *corev1.Pod) (*corev1.Pod, error)
}

type HoldoutProgress struct {
	// PodUID is exposed for authorization only after the durable create barrier.
	PodUID types.UID
	// Cleaned means the create barrier, stop proof and UID-scoped cleanup are complete.
	Cleaned bool
}

// Reconcile performs a bounded pass. A zero progress result without an error
// asks the caller to reconcile again. stop must follow revocation of API
// authority. The caller must check its durable authorization state before
// granting authority to a returned PodUID.
func (l HoldoutLifecycle) Reconcile(ctx context.Context, attemptID string, stop bool) (HoldoutProgress, error) {
	if l.Client == nil || l.Store == nil {
		return HoldoutProgress{}, errors.New("holdout lifecycle dependencies are missing")
	}
	ctx, cancel := context.WithTimeout(ctx, holdoutReconcileTimeout)
	defer cancel()
	intent, pod, err := l.load(ctx, attemptID)
	if err != nil {
		return HoldoutProgress{}, err
	}

	if stop && !intent.StopRequested {
		intent.StopRequested = true
		_, err := l.save(ctx, intent)
		return HoldoutProgress{}, err
	}

	if !intent.StopRequested && intent.Create == HoldoutCreateUnissued {
		return HoldoutProgress{}, l.create(ctx, intent, pod)
	}
	return l.observe(ctx, intent, pod)
}

func (l HoldoutLifecycle) load(ctx context.Context, attemptID string) (HoldoutIntent, *corev1.Pod, error) {
	intent, err := l.Store.LoadHoldoutIntent(ctx, attemptID)
	if err != nil {
		return HoldoutIntent{}, nil, errors.New("load holdout intent")
	}
	if intent.Spec.AttemptID != attemptID || intent.Namespace != l.Config.DockerNamespace ||
		intent.JoinSecretUID == "" || intent.Create > HoldoutCreateNeverCommitted ||
		(intent.Create == HoldoutCreateSucceeded && intent.PodUID == "") ||
		(intent.NodeName != "" && intent.PodUID == "") ||
		(intent.Stopped && (!intent.StopRequested || intent.PodUID == "")) ||
		((intent.Create == HoldoutCreateUnissued || intent.Create == HoldoutCreateNeverCommitted) && intent.PodUID != "") {
		return HoldoutIntent{}, nil, errors.New("invalid holdout intent")
	}
	pod, err := RenderHoldoutPod(intent.Spec, l.Config)
	if err != nil {
		return HoldoutIntent{}, nil, errors.New("render reserved holdout pod")
	}
	return intent, pod, nil
}

func (l HoldoutLifecycle) save(ctx context.Context, intent HoldoutIntent) (bool, error) {
	saved, err := l.Store.SwapHoldoutIntent(ctx, intent)
	if err != nil {
		return false, errors.New("persist holdout intent")
	}
	return saved, nil
}

func (l HoldoutLifecycle) create(ctx context.Context, intent HoldoutIntent, pod *corev1.Pod) error {
	if l.Creator == nil && l.createPod == nil {
		return errors.New("holdout pod creator is missing")
	}
	intent.Create = HoldoutCreateOutstanding
	saved, err := l.save(ctx, intent)
	if err != nil || !saved {
		return err
	}
	created, err := l.createOnce(ctx, pod)
	if err != nil {
		// Even a rejection can describe only the last transport attempt.
		return errors.New("holdout pod create outcome is unresolved")
	}
	// A concurrent observer or stop request can advance the revision while the
	// POST is in flight. Merge its changes through at most three CAS attempts.
	for range 3 {
		current, _, err := l.load(ctx, intent.Spec.AttemptID)
		if err != nil {
			return err
		}
		if (current.Create != HoldoutCreateOutstanding && current.Create != HoldoutCreateSucceeded) ||
			!observeHoldoutPod(&current, pod, created) {
			return errors.New("holdout create response conflicts with durable intent")
		}
		if current.Create == HoldoutCreateSucceeded {
			return nil
		}
		current.Create = HoldoutCreateSucceeded
		saved, err := l.save(ctx, current)
		if err != nil || saved {
			return err
		}
	}
	return errors.New("holdout create outcome could not be persisted")
}

// HoldoutPodCreator owns an isolated no-redirect HTTP client. Client-go's
// retry budget alone does not stop net/http from replaying a 307 or 308 POST.
type HoldoutPodCreator struct {
	client rest.Interface
}

func NewHoldoutPodCreator(config *rest.Config) (*HoldoutPodCreator, error) {
	httpClient, err := rest.HTTPClientFor(config)
	if err != nil {
		return nil, err
	}
	noRedirect := *httpClient
	noRedirect.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	client, err := coreclient.NewForConfigAndClient(config, &noRedirect)
	if err != nil {
		return nil, err
	}
	return &HoldoutPodCreator{client: client.RESTClient()}, nil
}

func (l HoldoutLifecycle) createOnce(ctx context.Context, pod *corev1.Pod) (*corev1.Pod, error) {
	if l.createPod != nil {
		return l.createPod(ctx, pod)
	}
	if l.Creator == nil {
		return nil, errors.New("holdout pod creator is missing")
	}
	created := &corev1.Pod{}
	err := l.Creator.client.Post().Namespace(pod.Namespace).Resource("pods").MaxRetries(0).
		Body(pod).Do(ctx).Into(created)
	if err != nil {
		return nil, err
	}
	return created, nil
}

func observeHoldoutPod(intent *HoldoutIntent, expected, observed *corev1.Pod) bool {
	if observed == nil || observed.UID == "" || observed.Name != expected.Name || observed.Namespace != expected.Namespace ||
		observed.Labels[LabelManagedBy] != holdoutManagedBy ||
		observed.Labels[LabelHoldoutAttemptID] != expected.Labels[LabelHoldoutAttemptID] ||
		observed.Labels[LabelWorkerID] != expected.Labels[LabelWorkerID] ||
		(intent.PodUID != "" && intent.PodUID != observed.UID) ||
		(intent.NodeName != "" && observed.Spec.NodeName != "" && intent.NodeName != observed.Spec.NodeName) {
		return false
	}
	intent.PodUID = observed.UID
	if observed.Spec.NodeName != "" {
		intent.NodeName = observed.Spec.NodeName
	}
	return true
}

func (l HoldoutLifecycle) observe(ctx context.Context, intent HoldoutIntent, expected *corev1.Pod) (HoldoutProgress, error) {
	pods := l.Client.CoreV1().Pods(expected.Namespace)
	pod, err := pods.Get(ctx, expected.Name, metav1.GetOptions{})
	if err != nil && !apierrors.IsNotFound(err) {
		return HoldoutProgress{}, errors.New("observe holdout pod")
	}
	present := err == nil
	if present {
		if intent.Create == HoldoutCreateUnissued || intent.Create == HoldoutCreateNeverCommitted {
			return HoldoutProgress{}, errors.New("unexpected pod at reserved holdout name")
		}
		previous := intent
		if !observeHoldoutPod(&intent, expected, pod) {
			return HoldoutProgress{}, errors.New("holdout pod identity mismatch")
		}
		// In this controller-owned namespace only the one authorized,
		// non-retried POST can create the reserved name. A matching observed
		// object proves that POST committed even if its response was lost.
		intent.Create = HoldoutCreateSucceeded
		if intent.Create != previous.Create || intent.PodUID != previous.PodUID || intent.NodeName != previous.NodeName {
			_, err := l.save(ctx, intent)
			return HoldoutProgress{}, err
		}
	}

	if !intent.StopRequested {
		if present && intent.Create == HoldoutCreateSucceeded && pod.DeletionTimestamp == nil &&
			pod.Status.Phase != corev1.PodFailed && pod.Status.Phase != corev1.PodSucceeded {
			if !holdoutPodShapeMatches(expected, pod) {
				return HoldoutProgress{}, errors.New("observed holdout pod has unsupported shape")
			}
			return HoldoutProgress{PodUID: intent.PodUID}, nil
		}
		return HoldoutProgress{}, nil
	}
	if intent.Create == HoldoutCreateOutstanding {
		return HoldoutProgress{}, nil
	}
	identity := HoldoutPodIdentity{
		Namespace: intent.Namespace, Name: expected.Name, UID: intent.PodUID, NodeName: intent.NodeName,
	}
	if intent.PodUID != "" && !intent.Stopped {
		if present && pod.DeletionTimestamp == nil &&
			pod.Status.Phase != corev1.PodFailed && pod.Status.Phase != corev1.PodSucceeded {
			// Request stop before consulting the evidence provider. Its
			// availability affects proof, not the stop request.
			return HoldoutProgress{}, l.requestHoldoutPodStop(ctx, identity, pod.ResourceVersion)
		}
		return HoldoutProgress{}, l.proveStopped(ctx, intent, identity, pod, present)
	}
	if present {
		return HoldoutProgress{}, l.requestHoldoutPodStop(ctx, identity, pod.ResourceVersion)
	}
	if intent.PodUID != "" {
		if l.Volumes == nil {
			return HoldoutProgress{}, nil
		}
		removed, err := l.Volumes.HoldoutVolumesRemoved(ctx, identity)
		if err != nil {
			return HoldoutProgress{}, errors.New("verify removal of holdout volumes")
		}
		if !removed {
			return HoldoutProgress{}, nil
		}
	}
	// Absence can only reach here after create resolution, stop proof and
	// volume removal, or proof we never created a pod.
	secrets := l.Client.CoreV1().Secrets(intent.Namespace)
	secret, err := secrets.Get(ctx, intent.Spec.JoinSecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return HoldoutProgress{Cleaned: true}, nil
	}
	if err != nil || secret == nil || secret.UID != intent.JoinSecretUID {
		return HoldoutProgress{}, errors.New("observe reserved holdout join Secret")
	}
	err = secrets.Delete(ctx, intent.Spec.JoinSecretName,
		metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &intent.JoinSecretUID}})
	if err != nil && !apierrors.IsNotFound(err) {
		return HoldoutProgress{}, errors.New("delete holdout join Secret")
	}
	return HoldoutProgress{}, nil
}

// Check the authorization-critical settings on the observed pod. Kubernetes
// supplies defaults for unrelated fields, so a full spec comparison would
// also reject an unmodified pod. Node and cgroup evidence are separate checks.
func holdoutPodShapeMatches(expected, observed *corev1.Pod) bool {
	want, got := &expected.Spec, &observed.Spec
	return !got.HostNetwork && !got.HostPID && !got.HostIPC &&
		(got.ShareProcessNamespace == nil || !*got.ShareProcessNamespace) &&
		got.AutomountServiceAccountToken != nil && !*got.AutomountServiceAccountToken &&
		got.EnableServiceLinks != nil && !*got.EnableServiceLinks &&
		len(got.EphemeralContainers) == 0 &&
		got.RestartPolicy == want.RestartPolicy &&
		apiequality.Semantic.DeepEqual(got.ActiveDeadlineSeconds, want.ActiveDeadlineSeconds) &&
		apiequality.Semantic.DeepEqual(got.SecurityContext, want.SecurityContext) &&
		apiequality.Semantic.DeepEqual(got.Volumes, want.Volumes) &&
		apiequality.Semantic.DeepEqual(got.NodeSelector, want.NodeSelector) &&
		apiequality.Semantic.DeepEqual(got.RuntimeClassName, want.RuntimeClassName) &&
		holdoutContainersMatch(want.Containers, got.Containers) &&
		holdoutContainersMatch(want.InitContainers, got.InitContainers)
}

func holdoutContainersMatch(want, got []corev1.Container) bool {
	if len(want) != len(got) {
		return false
	}
	for i, a := range want {
		b := got[i]
		if a.Name != b.Name || a.Image != b.Image || a.ImagePullPolicy != b.ImagePullPolicy ||
			!apiequality.Semantic.DeepEqual(a.Command, b.Command) ||
			!apiequality.Semantic.DeepEqual(a.Args, b.Args) ||
			!apiequality.Semantic.DeepEqual(a.Env, b.Env) ||
			!apiequality.Semantic.DeepEqual(a.EnvFrom, b.EnvFrom) ||
			!apiequality.Semantic.DeepEqual(a.SecurityContext, b.SecurityContext) ||
			!apiequality.Semantic.DeepEqual(a.RestartPolicy, b.RestartPolicy) ||
			!apiequality.Semantic.DeepEqual(a.VolumeMounts, b.VolumeMounts) ||
			!apiequality.Semantic.DeepEqual(a.Resources, b.Resources) ||
			len(b.VolumeDevices) != 0 {
			return false
		}
	}
	return true
}

func (l HoldoutLifecycle) requestHoldoutPodStop(ctx context.Context, identity HoldoutPodIdentity, revision string) error {
	if revision == "" {
		return errors.New("holdout pod revision is missing")
	}
	// An assignment made after observation changes the resource version.
	// Re-observe it before deletion, so we retain the node for teardown.
	err := l.Client.CoreV1().Pods(identity.Namespace).Delete(ctx, identity.Name,
		metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &identity.UID, ResourceVersion: &revision}})
	if err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return errors.New("request holdout pod stop")
	}
	return nil
}

func (l HoldoutLifecycle) proveStopped(ctx context.Context, intent HoldoutIntent, identity HoldoutPodIdentity, pod *corev1.Pod, present bool) error {
	stopped := present && podStopped(*pod)
	if !stopped && l.Fence != nil {
		var err error
		stopped, err = l.Fence.HoldoutPodFenced(ctx, identity)
		if err != nil {
			return errors.New("check holdout node fence")
		}
	}
	if !stopped {
		return nil
	}
	intent.Stopped = true
	_, err := l.save(ctx, intent)
	return err
}
