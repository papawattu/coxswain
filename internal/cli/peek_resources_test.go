package cli

import (
	"context"
	"errors"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// peekManifests renders every pod the CLI creates in a Loop's namespace.
// A new pod manifest belongs in this map.
func peekManifests(t *testing.T) map[string]string {
	t.Helper()
	out := map[string]string{}

	// Read builds the plan peek manifest inline: capture it at the create call.
	stop := errors.New("captured")
	p := &peekWorkspaceReader{
		ns: "ns1", runnerImage: "runner:t129",
		kubectlGetFn: func(context.Context, ...string) (string, error) { return "", errors.New("no pod") },
		kubectlCreate: func(_ context.Context, stdin string, _ ...string) (string, error) {
			out["plan peek"] = stdin
			return "", stop
		},
	}
	if _, err := p.Read(context.Background(), "loop1", ".coxswain/PLAN.md"); !errors.Is(err, stop) {
		t.Fatalf("Read: want the create error, got %v", err)
	}

	for name, readOnly := range map[string]bool{"memory read": true, "memory write": false} {
		m, err := memoryPodManifest("ns1", "memory-pvc", readOnly, []string{memShell, "-c", "true"})
		if err != nil {
			t.Fatalf("%s manifest: %v", name, err)
		}
		out[name] = m
	}
	return out
}

// T-129: a ResourceQuota on CPU or memory rejects a pod when a container
// declares no request or limit, so cox plan and cox approve could not read the
// plan.
func TestEveryPeekPodDeclaresResources(t *testing.T) {
	for name, manifest := range peekManifests(t) {
		var pod corev1.Pod
		if err := yaml.UnmarshalStrict([]byte(manifest), &pod); err != nil {
			t.Errorf("pod %s: %v", name, err)
			continue
		}
		if len(pod.Spec.Containers) == 0 {
			t.Errorf("pod %s: no containers", name)
		}
		for _, c := range append(pod.Spec.InitContainers, pod.Spec.Containers...) {
			for _, res := range []corev1.ResourceName{corev1.ResourceCPU, corev1.ResourceMemory} {
				for kind, list := range map[string]corev1.ResourceList{"requests": c.Resources.Requests, "limits": c.Resources.Limits} {
					if q := list[res]; q.IsZero() {
						t.Errorf("pod %s, container %s: no %s.%s", name, c.Name, kind, res)
					}
				}
			}
		}
	}
}
