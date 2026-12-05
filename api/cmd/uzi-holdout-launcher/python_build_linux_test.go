package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestLauncherPythonBuild(t *testing.T) {
	python, err := exec.LookPath("python3")
	if err != nil {
		t.Fatalf("python3 is required for the real adapter test: %v", err)
	}
	if !filepath.IsAbs(python) {
		t.Fatalf("expected an absolute python3 path, got %q", python)
	}

	const (
		completed = `{"kind":"test_completed","exitCode":0,"declaredCase":"passed"}`
		compile   = `{"kind":"compile_failed"}`
		dep       = `{"kind":"dependency_unavailable"}`
		setup     = `{"kind":"setup_failed"}`
		valid     = "raise RuntimeError('a compile-only build must not execute this')\n"
		invalid   = "def broken(:\n"
	)
	for _, tc := range []struct {
		name      string
		want      string
		inventory string
		files     map[string]string
		sources   []string
		prepare   func(*testing.T, launcher)
	}{
		{
			name: "compiles only named sources with installed requirements", want: completed,
			inventory: "some-package==1.2\nanother==2\n",
			files: map[string]string{
				"requirements.txt": "# image dependencies\r\nSome_Package==1.2 # exact pin\r\nAnother==2\r\n",
				"sitecustomize.py": invalid,
				"re.py":            invalid,
				"unlisted.py":      invalid,
			},
		},
		{
			name: "root requirements only", want: completed,
			files: map[string]string{"src/requirements.txt": "not-installed\n"},
		},
		{
			name: "exact requirements limit", want: completed,
			files: map[string]string{"requirements.txt": "#" + strings.Repeat("x", 64*1024-1)},
		},
		{
			name: "syntax error in second named source", want: compile,
			files: map[string]string{"src/second.py": invalid}, sources: []string{"src/main.py", "src/second.py"},
		},
		{
			name: "absent image dependency", want: dep,
			inventory: "installed==1.0\n",
			files: map[string]string{
				"requirements.txt":     "missing==9.1\n",
				"python-inventory.txt": "missing==9.1\n",
			},
		},
		{
			name: "different image version", want: dep,
			inventory: "package==1.0\n", files: map[string]string{"requirements.txt": "package==2.0\n"},
		},
		{
			name: "requirements include refused even after absent name", want: setup,
			files: map[string]string{"requirements.txt": "missing\n-r src/requirements.txt\n"},
		},
		{
			name: "oversized requirements", want: setup,
			files: map[string]string{"requirements.txt": "#" + strings.Repeat("x", 64*1024)},
		},
		{
			name: "unsupported declaration within byte limit", want: setup,
			files: map[string]string{"requirements.txt": "package" + strings.Repeat(" ", 64*1024-8) + "x"},
		},
		{
			name: "unspaced comment refused", want: setup,
			files: map[string]string{"requirements.txt": "package#comment"},
		},
		{name: "unknown image inventory", want: setup, inventory: "malformed\n"},
		{
			name: "unreadable image inventory", want: setup,
			prepare: func(t *testing.T, l launcher) {
				if err := os.Remove(l.python.inventory); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "symlink requirements", want: setup,
			prepare: func(t *testing.T, l launcher) {
				if err := os.Symlink(l.python.inventory, filepath.Join(l.stage, "requirements.txt")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "FIFO requirements", want: setup,
			prepare: func(t *testing.T, l launcher) {
				if err := unix.Mkfifo(filepath.Join(l.stage, "requirements.txt"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "source symlink", want: setup, sources: []string{"src/link.py"},
			prepare: func(t *testing.T, l launcher) {
				if err := os.Symlink("main.py", filepath.Join(l.stage, "src/link.py")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "source parent symlink", want: setup, sources: []string{"linked/main.py"},
			prepare: func(t *testing.T, l launcher) {
				if err := os.Symlink("src", filepath.Join(l.stage, "linked")); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unreadable source after syntax error", want: setup,
			files: map[string]string{"src/main.py": invalid}, sources: []string{"src/main.py", "src/missing.py"},
		},
		{name: "non-Python source", want: setup, sources: []string{"requirements.txt"}},
		{name: "parent traversal", want: setup, sources: []string{"src/../main.py"}},
		{name: "absolute path", want: setup, sources: []string{"/src/main.py"}},
		{name: "no sources", want: setup, sources: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, manifest := fixtureLauncher(t, "build", "pass")
			l.python = pythonBuild{executable: python, inventory: filepath.Join(t.TempDir(), "python-inventory.txt")}
			writePythonFixture(t, l.python.inventory, tc.inventory)
			writePythonFixture(t, filepath.Join(l.stage, "src/main.py"), valid)
			for path, content := range tc.files {
				writePythonFixture(t, filepath.Join(l.stage, path), content)
			}
			if tc.prepare != nil {
				tc.prepare(t, l)
			}

			sources := tc.sources
			if sources == nil {
				sources = []string{"src/main.py"}
			}
			manifest.BuildArgv = append([]string{"uzi-holdout-python-build"}, sources...)
			assertLauncherFrame(t, l, manifest, tc.want)

			entries, err := os.ReadDir(l.scratch)
			if err != nil {
				t.Fatal(err)
			}
			if tc.want == completed {
				if len(entries) != 1 || !entries[0].IsDir() || !strings.HasPrefix(entries[0].Name(), "junit-") {
					t.Fatalf("expected only the test report directory in scratch, got %v", entries)
				}
				sourceDir, err := os.ReadDir(filepath.Join(l.stage, "src"))
				if err != nil {
					t.Fatal(err)
				}
				for _, entry := range sourceDir {
					if entry.Name() != "main.py" && entry.Name() != "requirements.txt" {
						t.Fatalf("unexpected build artifact in stage: %s", entry.Name())
					}
				}
			} else if len(entries) != 0 {
				t.Fatalf("scratch touched after unsuccessful build: %v", entries)
			}
		})
	}
}

func writePythonFixture(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
