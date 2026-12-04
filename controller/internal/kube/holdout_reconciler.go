package kube

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes"

	"github.com/vtmocanu/uzi/controller/internal/apiclient"
)

// HoldoutProvisionAPI is the dedicated, durable controller protocol.
type HoldoutProvisionAPI interface {
	HoldoutWork(context.Context, string) ([]apiclient.HoldoutWork, error)
	LoadHoldoutProvision(context.Context, string) (apiclient.HoldoutProvision, error)
	ReserveHoldoutProvision(context.Context, string, string) (apiclient.HoldoutProvision, error)
	AuthorizeHoldoutCreate(context.Context, string, int64, apiclient.HoldoutProvisionResource) (apiclient.HoldoutCreateAuthorization, error)
	ObserveHoldoutCreate(context.Context, string, int64, apiclient.HoldoutCreateObservation) (apiclient.HoldoutProvision, error)
	BindHoldoutPod(context.Context, string, int64, apiclient.HoldoutProfileEvidence) (apiclient.HoldoutProvision, error)
	StopHoldoutProvision(context.Context, string, int64) (apiclient.HoldoutProvision, error)
	RecordHoldoutProcessStopped(context.Context, string, int64, string, string) (apiclient.HoldoutProvision, error)
	AcknowledgeHoldoutCleanup(context.Context, string, int64, apiclient.HoldoutCleanupEvidence) (apiclient.HoldoutProvision, error)
}

// HoldoutReconcileEvidence must be backed by a trusted source such as
// HoldoutNodeEvidence. An unresolved identity or missing proof keeps work pending.
type HoldoutReconcileEvidence interface {
	HoldoutEvidenceSource
	HoldoutNodeFence
	HoldoutVolumeFence
	HoldoutStoppedNode(context.Context, HoldoutPodIdentity) (string, error)
}

// HoldoutStoppedNode resolves a Pod UID whose assignment was lost before it
// could be recorded, using the same fresh, scoped record as HoldoutPodFenced.
func (s HoldoutNodeEvidence) HoldoutStoppedNode(ctx context.Context, identity HoldoutPodIdentity) (string, error) {
	record, err := s.current(ctx, identity)
	if record == nil || !record.ProcessesStopped {
		return "", err
	}
	return record.Runtime.Identity.NodeName, err
}

type HoldoutReconciler struct {
	api         HoldoutProvisionAPI
	lifecycle   HoldoutLifecycle
	evidence    HoldoutReconcileEvidence
	workerImage string
}

// NewHoldoutReconciler expects cfg.DockerNamespace to be dedicated to holdouts.
func NewHoldoutReconciler(api HoldoutProvisionAPI, client kubernetes.Interface, creator *HoldoutPodCreator, cfg RenderConfig, workerImage string, evidence HoldoutReconcileEvidence) (*HoldoutReconciler, error) {
	if api == nil || client == nil || creator == nil || creator.client == nil || evidence == nil ||
		len(validation.IsDNS1123Label(cfg.DockerNamespace)) != 0 || cfg.DinDNonRootless ||
		cfg.DockerNamespace == cfg.Namespace || cfg.DockerNamespace == cfg.IsolatedNamespace ||
		!holdoutPinnedImage.MatchString(cfg.DinDImage) || !holdoutPinnedImage.MatchString(workerImage) {
		return nil, errors.New("invalid holdout reconciler configuration")
	}
	return &HoldoutReconciler{
		api: api, workerImage: workerImage, evidence: evidence,
		lifecycle: HoldoutLifecycle{Client: client, Creator: creator, Config: cfg, Fence: evidence, Volumes: evidence},
	}, nil
}

// Reconcile processes at most one work page. Feed next back into the next
// pass, even after an item error. An empty page resets the cursor. A listing
// failure preserves after, including when the dedicated protocol is unavailable.
func (r *HoldoutReconciler) Reconcile(ctx context.Context, after string) (next string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	work, err := r.api.HoldoutWork(ctx, after)
	if err != nil {
		return after, err
	}
	if len(work) == 0 {
		return "", nil
	}
	next = after
	for _, item := range work {
		if ctx.Err() != nil {
			return next, errors.Join(err, ctx.Err())
		}
		if itemErr := r.reconcileOne(ctx, item); itemErr != nil {
			err = errors.Join(err, fmt.Errorf("holdout %s: %w", item.AttemptID, itemErr))
		}
		next = item.AttemptID
	}
	return next, err
}

