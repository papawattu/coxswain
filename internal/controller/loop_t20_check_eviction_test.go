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
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// t20EvictedPod builds the pod shape an emptyDir SizeLimit overrun leaves:
// the kubelet kills the check (exit 137, SIGKILL, NO container termination
// reason) and evicts the POD — the evidence is pod.Status (Phase Failed,
// Reason Evicted, the kubelet's message), not on any container (T-20).
func t20EvictedPod(evicted bool) *corev1.Pod {
	code := int32(137)
	pod := &corev1.Pod{
		Status: corev1.PodStatus{
			InitContainerStatuses: []corev1.ContainerStatus{{
				Name: "check-0",
				State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
					ExitCode: code,
				}},
			}},
		},
	}
	if evicted {
		pod.Status.Phase = corev1.PodFailed
		pod.Status.Reason = "Evicted"
		pod.Status.Message = "The node was low on resource: ephemeral-storage. " +
			"Usage of EmptyDir volume \"check-tmp-0\" exceeds the limit \"1Gi\"."
	}
	return pod
}

// TestCheckGateDecisionEvictedPodIsInfra (T-20) pins the classification: a
// check whose POD the kubelet evicted for its check-tmp emptyDir SizeLimit
// overrun is an INFRA failure (bounded retry), never an iterate that blames
// the agent. The bare exit 137 with no container reason (the T-18 [0, 0,
// 137] iterate) is the exact shape that used to fall into the code!=0 branch.
func TestCheckGateDecisionEvictedPodIsInfra(t *testing.T) {
	d := checkGateDecision(t20EvictedPod(true), 1)
	if d == nil {
		t.Fatal("checkGateDecision = nil, want a decision for a terminated check")
	}
	if d.outcome != verifyInfraFailed {
		t.Fatalf("evicted check pod outcome = %s, want %s (an emptyDir eviction is infra, not the agent's work)", d.outcome, verifyInfraFailed)
	}
	if d.requeue {
		t.Error("evicted check pod decision requeues, want an immediate infra failure")
	}
	if d.container != "check-0" {
		t.Errorf("container = %q, want %q", d.container, "check-0")
	}
	if d.exitCode != 137 {
		t.Errorf("exitCode = %d, want 137", d.exitCode)
	}
}

// TestCheckGateDecisionNonEvictedNonZeroIsIterate (T-20 regression guard)
// pins the other side: a plain non-zero exit from a check that is NOT evicted
// (no pod Status.Reason) still iterates — the eviction branch must key on the
// pod's Status.Reason, never on the exit code alone.
func TestCheckGateDecisionNonEvictedNonZeroIsIterate(t *testing.T) {
	d := checkGateDecision(t20EvictedPod(false), 1)
	if d == nil {
		t.Fatal("checkGateDecision = nil, want a decision for a terminated check")
	}
	if d.outcome != verifyIterate {
		t.Fatalf("non-evicted non-zero check outcome = %s, want %s", d.outcome, verifyIterate)
	}
}

// TestVerifyInfraFailureMessageEvictedCheck (T-20) pins the operator-facing
// message for an evicted check: it names the eviction, carries the kubelet's
// message, and points at the operator knob that raises the scratch.
func TestVerifyInfraFailureMessageEvictedCheck(t *testing.T) {
	msg := verifyInfraFailureMessage(t20EvictedPod(true), nil, "check-0", 137, false)
	for _, want := range []string{"check-0", "evicted", "exceeds the limit", "--check-scratch-limit"} {
		if !strings.Contains(msg, want) {
			t.Errorf("message %q does not name %q", msg, want)
		}
	}
}

// TestCheckTmpVolumeUsesConfiguredLimit (T-20) pins the operator knob: a
// reconciler with CheckScratchLimit set sizes every verify scratch emptyDir
// (check-tmp-N, tamper-tmp, scan) and the check containers' ephemeral-storage
// pair to the configured value (the limit = 2× the request, today's ratio).
// A zero-valued reconciler keeps the 1Gi default (a missed wiring would
// silently leave heavy toolchains at 1Gi — the bug T-20 fixes).
func TestCheckTmpVolumeUsesConfiguredLimit(t *testing.T) {
	for _, tc := range []struct {
		name        string
		limit       string // "" = zero-valued reconciler (default)
		wantScratch string // expected emptyDir SizeLimit
		wantESReq   string // expected check ephemeral-storage request
		wantESLimit string // expected check ephemeral-storage limit
	}{
		{"default", "", "1Gi", "1Gi", "2Gi"},
		{"raised", "2Gi", "2Gi", "2Gi", "4Gi"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &LoopReconciler{}
			if tc.limit != "" {
				r.CheckScratchLimit = resource.MustParse(tc.limit)
			}
			loop := &coxv1alpha1.Loop{
				ObjectMeta: metav1.ObjectMeta{Name: "t20loop", Namespace: "default"},
				Spec:       s5aLoopSpec(),
			}
			spec := r.buildVerifyJobSpec(loop)

			// Every scratch emptyDir carries the configured SizeLimit.
			for _, name := range []string{"check-tmp-0", verifyTamperTmpVolName, verifyScanVolName} {
				found := false
				for _, v := range spec.Template.Spec.Volumes {
					if v.Name != name {
						continue
					}
					found = true
					sl := v.VolumeSource.EmptyDir.SizeLimit
					if sl == nil {
						t.Fatalf("volume %s has no SizeLimit", name)
					}
					if !sl.Equal(resource.MustParse(tc.wantScratch)) {
						t.Errorf("volume %s SizeLimit = %s, want %s", name, sl.String(), tc.wantScratch)
					}
				}
				if !found {
					t.Fatalf("volume %s not found in the verify Job", name)
				}
			}

			// The check containers' ephemeral-storage pair tracks the scratch.
			for _, c := range spec.Template.Spec.InitContainers {
				if !strings.HasPrefix(c.Name, "check-") {
					continue
				}
				req := c.Resources.Requests[corev1.ResourceEphemeralStorage]
				lim := c.Resources.Limits[corev1.ResourceEphemeralStorage]
				if !req.Equal(resource.MustParse(tc.wantESReq)) {
					t.Errorf("check %s ephemeral-storage request = %s, want %s", c.Name, req.String(), tc.wantESReq)
				}
				if !lim.Equal(resource.MustParse(tc.wantESLimit)) {
					t.Errorf("check %s ephemeral-storage limit = %s, want %s", c.Name, lim.String(), tc.wantESLimit)
				}
			}
		})
	}
}
