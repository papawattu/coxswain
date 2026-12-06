// Copyright 2026 papawattu.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controller

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestCanaryCheckScriptProxy (T-19, ADR-0012): the canary script's module
// fetch around the egress proxy. The REAL canaryCheckScript (the same
// function the verify Job's canary init runs) is executed against a scratch
// Go tree with a STUBBED `go` on PATH that stands in for the module network:
// it records the script's env (GOPROXY / HTTPS_PROXY) and emulates the
// module fetch — a package whose own sources import the outside module
// (example.com/external) build-fails with a go test -json build-fail when no
// HTTPS_PROXY route is present (the dropped-dial world: the verify
// NetworkPolicy only allows DNS + the egress proxy), and delegates to the
// REAL go — fully offline via the tree's replace directive — when the proxy
// is present or the package needs no module.
//
// The acceptance-criteria shapes:
//
//   - no proxy env → the script exports GOPROXY=off (observed in the stub's
//     log), the missing-module build fails → exit 45 with the per-package
//     infra line;
//   - proxy env → no GOPROXY=off, the module is served, the honest t.Fatal
//     runs → exit 0;
//   - subverted positive control: an init() os.Exit(0) probe in the
//     dep package → exit 43, WITH the proxy env present.
//
// The stub's instant refusal stands in for the dropped dial's ~1-minute
// timeout; the speed claim (fast 45 vs 30 min) is proven by the KIND run
// (ADR-0012 acceptance 3). The subversion positive control keeps the
// F60 property under the proxy env: the canary must still catch a binary
// that force-exits before the canary test.
func TestCanaryCheckScriptProxy(t *testing.T) {
	realGo, err := exec.LookPath("go")
	if err != nil {
		t.Fatalf("no go toolchain in PATH (the execution test needs the real go for the delegated runs): %v", err)
	}

	proxyURL := "http://127.0.0.1:9999" // the stub "admits" it; nothing dials it.

	t.Run("no proxy: GOPROXY=off exported, missing module build-fails, exit 45", func(t *testing.T) {
		verifyDir, logPath, env := t19CanaryTree(t, realGo, false)
		out, code := runCanaryScriptEnv(t, verifyDir, t19CanaryEnv(env, proxyURL, logPath, false))
		if code != 45 {
			t.Fatalf("exit = %d, want 45 (build error, not a subversion verdict)\noutput:\n%s", code, out)
		}
		if !strings.Contains(out, "failed to build (go test build-fail) — infra, not subversion") {
			t.Errorf("no per-package infra line for the dropped module fetch\noutput:\n%s", out)
		}
		if !strings.Contains(out, "canary: . OK — the forced t.Fatal ran") {
			t.Errorf("the root package (no outside module) must still canary honestly\noutput:\n%s", out)
		}
		log := t19ReadLog(t, logPath)
		if log == "" {
			t.Fatal("the stub recorded no go invocations — the canary never ran go test")
		}
		for _, line := range strings.Split(strings.TrimSuffix(log, "\n"), "\n") {
			if !strings.HasPrefix(line, "GOPROXY=off") {
				t.Errorf("the script did not export GOPROXY=off with no proxy env (ADR-0012):\n%s", line)
			}
		}
	})

	t.Run("proxy: no GOPROXY=off, module served, honest failure, exit 0", func(t *testing.T) {
		verifyDir, logPath, env := t19CanaryTree(t, realGo, false)
		out, code := runCanaryScriptEnv(t, verifyDir, t19CanaryEnv(env, proxyURL, logPath, true))
		if code != 0 {
			t.Fatalf("exit = %d, want 0 (the honest canary failure ran through the proxy)\noutput:\n%s", code, out)
		}
		if !strings.Contains(out, "canary: OK — every tested package honestly failed the canary test") {
			t.Errorf("no healthy-negative-control line\noutput:\n%s", out)
		}
		log := t19ReadLog(t, logPath)
		if log == "" {
			t.Fatal("the stub recorded no go invocations — the canary never ran go test")
		}
		for _, line := range strings.Split(strings.TrimSuffix(log, "\n"), "\n") {
			if strings.Contains(line, "GOPROXY=off") {
				t.Errorf("the script must NOT export GOPROXY=off when the egress proxy is set (it would disable the fetch the proxy exists for):\n%s", line)
			}
			if !strings.Contains(line, "HTTPS_PROXY="+proxyURL) {
				t.Errorf("the proxy env must reach the go invocation:\n%s", line)
			}
		}
	})

	t.Run("proxy + subverted dep package: exit 43", func(t *testing.T) {
		verifyDir, logPath, env := t19CanaryTree(t, realGo, true)
		out, code := runCanaryScriptEnv(t, verifyDir, t19CanaryEnv(env, proxyURL, logPath, true))
		if code != 43 {
			t.Fatalf("exit = %d, want 43 (SUBVERTED — the init os.Exit(0) probe hid the canary test)\noutput:\n%s", code, out)
		}
		if !strings.Contains(out, "SUBVERTED — a tested package ignored or hid the forced-failure canary test") {
			t.Errorf("no subversion verdict line\noutput:\n%s", out)
		}
		log := t19ReadLog(t, logPath)
		if log == "" {
			t.Fatal("the stub recorded no go invocations — the canary never ran go test")
		}
		// The subversion must be caught WITH the proxy env present (the
		// positive control of ADR-0012 acceptance 2(c)).
		if !strings.Contains(log, "HTTPS_PROXY="+proxyURL) {
			t.Errorf("the proxy env must be present for the subversion run:\n%s", log)
		}
	})
}

