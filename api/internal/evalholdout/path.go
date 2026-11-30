package evalholdout

import (
	"io/fs"
	"strings"
)

func validatePath(path string) error {
	if len(path) > maxPathBytes || path == "." || !fs.ValidPath(path) ||
		!safeIdentifier(path) || strings.ContainsAny(path, `\:<>"|?*`) {
		return ErrPath
	}
	for part := range strings.SplitSeq(path, "/") {
		if strings.TrimSpace(part) != part || strings.HasSuffix(part, ".") || reservedDevice(part) {
			return ErrPath
		}
		if configurationPath(strings.ToLower(part)) {
			return ErrConfigPath
		}
	}
	return nil
}

func reservedDevice(part string) bool {
	stem, _, _ := strings.Cut(strings.ToLower(part), ".")
	switch strings.TrimSpace(stem) {
	case "con", "prn", "aux", "nul",
		"com1", "com2", "com3", "com4", "com5", "com6", "com7", "com8", "com9",
		"lpt1", "lpt2", "lpt3", "lpt4", "lpt5", "lpt6", "lpt7", "lpt8", "lpt9",
		"com¹", "com²", "com³", "lpt¹", "lpt²", "lpt³":
		return true
	default:
		return false
	}
}

// Check every component so overlays also cannot populate configuration and
// dependency directories. Keep this list aligned with supported build tools.
func configurationPath(part string) bool {
	if strings.HasPrefix(part, ".") {
		return true
	}
	switch part {
	case "dockerfile", "containerfile", "makefile", "gnumakefile", "cmakelists.txt", "cmakepresets.json", "cmakeuserpresets.json",
		"meson.build", "meson.options", "meson_options.txt", "configure", "configure.ac", "configure.in",
		"build", "build.xml", "build.rs", "workspace", "module.bazel", "module.bazel.lock", "taskfile", "justfile",
		"go.mod", "go.sum", "go.work", "go.work.sum",
		"package.json", "package-lock.json", "npm-shrinkwrap.json", "yarn.lock", "pnpm-lock.yaml",
		"pnpm-workspace.yaml", "bun.lock", "bun.lockb", "bunfig.toml", "deno.json", "deno.jsonc", "deno.lock",
		"pyproject.toml", "setup.py", "setup.cfg", "pipfile", "pipfile.lock", "poetry.lock", "pdm.lock",
		"uv.lock", "tox.ini", "pytest.ini", "pytest.toml", "conftest.py", "pip.conf", "environment.yml", "environment.yaml",
		"cargo.toml", "cargo.lock", "rust-toolchain", "rust-toolchain.toml",
		"pom.xml", "gradlew", "gradlew.bat", "gradle.properties", "gradle.lockfile",
		"gemfile", "gemfile.lock", "rakefile", "composer.json", "composer.lock",
		"mix.exs", "mix.lock", "pubspec.yaml", "pubspec.lock", "package.swift", "package.resolved",
		"packages.config", "nuget.config", "global.json", "packages.lock.json", "devbox.json", "devbox.lock",
		"flake.nix", "flake.lock", "default.nix", "shell.nix",
		"vendor", "node_modules", "bower_components", "gradle", "cmake":
		return true
	}
	for _, suffix := range []string{
		".bazel", ".bzl", ".bp", ".mk", ".cmake", ".gradle", ".gradle.kts", ".csproj", ".fsproj",
		".vbproj", ".sln", ".slnx", ".props", ".targets", ".dockerfile", ".containerfile",
	} {
		if strings.HasSuffix(part, suffix) {
			return true
		}
	}
	if strings.HasSuffix(part, ".txt") || strings.HasSuffix(part, ".in") {
		for _, stem := range []string{"requirements", "constraints"} {
			if strings.HasPrefix(part, stem+".") || strings.HasPrefix(part, stem+"-") || strings.HasPrefix(part, stem+"_") {
				return true
			}
		}
	}
	for _, prefix := range []string{
		"next.config.", "dockerfile.", "containerfile.", "tsconfig", "jsconfig",
		"vite.config.", "vitest.config.", "jest.config.", "webpack.config.", "rollup.config.",
		"babel.config.", "taskfile.", "makefile.",
	} {
		if strings.HasPrefix(part, prefix) {
			return true
		}
	}
	return false
}
