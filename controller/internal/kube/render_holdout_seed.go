package kube

import (
	"strconv"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

const (
	holdoutSeedRoot       = "/var/lib/uzi-holdout-images/sha256"
	holdoutSeedVolume     = "holdout-image-seed"
	holdoutSeedMount      = "/holdout-image"
	holdoutSeedDataMount  = "/holdout-daemon-data"
	holdoutSeedMaxBytes   = 2 * 1024 * 1024 * 1024
	holdoutSeedMaxEntries = 100_000
)

// Transfer only the vfs image metadata and layers from a stopped image store.
// The internal stream preserves ownership, links and attributes from the same
// pinned rootless daemon profile. Neither runtime state nor operator-provided
// archive files are imported. A failed transfer prevents dockerd from starting.
const holdoutSeedScript = `set -euo pipefail
export PATH=/usr/bin:/bin
umask 077
source=$1 destination=$2 max_bytes=$3 max_entries=$4 daemon_user=$5
if [ -L "$source/image" ] || [ -L "$source/image/vfs" ] || [ -L "$source/vfs" ] || \
   [ -L "$source/vfs/dir" ] || [ ! -d "$source/image/vfs" ] || [ ! -d "$source/vfs/dir" ]; then
  exit 1
fi
entries=$(find "$source/image/vfs" "$source/vfs" -xdev -print0 |
  tr -cd '\000' | head -c "$((max_entries + 1))" | wc -c)
[ "$entries" -le "$max_entries" ]
archive=$(mktemp "$destination/.holdout-image.XXXXXX")
trap 'rm -f "$archive"' EXIT
tar --one-file-system --format=pax --numeric-owner --acls --xattrs --xattrs-include='*' \
  -C "$source" -cf - image/vfs vfs | head -c "$((max_bytes + 1))" > "$archive"
[ "$(wc -c < "$archive")" -le "$max_bytes" ]
mkdir -m 0700 "$destination/engine"
mkdir -m 0700 "$destination/engine/image"
tar --numeric-owner --same-owner --same-permissions --acls --xattrs --xattrs-include='*' \
  -C "$destination/engine" -xf "$archive"
chown "$daemon_user" "$destination/engine" "$destination/engine/image"
`

func holdoutSeedContainer(workerImage string) corev1.Container {
	return corev1.Container{
		Name:            "holdout-image-seed",
		Image:           workerImage,
		ImagePullPolicy: corev1.PullNever,
		Command:         []string{"/bin/bash", "-c", holdoutSeedScript},
		Args: []string{"holdout-image-seed", holdoutSeedMount, holdoutSeedDataMount,
			strconv.FormatInt(holdoutSeedMaxBytes, 10), strconv.Itoa(holdoutSeedMaxEntries),
			strconv.FormatInt(dindUID, 10) + ":" + strconv.FormatInt(dindGID, 10)},
		SecurityContext: &corev1.SecurityContext{
			AllowPrivilegeEscalation: ptr(false),
			Privileged:               ptr(false),
			RunAsNonRoot:             ptr(false),
			RunAsUser:                ptr(int64(0)),
			RunAsGroup:               ptr(int64(0)),
			ReadOnlyRootFilesystem:   ptr(true),
			SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
			Capabilities: &corev1.Capabilities{
				Drop: []corev1.Capability{"ALL"},
				Add:  []corev1.Capability{"CHOWN", "DAC_OVERRIDE", "FOWNER", "FSETID", "SETFCAP"},
			},
		},
		VolumeMounts: []corev1.VolumeMount{
			{Name: holdoutSeedVolume, MountPath: holdoutSeedMount, ReadOnly: true, RecursiveReadOnly: ptr(corev1.RecursiveReadOnlyEnabled)},
			{Name: dindDataVolume, MountPath: holdoutSeedDataMount},
		},
		Resources: corev1.ResourceRequirements{
			Requests: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("250m"), corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
			Limits: corev1.ResourceList{
				corev1.ResourceCPU: resource.MustParse("1"), corev1.ResourceMemory: resource.MustParse("128Mi"),
			},
		},
	}
}
