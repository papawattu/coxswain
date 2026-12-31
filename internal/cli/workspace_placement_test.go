package cli

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/yaml"
)

// The Loop's model proxy, as listed by -l coxswain.io/proxy-for=<loop>: the
// controller's sandbox placement plus the tolerations the API server adds.
const proxyPodListJSON = `{"kind":"List","items":[{"kind":"Pod","spec":{
  "nodeSelector":{"coxswain.io/sandbox":"true"},
  "tolerations":[
    {"key":"coxswain.io/sandbox","operator":"Equal","value":"true","effect":"NoSchedule"},
    {"key":"node.kubernetes.io/not-ready","operator":"Exists","effect":"NoExecute","tolerationSeconds":300},
    {"key":"node.kubernetes.io/unreachable","operator":"Exists","effect":"NoExecute","tolerationSeconds":300}]}}]}`

// placementReader is a peek reader whose cluster has the given proxy pod list
// (an error when ""), the given sandbox pod JSON (a "NotFound" error when
// ""), a succeeding peek pod, and which records the manifest it creates.
func placementReader(proxyList, sandboxPod string, manifest *string) *peekWorkspaceReader {
	return &peekWorkspaceReader{
		ns:          "ns",
		runnerImage: "runner:1",
		kubectlGetFn: func(_ context.Context, args ...string) (string, error) {
			switch {
			case slices.Contains(args, "coxswain.io/proxy-for=loop1"):
				if proxyList == "" {
					return "", errors.New("no proxy")
				}
				return proxyList, nil
			case slices.Contains(args, "loop1-sandbox"):
				if sandboxPod == "" {
					return "", errors.New("NotFound")
				}
				return sandboxPod, nil
			case slices.Contains(args, "-l"):
				return "peek-abc", nil
			}
			return peekPodSucceededJSON, nil
		},
		kubectlLogsFn: func(context.Context, ...string) (string, error) { return "the plan\n", nil },
		kubectlCreate: func(_ context.Context, stdin string, _ ...string) (string, error) {
			*manifest = stdin
			return "pod/cox-plan-peek-place1 created\n", nil
		},
		kubectlDelete: func(context.Context, ...string) error { return nil },
	}
}

func parsePod(t *testing.T, manifest string) corev1.Pod {
	t.Helper()
	var pod corev1.Pod
	if err := yaml.UnmarshalStrict([]byte(manifest), &pod); err != nil {
		t.Fatalf("the peek manifest isn't a valid Pod: %v\n%s", err, manifest)
	}
	return pod
}

// T-108: the peek pod gets the Loop's own placement (its proxy pod's
// nodeSelector and tolerations, without the API server's not-ready/unreachable
// ones), so it lands on a node that can attach the workspace volume.
func TestPeekPodGetsLoopPlacement(t *testing.T) {
	var manifest string
	out, err := placementReader(proxyPodListJSON, "", &manifest).Read(context.Background(), "loop1", planPath)
	if err != nil || out != "the plan\n" {
		t.Fatalf("Read: %q %v", out, err)
	}
	pod := parsePod(t, manifest)
	if pod.Spec.NodeSelector["coxswain.io/sandbox"] != "true" || len(pod.Spec.NodeSelector) != 1 {
		t.Errorf("nodeSelector = %v", pod.Spec.NodeSelector)
	}
	want := corev1.Toleration{Key: "coxswain.io/sandbox", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule}
	if len(pod.Spec.Tolerations) != 1 || pod.Spec.Tolerations[0] != want {
		t.Errorf("tolerations = %+v, want only %+v", pod.Spec.Tolerations, want)
	}
	if pod.Spec.Volumes[0].PersistentVolumeClaim.ClaimName != "loop1-workspace" || pod.Spec.Containers[0].Image != "runner:1" {
		t.Errorf("the rest of the manifest changed: %+v", pod.Spec)
	}
}

// T-108: with no pod of the Loop's to copy from, the peek pod is placed as
// before (no nodeSelector, no tolerations) and still valid.
func TestPeekPodWithoutPlacement(t *testing.T) {
	var manifest string
	if _, err := placementReader("", "", &manifest).Read(context.Background(), "loop1", planPath); err != nil {
		t.Fatal(err)
	}
	pod := parsePod(t, manifest)
	if len(pod.Spec.NodeSelector) != 0 || len(pod.Spec.Tolerations) != 0 {
		t.Errorf("placement without a pod to copy: %v %v", pod.Spec.NodeSelector, pod.Spec.Tolerations)
	}
}

