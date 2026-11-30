package kube

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

func holdoutRenderInput() (HoldoutPodSpec, RenderConfig) {
	return HoldoutPodSpec{
		AttemptID:      "68bd0d7d-9d34-4019-b0ee-3999a6498141",
		WorkerID:       "8310c85b-4b7a-45b3-89bf-af6c5f8759dc",
		JoinSecretName: "attempt-join",
		WorkerImage:    "worker@sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		ImageDigest:    "sha256:" + strings.Repeat("c", 64),
		WorkerCommand:  []string{"/usr/local/bin/holdout-worker"},
	}, RenderConfig{
		DockerNamespace:    "docker-workers",
		DinDImage:          "docker@sha256:bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb",
		ServiceAccountName: "worker-pulls",
		DinDLimitCPU:       "4",
		DinDLimitMemory:    "6Gi",
	}
}

func TestRenderHoldoutPodProjectsAPICA(t *testing.T) {
	attempt, cfg := holdoutRenderInput()
	cfg.APICAPEM = []byte("api CA")
	pod, err := RenderHoldoutPod(attempt, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(pod.Spec.Containers[0].Env, func(v corev1.EnvVar) bool {
		return v.Name == "NODE_EXTRA_CA_CERTS" && v.Value == cfg.caCertPath()
	}) {
		t.Fatal("worker lacks the projected API CA path")
	}
	for _, volume := range pod.Spec.Volumes {
		if volume.Name == holdoutJoinVolume && volume.Secret != nil &&
			slices.Contains(volume.Secret.Items, corev1.KeyToPath{Key: caCertKey, Path: caCertKey}) {
			return
		}
	}
	t.Fatal("join volume does not project the API CA")
}

func TestRenderHoldoutPodRefusesFallback(t *testing.T) {
	attempt, cfg := holdoutRenderInput()
	cfg.DinDNonRootless = true
	pod, err := RenderHoldoutPod(attempt, cfg)
	if pod != nil || err == nil || !strings.Contains(err.Error(), "DinDNonRootless") {
		t.Fatalf("expected an explicit refusal for rootful DinD, got pod=%v err=%v", pod, err)
	}

	cfg.DinDNonRootless = false
	cfg.DockerNamespace = ""
	pod, err = RenderHoldoutPod(attempt, cfg)
	if pod != nil || err == nil {
		t.Fatalf("expected refusal with Docker tier disabled, got pod=%v err=%v", pod, err)
	}
}

func TestRenderHoldoutPodAttemptIdentityAndLifecycle(t *testing.T) {
	attempt, cfg := holdoutRenderInput()
	pod, err := RenderHoldoutPod(attempt, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if pod.Name != "uzi-holdout-"+attempt.AttemptID || pod.Namespace != cfg.DockerNamespace ||
		pod.Labels[LabelHoldoutAttemptID] != attempt.AttemptID || pod.Labels[LabelWorkerID] != attempt.WorkerID ||
		pod.Labels[LabelManagedBy] != holdoutManagedBy || pod.Labels[LabelComponent] != "holdout" ||
		pod.Labels[LabelName] != ValueName {
		t.Fatalf("unexpected Pod metadata: %+v", pod.ObjectMeta)
	}
	spec := pod.Spec
	if spec.RestartPolicy != corev1.RestartPolicyNever || spec.ActiveDeadlineSeconds == nil ||
		*spec.ActiveDeadlineSeconds != 600 || spec.TerminationGracePeriodSeconds == nil ||
		*spec.TerminationGracePeriodSeconds != 10 {
		t.Fatalf("unexpected Pod lifecycle: restart=%s deadline=%v grace=%v",
			spec.RestartPolicy, spec.ActiveDeadlineSeconds, spec.TerminationGracePeriodSeconds)
	}
	if spec.AutomountServiceAccountToken == nil || *spec.AutomountServiceAccountToken ||
		spec.ServiceAccountName != cfg.ServiceAccountName {
		t.Fatal("Pod must retain its image-pull ServiceAccount with token automount disabled")
	}
	if spec.HostNetwork || spec.HostPID || spec.HostIPC ||
		(spec.ShareProcessNamespace != nil && *spec.ShareProcessNamespace) {
		t.Fatal("Pod must use private network, IPC and per-container PID namespaces")
	}

	attempt.AttemptID = "e8d3ac89-d069-4a3e-ac63-44bcd4eeca94"
	replacement, err := RenderHoldoutPod(attempt, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if replacement.Name == pod.Name || replacement.Labels[LabelHoldoutAttemptID] != attempt.AttemptID {
		t.Fatal("replacement attempt must have a new Pod name and attempt label")
	}

	badDigest := attempt
	badDigest.ImageDigest = "../other"
	if invalid, err := RenderHoldoutPod(badDigest, cfg); invalid != nil || err == nil {
		t.Fatal("invalid suite digest must be refused before selecting a node path")
	}

	attempt.AttemptID = "../invalid"
	if invalid, err := RenderHoldoutPod(attempt, cfg); invalid != nil || err == nil {
		t.Fatal("invalid attempt identity must be refused")
	}
}

func TestRenderHoldoutPodContainerConstraints(t *testing.T) {
	attempt, cfg := holdoutRenderInput()
	pod, err := RenderHoldoutPod(attempt, cfg)
	if err != nil {
		t.Fatal(err)
	}
	if len(pod.Spec.Containers) != 1 || len(pod.Spec.InitContainers) != 3 {
		t.Fatal("expected one one-shot worker, one preload init, and two native sidecars")
	}
	worker := pod.Spec.Containers[0]
	seed, helper, daemon := pod.Spec.InitContainers[0], pod.Spec.InitContainers[1], pod.Spec.InitContainers[2]
	if worker.RestartPolicy != nil || worker.Image != attempt.WorkerImage ||
		!slices.Equal(worker.Command, attempt.WorkerCommand) {
		t.Fatal("worker must use the trusted one-shot entrypoint and Pod restart policy")
	}
	if seed.Name != "holdout-image-seed" || seed.RestartPolicy != nil ||
		seed.SecurityContext == nil || seed.SecurityContext.Privileged == nil ||
		*seed.SecurityContext.Privileged || seed.SecurityContext.AllowPrivilegeEscalation == nil ||
		*seed.SecurityContext.AllowPrivilegeEscalation {
		t.Fatal("image seed must run once without privileged mode")
	}
	for _, sidecar := range []corev1.Container{helper, daemon} {
		if sidecar.RestartPolicy == nil || *sidecar.RestartPolicy != corev1.ContainerRestartPolicyAlways ||
			sidecar.StartupProbe == nil {
			t.Fatalf("sidecar %s must start in order and use native sidecar lifecycle", sidecar.Name)
		}
		if len(sidecar.Ports) != 0 {
			t.Fatalf("sidecar %s declares ports", sidecar.Name)
		}
	}
	wsc, dsc := worker.SecurityContext, daemon.SecurityContext
	if wsc == nil || wsc.RunAsUser == nil || *wsc.RunAsUser != 10001 ||
		wsc.RunAsNonRoot == nil || !*wsc.RunAsNonRoot || wsc.Privileged == nil || *wsc.Privileged ||
		wsc.AllowPrivilegeEscalation == nil || *wsc.AllowPrivilegeEscalation ||
		wsc.Capabilities == nil || !slices.Equal(wsc.Capabilities.Drop, []corev1.Capability{"ALL"}) ||
		len(wsc.Capabilities.Add) != 0 || wsc.SeccompProfile == nil ||
		wsc.SeccompProfile.Type != corev1.SeccompProfileTypeRuntimeDefault {
		t.Fatalf("unexpected worker security context: %+v", wsc)
	}
	if dsc == nil || dsc.RunAsUser == nil || *dsc.RunAsUser != 1000 ||
		dsc.RunAsNonRoot == nil || !*dsc.RunAsNonRoot || dsc.Privileged == nil || !*dsc.Privileged {
		t.Fatalf("expected privileged daemon under distinct rootless UID: %+v", dsc)
	}
	if helper.SecurityContext == nil || (helper.SecurityContext.Privileged != nil && *helper.SecurityContext.Privileged) {
		t.Fatal("socket helper must be nonprivileged")
	}
	if len(daemon.Args) < 2 || daemon.Args[0] != "dockerd" ||
		daemon.Args[1] != "--host=unix:///run/dind/docker.sock" ||
		strings.Count(strings.Join(daemon.Args, " "), "--host") != 1 {
		t.Fatalf("expected explicit Unix-only listener, got %q", daemon.Args)
	}
	if !slices.Contains(daemon.Args, "--storage-driver=vfs") ||
		!slices.Contains(daemon.Args, "--feature=containerd-snapshotter=false") ||
		!strings.Contains(daemon.StartupProbe.Exec.Command[2], `"$UZI_HOLDOUT_IMAGE"`) {
		t.Fatal("daemon must use the prepared VFS store and require the exact local digest before starting the worker")
	}
	if !slices.Contains(worker.Env, corev1.EnvVar{Name: "DOCKER_HOST", Value: "unix:///run/dind/docker.sock"}) {
		t.Fatal("worker must target the private socket")
	}
	cpu, memory := daemon.Resources.Limits[corev1.ResourceCPU], daemon.Resources.Limits[corev1.ResourceMemory]
	if cpu.Cmp(resource.MustParse("1")) != 0 || memory.Cmp(resource.MustParse("2Gi")) != 0 {
		t.Fatalf("unexpected declared daemon limits: %+v", daemon.Resources.Limits)
	}
}

func TestRenderHoldoutPodVolumeIsolation(t *testing.T) {
	attempt, cfg := holdoutRenderInput()
	pod, err := RenderHoldoutPod(attempt, cfg)
	if err != nil {
		t.Fatal(err)
	}
	worker := pod.Spec.Containers[0]
	seed, helper, daemon := pod.Spec.InitContainers[0], pod.Spec.InitContainers[1], pod.Spec.InitContainers[2]
	stage := corev1.VolumeMount{Name: "holdout-stage", MountPath: "/var/lib/uzi-holdout/stage"}
	for _, c := range []corev1.Container{worker, seed, helper, daemon} {
		if c.ImagePullPolicy != corev1.PullNever {
			t.Fatal("holdout profile permits runtime Kubernetes image pulls")
		}
	}

	readOnlyStage := stage
	readOnlyStage.ReadOnly = true
	socket := corev1.VolumeMount{Name: "dind-sock", MountPath: "/run/dind"}
	readOnlySocket := socket
	readOnlySocket.ReadOnly = true
	for _, tc := range []struct {
		container corev1.Container
		want      []corev1.VolumeMount
	}{
		{worker, []corev1.VolumeMount{stage, {Name: "holdout-acquisition", MountPath: "/var/lib/uzi-holdout/acquisition"},
			readOnlySocket, {Name: "holdout-join", MountPath: "/run/secrets", ReadOnly: true}}},
		{seed, []corev1.VolumeMount{
			{Name: holdoutSeedVolume, MountPath: holdoutSeedMount, ReadOnly: true, RecursiveReadOnly: ptr(corev1.RecursiveReadOnlyEnabled)},
			{Name: dindDataVolume, MountPath: holdoutSeedDataMount},
		}},
		{helper, []corev1.VolumeMount{socket}},
		{daemon, []corev1.VolumeMount{readOnlyStage, socket, {Name: "dind-data", MountPath: "/home/rootless/.local/share/docker"}}},
	} {
		if !reflect.DeepEqual(tc.container.VolumeMounts, tc.want) {
			t.Errorf("%s mounts = %+v, want %+v", tc.container.Name, tc.container.VolumeMounts, tc.want)
		}
	}
	volumes := make(map[string]corev1.VolumeSource)
	for _, volume := range pod.Spec.Volumes {
		volumes[volume.Name] = volume.VolumeSource
	}
	if len(pod.Spec.Volumes) != 6 || volumes["dind-sock"].EmptyDir == nil || volumes["dind-data"].EmptyDir == nil {
		t.Fatal("socket and daemon data must be per-Pod emptyDirs")
	}
	daemonData := volumes["dind-data"].EmptyDir
	if daemonData.SizeLimit == nil || daemonData.SizeLimit.Cmp(resource.MustParse("6Gi")) != 0 {
		t.Errorf("daemon data size limit = %v, want 6Gi", daemonData.SizeLimit)
	}
	host := volumes[holdoutSeedVolume].HostPath
	if host == nil || host.Type == nil || *host.Type != corev1.HostPathDirectory ||
		host.Path != holdoutSeedRoot+"/"+strings.Repeat("c", 64) {
		t.Fatalf("preload must use the existing directory of the exact approved digest: %+v", host)
	}
	staging := volumes["holdout-stage"].EmptyDir
	if staging == nil || staging.Medium != corev1.StorageMediumMemory || staging.SizeLimit == nil ||
		staging.SizeLimit.Cmp(resource.MustParse("256Mi")) != 0 {
		t.Fatalf("unexpected staging volume: %+v", staging)
	}
	acquisition := volumes["holdout-acquisition"].EmptyDir
	if acquisition == nil || acquisition.Medium != corev1.StorageMediumMemory || acquisition.SizeLimit == nil ||
		acquisition.SizeLimit.Cmp(resource.MustParse("448Mi")) != 0 {
		t.Fatalf("unexpected acquisition volume: %+v", acquisition)
	}
	join := volumes["holdout-join"].Secret
	wantItems := []corev1.KeyToPath{{Key: "worker_token", Path: "worker_token"}}
	if join == nil || join.SecretName != attempt.JoinSecretName || !slices.Equal(join.Items, wantItems) {
		t.Fatalf("unexpected join secret volume: %+v", join)
	}
}
