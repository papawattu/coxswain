package controller

import (
	"context"
	"fmt"
	"slices"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// everyPodSpec builds every pod the operator creates in a Loop's namespace.
// A new pod builder belongs in this map.
func everyPodSpec(t *testing.T, r *LoopReconciler) map[string]corev1.PodSpec {
	t.Helper()
	loop := jobFenceLoop()
	loop.Spec.Verify.AcceptanceChecks = []string{loopCheckCmd}
	loop.Spec.Workspace.GitCredentialSecret = "git-cred"
	loop.Status.DesiredPhase = coxv1alpha1.LoopPhaseImplementing

	pods := jobPodSpecsUnderTest(t, r)
	pods["verify"] = r.buildVerifyJobSpec(loop, "").Template.Spec
	pods["clone"] = r.buildCloneJob(loop).Spec.Template.Spec

	containers, inits, volumes := agentPodSpec(context.Background(), r, loop, true)
	inits, volumes = appendMemoryCopyIn(inits, volumes, true, "memory-pvc", r)
	pods["sandbox"] = corev1.PodSpec{Containers: containers, InitContainers: inits, Volumes: volumes}

	pods["model-proxy"] = r.buildProxyPod(loop, loop.Name, loop.Namespace, "proxy:t129").Spec
	pods["judge-proxy"] = r.buildJudgeProxyPod(loop).Spec
	pods["egress-proxy"] = r.buildEgressProxyPod(loop.Name, loop.Namespace, "egress:t129", nil, "", "", "").Spec
	pods["tool-proxy"] = r.buildToolProxyPod(loop.Name, loop.Namespace, "tool:t129", coxv1alpha1.ToolSpec{Name: "tool"}, "", "", "").Spec
	pods["dns-forwarder"] = r.buildDNSForwarderPod(loop.Name, loop.Namespace).Spec
	return pods
}

// missingResources names each CPU or memory request or limit the pod's
// containers do not declare.
func missingResources(pod string, spec corev1.PodSpec) []string {
	var missing []string
	for _, c := range slices.Concat(spec.InitContainers, spec.Containers) {
		for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			if q := c.Resources.Requests[name]; q.IsZero() {
				missing = append(missing, fmt.Sprintf("pod %s, container %s: no requests.%s", pod, c.Name, name))
			}
			if q := c.Resources.Limits[name]; q.IsZero() {
				missing = append(missing, fmt.Sprintf("pod %s, container %s: no limits.%s", pod, c.Name, name))
			}
		}
	}
	return missing
}

// T-129: a ResourceQuota on CPU or memory rejects a pod when any one of its
// containers declares no request or limit, so the Loop never starts.
func TestEveryPodContainerDeclaresResources(t *testing.T) {
	for pod, spec := range everyPodSpec(t, &LoopReconciler{}) {
		if len(spec.Containers) == 0 {
			t.Errorf("pod %s: built with no containers", pod)
		}
		for _, m := range missingResources(pod, spec) {
			t.Error(m)
		}
	}
}

// The sandbox pod counts against a quota at the larger of its agent and its
// biggest init container, so the init containers must not exceed the agent.
func TestSandboxInitContainersDoNotRaisePodResources(t *testing.T) {
	spec := everyPodSpec(t, &LoopReconciler{})["sandbox"]
	agent := spec.Containers[0].Resources
	for _, c := range spec.InitContainers {
		for _, name := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
			for kind, pair := range map[string][2]resource.Quantity{
				"requests": {c.Resources.Requests[name], agent.Requests[name]},
				"limits":   {c.Resources.Limits[name], agent.Limits[name]},
			} {
				if pair[0].Cmp(pair[1]) > 0 {
					t.Errorf("container %s: %s.%s %s is over the agent's %s", c.Name, kind, name, pair[0].String(), pair[1].String())
				}
			}
		}
	}
}
