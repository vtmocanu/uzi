package providers

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

type builtinSlugsFixture struct {
	CodexVersion string   `json:"codex_version"`
	Slugs        []string `json:"slugs"`
	Observed     []struct {
		Name           string `json:"name"`
		EffortInjected bool   `json:"effort_injected"`
	} `json:"observed"`
}

// loadBuiltinSlugsFixture fails (never skips) on an unreadable fixture: a skipped contract asserts nothing.
func loadBuiltinSlugsFixture(t *testing.T) builtinSlugsFixture {
	t.Helper()
	path := filepath.Join("..", "..", "..", "fixtures", "provider-effort-wire", "codex-builtin-slugs.json")
	b, err := os.ReadFile(path) //nolint:gosec // G304: test reads a fixed repo-relative fixture path
	if err != nil {
		t.Fatalf("fixture unreadable: %s: %v", path, err)
	}
	var fx builtinSlugsFixture
	if err := json.Unmarshal(b, &fx); err != nil {
		t.Fatalf("%s is not valid JSON: %v", path, err)
	}
	return fx
}

func TestCodexBuiltinEffortSlugsMatchFixture(t *testing.T) {
	fx := loadBuiltinSlugsFixture(t)
	if fx.CodexVersion != CodexBuiltinEffortSlugsRuntime {
		t.Fatalf("fixture codex_version = %q, CodexBuiltinEffortSlugsRuntime = %q", fx.CodexVersion, CodexBuiltinEffortSlugsRuntime)
	}
	if !reflect.DeepEqual(fx.Slugs, CodexBuiltinEffortSlugs) {
		t.Fatalf("CodexBuiltinEffortSlugs = %v, fixture slugs = %v", CodexBuiltinEffortSlugs, fx.Slugs)
	}
}

func TestCodexBuiltinEffortNameCoversObservedInjections(t *testing.T) {
	fx := loadBuiltinSlugsFixture(t)
	if len(fx.Observed) == 0 {
		t.Fatal("fixture has no observed names")
	}
	injected := 0
	for _, o := range fx.Observed {
		if o.EffortInjected {
			injected++
			if _, ok := CodexBuiltinEffortSlug(o.Name); !ok {
				t.Errorf("name %q gets an injected effort at runtime but CodexBuiltinEffortSlug finds no slug", o.Name)
			}
		}
	}
	if injected == 0 {
		t.Fatal("fixture has no injected names")
	}
	for _, control := range []string{"gw-model-a", "custom-model"} {
		if _, ok := CodexBuiltinEffortSlug(control); ok {
			t.Errorf("control %q must not be a built-in name", control)
		}
	}
}

func TestCodexBuiltinEffortSlugsPinMatchesLock(t *testing.T) {
	path := filepath.Join("..", "..", "..", "agent", "codex", "codex-package.lock")
	b, err := os.ReadFile(path) //nolint:gosec // G304: test reads a fixed repo-relative lock path
	if err != nil {
		t.Fatalf("lock unreadable: %s: %v", path, err)
	}
	version := ""
	for _, line := range strings.Split(string(b), "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "CODEX_VERSION="); ok {
			version = strings.Trim(v, `"' `)
		}
	}
	if version == "" {
		t.Fatalf("no CODEX_VERSION= line in %s", path)
	}
	if version != CodexBuiltinEffortSlugsRuntime {
		t.Fatalf("agent/codex/codex-package.lock pins Codex %s but CodexBuiltinEffortSlugsRuntime is %s: re-capture fixtures/provider-effort-wire/codex-builtin-slugs.json for the new runtime, then update CodexBuiltinEffortSlugs and CodexBuiltinEffortSlugsRuntime here and the agent's slug set to match", version, CodexBuiltinEffortSlugsRuntime)
	}
}
