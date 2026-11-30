package kube

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"

	"github.com/vtmocanu/uzi/controller/internal/protocol"
)

const (
	LabelHoldoutAttemptID    = "uzi.dev/holdout-attempt-id"
	HoldoutStagePath         = "/var/lib/uzi-holdout/stage"
	holdoutAcquisitionPath   = "/var/lib/uzi-holdout/acquisition"
	holdoutNamePrefix        = "uzi-holdout-"
	holdoutManagedBy         = "uzi-holdout"
	holdoutStageVolume       = "holdout-stage"
	holdoutAcquisitionVolume = "holdout-acquisition"
	holdoutJoinVolume        = "holdout-join"
	holdoutDeadline          = int64(600)
)

var holdoutSuiteDigest = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

var holdoutPinnedImage = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]*@sha256:[0-9a-f]{64}$`)

// HoldoutPodSpec is resolved by the controller for one provisioned attempt.
// WorkerCommand and WorkerArgs select the trusted one-shot worker entrypoint.
// JoinSecretName names the attempt's existing join Secret in the Docker namespace.
type HoldoutPodSpec struct {
	AttemptID      string
	WorkerID       string
	JoinSecretName string
	WorkerImage    string
	ImageDigest    string
	WorkerCommand  []string
	WorkerArgs     []string
}

// RenderHoldoutPod renders a single-use Pod in the configured privileged Docker
// tier. The caller owns attempt authorization, Secret lifecycle, and Pod cleanup.
// The Pod deadline includes daemon bring-up. Nested execution limits and node
// enforcement require separate validation before this profile can be enabled.
func RenderHoldoutPod(attempt HoldoutPodSpec, cfg RenderConfig) (*corev1.Pod, error) {
	if cfg.DinDNonRootless {
		return nil, errors.New("holdout requires rootless DinD: DinDNonRootless is enabled")
	}
	if cfg.DockerNamespace == "" || !holdoutPinnedImage.MatchString(cfg.DinDImage) {
		return nil, errors.New("holdout requires a configured rootless Docker tier")
	}
	name := holdoutNamePrefix + attempt.AttemptID
	if attempt.AttemptID == "" || len(validation.IsDNS1123Label(attempt.AttemptID)) != 0 || len(validation.IsDNS1123Label(name)) != 0 {
		return nil, fmt.Errorf("invalid holdout attempt ID %q", attempt.AttemptID)
	}
	if attempt.WorkerID == "" || len(validation.IsValidLabelValue(attempt.WorkerID)) != 0 {
		return nil, fmt.Errorf("invalid holdout worker ID %q", attempt.WorkerID)
	}
	if len(validation.IsDNS1123Subdomain(attempt.JoinSecretName)) != 0 {
		return nil, fmt.Errorf("invalid holdout join Secret name %q", attempt.JoinSecretName)
	}
	if !holdoutPinnedImage.MatchString(attempt.WorkerImage) || len(attempt.WorkerCommand) == 0 || attempt.WorkerCommand[0] == "" {
		return nil, errors.New("holdout requires a trusted worker image and one-shot command")
	}

	if !holdoutSuiteDigest.MatchString(attempt.ImageDigest) {
		return nil, errors.New("holdout requires an exact suite image digest")
	}
	seedPath := path.Join(holdoutSeedRoot, attempt.ImageDigest[len("sha256:"):])

	stage := corev1.VolumeMount{Name: holdoutStageVolume, MountPath: HoldoutStagePath}
	socket := corev1.VolumeMount{Name: dindSocketVolume, MountPath: dindSocketDir}
	secretPath := cfg.tokenPath()
	worker := corev1.Container{
		Name:            workerContainerName,
		Image:           attempt.WorkerImage,
		ImagePullPolicy: corev1.PullNever,
		Command:         slices.Clone(attempt.WorkerCommand),
		Args:            slices.Clone(attempt.WorkerArgs),
		Env: []corev1.EnvVar{
			{Name: "DOCKER_HOST", Value: dockerHostValue},
			{Name: "UZI_API_URL", Value: cfg.APIURL},
			{Name: "UZI_WORKER_TOKEN_FILE", Value: secretPath},
			{Name: "UZI_POD_UID", ValueFrom: &corev1.EnvVarSource{FieldRef: &corev1.ObjectFieldSelector{APIVersion: "v1", FieldPath: "metadata.uid"}}},
		},
		SecurityContext: &corev1.SecurityContext{
			Privileged:               ptr(false),
			AllowPrivilegeEscalation: ptr(false),
			RunAsNonRoot:             ptr(true),
			RunAsUser:                ptr(workerUID),
			RunAsGroup:               ptr(workerGID),
			Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{"ALL"}},
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("250m"),
				corev1.ResourceMemory: resource.MustParse("512Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU:    resource.MustParse("1"),
				corev1.ResourceMemory: resource.MustParse("1Gi"),
			},
		},
		VolumeMounts: []corev1.VolumeMount{
			stage,
			{Name: holdoutAcquisitionVolume, MountPath: holdoutAcquisitionPath},
			{Name: socket.Name, MountPath: socket.MountPath, ReadOnly: true},
			{Name: holdoutJoinVolume, MountPath: cfg.secretMountPath(), ReadOnly: true},
		},
	}

	joinItems := []corev1.KeyToPath{{Key: tokenKey, Path: tokenKey}}
	if len(cfg.APICAPEM) != 0 {
		joinItems = append(joinItems, corev1.KeyToPath{Key: caCertKey, Path: caCertKey})
		worker.Env = append(worker.Env, corev1.EnvVar{Name: "NODE_EXTRA_CA_CERTS", Value: cfg.caCertPath()})
	}

	// Keep the daemon's budget fixed for this profile. These are outer container
	// resources. Nested PID, scratch and per-suite time limits belong to the
	// execution contract and need live enforcement evidence.
	cfg.DinDRequestCPU, cfg.DinDLimitCPU = "1", "1"
	cfg.DinDRequestMemory, cfg.DinDLimitMemory = "2Gi", "2Gi"
	daemon := dindContainer(cfg)
	daemon.ImagePullPolicy = corev1.PullNever
	helper := dindInitContainer(cfg)
	helper.ImagePullPolicy = corev1.PullNever
	daemon.VolumeMounts = []corev1.VolumeMount{
		{Name: stage.Name, MountPath: stage.MountPath, ReadOnly: true},
		socket,
		{Name: dindDataVolume, MountPath: dindDataDir},
	}
	// An explicit dockerd invocation keeps the image entrypoint's rootless
	// setup and skips its default TCP listener. Use a daemon-owned child of
	// the fsGroup-writable data volume as the Docker data root.
	daemon.Args = append([]string{"dockerd", "--host=" + dockerHostValue,
		"--data-root=" + dindDataDir + "/engine", "--storage-driver=vfs",
		"--feature=containerd-snapshotter=false", "--log-driver=none"}, daemon.Args...)
	daemon.Env = append(daemon.Env, corev1.EnvVar{Name: "UZI_HOLDOUT_IMAGE", Value: attempt.ImageDigest})
	// The daemon can answer its own probe before the socket helper has made
	// the inode accessible to the worker's distinct UID.
	daemon.StartupProbe.Exec.Command[2] += ` && [ "$(stat -c %a ` + dindSocketPath + `)" = 666 ] &&