func (r *HoldoutReconciler) reconcileOne(ctx context.Context, item apiclient.HoldoutWork) error {
	ctx, cancel := context.WithTimeout(ctx, holdoutReconcileTimeout)
	defer cancel()
	p, err := r.api.LoadHoldoutProvision(ctx, item.AttemptID)
	if errors.Is(err, apiclient.ErrHoldoutProvisionNotFound) {
		if item.Stop {
			p, err = r.api.StopHoldoutProvision(ctx, item.AttemptID, 0)
		} else {
			p, err = r.api.ReserveHoldoutProvision(ctx, item.AttemptID, r.lifecycle.Config.DockerNamespace)
		}
	}
	if err != nil {
		return err
	}
	if p.Stopped {
		return nil
	}
	if p.Namespace != r.lifecycle.Config.DockerNamespace && (p.Namespace != "" || !p.Stopping) {
		return errors.New("holdout provision is outside the dedicated namespace")
	}
	if item.Stop && !p.Stopping {
		p, err = r.stopProvision(ctx, p)
		if err != nil {
			return err
		}
	}
	if p.Secret == apiclient.HoldoutCreateOutstanding || (!p.Stopping && p.Secret == apiclient.HoldoutCreateUnissued) {
		return r.reconcileSecret(ctx, p)
	}
	if p.Secret != apiclient.HoldoutCreateSucceeded {
		// No authorized create can still commit. The API forbids Pod
		// authorization until Secret creation has succeeded.
		if p.Stopping && p.Pod == apiclient.HoldoutCreateUnissued {
			return r.acknowledge(ctx, p, HoldoutProgress{Cleaned: true})
		}
		return nil
	}

	store := &holdoutAPIIntentStore{api: r.api, evidence: r.evidence, spec: r.podSpec(p), provision: p}
	lifecycle := r.lifecycle
	lifecycle.Store = store
	if !p.Stopping {
		lost, err := r.workloadLost(ctx, p, store.spec)
		if err != nil {
			return err
		}
		if lost {
			// API authority must be revoked before lifecycle cleanup.
			_, err := r.stopProvision(ctx, p)
			return err
		}
	}
	progress, err := lifecycle.Reconcile(ctx, p.AttemptID, p.Stopping)
	if err != nil {
		return err
	}
	p = store.provision
	if p.Stopping {
		return r.acknowledge(ctx, p, progress)
	}
	if progress.PodUID == "" || p.NodeName == "" {
		return nil
	}

	e, err := lifecycle.ObservePreparedHoldout(ctx, p.AttemptID, p.ImageDigest, r.evidence)
	p = store.provision
	if errors.Is(err, errHoldoutDaemonLost) {
		_, err := r.stopProvision(ctx, p)
		return err
	}
	if err != nil {
		// Pending node, Pod or runtime observations confer no authority.
		return nil
	}
	_, err = r.api.BindHoldoutPod(ctx, p.AttemptID, p.Revision, apiclient.HoldoutProfileEvidence{
		PodUID: string(e.Identity.UID), NodeName: e.Identity.NodeName, ObservedAt: e.ObservedAt,
		ImageDigest: e.ImageDigest, LocalImageID: e.LocalImageID, Rootless: e.Rootless, Preloaded: e.Preloaded,
		OuterCgroupEnforced: e.OuterCgroupEnforced, CgroupControlsHidden: e.CgroupControlsHidden,
		CPUMillis: e.CPUMillis, MemoryBytes: e.MemoryBytes, PIDs: e.PIDs, ScratchBytes: e.ScratchBytes, StageBytes: e.StageBytes,
	})
	return err
}

func (r *HoldoutReconciler) stopProvision(ctx context.Context, p apiclient.HoldoutProvision) (apiclient.HoldoutProvision, error) {
	stopped, err := r.api.StopHoldoutProvision(ctx, p.AttemptID, p.Revision)
	if err == nil && !stopped.Stopping {
		err = errors.New("holdout stop was not committed")
	}
	return stopped, err
}

func (r *HoldoutReconciler) podSpec(p apiclient.HoldoutProvision) HoldoutPodSpec {
	args := []string{p.AttemptID, p.RunID, p.WorkerID, p.ImageDigest}
	if p.Trial {
		args = append(args, apiclient.HoldoutTrialProfile)
	}
	return HoldoutPodSpec{
		AttemptID: p.AttemptID, WorkerID: p.WorkerID, JoinSecretName: holdoutSecretName(p.AttemptID),
		WorkerImage:   r.workerImage,
		ImageDigest:   p.ImageDigest,
		WorkerCommand: []string{"node", "--import", "tsx", "/app/src/eval-holdout-worker.ts"},
		WorkerArgs:    args,
	}
}

func holdoutSecretName(attemptID string) string { return holdoutNamePrefix + attemptID + "-join" }

