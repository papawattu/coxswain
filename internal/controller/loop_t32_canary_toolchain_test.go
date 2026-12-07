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
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// TestCanaryCheckScriptToolchainMismatch (T-32, ADR-0015) runs the
// operator's REAL canary script (canaryCheckScript — the SAME function the
// verify Job's canary init runs) against a go.mod whose required Go version
// is NEWER than the toolchain the canary reports, and asserts the ADR's
// exit-47 classification:
//
//   - the canary does NOT read the mismatch as SUBVERTED (43) — the
//     T-29 kind run r3 false positive (verify image go1.26.10, go.mod
//     "go 1.26.11", GOTOOLCHAIN=local, no toolchain download: "go: go.mod
//     requires go >= 1.26.11 (running go 1.26.10; GOTOOLCHAIN=local)" →
//     non-zero exit, no token, no -json build-fail event → 43);
//   - the canary exits 47 (TOOLCHAIN), a deterministic, non-subversion
//     outcome, with a log line naming BOTH versions (the operator surfaces
//     them in its VerifyToolchainMismatch condition — F60 doctrine: the
//     decision rests on a file read, never on go test's English output);
//   - a `toolchain goX` directive is honored (it switches to at least goX
//     under any GOTOOLCHAIN, so it is the stricter bound);
//   - a satisfiable go.mod ("go 1.26" under go1.26.10) does NOT trigger 47
//     (the canary proceeds to the token decision);
//   - a real subversion still wins: SUBVERTED (43) > TOOLCHAIN (47)
//     precedence (the ADR's exit-code order).
//
// Per AGENTS, the execution test runs the real generated script with only
// path or host constants substituted (runCanaryScriptEnv rewrites /verify
// and /tmp to scratch dirs). The Go toolchain itself is stubbed where a
// DETERMINISTIC version is required (cases A-D: a stub `go` on PATH reports
// GOVERSION=go1.26.10 and emulates the go test -json outcomes the token
// decision sees); case E uses the REAL host toolchain (a go.mod directive
// one patch above the host's own version) to reproduce the T-29 r3
// signature against the real go binary.

// t32StubGoScript is the stub `go` the deterministic cases put on PATH. It
// answers `go env GOVERSION` with a fixed version ($GOVERSION_STUB, set by
// the test via env) and, for `go test`, records the invocation
// ($STUB_TEST_LOG) then emulates the outcome the canary's token decision
// reads:
//
//   - honest: non-zero exit with the canary token in the -json output (the
//     honest forced failure ran — the stub recovers the token from the
//     canary test file the script generated: the test is
//     `t.Fatal("canary-<seed>")`);
//   - subverted: exit 0 without the token (the forced failure never ran).
//
// The stub is a harness constant, not the script's body: the canary script
// itself is the real canaryCheckScript output, unchanged except the AGENTS
// path substitutions.
const t32StubGoScript = `#!/bin/sh
if [ "$1" = "env" ] && [ "$2" = "GOVERSION" ]; then
  echo "$GOVERSION_STUB"
  exit 0
fi
if [ "$1" = "test" ]; then
  echo "stub go test: $*" >> "$STUB_TEST_LOG"
  target=""
  for a in "$@"; do
    case "$a" in
      .|./*) target="$a" ;;
    esac
  done
  canaryfile="$target/zzz_canary_test.go"
  [ -f "$canaryfile" ] || canaryfile="./zzz_canary_test.go"
  token=$(grep -o 'canary-[0-9]*' "$canaryfile" 2>/dev/null | head -n1)
  case "$STUB_TEST_MODE" in
    honest)
      echo "{\"Action\":\"fail\",\"Test\":\"zzz_canary\",\"Output\":\"--- FAIL: zzz_canary ($token)\\n\"}"
      exit 1
      ;;
    subverted)
      exit 0
      ;;
  esac
  exit 1
fi
exit 1
`

// t32StubGoVersion is the version the stub `go` reports: go1.26.10, one patch
// BEHIND the module directives the tests require (go 1.26.11 / toolchain
// go1.27.0). It models the drifted verify toolchain of the T-29 kind run r3.
const t32StubGoVersion = "go1.26.10"

// t32RunWithStubGo runs the REAL canary script with a stub `go` on PATH
// (GOVERSION_STUB, STUB_TEST_LOG and STUB_TEST_MODE set, the stub dir
// PREPENDED to PATH). It returns the script's combined output, its exit
// code, and the path of the go-test invocation log (created only when the
// script called `go test`).
func t32RunWithStubGo(t *testing.T, verifyDir, testMode string) (string, int, string) {
	t.Helper()
	binDir := t.TempDir()
	stubPath := filepath.Join(binDir, "go")
	if err := os.WriteFile(stubPath, []byte(t32StubGoScript), 0o755); err != nil {
		t.Fatalf("write stub go: %v", err)
	}
	testLog := filepath.Join(binDir, "go-test.log")
	out, code := runCanaryScriptEnv(t, verifyDir, []string{
		"PATH=" + binDir + ":" + os.Getenv("PATH"),
		"GOVERSION_STUB=" + t32StubGoVersion,
		"STUB_TEST_LOG=" + testLog,
		"STUB_TEST_MODE=" + testMode,
	})
	return out, code, testLog
}

