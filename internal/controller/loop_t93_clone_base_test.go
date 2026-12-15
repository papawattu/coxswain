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

// T-93 (AC1): the trusted verify clone-base init's failure reason must be
// DURABLE. The clone-base script writes the git fetch's stderr to the
// container termination message (the verify pod's /tmp/termination.log, injected
// as TERMINATION_MESSAGE_PATH), and the operator
// copies it into the (durable) VerifyInfraRetry/VerifyInfraFailed condition
// message — so an exit 128 is diagnosable AFTER the pod is deleted (the T-89
// cox-t28-step-limit case: a public-repo clone-base fetch failed, the pod was
// gone, and the operator had nothing but "reason Error, exit 128").
//
// These unit tests pin the operator side: the infra-failure message surfaces
// the clone-base termination message (clipped), is byte-identical to the
// pre-T-93 wording when there is no termination message, and does NOT leak
// another init's termination message into the clone-base clause (scoped to
// clone-base — the import-agent / fence-wait messages are unchanged).
package controller

import (
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
)

// aT93Pod builds a verify pod whose named init terminated with the given
// exit code / reason / message (the termination message is the git stderr the
// clone-base script writes to the termination message; empty = the pre-T-93 shape
// where no termination message was written).
func aT93Pod(inits ...corev1.ContainerStatus) *corev1.Pod {
	return &corev1.Pod{Status: corev1.PodStatus{InitContainerStatuses: inits}}
}

// t93Terminated builds a Terminated init-container status. The kubelet's
// reason for a non-zero exit is always "Error", so it is not a parameter.
func t93Terminated(name string, exit int32, message string) corev1.ContainerStatus {
	return corev1.ContainerStatus{Name: name, State: corev1.ContainerState{
		Terminated: &corev1.ContainerStateTerminated{ExitCode: exit, Reason: "Error", Message: message},
	}}
}

// TestT93CloneBaseMessageSurfacesGitStderr: the clone-base termination message
// (the git stderr) is surfaced in the infra-failure message so the cause
// survives the pod's deletion (the message rides the durable condition).
func TestT93CloneBaseMessageSurfacesGitStderr(t *testing.T) {
	gitStderr := "fatal: unable to access 'https://github.com/samples/pixme.git/info/refs?service=git-upload-pack': Could not resolve host: github.com"
	pod := aT93Pod(t93Terminated(verifyCloneBaseInit, 128, gitStderr))
	msg := verifyInfraFailureMessage(pod, nil, verifyCloneBaseInit, 128, false, "t93verify", "https://github.com/samples/pixme.git")
	if !strings.Contains(msg, gitStderr) {
		t.Fatalf("the infra-failure message must surface the clone-base git stderr (the termination message) so exit 128 is diagnosable after pod deletion:\ngot:  %s\nwant a substring: %s", msg, gitStderr)
	}
	// the failure context (the exit code and that the checks did not run) is
	// retained alongside the surfaced stderr.
	if !strings.Contains(msg, "exit 128") || !strings.Contains(msg, "before the acceptance checks ran") {
		t.Fatalf("the surfaced message must retain the failure context (exit 128, checks did not run):\n%s", msg)
	}
}

// TestT93CloneBaseMessageNoTerminationMessageKeepsPreT93Shape: when the
// clone-base init has no termination message (the pre-T-93 shape — e.g., an
// older operator that did not write it), the message is byte-identical to the
// pre-T-93 wording (no git-stderr clause; no rewording).
func TestT93CloneBaseMessageNoTerminationMessageKeepsPreT93Shape(t *testing.T) {
	pod := aT93Pod(t93Terminated(verifyCloneBaseInit, 128, ""))
	msg := verifyInfraFailureMessage(pod, nil, verifyCloneBaseInit, 128, false, "t93verify", "https://github.com/samples/pixme.git")
	const want = "trusted verify init clone-base failed (exit 128, reason Error) before the acceptance checks ran — the verify infrastructure failed, not the agent's work"
	if msg != want {
		t.Fatalf("without a termination message the clone-base message is byte-identical to the pre-T-93 wording:\ngot:  %s\nwant: %s", msg, want)
	}
}

// TestT93CloneBaseMessageClipsLongStderr: a very long git stderr is clipped to
// a bounded size (the condition message is durable but must stay within the
// status size bound; the tail is kept — the most recent git output is the
// diagnostic).
func TestT93CloneBaseMessageClipsLongStderr(t *testing.T) {
	long := "fatal: unable to access 'https://github.com/samples/pixme.git': " + strings.Repeat("x", 8*1024) + " END-OF-TAIL"
	pod := aT93Pod(t93Terminated(verifyCloneBaseInit, 128, long))
	msg := verifyInfraFailureMessage(pod, nil, verifyCloneBaseInit, 128, false, "t93verify", "https://github.com/samples/pixme.git")
	// the tail survives (the clip keeps the LAST N bytes, where the git error
	// actually ends), and the head is clipped (not the whole 8 KiB carried).
	if !strings.Contains(msg, "END-OF-TAIL") {
		t.Fatalf("the clip must keep the tail of the git stderr (the diagnostic):\n%s", msg)
	}
	if len(msg) > 4*1024 {
		t.Fatalf("the clip must bound the surfaced stderr (the condition message must stay small); got %d bytes:\n%s", len(msg), msg)
	}
}

// TestT93OtherInitTerminationMessageNotSurfacedAsCloneBase: the git-stderr
// clause is scoped to the clone-base init. A DIFFERENT trusted init (the
// import-agent) that terminated with a message must NOT have that message
// surfaced as the clone-base git stderr (its message keeps the pre-T-93 shape,
// byte-identical — no cross-init leak).
func TestT93OtherInitTerminationMessageNotSurfacedAsCloneBase(t *testing.T) {
	// the import-agent failed (exit 1) with its own termination message; the
	// clone-base is NOT the failedCheck, so its (absent) termination message
	// is not consulted, and the import-agent's is not leaked into the clause.
	pod := aT93Pod(t93Terminated(s5aImportAgent, 1, "import-agent: no such file or directory"))
	msg := verifyInfraFailureMessage(pod, nil, s5aImportAgent, 1, false, "t93verify", "https://github.com/samples/pixme.git")
	const want = "trusted verify init import-agent failed (exit 1, reason Error) before the acceptance checks ran — the verify infrastructure failed, not the agent's work"
	if msg != want {
		t.Fatalf("a non-clone-base trusted init keeps the pre-T-93 message (no git-stderr clause; its own termination message is not surfaced here):\ngot:  %s\nwant: %s", msg, want)
	}
}