func (r *HoldoutReconciler) reconcileSecret(ctx context.Context, p apiclient.HoldoutProvision) error {
	name := holdoutSecretName(p.AttemptID)
	secret, err := r.lifecycle.Client.CoreV1().Secrets(p.Namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		if p.Secret == apiclient.HoldoutCreateOutstanding {
			return nil // Absence cannot resolve an authorized POST.
		}
		auth, err := r.api.AuthorizeHoldoutCreate(ctx, p.AttemptID, p.Revision, apiclient.HoldoutProvisionSecret)
		if err != nil {
			return err
		}
		if !sameHoldoutReservation(p, auth.HoldoutProvision) || auth.Revision != p.Revision+1 ||
			auth.Secret != apiclient.HoldoutCreateOutstanding || auth.Stopping || auth.JoinToken == "" {
			return errors.New("holdout Secret create grant does not match reservation")
		}
		p = auth.HoldoutProvision
		data := map[string][]byte{tokenKey: []byte(auth.JoinToken)}
		if ca := r.lifecycle.Config.APICAPEM; len(ca) != 0 {
			data[caCertKey] = ca
		}
		request := &corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{
				Name: name, Namespace: p.Namespace,
				Labels: map[string]string{LabelManagedBy: holdoutManagedBy, LabelHoldoutAttemptID: p.AttemptID, LabelWorkerID: p.WorkerID},
			},
			Type: corev1.SecretTypeOpaque, Immutable: ptr(true), Data: data,
		}
		secret = &corev1.Secret{}
		if err := r.lifecycle.Creator.client.Post().Namespace(p.Namespace).Resource("secrets").MaxRetries(0).
			Body(request).Do(ctx).Into(secret); err != nil {
			return errors.New("holdout join Secret create outcome is unresolved")
		}
	} else if err != nil {
		return errors.New("observe holdout join Secret")
	}
	if p.Secret != apiclient.HoldoutCreateOutstanding || !holdoutSecretMatches(p, secret) {
		return errors.New("holdout join Secret identity mismatch")
	}
	_, err = r.api.ObserveHoldoutCreate(ctx, p.AttemptID, p.Revision, apiclient.HoldoutCreateObservation{
		Resource: apiclient.HoldoutProvisionSecret, Outcome: apiclient.HoldoutCreateSucceeded, UID: string(secret.UID),
	})
	return err
}

func holdoutSecretMatches(p apiclient.HoldoutProvision, s *corev1.Secret) bool {
	return s != nil && s.UID != "" && (p.SecretUID == "" || p.SecretUID == string(s.UID)) &&
		s.Name == holdoutSecretName(p.AttemptID) && s.Namespace == p.Namespace &&
		s.Labels[LabelManagedBy] == holdoutManagedBy && s.Labels[LabelHoldoutAttemptID] == p.AttemptID &&
		s.Labels[LabelWorkerID] == p.WorkerID && s.Type == corev1.SecretTypeOpaque &&
		s.Immutable != nil && *s.Immutable && len(s.Data[tokenKey]) != 0
}

func (r *HoldoutReconciler) workloadLost(ctx context.Context, p apiclient.HoldoutProvision, spec HoldoutPodSpec) (bool, error) {
	cfg := r.lifecycle.Config
	secret, err := r.lifecycle.Client.CoreV1().Secrets(p.Namespace).Get(ctx, spec.JoinSecretName, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, errors.New("observe holdout join Secret")
	}
	if !holdoutSecretMatches(p, secret) || secret.DeletionTimestamp != nil || !bytes.Equal(cfg.APICAPEM, secret.Data[caCertKey]) {
		return true, nil
	}
	if p.Pod != apiclient.HoldoutCreateSucceeded {
		return false, nil
	}
	expected, err := RenderHoldoutPod(spec, cfg)
	if err != nil {
		return false, err
	}
	pod, err := r.lifecycle.Client.CoreV1().Pods(p.Namespace).Get(ctx, expected.Name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, errors.New("observe holdout pod")
	}
	return string(pod.UID) != p.PodUID || (p.NodeName != "" && pod.Spec.NodeName != p.NodeName) ||
		pod.DeletionTimestamp != nil || pod.Status.Phase == corev1.PodFailed || pod.Status.Phase == corev1.PodSucceeded ||
		!holdoutPodShapeMatches(expected, pod) || holdoutDaemonLost(pod), nil
}

