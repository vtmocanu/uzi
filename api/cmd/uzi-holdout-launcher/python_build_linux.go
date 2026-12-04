package main

import (
	_ "embed"
	"io/fs"
	"os/exec"
	"strings"
)

const (
	pythonBuildName  = "uzi-holdout-python-build"
	pythonExecutable = "/usr/local/bin/python3"
	pythonInventory  = "/usr/local/share/uzi-holdout/python-inventory.txt"

	// These statuses belong only to the embedded adapter protocol.
	pythonCompileFailed         = 20
	pythonDependencyUnavailable = 21
)

//go:embed python_build.py
var pythonBuildCode string

type pythonBuild struct {
	executable string
	inventory  string
}

func (l launcher) runPythonBuild(sources []string) outcomeKind {
	if len(sources) == 0 {
		return setupFailed
	}
	for _, source := range sources {
		if !fs.ValidPath(source) || strings.Contains(source, "\\") || !strings.HasSuffix(source, ".py") {
			return setupFailed
		}
	}

	args := append([]string{"-I", "-S", "-B", "-W", "ignore", "-c", pythonBuildCode, l.stage, l.python.inventory}, sources...)
	cmd := exec.Command(l.python.executable, args...) // #nosec G204 -- Production supplies an absolute image-owned interpreter and fixed code; validated sources are data.
	cmd.Dir = "/"
	cmd.Env = []string{}
	// Neither diagnostics nor staged content may enter the result stream.
	if err := cmd.Run(); err == nil {
		return ""
	}
	if cmd.ProcessState != nil {
		switch cmd.ProcessState.ExitCode() {
		case pythonCompileFailed:
			return compileFailed
		case pythonDependencyUnavailable:
			return dependencyUnavailable
		}
	}
	return setupFailed
}
