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
	"go/version"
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

// pinnedVerifyImage returns the operator's default verify image from cmd/main.go.
func pinnedVerifyImage(t *testing.T) string {
	t.Helper()
	mainGo := readRepoFile(t, "cmd/main.go")
	m := regexp.MustCompile(`pinnedVerifyImage\s*=\s*"([^"]+)"\s*\+\s*"([0-9a-f]{64})"`).FindStringSubmatch(mainGo)
	if m == nil {
		t.Fatalf("cmd/main.go: pinnedVerifyImage not found in the expected \"<repo>@sha256:\" + \"<digest>\" form")
	}
	return m[1] + m[2]
}

// The image's base is the operator's default verify image (cmd/main.go
// pinnedVerifyImage, the F65 digest pin), so a dogfood Loop's go build / go
// test checks run on the same toolchain bytes with or without spec.verify.image.
func TestDockerfileBaseIsThePinnedVerifyImage(t *testing.T) {
	pinned := pinnedVerifyImage(t)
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

// The runner's base image is digest-pinned to the SAME golang digest as the
// verify image (T-118 / ADOPTION-DEFECTS T-113-D7, ADR-0015(a) lockstep made
// mechanical): the runner's Go toolchain writes the go.mod the verify checks
// load, so a floating runner base can outdate the pinned verifier on the next
// upstream Go patch release (T-113: runner go1.26.12 vs verify go1.26.11,
// `go mod init` wrote `go 1.26.12`, every check refused under
// GOTOOLCHAIN=local, 3 identical verify failures -> StallDetected). Bumping
// the pair is a release operation: change this digest and the
// pinnedVerifyImage constant together.
func TestRunnerDockerfileBaseIsThePinnedVerifyImage(t *testing.T) {
	pinned := pinnedVerifyImage(t)
	runner := readRepoFile(t, "cmd/runner/Dockerfile")
	froms := regexp.MustCompile(`(?m)^FROM\s+(.+)$`).FindAllStringSubmatch(runner, -1)
	if len(froms) == 0 {
		t.Fatalf("cmd/runner/Dockerfile has no FROM line")
	}
	for _, f := range froms {
		fields := strings.Fields(f[1])
		var img string
		for _, tok := range fields {
			if !strings.HasPrefix(tok, "-") { // skip --platform=... build args
				img = tok
				break
			}
		}
		if img == "" {
			t.Errorf("runner Dockerfile FROM line %q: no image found", f[1])
			continue
		}
		if !strings.Contains(img, "@sha256:") {
			t.Errorf("runner Dockerfile FROM %q: base image is not digest-pinned "+
				"(a floating tag drifts the runner's Go ahead of the pinned verify image; T-113-D7)", img)
			continue
		}
		if img != pinned {
			t.Errorf("runner Dockerfile base %q, want the pinned verify image %q "+
				"(ADR-0015(a) lockstep: runner and verify must carry the same Go)", img, pinned)
		}
	}
}

// goImageVersions is the Go version in each golang image digest that the verify
// image or agents/Dockerfile may pin. A digest does not say which Go it holds,
// and its tag (1.26-trixie) moves, so the version is recorded here. Read it with:
//
//	docker buildx imagetools inspect golang@sha256:<digest> --format '{{json .Image}}' | grep -o 'GOLANG_VERSION=[0-9.]*'
var goImageVersions = map[string]string{
	"32e4116251cf38ec753a68834050bf4c973d3fd6678ffc02a0d932d1bcd4b0f3": "go1.26.12",
	"cff05dd6b81c901f2e8249eb6f91c69a60451d0f12c26bfef08e476a85b32d4d": "go1.26.11", // 1.26-trixie
}

// goVersionOf returns the recorded Go version of a digest-pinned golang image.
func goVersionOf(t *testing.T, where, image string) string {
	t.Helper()
	_, digest, ok := strings.Cut(image, "@sha256:")
	if !ok {
		t.Fatalf("%s: Go image %q is not digest-pinned", where, image)
	}
	v := goImageVersions[digest]
	if !version.IsValid(v) {
		t.Fatalf("%s: no Go version recorded for %q; read it from the image and add it to goImageVersions", where, image)
	}
	return v
}

// The agent images' Go must not be newer than the pinned verify image's
// (T-132). A newer one writes a go.mod that every verify check refuses, which is
// the T-113-D7 stall. They use another golang variant (trixie), so the digests
// differ and the Go versions are compared.
func TestAgentsDockerfileGoIsNotNewerThanTheVerifyImage(t *testing.T) {
	const agents = "agents/Dockerfile"
	df := readRepoFile(t, agents)
	args := regexp.MustCompile(`(?m)^ARG GO_IMAGE=(\S+)$`).FindAllStringSubmatch(df, -1)
	if len(args) != 1 {
		t.Fatalf("%s: found %d `ARG GO_IMAGE=<image>` lines, want 1", agents, len(args))
	}
	// Any other golang reference would be a Go this test does not compare.
	for _, l := range regexp.MustCompile(`(?m)^(?:FROM|COPY|ARG)\b.*golang[:@].*$`).FindAllString(df, -1) {
		if l != args[0][0] {
			t.Errorf("%s: %q names a golang image directly; use ${GO_IMAGE}", agents, l)
		}
	}
	agentGo := goVersionOf(t, agents, args[0][1])
	verifyGo := goVersionOf(t, "cmd/main.go pinnedVerifyImage", pinnedVerifyImage(t))
	if version.Compare(agentGo, verifyGo) > 0 {
		t.Errorf("%s pins %s, newer than the verify image's %s: verify would refuse the go.mod it writes (T-113-D7)",
			agents, agentGo, verifyGo)
	}
}

// canonicalChecks returns the lines of the standard dogfood checks block in
// docs/QUICKSTART.md (the fenced ```checks block after the T-78 marker).
func canonicalChecks(t *testing.T) []string {
	t.Helper()
	qs := readRepoFile(t, "docs/QUICKSTART.md")
	const marker = "<!-- T-78: standard dogfood checks block -->"
	_, rest, ok := strings.Cut(qs, marker)
	if !ok {
		t.Fatalf("docs/QUICKSTART.md has no %q marker", marker)
	}
	m := regexp.MustCompile("(?s)\\A\\s*```checks\\n(.*?)\\n```").FindStringSubmatch(rest)
	if m == nil {
		t.Fatalf("docs/QUICKSTART.md: no ```checks fenced block right after the T-78 marker")
	}
	var lines []string
	for l := range strings.SplitSeq(m[1], "\n") {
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
			t.Errorf("canonical checks block runs `make lint` (%q): it writes LOCALBIN under "+
				"the read-only /verify and needs docker + shellcheck", l)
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
	writeFile(t, real, "#!/bin/sh\necho \"args: $*\"\n"+
		"cat \"$GOCACHE/ab/ab12-a\"; echo\ncat \"$GOLANGCI_LINT_CACHE/fa/fa34\"; echo\n"+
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
	for l := range strings.SplitSeq(logical, "\n") {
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

// T-100: the repo's own envtest suite (internal/controller BeforeSuite) needs
// the control-plane binaries. The Makefile's test target injects
// KUBEBUILDER_ASSETS, but a verify check is a bare `go test ./...` with no
// Makefile in between, and the checks run behind the Loop's egress proxy, so
// an inline `setup-envtest use` download at check time is not an option.
// The image therefore bakes the assets: (1) the asset VERSION is the
// Makefile's ENVTEST_K8S_VERSION (AC2: pinned and matching what CI / make
// test uses), (2) the setup-envtest TOOL version is the go.mod
// controller-runtime version (the same derivation as the Makefile's
// ENVTEST_VERSION), (3) the final stage exposes them via
// KUBEBUILDER_ASSETS at the versioned directory layout the suite expects
// (the Makefile's own bin/k8s/<ver>-<os>-<arch> shape; in the verify env
// suite_test.go leaves BinaryAssetsDirectory empty, so controller-runtime's
// envtest falls back to KUBEBUILDER_ASSETS).
func TestDockerfileBakesEnvtestAssets(t *testing.T) {
	df := readRepoFile(t, verifyDockerfile)
	logical := strings.ReplaceAll(df, "\\\n", " ")

	mk := regexp.MustCompile(`(?m)^ENVTEST_K8S_VERSION \?= (\S+)`).FindStringSubmatch(readRepoFile(t, "Makefile"))
	if mk == nil {
		t.Fatalf("Makefile has no ENVTEST_K8S_VERSION ?= pin")
	}
	assetVer := mk[1]

	if m := regexp.MustCompile(`(?m)^ARG ENVTEST_K8S_VERSION=(\S+)`).FindStringSubmatch(df); m == nil {
		t.Fatalf("%s has no `ARG ENVTEST_K8S_VERSION=` pin (global, before the first FROM)",
			verifyDockerfile)
	} else if m[1] != assetVer {
		t.Errorf("%s ARG ENVTEST_K8S_VERSION=%s != Makefile's %s: the asset version must be the Makefile's (AC2)",
			verifyDockerfile, m[1], assetVer)
	}

	gomod := regexp.MustCompile(`(?m)^\tsigs\.k8s\.io/controller-runtime v(\S+)`).FindStringSubmatch(
		readRepoFile(t, "go.mod"))
	if gomod == nil {
		t.Fatalf("go.mod has no sigs.k8s.io/controller-runtime require line")
	}
	wantTool := "sigs.k8s.io/controller-runtime/tools/setup-envtest@v" + gomod[1]
	if !strings.Contains(logical, wantTool) {
		t.Errorf("%s must fetch setup-envtest at the go.mod controller-runtime version (%s), the Makefile's derivation",
			verifyDockerfile, wantTool)
	}

	for _, step := range []string{
		"use ${ENVTEST_K8S_VERSION}",
		"--bin-dir /opt/coxswain/envtest",
	} {
		if !strings.Contains(logical, step) {
			t.Errorf("%s envtest bake lacks %q", verifyDockerfile, step)
		}
	}
	if !strings.Contains(df, "COPY --from=build /opt/coxswain/envtest /opt/coxswain/envtest") {
		t.Errorf("%s must COPY the baked assets into the final stage at /opt/coxswain/envtest", verifyDockerfile)
	}
	// A global ARG is in scope only in FROM instructions: each stage that
	// uses ${ENVTEST_K8S_VERSION} (the build-stage fetch, the final-stage
	// ENV) must re-declare it, or the expansion is empty and setup-envtest
	// silently falls back to its own default version. Count >= 3: global +
	// build stage + final stage.
	if n := regexp.MustCompile(`(?m)^ARG ENVTEST_K8S_VERSION`).FindAllString(df, -1); len(n) < 3 {
		t.Errorf("%s must re-declare ARG ENVTEST_K8S_VERSION in the build and final stages "+
			"(global ARGs are not in scope in RUN/ENV); found %d declaration(s)", verifyDockerfile, len(n))
	}
	// The final stage (the one the check containers run) must expose the
	// assets to envtest. setup-envtest's store layout is
	// <bin-dir>/k8s/<version>-<os>-<arch>/, so the path carries the k8s/
	// segment (the Makefile's bin/k8s/ layout). The versioned dir may be
	// the literal or the ARG expansion.
	envRe := regexp.MustCompile(`(?m)^ENV KUBEBUILDER_ASSETS=/opt/coxswain/envtest/k8s/`)
	if !envRe.MatchString(df) {
		t.Errorf("%s final stage must set ENV KUBEBUILDER_ASSETS=/opt/coxswain/envtest/k8s/...: "+
			"no Makefile in a check container", verifyDockerfile)
	}
	found := false
	for _, ver := range []string{"${ENVTEST_K8S_VERSION}", assetVer} {
		if strings.Contains(df, "/opt/coxswain/envtest/k8s/"+ver+"-linux-amd64") {
			found = true
		}
	}
	if !found {
		t.Errorf("%s KUBEBUILDER_ASSETS must point at the versioned assets dir "+
			"(/opt/coxswain/envtest/k8s/%s-linux-amd64 today or the ARG expansion)",
			verifyDockerfile, assetVer)
	}
}

// T-100: a bare `go test ./...` uses go test's 10-minute PER-PACKAGE default
// timeout, and the repo's own internal/controller envtest suite (876 specs,
// serial) needs ~22 minutes on a loaded 8-core devbox (T-91-era
// measurement) — so the suite times out even with the assets present.
// The image therefore sets the per-package budget via GOFLAGS: `go test`
// honours -timeout from GOFLAGS (verified: GOFLAGS=-timeout=100ms panics a
// fast package with "test timed out after 100ms"), while `go build` and
// `go vet` ignore it (verified: no "flag provided but not defined"), so the
// same image serves both of the eval template's checks. The operator injects
// no GOFLAGS env (grep: none), so this image ENV reaches the check process;
// the eval template's preset is `none`, which adds no env of its own. 60m:
// the suite is the repo's longest package and the check container is
// CPU-capped (default limit 2), so the budget is generous; the verify Job's
// activeDeadline remains the hard outer bound.
// TestDockerfileSetsTheGoTestTimeoutBudget pins the verify-go image's
// GOFLAGS line. -timeout=60m: bare `go test ./...` dies at go test's 10m
// per-package default (the internal/controller envtest suite needs ~22m).
// -short (T-102): the verify env is default-deny (no direct egress), and two
// cmd/egress-proxy specs (TestConnectSNIShortHello,
// TestConnectSNISNIPastByte512) dial the real upstream 151.101.0.223:443
// because the CONNECT path dials the resolved IP directly (main.go) instead
// of through the p.dialer test seam; under -short they gate on
// testing.Short() and skip in-cluster, while a plain host/CI `go test` still
// runs them. -short reaches the test binary via GOFLAGS the same way
// -timeout does, and `go build`/`go vet` ignore both.
func TestDockerfileSetsTheGoTestTimeoutBudget(t *testing.T) {
	df := readRepoFile(t, verifyDockerfile)
	if !regexp.MustCompile(`(?m)^ENV GOFLAGS="-short -timeout=60m"$`).MatchString(df) {
		t.Errorf("%s must set ENV GOFLAGS=-short -timeout=60m (-short: skip real-internet "+
			"SNI specs in the default-deny verify env; -timeout: 10m per-package default)",
			verifyDockerfile)
	}
}