func (r *HoldoutReconciler) acknowledge(ctx context.Context, p apiclient.HoldoutProvision, progress HoldoutProgress) error {
	if !progress.Cleaned || p.Stopped {
		return nil
	}
	_, err := r.api.AcknowledgeHoldoutCleanup(ctx, p.AttemptID, p.Revision, apiclient.HoldoutCleanupEvidence{
		PodUID: p.PodUID, NodeName: p.NodeName, SecretUID: p.SecretUID,
		PodTerminated: p.PodUID != "" && p.ProcessStopped, VolumesRemoved: p.PodUID != "", JoinRemoved: p.SecretUID != "",
	})
	return err
}

func sameHoldoutReservation(a, b apiclient.HoldoutProvision) bool {
	return a.AttemptID == b.AttemptID && a.Namespace == b.Namespace && a.SecretUID == b.SecretUID &&
		a.WorkerID == b.WorkerID && a.RunID == b.RunID && a.ImageDigest == b.ImageDigest && a.Trial == b.Trial
}

type holdoutAPIIntentStore struct {
	api       HoldoutProvisionAPI
	evidence  HoldoutReconcileEvidence
	spec      HoldoutPodSpec
	provision apiclient.HoldoutProvision
}

func (s *holdoutAPIIntentStore) LoadHoldoutIntent(ctx context.Context, attemptID string) (HoldoutIntent, error) {
	p, err := s.api.LoadHoldoutProvision(ctx, attemptID)
	if err != nil {
		return HoldoutIntent{}, err
	}
	if !sameHoldoutReservation(s.provision, p) || p.Revision < s.provision.Revision {
		return HoldoutIntent{}, errors.New("holdout reservation changed")
	}
	s.provision = p
	var create HoldoutCreateOutcome
	switch p.Pod {
	case apiclient.HoldoutCreateUnissued:
		create = HoldoutCreateUnissued
	case apiclient.HoldoutCreateOutstanding:
		create = HoldoutCreateOutstanding
	case apiclient.HoldoutCreateSucceeded:
		create = HoldoutCreateSucceeded
	case apiclient.HoldoutCreateNeverCommitted:
		create = HoldoutCreateNeverCommitted
	default:
		return HoldoutIntent{}, errors.New("unknown holdout Pod create state")
	}
	return HoldoutIntent{
		Spec: s.spec, Namespace: p.Namespace, JoinSecretUID: types.UID(p.SecretUID), Revision: p.Revision,
		Create: create, StopRequested: p.Stopping, PodUID: types.UID(p.PodUID), NodeName: p.NodeName, Stopped: p.ProcessStopped,
	}, nil
}

func (s *holdoutAPIIntentStore) SwapHoldoutIntent(ctx context.Context, next HoldoutIntent) (bool, error) {
	p := s.provision
	if next.Revision != p.Revision {
		return false, nil
	}
	var committed apiclient.HoldoutProvision
	var err error
	switch {
	case next.StopRequested && !p.Stopping:
		committed, err = s.api.StopHoldoutProvision(ctx, p.AttemptID, p.Revision)
	case next.Stopped && !p.ProcessStopped:
		node := next.NodeName
		if node == "" {
			node, err = s.evidence.HoldoutStoppedNode(ctx, HoldoutPodIdentity{
				Namespace: p.Namespace, Name: holdoutNamePrefix + p.AttemptID, UID: next.PodUID,
			})
			if err != nil || node == "" {
				return false, err
			}
		}
		committed, err = s.api.RecordHoldoutProcessStopped(ctx, p.AttemptID, p.Revision, string(next.PodUID), node)
	case next.Create == HoldoutCreateOutstanding && p.Pod == apiclient.HoldoutCreateUnissued:
		auth, authErr := s.api.AuthorizeHoldoutCreate(ctx, p.AttemptID, p.Revision, apiclient.HoldoutProvisionPod)
		committed, err = auth.HoldoutProvision, authErr
		if err == nil && (committed.Pod != apiclient.HoldoutCreateOutstanding || committed.Stopping) {
			return false, errors.New("holdout Pod create grant does not match reservation")
		}
	case next.Create == HoldoutCreateSucceeded:
		committed, err = s.api.ObserveHoldoutCreate(ctx, p.AttemptID, p.Revision, apiclient.HoldoutCreateObservation{
			Resource: apiclient.HoldoutProvisionPod, Outcome: apiclient.HoldoutCreateSucceeded, UID: string(next.PodUID), NodeName: next.NodeName,
		})
	default:
		return false, errors.New("unsupported holdout lifecycle transition")
	}
	if errors.Is(err, apiclient.ErrHoldoutProvisionConflict) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if !sameHoldoutReservation(p, committed) || committed.Revision != p.Revision+1 {
		return false, errors.New("holdout CAS did not advance revision")
	}
	s.provision = committed
	return true, nil
}
