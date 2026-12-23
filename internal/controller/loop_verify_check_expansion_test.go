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

	corev1 "k8s.io/api/core/v1"
)

// kubeletExpand follows the documented rules for a container's command: "$$"
// becomes "$", "$(NAME)" becomes the value of a known env var, and anything
// else stays as it is.
func kubeletExpand(s string, env map[string]string) string {
	var out strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] != '$' || i+1 == len(s) {
			out.WriteByte(s[i])
			continue
		}
		switch s[i+1] {
		case '$':
			out.WriteByte('$')
			i++
		case '(':
			end := strings.IndexByte(s[i:], ')')
			if end < 0 {
				out.WriteByte('$')
				continue
			}
			ref := s[i : i+end+1]
			if v, ok := env[ref[2:len(ref)-1]]; ok {
				ref = v
			}
			out.WriteString(ref)
			i += end
		default:
			out.WriteByte('$')
		}
	}
	return out.String()
}

// TestCheckRunsAsWrittenAfterKubeletExpansion runs the real command of a
// check-<i> container after the kubelet's rewriting and compares what the check
// prints with what the same command prints when a shell runs it directly.
func TestCheckRunsAsWrittenAfterKubeletExpansion(t *testing.T) {
	env := map[string]string{"HOME": "/from-the-pod-spec"}

	// The positive control for kubeletExpand itself.
	got := kubeletExpand("$$ $(HOME) $(OTHER) $x $(open", env)
	if want := "$ /from-the-pod-spec $(OTHER) $x $(open"; got != want {
		t.Fatalf("kubeletExpand gives %q, want %q", got, want)
	}

	for name, check := range map[string]string{
		"double dollar":               `echo 'a$$b'`,
		"env var reference":           `echo '$(HOME)'`,
		"four dollars":                `echo '$$$$'`,
		"shell variable":              `x=1; echo "$x ${x}"`,
		"command substitution":        `echo "$(echo hi)"`,
		"dollars in a substitution":   `echo "$(echo '$$')"`,
		"trailing regular expression": `printf 'ab\n' | grep -c 'b$'`,
	} {
		t.Run(name, func(t *testing.T) {
			want, err := exec.Command(verifySh, "-c", check).CombinedOutput()
			if err != nil {
				t.Fatalf("the check itself fails: %v: %s", err, want)
			}

			spec := corev1.PodSpec{
				InitContainers: []corev1.Container{{Name: "check-0"}},
				Containers:     []corev1.Container{{Name: "done"}},
			}
			setCheckCommands(&spec, []string{check})
			argv := make([]string, 0, 3)
			logPath := filepath.Join(t.TempDir(), "termination.log")
			for _, a := range spec.InitContainers[0].Command {
				a = strings.ReplaceAll(a, verifyTerminationLogPath, logPath)
				argv = append(argv, kubeletExpand(a, env))
			}
			if out, err := exec.Command(argv[0], argv[1:]...).CombinedOutput(); err != nil {
				t.Fatalf("the container command fails: %v: %s", err, out)
			}
			got, err := os.ReadFile(logPath)
			if err != nil {
				t.Fatal(err)
			}
			if string(got) != string(want) {
				t.Fatalf("the check printed %q, want %q", got, want)
			}
		})
	}
}
