/*
Copyright 2026.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package verifygo holds the tests for the verify-go check image (T-78): the
// operator-built verify image that ships the project's pinned golangci-lint
// (the Makefile's own custom build) plus warm Go caches, so a dogfood Loop's
// declared lint checks run in verify, offline in the common case.
package verifygo

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const repoRoot = "../.."

// verifyDockerfile is the image's Dockerfile, at the repo root beside the
// operator's own Dockerfile (architect 00ad096b4d: a build-artifact image, not
// a command, so not under cmd/).
const verifyDockerfile = "Dockerfile.verify"

func readRepoFile(t *testing.T, rel string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(repoRoot, rel))
	if err != nil {
		t.Fatalf("read %s: %v", rel, err)
	}
	return string(b)
}

// The image build installs the linter by running the repo's own Makefile
// target, so GOLANGCI_LINT_VERSION (Makefile) is the only version constant: no
// second, drifting pin in the image build (ruling 7f9e6f71df (2), build side).
func TestDockerfileBuildsLinterWithTheMakefileTarget(t *testing.T) {
	df := readRepoFile(t, verifyDockerfile)
	if !regexp.MustCompile(`(?m)^RUN .*\bmake golangci-lint\b`).MatchString(df) {
		t.Errorf("Dockerfile has no RUN step running `make golangci-lint` (the Makefile lint-tool target)")
	}
	// A literal linter version or a direct go install would be a second pin.
	for _, bad := range []*regexp.Regexp{
		regexp.MustCompile(`golangci-lint(/v2)?(/cmd/golangci-lint)?@`),
		regexp.MustCompile(`GOLANGCI_LINT_VERSION\s*[?:]?=`),
		regexp.MustCompile(`\bv2\.[0-9]+\.[0-9]+\b`),
	} {
		if loc := bad.FindString(df); loc != "" {
			t.Errorf("Dockerfile carries a second linter version pin %q; the Makefile is the only pin", loc)
		}
	}
}

// The image's base is the operator's default verify image (cmd/main.go
// pinnedVerifyImage, the F65 digest pin), so a dogfood Loop's go build / go
// test checks run on the same toolchain bytes with or without spec.verify.image.
func TestDockerfileBaseIsThePinnedVerifyImage(t *testing.T) {
	mainGo := readRepoFile(t, "cmd/main.go")
	m := regexp.MustCompile(`pinnedVerifyImage\s*=\s*"([^"]+)"\s*\+\s*"([0-9a-f]{64})"`).FindStringSubmatch(mainGo)
	if m == nil {
		t.Fatalf("cmd/main.go: pinnedVerifyImage not found in the expected \"<repo>@sha256:\" + \"<digest>\" form")
	}
	pinned := m[1] + m[2]
	df := readRepoFile(t, verifyDockerfile)
	arg := regexp.MustCompile(`(?m)^ARG GO_IMAGE=(\S+)$`).FindStringSubmatch(df)
	if arg == nil {
		t.Fatalf("Dockerfile has no `ARG GO_IMAGE=<image>` line")
	}
	if arg[1] != pinned {
		t.Errorf("Dockerfile GO_IMAGE = %q, want cmd/main.go pinnedVerifyImage %q", arg[1], pinned)
	}
	froms := regexp.MustCompile(`(?m)^FROM (\S+)`).FindAllStringSubmatch(df, -1)
	if len(froms) == 0 {
		t.Fatalf("Dockerfile has no FROM line")
	}
	for _, f := range froms {
		if f[1] != "${GO_IMAGE}" {
			t.Errorf("Dockerfile FROM %q: every stage must build FROM ${GO_IMAGE}", f[1])
		}
	}
}

// canonicalChecks returns the lines of the standard dogfood checks block in
// docs/QUICKSTART.md (the fenced ```checks block after the T-78 marker).
func canonicalChecks(t *testing.T) []string {
	t.Helper()
	qs := readRepoFile(t, "docs/QUICKSTART.md")
	const marker = "<!-- T-78: standard dogfood checks block -->"
	i := strings.Index(qs, marker)
	if i < 0 {
		t.Fatalf("docs/QUICKSTART.md has no %q marker", marker)
	}
	rest := qs[i+len(marker):]
	m := regexp.MustCompile("(?s)\\A\\s*```checks\\n(.*?)\\n```").FindStringSubmatch(rest)
	if m == nil {
		t.Fatalf("docs/QUICKSTART.md: no ```checks fenced block right after the T-78 marker")
	}
	var lines []string
	for _, l := range strings.Split(m[1], "\n") {
		if strings.TrimSpace(l) != "" {
			lines = append(lines, l)
		}
	}
	return lines
}

func TestCanonicalChecksBlockDeclaresTheLintChecks(t *testing.T) {
	lines := canonicalChecks(t)
	want := []string{
		"golangci-lint run ./...",
		"cd runner && golangci-lint run ./...",
	}
	for _, w := range want {
		found := false
		for _, l := range lines {
			if l == w {
				found = true
			}
		}
		if !found {
			t.Errorf("canonical checks block has no %q line; got %q", w, lines)
		}
	}
	if guardLine(t, lines) == "" {
		t.Errorf("canonical checks block has no version-guard line (golangci-lint version --json vs the Makefile pin)")
	}
	for _, l := range lines {
		if strings.Contains(l, "make lint") {
			t.Errorf("canonical checks block runs `make lint` (%q): it writes LOCALBIN under the read-only /verify and needs docker + shellcheck", l)
		}
	}
}

func guardLine(t *testing.T, lines []string) string {
	t.Helper()
	for _, l := range lines {
		if strings.Contains(l, "golangci-lint version --json") && strings.Contains(l, "GOLANGCI_LINT_VERSION") {
			return l
		}
	}
	return ""
}

// runGuard executes the REAL version-guard line from docs/QUICKSTART.md, as the
// verify check container would (sh -c '<line>', cwd = the worktree), with a
// stub golangci-lint on PATH that prints a captured `version --json` output.
func runGuard(t *testing.T, makefile, versionJSON string) (string, error) {
	t.Helper()
	line := guardLine(t, canonicalChecks(t))
	if line == "" {
		t.Fatalf("no version-guard line in the canonical checks block")
	}
	work := t.TempDir()
	if err := os.WriteFile(filepath.Join(work, "Makefile"), []byte(makefile), 0o644); err != nil {
		t.Fatal(err)
	}
	stubDir := t.TempDir()
	stub := "#!/bin/sh\n[ \"$1 $2\" = 'version --json' ] || { echo \"stub: unexpected args $*\" >&2; exit 64; }\ncat '" +
		filepath.Join(stubDir, "version.json") + "'\n"
	if err := os.WriteFile(filepath.Join(stubDir, "golangci-lint"), []byte(stub), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stubDir, "version.json"), []byte(versionJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command("/bin/sh", "-c", line)
	cmd.Dir = work
	cmd.Env = []string{"PATH=" + stubDir + ":/usr/bin:/bin"}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

func testdata(t *testing.T, name string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// AC4 run side: the guard passes only for the custom (plugin) build of exactly
// the worktree Makefile's pin. The version outputs are real captures
// (testdata/, byte for byte from `golangci-lint version --json`, R49 I220).
func TestVersionGuardAgainstTheWorktreeMakefile(t *testing.T) {
	realMakefile := readRepoFile(t, "Makefile")
	pin := regexp.MustCompile(`(?m)^GOLANGCI_LINT_VERSION \?= (v\S+)$`).FindStringSubmatch(realMakefile)
	if pin == nil || pin[1] != "v2.16.0" {
		t.Fatalf("Makefile GOLANGCI_LINT_VERSION = %v; the testdata captures are v2.16.0 — recapture them on a bump", pin)
	}
	cases := []struct {
		name     string
		makefile string
		version  string
		pass     bool
	}{
		// Positive control: the real Makefile + the real custom v2.16.0 build.
		{"custom build at the pin", realMakefile, "version-custom-v2.16.0.json", true},
		// The image is stale against a bumped pin (bump-without-rebuild).
		{"custom build behind the pin", realMakefile, "version-custom-v2.13.1.json", false},
		// The plain (no-plugin) binary at the right version is not the T-66 artifact.
		{"plain build at the pin", realMakefile, "version-plain-v2.16.0.json", false},
		{"plain build behind the pin", realMakefile, "version-plain-v2.13.1.json", false},
		// A worktree whose Makefile has no pin must not pass on an empty compare.
		{"no pin in the Makefile", "all:\n\ttrue\n", "version-custom-v2.16.0.json", false},
		{"empty version output", realMakefile, "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var v string
			if tc.version != "" {
				v = testdata(t, tc.version)
			}
			out, err := runGuard(t, tc.makefile, v)
			if tc.pass && err != nil {
				t.Errorf("guard failed, want pass: %v\n%s", err, out)
			}
			if !tc.pass && err == nil {
				t.Errorf("guard passed, want fail\n%s", out)
			}
		})
	}
}

// installWrapper copies the REAL wrapper with only its path constants
// substituted (AGENTS.md: execution test of an embedded script).
func installWrapper(t *testing.T, warm, real string) string {
	t.Helper()
	src := readRepoFile(t, "images/verify-go/golangci-lint")
	for _, c := range []string{"WARM=/opt/coxswain/warm", "REAL=/opt/coxswain/bin/golangci-lint"} {
		if strings.Count(src, c) != 1 {
			t.Fatalf("wrapper: want exactly one %q line", c)
		}
	}
	src = strings.Replace(src, "WARM=/opt/coxswain/warm", "WARM="+warm, 1)
	src = strings.Replace(src, "REAL=/opt/coxswain/bin/golangci-lint", "REAL="+real, 1)
	p := filepath.Join(t.TempDir(), "golangci-lint")
	if err := os.WriteFile(p, []byte(src), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeFile(t *testing.T, p, s string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(s), mode); err != nil {
		t.Fatal(err)
	}
}

// The wrapper seeds the (empty, per-check, writable) GOCACHE and golangci-lint
// cache from the image's warm copies before `run`, then execs the real binary
// with the same args and propagates its exit code — a finding (exit 1) must
// fail the check.
func TestWrapperSeedsCachesAndPropagatesTheExitCode(t *testing.T) {
	warm := t.TempDir()
	writeFile(t, filepath.Join(warm, "gocache", "ab", "ab12-a"), "build-cache-entry", 0o444)
	writeFile(t, filepath.Join(warm, "golangci-lint", "fa", "fa34"), "lint-cache-entry", 0o444)
	realDir := t.TempDir()
	real := filepath.Join(realDir, "real-golangci-lint")
	// The real-binary stub records its args and what it saw in the caches.
	writeFile(t, real, "#!/bin/sh\necho \"args: $*\"\ncat \"$GOCACHE/ab/ab12-a\"; echo\ncat \"$GOLANGCI_LINT_CACHE/fa/fa34\"; echo\n"+
		"touch \"$GOCACHE/ab/ab12-a\" && echo gocache-entry-writable\nexit \"${STUB_RC:-0}\"\n", 0o755)
	wrapper := installWrapper(t, warm, real)

	for _, rc := range []string{"0", "1"} {
		t.Run("rc="+rc, func(t *testing.T) {
			tmp := t.TempDir()
			cmd := exec.Command("/bin/sh", wrapper, "run", "./...")
			cmd.Env = []string{
				"PATH=/usr/bin:/bin", "HOME=" + tmp,
				"GOCACHE=" + filepath.Join(tmp, "gocache"),
				"GOLANGCI_LINT_CACHE=" + filepath.Join(tmp, "lintcache"),
				"STUB_RC=" + rc,
			}
			out, err := cmd.CombinedOutput()
			s := string(out)
			for _, w := range []string{"args: run ./...", "build-cache-entry", "lint-cache-entry", "gocache-entry-writable"} {
				if !strings.Contains(s, w) {
					t.Errorf("output lacks %q:\n%s", w, s)
				}
			}
			code := 0
			if ee, ok := err.(*exec.ExitError); ok {
				code = ee.ExitCode()
			} else if err != nil {
				t.Fatalf("run wrapper: %v", err)
			}
			if want := map[string]int{"0": 0, "1": 1}[rc]; code != want {
				t.Errorf("exit code %d, want %d (the real binary's)\n%s", code, want, s)
			}
		})
	}
}

// `version` (the guard) and other subcommands go straight to the real binary
// without copying the caches; with no warm copy at all, `run` still works.
func TestWrapperPassesThroughWithoutSeeding(t *testing.T) {
	realDir := t.TempDir()
	real := filepath.Join(realDir, "real-golangci-lint")
	writeFile(t, real, "#!/bin/sh\necho \"args: $*\"\nls -A \"$GOCACHE\" 2>/dev/null | wc -l | tr -d ' '\n", 0o755)

	t.Run("version does not seed", func(t *testing.T) {
		warm := t.TempDir()
		writeFile(t, filepath.Join(warm, "gocache", "ab", "x"), "e", 0o444)
		tmp := t.TempDir()
		cmd := exec.Command("/bin/sh", installWrapper(t, warm, real), "version", "--json")
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + tmp, "GOCACHE=" + filepath.Join(tmp, "gocache")}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if got := strings.TrimSpace(string(out)); got != "args: version --json\n0" {
			t.Errorf("got %q, want the args passed through and an unseeded GOCACHE", got)
		}
	})
	t.Run("run with no warm copy", func(t *testing.T) {
		tmp := t.TempDir()
		cmd := exec.Command("/bin/sh", installWrapper(t, filepath.Join(tmp, "absent"), real), "run")
		cmd.Env = []string{"PATH=/usr/bin:/bin", "HOME=" + tmp, "GOCACHE=" + filepath.Join(tmp, "gocache")}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v\n%s", err, out)
		}
		if !strings.HasPrefix(string(out), "args: run\n") {
			t.Errorf("got %q, want the real binary run with `run`", out)
		}
	})
}

// `make docker-build-verify-go` builds this image from the repo root with
// BuildKit (the image's own Dockerfile.dockerignore needs it).
func TestMakefileBuildsTheVerifyGoImage(t *testing.T) {
	mk := readRepoFile(t, "Makefile")
	m := regexp.MustCompile(`(?ms)^docker-build-verify-go:[^\n]*\n((?:\t[^\n]*\n)+)`).FindStringSubmatch(mk)
	if m == nil {
		t.Fatalf("Makefile has no docker-build-verify-go target")
	}
	recipe := m[1]
	for _, w := range []string{"DOCKER_BUILDKIT=1", "-f Dockerfile.verify", "$(VERIFY_GO_IMG)"} {
		if !strings.Contains(recipe, w) {
			t.Errorf("docker-build-verify-go recipe lacks %q:\n%s", w, recipe)
		}
	}
	if !regexp.MustCompile(`(?m)^VERIFY_GO_IMG \?= \S+`).MatchString(mk) {
		t.Errorf("Makefile has no overridable VERIFY_GO_IMG ?= default")
	}
}

// The build stage lints the tree it baked once with the baked linter (a
// build-time smoke test, architect 00ad096b4d): a broken linter, a cache
// mismatch or a finding fails the IMAGE BUILD, not the first verify pod. So
// each smoke `golangci-lint run` step must gate: no `|| true`, no `; echo`
// swallowing its exit code.
func TestDockerfileSmokeLintGatesTheBuild(t *testing.T) {
	df := readRepoFile(t, verifyDockerfile)
	// Join continuation lines so a RUN step is one logical line.
	logical := strings.ReplaceAll(df, "\\\n", " ")
	var smoke []string
	for _, l := range strings.Split(logical, "\n") {
		if strings.HasPrefix(l, "RUN ") && strings.Contains(l, "golangci-lint run") {
			smoke = append(smoke, l)
		}
	}
	if len(smoke) == 0 {
		t.Fatalf("%s has no RUN step running `golangci-lint run` (the build-time smoke test)", verifyDockerfile)
	}
	var root, runner bool
	for _, l := range smoke {
		if regexp.MustCompile(`\|\|\s*(true|:)|;`).MatchString(l) {
			t.Errorf("smoke lint step swallows the linter's exit code (`|| true` or `;`): %s", l)
		}
		if strings.Contains(l, "cd runner") {
			runner = true
		} else {
			root = true
		}
	}
	if !root || !runner {
		t.Errorf("smoke lint must cover both CI scopes (root and runner/, Makefile:211-212): root=%v runner=%v", root, runner)
	}
}

// Every module plugin in .custom-gcl.yml carries an explicit version (AC4,
// architect c4072879a9): `version: latest` resolves at build time, so the
// custom linter's bytes would drift with no change in the tree.
func TestCustomGCLPluginsArePinned(t *testing.T) {
	var cfg struct {
		Version string `yaml:"version"`
		Plugins []struct {
			Module  string `yaml:"module"`
			Version string `yaml:"version"`
			Path    string `yaml:"path"`
		} `yaml:"plugins"`
	}
	if err := yaml.Unmarshal([]byte(readRepoFile(t, ".custom-gcl.yml")), &cfg); err != nil {
		t.Fatalf("parse .custom-gcl.yml: %v", err)
	}
	if len(cfg.Plugins) == 0 {
		t.Fatalf(".custom-gcl.yml lists no plugins")
	}
	semver := regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+$`)
	for _, p := range cfg.Plugins {
		if p.Path != "" {
			continue // a local plugin is pinned by the tree itself
		}
		if !semver.MatchString(p.Version) {
			t.Errorf(".custom-gcl.yml plugin %s version %q: want an explicit vX.Y.Z (never latest/empty)", p.Module, p.Version)
		}
	}
	// The custom build's golangci-lint version is the Makefile pin.
	mk := regexp.MustCompile(`(?m)^GOLANGCI_LINT_VERSION \?= (\S+)`).FindStringSubmatch(readRepoFile(t, "Makefile"))
	if mk == nil || cfg.Version != mk[1] {
		t.Errorf(".custom-gcl.yml version %q != Makefile GOLANGCI_LINT_VERSION %v", cfg.Version, mk)
	}
}