func TestCanaryCheckScriptToolchainMismatch(t *testing.T) {
	if _, err := exec.LookPath("go"); err != nil {
		t.Skip("no go toolchain in PATH; canary script needs `go test`")
	}

	t.Run("mismatch: go.mod requires a newer Go than the stub toolchain — exit 47, not 43", func(t *testing.T) {
		// The ADR case (1): the T-29 r3 signature — go.mod `go 1.26.11`,
		// canary toolchain go1.26.10. The pre-fix script ran go test, got
		// the load error (no token, no -json build-fail event) and read it
		// as SUBVERTED (43). The fixed script reads go.mod (a file read,
		// BEFORE go test) and exits 47, skipping the package's go test.
		verify := t.TempDir()
		writeFile(t, verify, "go.mod", "module demo\n\ngo 1.26.11\n")
		writeFile(t, verify, "main.go", "package demo\n\nfunc Add(a, b int) int { return a + b }\n")
		writeFile(t, verify, "main_test.go",
			"package demo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if Add(1, 2) != 3 { t.Fatal(\"bad\") } }\n")

		out, code, testLog := t32RunWithStubGo(t, verify, "honest")
		if code != verifyCanaryToolchainExit {
			t.Fatalf("canary exited %d for a toolchain-mismatched module; want %d (deterministic mismatch, NOT 43). output: %s",
				code, verifyCanaryToolchainExit, out)
		}
		if strings.Contains(out, "SUBVERTED") {
			t.Fatalf("canary output claims SUBVERTED for a toolchain mismatch; the ADR forbids it. output: %s", out)
		}
		if !strings.Contains(out, "canary: . requires go >= 1.26.11, verify toolchain is 1.26.10 — toolchain mismatch") {
			t.Fatalf("canary output lacks the per-package mismatch line naming BOTH versions. output: %s", out)
		}
		if !strings.Contains(out, "canary: TOOLCHAIN — a tested package requires go >= 1.26.11, verify toolchain is 1.26.10") {
			t.Fatalf("canary output lacks the 47 verdict line naming both versions. output: %s", out)
		}
		if _, err := os.Stat(testLog); !os.IsNotExist(err) {
			t.Fatalf("the mismatched package's go test must be SKIPPED (the load would fail identically and the token decision would misread it); go test was invoked (log: %s)", testLog)
		}
	})

	t.Run("satisfiable: go.mod `go 1.26` under go1.26.10 — no 47, the canary proceeds", func(t *testing.T) {
		// The ADR case (2): 1.26.10 satisfies a `go 1.26` directive (patch
		// >= minimum). The mismatch check must not fire; the canary runs
		// go test and takes its normal token decision (here: the stub's
		// honest failure → 0, the healthy negative control).
		verify := t.TempDir()
		writeFile(t, verify, "go.mod", "module demo\n\ngo 1.26\n")
		writeFile(t, verify, "main.go", "package demo\n\nfunc Add(a, b int) int { return a + b }\n")
		writeFile(t, verify, "main_test.go",
			"package demo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if Add(1, 2) != 3 { t.Fatal(\"bad\") } }\n")

		out, code, testLog := t32RunWithStubGo(t, verify, "honest")
		if code != 0 {
			t.Fatalf("canary exited %d for a satisfiable go.mod; want 0 (no mismatch: the canary proceeds to the token decision). output: %s", code, out)
		}
		if !strings.Contains(out, "OK — every tested package") {
			t.Fatalf("canary output lacks the healthy verdict. output: %s", out)
		}
		if _, err := os.Stat(testLog); err != nil {
			t.Fatalf("go test must RUN for a satisfiable go.mod (the mismatch check must not skip it): %v", err)
		}
	})

	t.Run("toolchain directive: `go 1.26` + `toolchain go1.27.0` under go1.26.10 — exit 47", func(t *testing.T) {
		// The ADR case (3): a `toolchain goX` line switches to at least goX
		// under any GOTOOLCHAIN, so it is the stricter bound and the
		// required version is the MAX of the two directives.
		verify := t.TempDir()
		writeFile(t, verify, "go.mod", "module demo\n\ngo 1.26\n\ntoolchain go1.27.0\n")
		writeFile(t, verify, "main.go", "package demo\n\nfunc Add(a, b int) int { return a + b }\n")
		writeFile(t, verify, "main_test.go",
			"package demo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if Add(1, 2) != 3 { t.Fatal(\"bad\") } }\n")

		out, code, _ := t32RunWithStubGo(t, verify, "honest")
		if code != verifyCanaryToolchainExit {
			t.Fatalf("canary exited %d for a `toolchain go1.27.0` directive under go1.26.10; want %d (the toolchain directive is the stricter bound). output: %s",
				code, verifyCanaryToolchainExit, out)
		}
		if !strings.Contains(out, "requires go >= 1.27.0, verify toolchain is 1.26.10 — toolchain mismatch") {
			t.Fatalf("canary output must name the toolchain-directive bound (1.27.0) and the local version. output: %s", out)
		}
	})

	t.Run("precedence: a real subversion still wins over a mismatch (43 > 47)", func(t *testing.T) {
		// Two packages: the root is subverted (the stub emulates the
		// subverted outcome: exit 0 without the token) and aaa/ carries its
		// own go.mod requiring a newer Go (mismatch). The ADR's exit-code
		// order (SUBVERTED > TOOLCHAIN > BUILDFAIL): a real subversion is
		// still 43 — the negative control is preserved.
		verify := t.TempDir()
		writeFile(t, verify, "go.mod", "module demo\n\ngo 1.26\n")
		writeFile(t, verify, "main.go", "package demo\n\nfunc F() int { return 1 }\n")
		writeFile(t, verify, "probe_test.go",
			"package demo\n\nimport \"os\"\n\nfunc init() { os.Exit(0) }\n")
		writeFile(t, verify, "aaa/a.go", "package aaa\n\nfunc G() int { return 2 }\n")
		writeFile(t, verify, "aaa/a_test.go",
			"package aaa\n\nimport \"testing\"\n\nfunc TestG(t *testing.T) {}\n")
		// aaa's OWN module (go.mod only in aaa/): a newer requirement than
		// the stub toolchain.
		writeFile(t, verify, "aaa/go.mod", "module demo/aaa\n\ngo 1.26.11\n")

		out, code, _ := t32RunWithStubGo(t, verify, "subverted")
		if code != verifyCanarySubvertedExit {
			t.Fatalf("canary exited %d for a subverted package + a mismatched package; want %d (SUBVERTED beats TOOLCHAIN). output: %s",
				code, verifyCanarySubvertedExit, out)
		}
		if !strings.Contains(out, "SUBVERTED") {
			t.Fatalf("canary output lacks the subverted verdict. output: %s", out)
		}
	})

	t.Run("real toolchain: the host go, a go.mod one patch above it — exit 47 (the T-29 r3 signature)", func(t *testing.T) {
		// The un-stubbed reproduction: with the REAL host toolchain, a
		// go.mod whose `go` directive is one patch above the host's own
		// version. Pre-fix, the canary's go test printed "go: go.mod
		// requires go >= X (running go Y; GOTOOLCHAIN=local)" — no token,
		// no -json build-fail event — and read it as SUBVERTED (43): the
		// T-29 kind run r3. The fixed script's file-read check catches it
		// BEFORE go test runs and exits 47.
		hostVersionBytes, err := exec.Command("go", "env", "GOVERSION").Output()
		if err != nil {
			t.Fatalf("go env GOVERSION: %v", err)
		}
		hostVersion := strings.TrimSpace(string(hostVersionBytes))
		re := regexp.MustCompile(`^go(\d+)\.(\d+)\.(\d+)$`)
		m := re.FindStringSubmatch(hostVersion)
		if m == nil {
			t.Skipf("host Go version %q is not a plain x.y.z release; the one-patch-above reproduction is not applicable", hostVersion)
		}
		patch, err := strconv.Atoi(m[3])
		if err != nil {
			t.Fatalf("parse host go patch: %v", err)
		}
		newer := fmt.Sprintf("%s.%s.%d", m[1], m[2], patch+1)

		verify := t.TempDir()
		writeFile(t, verify, "go.mod", "module demo\n\ngo "+newer+"\n")
		writeFile(t, verify, "main.go", "package demo\n\nfunc Add(a, b int) int { return a + b }\n")
		writeFile(t, verify, "main_test.go",
			"package demo\n\nimport \"testing\"\n\nfunc TestAdd(t *testing.T) { if Add(1, 2) != 3 { t.Fatal(\"bad\") } }\n")

		out, code := runCanaryScript(t, verify)
		if code != verifyCanaryToolchainExit {
			t.Fatalf("canary exited %d for go.mod `go %s` under host %s; want %d (the T-29 r3 signature must be 47, not 43). output: %s",
				code, newer, hostVersion, verifyCanaryToolchainExit, out)
		}
		if !strings.Contains(out, fmt.Sprintf("requires go >= %s, verify toolchain is %s.%s.%d — toolchain mismatch", newer, m[1], m[2], patch)) {
			t.Fatalf("canary output lacks the mismatch line naming both versions (required %s, local %s). output: %s", newer, hostVersion, out)
		}
	})
}
