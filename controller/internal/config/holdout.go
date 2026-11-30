package config

import (
	"errors"
	"os"
	"regexp"
	"strings"

	"k8s.io/apimachinery/pkg/util/validation"
)

type HoldoutProfile struct {
	Namespace         string
	EvidenceNamespace string
	WorkerImage       string
}

var holdoutPinnedWorker = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._:/-]*@sha256:[0-9a-f]{64}$`)

func loadHoldoutProfile(cfg *Config) error {
	profile := HoldoutProfile{
		Namespace:         strings.TrimSpace(os.Getenv("UZI_HOLDOUT_NAMESPACE")),
		EvidenceNamespace: strings.TrimSpace(os.Getenv("UZI_HOLDOUT_EVIDENCE_NAMESPACE")),
		WorkerImage:       strings.TrimSpace(os.Getenv("UZI_HOLDOUT_WORKER_IMAGE")),
	}
	if profile == (HoldoutProfile{}) {
		return nil
	}
	if !holdoutPinnedWorker.MatchString(profile.WorkerImage) ||
		len(validation.IsDNS1123Label(profile.Namespace)) != 0 ||
		len(validation.IsDNS1123Label(profile.EvidenceNamespace)) != 0 ||
		profile.Namespace == profile.EvidenceNamespace {
		return errors.New("holdout profile requires distinct namespaces and a digest-pinned worker image")
	}
	for _, normal := range []string{cfg.WorkerNamespace, cfg.WorkerDockerNamespace, cfg.WorkerIsolatedNamespace} {
		if profile.Namespace == normal || profile.EvidenceNamespace == normal {
			return errors.New("holdout namespace and evidence cannot share ordinary worker namespaces")
		}
	}
	if !strings.HasPrefix(strings.ToLower(cfg.WorkerAPIURL), "https://") {
		return errors.New("holdout profile requires the TLS worker API")
	}
	if !cfg.WorkerDinDRootless || !holdoutPinnedWorker.MatchString(cfg.WorkerDinDImage) {
		return errors.New("holdout profile requires the digest-pinned rootless DinD renderer")
	}
	cfg.Holdout = profile
	return nil
}
