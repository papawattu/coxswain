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

// T-197 AC4: the MemoryLoaded condition — what the memory volume held at the
// last copy-in, told apart from "we could not read it".
//
// The false "empty" this task fixes is a READ that failed reporting itself as
// "no lessons". The count channel (product-owner 5dd31c302c, Q2 experiment
// .samples/t197/q2-run.txt): the copy-in init container reports the verified
// lesson count on the pod's termination log ("memory-files: <n>"), and the
// kubelet surfaces it as the init container's state.terminated.message. The
// operator reads that message here:
//
//   - a verified non-zero count            -> True/MemoryLoaded;
//   - a verified ZERO + the PVC-created
//     marker (this Loop created the volume) -> False/EmptyNewRepo (expected,
//     NO Event — a fresh repo has no memory yet);
//   - a verified ZERO without the marker    -> False/EmptyExistingMemory
//     (suspect: the volume was already here and holds nothing now — one
//     MemoryStartedEmpty Event per quiet window, the R39 I144 pattern);
//   - a missing/unparseable count, a failed
//     copy-in, or an unreadable pod        -> Unknown/MemoryCountUnavailable
//     (fail-loud: unverified is never zero, I49).
//
// The marker is the PVC-created annotation set by ensureMemoryPVC
// (loop_p5a_memory.go); a Loop that found the PVC already present never
// carries it. The cross-Loop false positive (another Loop created the PVC and
// wrote no lessons) is ACCEPTED (product-owner 7220c0c06f): it still means
// "this repo's memory has been around and holds nothing now".
//
// The in-progress norm (I49): a copy-in that has not terminated, a sandbox
// pod that does not exist yet, and a repo-less Loop (no memory at all) make
// NO decision — the condition is simply absent until there is something to
// say.
package controller

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// memoryLoadedConditionType is the condition the surface writes.
const memoryLoadedConditionType = "MemoryLoaded"

const (
	// memoryLoadedReason: the copy-in pod verified a non-zero lesson count.
	memoryLoadedReason = "MemoryLoaded"
	// emptyNewRepoReason: this Loop created the memory PVC and the pod
	// verified zero lessons — a fresh repo has no memory yet (no Event).
	emptyNewRepoReason = "EmptyNewRepo"
	// emptyExistingMemoryReason: the memory PVC already existed and the pod
	// verified zero lessons — suspect (one Event per quiet window).
	emptyExistingMemoryReason = "EmptyExistingMemory"
	// memoryCountUnavailableReason: the count could not be verified (no
	// message, an unparseable message, a failed copy-in, an unreadable pod).
	// Unverified is never zero.
	memoryCountUnavailableReason = "MemoryCountUnavailable"
)

// memoryStartedEmptyEventReason is the Warning Event a suspect zero emits.
const memoryStartedEmptyEventReason = "MemoryStartedEmpty"

// memoryStartedEmptyNotifiedAnnotation is the quiet-window marker for the
// MemoryStartedEmpty Event (the F83f pattern, loop_quiet_marker.go).
const memoryStartedEmptyNotifiedAnnotation = "coxswain.io/memory-started-empty-notified"

// memoryStartedEmptyQuiet is how long the marker mutes a repeat Event (the
// memory-PVC surface's window, R39 I144).
const memoryStartedEmptyQuiet = 5 * time.Minute

// memoryCountLineRe matches the count line the copy-in init container writes
// (the same protocol the CLI read path uses; the CLI's parseCountLine is the
// twin — the controller deliberately does not import internal/cli).
var memoryCountLineRe = regexp.MustCompile(`^memory-files: ([0-9]+)$`)