docker -H unix://` + dindSocketPath + ` image ls --digests --format '{{.Digest}}' |
  grep -Fx -- "$UZI_HOLDOUT_IMAGE" >/dev/null`

	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: cfg.DockerNamespace,
			Labels: map[string]string{
				LabelName:             ValueName,
				LabelComponent:        "holdout",
				LabelManagedBy:        holdoutManagedBy,
				LabelWorkerID:         attempt.WorkerID,
				LabelHoldoutAttemptID: attempt.AttemptID,
			},
		},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken:  ptr(false),
			ServiceAccountName:            cfg.ServiceAccountName,
			EnableServiceLinks:            ptr(false),
			RestartPolicy:                 corev1.RestartPolicyNever,
			ActiveDeadlineSeconds:         ptr(holdoutDeadline),
			TerminationGracePeriodSeconds: ptr(int64(10)),
			SecurityContext:               &corev1.PodSecurityContext{FSGroup: ptr(workerGID)},
			NodeSelector:                  maps.Clone(cfg.NodeSelector),
			Tolerations:                   slices.Clone(cfg.Tolerations),
			PriorityClassName:             cfg.PriorityClassName,
			Affinity:                      dockerNodeAntiAffinity(protocol.DesiredWorker{Docker: true}),
			InitContainers:                []corev1.Container{holdoutSeedContainer(attempt.WorkerImage), helper, daemon},
			Containers:                    []corev1.Container{worker},
			Volumes: []corev1.Volume{
				{Name: holdoutSeedVolume, VolumeSource: corev1.VolumeSource{HostPath: &corev1.HostPathVolumeSource{
					Path: seedPath, Type: ptr(corev1.HostPathDirectory),
				}}},
				{Name: dindSocketVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
				{Name: dindDataVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
					// Allow two seed transfers of up to 2Gi each plus 2Gi of headroom.
					SizeLimit: ptr(resource.MustParse("6Gi")),
				}}},
				{Name: holdoutStageVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium: corev1.StorageMediumMemory, SizeLimit: ptr(resource.MustParse("256Mi")),
				}}},
				{Name: holdoutAcquisitionVolume, VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{
					Medium: corev1.StorageMediumMemory, SizeLimit: ptr(resource.MustParse("448Mi")),
				}}},
				{Name: holdoutJoinVolume, VolumeSource: corev1.VolumeSource{Secret: &corev1.SecretVolumeSource{
					SecretName:  attempt.JoinSecretName,
					DefaultMode: ptr(int32(0440)),
					Items:       joinItems,
				}}},
			},
		},
	}, nil
}
