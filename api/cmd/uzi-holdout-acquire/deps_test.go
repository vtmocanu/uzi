package main

import (
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestAcquireDependenciesBuildOffline(t *testing.T) {
	// Match the worker image's dependency policy. An empty module cache
	// detects new third-party dependencies even on a developer's warm host.
	const external = "{{if not .Standard}}{{if .Module}}{{if not .Module.Main}}{{.ImportPath}}{{end}}{{else}}{{.ImportPath}}{{end}}{{end}}"
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-buildvcs=false", "-mod=readonly", "-f", external, ".")
	cmd.Env = append(os.Environ(), "GOTOOLCHAIN=local", "GOWORK=off", "GOPROXY=off", "CGO_ENABLED=0", "GOMODCACHE="+t.TempDir())
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("list acquire dependencies offline: %v\n%s", err, out)
	}
	if deps := strings.TrimSpace(string(out)); deps != "" {
		t.Fatalf("acquire links external packages:\n%s", deps)
	}
}