// T-108: the placement comes from a single pod too (the sandbox), and an empty
// list isn't a placement.
func TestParsePlacement(t *testing.T) {
	sel, tol, ok := parsePlacement(`{"kind":"Pod","spec":{"nodeSelector":{"a":"b"},"tolerations":[{"key":"x","operator":"Exists"}]}}`)
	if !ok || sel["a"] != "b" || len(tol) != 1 {
		t.Fatalf("pod: %v %v %v", sel, tol, ok)
	}
	if _, _, ok := parsePlacement(`{"kind":"List","items":[]}`); ok {
		t.Fatal("an empty list is a placement")
	}
	if _, _, ok := parsePlacement("peek-abc"); ok {
		t.Fatal("junk is a placement")
	}
}

// T-108: when listing the proxy pod ERRORS (it is gone or unlistable), the
// placement falls back to the Loop's sandbox pod, which the peek pod copies.
const sandboxPodJSON = `{"kind":"Pod","spec":{
  "nodeSelector":{"coxswain.io/sandbox":"true"},
  "tolerations":[
    {"key":"coxswain.io/sandbox","operator":"Equal","value":"true","effect":"NoSchedule"},
    {"key":"node.kubernetes.io/not-ready","operator":"Exists","effect":"NoExecute","tolerationSeconds":300},
    {"key":"node.kubernetes.io/unreachable","operator":"Exists","effect":"NoExecute","tolerationSeconds":300}]}}`

func TestPeekPodSandboxFallback(t *testing.T) {
	var manifest string
	out, err := placementReader("", sandboxPodJSON, &manifest).Read(context.Background(), "loop1", planPath)
	if err != nil || out != "the plan\n" {
		t.Fatalf("Read: %q %v", out, err)
	}
	pod := parsePod(t, manifest)
	if pod.Spec.NodeSelector["coxswain.io/sandbox"] != "true" || len(pod.Spec.NodeSelector) != 1 {
		t.Errorf("nodeSelector = %v", pod.Spec.NodeSelector)
	}
	want := corev1.Toleration{Key: "coxswain.io/sandbox", Operator: corev1.TolerationOpEqual, Value: "true", Effect: corev1.TaintEffectNoSchedule}
	if len(pod.Spec.Tolerations) != 1 || pod.Spec.Tolerations[0] != want {
		t.Errorf("tolerations = %+v, want only %+v", pod.Spec.Tolerations, want)
	}
}

// T-108: a peek pod that never ran says why: the last Warning event in
// kubectl's list order, such as
// a volume that can't attach on the node it was put on.
func TestPendingReason(t *testing.T) {
	p := &peekWorkspaceReader{ns: "ns", kubectlGetFn: func(_ context.Context, args ...string) (string, error) {
		if !slices.Contains(args, "events") || !slices.Contains(args, "involvedObject.name=peek-abc,type=Warning") {
			t.Fatalf("args %v", args)
		}
		return `{"items":[{"reason":"FailedScheduling","message":"0/3 nodes"},
		  {"reason":"FailedAttachVolume","message":"AttachVolume.Attach failed for volume \"pvc-1\" :\n CSINode pi13 does not contain driver rbd.csi.ceph.com"}]}`, nil
	}}
	got := p.pendingReason(context.Background(), "peek-abc")
	if got != "FailedAttachVolume: AttachVolume.Attach failed for volume \"pvc-1\" : CSINode pi13 does not contain driver rbd.csi.ceph.com" {
		t.Fatalf("reason %q", got)
	}
	p.kubectlGetFn = func(context.Context, ...string) (string, error) { return `{"items":[]}`, nil }
	if got := p.pendingReason(context.Background(), "peek-abc"); got != "" {
		t.Fatalf("no events: %q", got)
	}
	p.kubectlGetFn = func(context.Context, ...string) (string, error) { return "", errors.New("forbidden") }
	if got := p.pendingReason(context.Background(), "peek-abc"); !strings.EqualFold(got, "") {
		t.Fatalf("unreadable: %q", got)
	}
}