// parseMemoryCount returns the count from a termination message: the LAST
// non-empty line must be "memory-files: <n>". Anything else (no line, a
// different shape, a non-numeric count) is ok=false — the caller treats it as
// unverified, never as zero.
func parseMemoryCount(message string) (int, bool) {
	lines := strings.Split(message, "\n")
	for _, line := range slices.Backward(lines) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		m := memoryCountLineRe.FindStringSubmatch(line)
		if m == nil {
			return 0, false
		}
		n, err := strconv.Atoi(m[1])
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

// surfaceMemoryLoaded writes the MemoryLoaded condition from the sandbox pod's
// copy-in init container status. It makes no decision (and leaves any earlier
// condition alone) while there is nothing to decide from: a repo-less Loop, an
// absent sandbox pod, or a copy-in that has not terminated.
func (r *LoopReconciler) surfaceMemoryLoaded(ctx context.Context, loop *coxv1alpha1.Loop) {
	if memoryPVCName(loop) == "" {
		// A repo-less Loop has no memory PVC and no copy-in: nothing to say.
		return
	}
	// The sandbox pod is owned by the Sandbox CR and is not a proxy component,
	// so it never enters the manager's scoped Pod cache (cmd/main.go:472,
	// policy.ProxyComponentSelector; I45 pins the cache proxies-only at
	// internal/policy/effective.go:302-307). A Get through the manager's
	// client is served from that cache: a miss is NotFound, which would make
	// this hook silently decide nothing on every reconcile (kind run 5,
	// .samples/t197/kind-run-20270102-123442.txt). Read through the
	// non-cached reader instead — mgr.GetAPIReader(), wired by
	// SetupWithManager's fallback (loop_controller.go:7217) and the same path
	// as the Loop re-read in loop_clone_job.go:125. A bare reconciler (a test
	// that wires only Client) has no apiReader: fall back to the wired client.
	reader := r.apiReader
	if reader == nil {
		reader = r.Client
	}
	pod := &corev1.Pod{}
	if err := reader.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, pod); err != nil {
		if isNotFound(err) {
			// The sandbox pod does not exist yet (or is gone): no decision.
			return
		}
		// A failed read is not a success (I49) and not "no memory": say so.
		r.setMemoryLoaded(loop, metav1.ConditionUnknown, memoryCountUnavailableReason,
			fmt.Sprintf("could not read the sandbox pod: %v", err))
		return
	}
	var cs *corev1.ContainerStatus
	for i := range pod.Status.InitContainerStatuses {
		if pod.Status.InitContainerStatuses[i].Name == memoryCopyInContainerName {
			cs = &pod.Status.InitContainerStatuses[i]
			break
		}
	}
	if cs == nil {
		// No copy-in container in the status yet (the pod predates the
		// container, or the status has not landed): no decision.
		return
	}
	if cs.State.Terminated == nil {
		// Waiting or Running: the copy has not finished; no decision (I49).
		return
	}
	if cs.State.Terminated.ExitCode != 0 {
		// The copy-in FAILED: the read is unverified. Never an "Empty"
		// reason — that is the false "empty" this task fixes.
		r.setMemoryLoaded(loop, metav1.ConditionUnknown, memoryCountUnavailableReason,
			fmt.Sprintf("the copy-in init container failed (exit %d): the memory read is unverified", cs.State.Terminated.ExitCode))
		return
	}
	count, ok := parseMemoryCount(cs.State.Terminated.Message)
	if !ok {
		r.setMemoryLoaded(loop, metav1.ConditionUnknown, memoryCountUnavailableReason,
			`the copy-in init container reported no verifiable file count (its termination message must be "memory-files: <n>")`)
		return
	}
	if count > 0 {
		r.setMemoryLoaded(loop, metav1.ConditionTrue, memoryLoadedReason,
			fmt.Sprintf("the copy-in pod read %d lesson file(s) from the memory PVC %s", count, memoryPVCName(loop)))
		return
	}
	// A pod-verified ZERO. Which zero?
	if _, marked := loop.Annotations[memoryPVCCreatedAnnotation]; marked {
		// This Loop created the volume and it holds nothing: a fresh repo.
		// Expected — no Event (product-owner 7220c0c06f).
		r.setMemoryLoaded(loop, metav1.ConditionFalse, emptyNewRepoReason,
			fmt.Sprintf("this Loop created the memory PVC %s and the copy-in pod verified 0 lesson files (a fresh repo has no memory yet)", memoryPVCName(loop)))
		return
	}
	// The volume was already here and holds nothing now: suspect.
	r.setMemoryLoaded(loop, metav1.ConditionFalse, emptyExistingMemoryReason,
		fmt.Sprintf("the memory PVC %s already existed and the copy-in pod verified 0 lesson files", memoryPVCName(loop)))
	r.markAndSurfaceQuietly(ctx, loop, quietMarker{
		key:     memoryStartedEmptyNotifiedAnnotation,
		quiet:   memoryStartedEmptyQuiet,
		reason:  memoryStartedEmptyEventReason,
		message: fmt.Sprintf("the memory PVC %s already existed and the copy-in pod verified 0 lesson files; if this repo's memory should hold lessons, the read or the volume lost them — check the PVC and the memory-writer Job", memoryPVCName(loop)),
	})
}

// setMemoryLoaded writes (or updates) the MemoryLoaded condition on the Loop.
func (r *LoopReconciler) setMemoryLoaded(loop *coxv1alpha1.Loop, status metav1.ConditionStatus, reason, message string) {
	meta.SetStatusCondition(&loop.Status.Conditions, metav1.Condition{
		Type:               memoryLoadedConditionType,
		Status:             status,
		Reason:             reason,
		Message:            message,
		ObservedGeneration: loop.Generation,
	})
}
