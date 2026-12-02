package config

import (
	"strings"
	"testing"
)

func TestLoadHoldoutProfileRequiresRootlessAndSeparateNamespaces(t *testing.T) {
	image := "registry.example/worker@sha256:" + strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, namespace, evidence, worker string
		rootless, wantError               bool
	}{
		{"disabled", "", "", "", false, false},
		{"supported", "holdout-workers", "node-witness", image, true, false},
		{"missing trusted source", "holdout-workers", "", image, true, true},
		{"rootful", "holdout-workers", "node-witness", image, false, true},
		{"tagged worker", "holdout-workers", "node-witness", "registry.example/worker:latest", true, true},
		{"shared worker controls", "workers", "node-witness", image, true, true},
		{"untrusted evidence writer", "holdout-workers", "docker", image, true, true},
		{"same namespace", "only", "only", image, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("UZI_HOLDOUT_NAMESPACE", tc.namespace)
			t.Setenv("UZI_HOLDOUT_EVIDENCE_NAMESPACE", tc.evidence)
			t.Setenv("UZI_HOLDOUT_WORKER_IMAGE", tc.worker)
			cfg := Config{WorkerNamespace: "workers", WorkerDockerNamespace: "docker",
				WorkerDinDImage: image, WorkerDinDRootless: tc.rootless, WorkerAPIURL: "https://api.example"}
			if err := loadHoldoutProfile(&cfg); (err != nil) != tc.wantError {
				t.Fatalf("unexpected configuration error: %v", err)
			}
			if !tc.wantError && cfg.Holdout.Namespace != tc.namespace {
				t.Fatalf("unexpected profile: %+v", cfg.Holdout)
			}
			if tc.name == "supported" {
				cfg.WorkerAPIURL = "http://api.example"
				if err := loadHoldoutProfile(&cfg); err == nil {
					t.Fatal("plaintext custody profile was allowed")
				}
			}
		})
	}
}