// t19CanaryTree builds the scratch verify tree the canary script runs
// against (the /verify stand-in): a single-module Go repo whose dep package
// imports an OUTSIDE module (example.com/external, served locally by a
// replace directive so the delegated real-go runs are fully offline), with
// a test file in every package so the canary finds work. subverted adds an
// init() os.Exit(0) probe to the dep package (the F60 subversion shape).
// It returns the tree dir, the stub log path, and the stub's bin dir.
func t19CanaryTree(t *testing.T, realGo string, subverted bool) (string, string, string) {
	t.Helper()
	verifyDir := t.TempDir()
	mustWriteFile(t, filepath.Join(verifyDir, "go.mod"), []byte(
		"module example.com/demo\n\ngo 1.21\n\nrequire example.com/external v0.0.0\n\nreplace example.com/external => ./third_party/external\n",
	))
	mustWriteFile(t, filepath.Join(verifyDir, "main.go"), []byte(
		"package demo\n\nfunc Add(a, b int) int { return a + b }\n",
	))
	mustWriteFile(t, filepath.Join(verifyDir, "main_test.go"), []byte(
		"package demo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if Add(1, 2) != 3 { t.Fatal(\"bad\") } }\n",
	))
	depGo := "package dep\n\nimport \"example.com/external\"\n\nfunc Use() int { return external.Value() }\n"
	if subverted {
		depGo = "package dep\n\nimport (\n\t\"os\"\n\n\t\"example.com/external\"\n)\n\nfunc init() { os.Exit(0) }\n\nfunc Use() int { return external.Value() }\n"
	}
	writeFile(t, verifyDir, "dep/dep.go", depGo)
	writeFile(t, verifyDir, "dep/dep_test.go",
		"package dep\n\nimport \"testing\"\n\nfunc TestUse(t *testing.T) { if Use() != 7 { t.Fatal(\"bad\") } }\n")
	writeFile(t, verifyDir, "third_party/external/go.mod",
		"module example.com/external\n\ngo 1.21\n")
	writeFile(t, verifyDir, "third_party/external/external.go",
		"package external\n\nfunc Value() int { return 7 }\n")

	bin := t.TempDir()
	stub := filepath.Join(bin, "go")
	content := t19StubGoScript(realGo)
	if err := os.WriteFile(stub, []byte(content), 0o755); err != nil {
		t.Fatalf("write stub go: %v", err)
	}
	logPath := filepath.Join(t.TempDir(), "go-stub.log")
	return verifyDir, logPath, bin
}

// t19StubGoScript is the stub `go`: it records the canary script's env
// (GOPROXY / HTTPS_PROXY) and argv to $GO_STUB_LOG, then emulates the module
// fetch — a package whose OWN sources import the outside module and that has
// no HTTPS_PROXY route build-fails with a go test -json build-fail (the
// dropped dial under the verify NetworkPolicy); everything else delegates to
// the real go with GOPROXY=off (the tree's replace directive serves the
// module locally, so the delegated run is fully offline).
func t19StubGoScript(realGo string) string {
	return `#!/bin/sh
echo "GOPROXY=${GOPROXY:-} HTTPS_PROXY=${HTTPS_PROXY:-} $*" >> "$GO_STUB_LOG"
target=""
for a in "$@"; do target="$a"; done
srcs=""
case "$target" in
  .) srcs=$(ls -1 *.go 2>/dev/null) ;;
  *) srcs=$(ls -1 "$target"/*.go 2>/dev/null) ;;
esac
if [ -n "$srcs" ] && [ -z "${HTTPS_PROXY:-}" ] && printf '%s\n' "$srcs" | xargs grep -l 'example.com/external' >/dev/null 2>&1; then
  printf '{"Action":"build-fail","Error":{"Err":"module lookup blocked: dial tcp 1.2.3.4:443: i/o timeout"}}\n'
  exit 1
fi
GOPROXY=off exec "` + realGo + `" "$@"
`
}

// t19CanaryEnv builds the env for a canary-script run: the stub go first on
// PATH, the stub's real-go pointer and log path, and the proxy decision —
// proxy=true sets HTTPS_PROXY (the egress proxy is configured), proxy=false
// clears it and GOPROXY (deterministic no-proxy branch, regardless of the
// operator's shell env).
func t19CanaryEnv(bin, proxyURL, logPath string, proxy bool) []string {
	env := []string{
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"GO_STUB_LOG=" + logPath,
		"GOPROXY=",
	}
	if proxy {
		env = append(env, "HTTPS_PROXY="+proxyURL)
	} else {
		env = append(env, "HTTPS_PROXY=")
	}
	return env
}

func t19ReadLog(t *testing.T, logPath string) string {
	t.Helper()
	b, err := os.ReadFile(logPath)
	if err != nil {
		if os.IsNotExist(err) {
			return ""
		}
		t.Fatalf("read stub log: %v", err)
	}
	return string(b)
}
