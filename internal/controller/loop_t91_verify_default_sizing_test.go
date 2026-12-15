// T-91: the DEFAULT verify scratch must fit two cold Go checks of a real
// (non-toy) repository.
//
// ADR-0013 set the default per-check scratch to 1Gi, sized for the shipped
// sample apps (small Go modules). A cold `go build ./...` / `go test` of the
// coxswain repo itself — the Kubernetes-operator monorepo the evals use as
// their baseline — writes ~385Mi of Go modules plus a ~1.3Gi build cache
// PER CHECK (measured, .samples/t91-kind/02), and the Kubernetes 1.34
// pod-level ephemeral-storage eviction budget is the MAX over the init
// containers' ephemeral limits (KEP-753; T-91 kind probe
// .samples/t91-kind/01: two 4Gi-limited inits evicted at the 4Gi "total
// limit of containers", not 8Gi). Two 1Gi checks therefore share ONE 1Gi
// pod-level budget, and the toolchain writes of a cold Go build evict the
// verify pod (the t23 eval failure: "Pod ephemeral local storage usage
// exceeds the total limit of containers 4Gi", with an explicit 4Gi
// tmpSizeLimit override — two cold checks plus the toolchain rootfs fill
// more than 4Gi as well).
//
// The default is now 8Gi: the measured two-cold-check footprint (scratch +
// toolchain rootfs + clone, .samples/t91-kind/02) plus margin for heavier
// check sets and toolchain growth. spec.verify.tmpSizeLimit still overrides
// it for smaller or heavier Loops (the override shape is pinned by the F58
// and T-20 specs; this spec pins the UNSET shape).
package controller

import (
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// t91DefaultScratch is the expected default verify scratch size (T-91). A
// change to the default must move this constant AND the kind evidence (the
// PR must re-run the two-cold-check kind run), so a silent default change
// fails this spec and not only a review.
const t91DefaultScratch = "8Gi"

// t91Qty renders a resource quantity in its API string form (quantity
// comparisons via DeepEqual are unreliable: the type caches its own
// string). "<unset>" marks an absent entry so the failure message names
// the missing resource.
func t91Qty(l corev1.ResourceList, name corev1.ResourceName) string {
	q, ok := l[name]
	if !ok {
		return "<unset>"
	}
	return q.String()
}

func t91Container(podSpec corev1.PodSpec, name string) *corev1.Container {
	for i := range podSpec.InitContainers {
		if podSpec.InitContainers[i].Name == name {
			return &podSpec.InitContainers[i]
		}
	}
	for i := range podSpec.Containers {
		if podSpec.Containers[i].Name == name {
			return &podSpec.Containers[i]
		}
	}
	return nil
}

// TestT91DefaultScratchFitsTwoColdChecks is the T-91 gate: with
// spec.verify.tmpSizeLimit UNSET, every scratch the check toolchains write
// to (the per-check /tmp volumes, the canary's, the tamper init's) and the
// check containers' ephemeral request/limit pair are sized at the default
// that fits two cold Go checks of a real repo.
func TestT91DefaultScratchFitsTwoColdChecks(t *testing.T) {
	r := &LoopReconciler{MemoryWriterImage: "operator:t91", WorkspaceGitImage: "git:t91"}
	loop := &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: "t91-default", Namespace: "ns"},
		Spec: coxv1alpha1.LoopSpec{
			Goal:      loopGoal,
			Workspace: testWorkspace(),
			Agent:     coxv1alpha1.AgentConfig{Image: runnerImage, Model: testModel, ModelEndpoint: "vllm.svc:8000"},
			Verify: coxv1alpha1.VerifyConfig{
				AcceptanceChecks: []string{loopCheckCmd, loopCheckCmd},
			},
			// TmpSizeLimit deliberately UNSET: this spec pins the DEFAULT
			// shape (the F58/T-20 specs pin the override shape).
		},
		Status: coxv1alpha1.LoopStatus{
			BaseCommit:    "base0001",
			CurrentVerify: &coxv1alpha1.CurrentVerifyStatus{VerifiedCommit: "verified0002"},
		},
	}

	if got := verifyTmpSizeLimit(loop); got != t91DefaultScratch {
		t.Fatalf("verifyTmpSizeLimit (unset) = %q, want %q (T-91: the default must fit two cold Go checks of a real repo)", got, t91DefaultScratch)
	}

	podSpec := r.buildVerifyJobSpec(loop, "10.0.0.10").Template.Spec

	// The check containers' ephemeral pair follows the default scratch:
	// the request makes the scheduler account for it, the limit makes the
	// pod the kubelet evicts when full — and the pod-level eviction budget
	// is the MAX over the init limits (KEP-753), so the DEFAULT must be
	// the size two cold checks actually need.
	for _, name := range []string{"check-0", "check-1"} {
		ct := t91Container(podSpec, name)
		if ct == nil {
			t.Fatalf("verify Job pod has no %q container", name)
		}
		if got := t91Qty(ct.Resources.Requests, corev1.ResourceEphemeralStorage); got != t91DefaultScratch {
			t.Errorf("%s ephemeral-storage request = %s, want %s (the default scratch)", name, got, t91DefaultScratch)
		}
		if got := t91Qty(ct.Resources.Limits, corev1.ResourceEphemeralStorage); got != t91DefaultScratch {
			t.Errorf("%s ephemeral-storage limit = %s, want %s (the default scratch)", name, got, t91DefaultScratch)
		}
	}

	// Every scratch the toolchain writes to is bounded at the default.
	for _, volName := range []string{verifyCheckTmpVolName(0), verifyCheckTmpVolName(1), verifyCanaryTmpVolName, verifyTamperTmpVolName, verifyScanVolName} {
		vol := t91Volume(podSpec, volName)
		if vol == nil || vol.EmptyDir == nil || vol.EmptyDir.SizeLimit == nil {
			t.Fatalf("verify Job pod has no bounded emptyDir volume %q", volName)
		}
		if got := vol.EmptyDir.SizeLimit.String(); got != t91DefaultScratch {
			t.Errorf("volume %q sizeLimit = %s, want %s (the default scratch)", volName, got, t91DefaultScratch)
		}
	}

	// The scan init's own output volume does NOT follow the scratch
	// (unchanged by T-91), and the /verify checkout stays unbounded: its
	// size is the user's repository.
	if scanTmp := t91Volume(podSpec, verifyScanTmpVolName); scanTmp == nil || scanTmp.EmptyDir == nil || scanTmp.EmptyDir.SizeLimit == nil || scanTmp.EmptyDir.SizeLimit.String() != "16Mi" {
		t.Fatalf("scan-tmp must keep its fixed 16Mi sizeLimit (T-91 only moves the scratch default)")
	}
	if checkout := t91Volume(podSpec, verifyVol); checkout == nil || checkout.EmptyDir == nil || checkout.EmptyDir.SizeLimit != nil {
		t.Fatalf("the %q checkout volume must stay unbounded (its size is the user's repo)", verifyVol)
	}
}

func t91Volume(podSpec corev1.PodSpec, name string) *corev1.Volume {
	for i := range podSpec.Volumes {
		if podSpec.Volumes[i].Name == name {
			return &podSpec.Volumes[i]
		}
	}
	return nil
}
