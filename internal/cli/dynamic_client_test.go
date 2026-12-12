package cli

import (
	"context"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

// T-76: wiring specs for the REAL dynamicLoopClient (internal/cli/client.go),
// driven through the k8s.io/client-go/dynamic/fake client. The command specs
// use the fakeLoopClient harness (which records calls but bypasses the GVR /
// namespace / subresource routing these specs pin); see
// docs/specs/cli-dynamic-client-wiring-tests.md.

// dynNS / dynName are the fixed namespace and Loop name the specs below use.
const (
	dynNS   = "dyn-ns"
	dynName = "loop-dyn"
)

// seedDynLoop builds the *unstructured.Unstructured used to seed the fake
// dynamic client: a Loop in dynNS with a status condition and a spec the
// Patch specs keep distinct from the subresource writes.
func seedDynLoop() *unstructured.Unstructured {
	return &unstructured.Unstructured{Object: map[string]any{
		"apiVersion": "coxswain.wattu.com/v1alpha1",
		"kind":       "Loop",
		"metadata": map[string]any{
			"name":      dynName,
			"namespace": dynNS,
			"labels":    map[string]any{"seed": "yes"},
		},
		"spec": map[string]any{
			"suspend": false,
		},
		"status": map[string]any{
			"conditions": []any{
				map[string]any{"type": "SeedReady", "status": "True"},
			},
		},
	}}
}

// newDynClientFor builds the REAL dynamicLoopClient (same package, so the
// unexported struct is constructed directly) over the fake dynamic client,
// pre-seeded with seedDynLoop() in dynNS. The spec calls the fake "the
// dynamic/fake NewSimpleClientForObjects"; on client-go v0.37.0 that
// constructor is fake.NewSimpleDynamicClient (the alias is not part of the
// upstream API). Each spec uses its own namespace so the routing specs are
// independent.
func newDynClientFor(t *testing.T, ns string) *dynamicLoopClient {
	t.Helper()
	return &dynamicLoopClient{ns: ns, c: newDynFake(t)}
}

// newDynFake builds the fake dynamic client the specs drive the real
// dynamicLoopClient over (the same package, so the unexported struct is
// constructed directly). It is the k8s.io/client-go/dynamic/fake client
// pre-seeded with seedDynLoop() in dynNS.
func newDynFake(t *testing.T) *fake.FakeDynamicClient {
	t.Helper()
	return fake.NewSimpleDynamicClient(runtime.NewScheme(), seedDynLoop())
}

// dynGet fetches the stored Loop straight from the fake (a second handle to
// the same tracker), independent of the client under test.
func dynGet(t *testing.T, c *dynamicLoopClient, ns string) *unstructured.Unstructured {
	t.Helper()
	obj, err := c.c.Resource(loopGVR).Namespace(ns).Get(context.Background(), dynName, metav1.GetOptions{})
	if err != nil {
		t.Fatalf("fake direct Get(%s/%s): %v", ns, dynName, err)
	}
	return obj
}

// dynPatchSubresource returns the subresource recorded on the Patch action the
// fake dynamic client saw. This is the signal the routing specs assert on: the
// fake's default reactor applies the merge patch to the object regardless of
// the subresource (client-go v0.37 does not model the /status store), so the
// action's recorded subresource is the wiring the spec pins. A Patch that
// always passes "" (the AC3 mutation) records "" here and fails the
// status-subresource spec.
func dynPatchSubresource(t *testing.T, c *dynamicLoopClient) string {
	t.Helper()
	actions := c.c.(*fake.FakeDynamicClient).Actions()
	for i := len(actions) - 1; i >= 0; i-- {
		if pa, ok := actions[i].(ktesting.PatchActionImpl); ok {
			return pa.GetSubresource()
		}
	}
	t.Fatalf("no Patch action recorded on the fake dynamic client")
	return ""
}

// dynUpdateSubresource returns the subresource recorded on the last Update
// action the fake dynamic client saw (or "" if none).
func dynUpdateSubresource(t *testing.T, c *dynamicLoopClient) (string, bool) {
	t.Helper()
	actions := c.c.(*fake.FakeDynamicClient).Actions()
	for i := len(actions) - 1; i >= 0; i-- {
		if ua, ok := actions[i].(ktesting.UpdateActionImpl); ok {
			return ua.GetSubresource(), true
		}
	}
	return "", false
}

// TestDynamicLoopClient_Get pins the GVR/namespace routing and the not-found
// error shape the commands rely on (apierrors.IsNotFound).
func TestDynamicLoopClient_Get(t *testing.T) {
	t.Run("returns the seeded Loop from the right ns/GVR", func(t *testing.T) {
		c := &dynamicLoopClient{ns: dynNS, c: newDynFake(t)}
		obj, err := c.Get(context.Background(), dynName)
		if err != nil {
			t.Fatalf("Get(%s) in %s: %v", dynName, dynNS, err)
		}
		u, ok := obj.(*unstructured.Unstructured)
		if !ok {
			t.Fatalf("Get returned %T, want *unstructured.Unstructured", obj)
		}
		if u.GetKind() != "Loop" || u.GetAPIVersion() != "coxswain.wattu.com/v1alpha1" {
			t.Fatalf("Get returned kind/apiVersion %q/%q, want Loop/coxswain.wattu.com/v1alpha1 (GVR routing wrong)", u.GetKind(), u.GetAPIVersion())
		}
		if u.GetNamespace() != dynNS || u.GetName() != dynName {
			t.Fatalf("Get returned %s/%s, want %s/%s", u.GetNamespace(), u.GetName(), dynNS, dynName)
		}
	})

	t.Run("missing name yields a not-found error", func(t *testing.T) {
		c := &dynamicLoopClient{ns: dynNS, c: newDynFake(t)}
		_, err := c.Get(context.Background(), "does-not-exist")
		if err == nil {
			t.Fatal("Get(missing) returned nil error, want not-found")
		}
		if !apierrors.IsNotFound(err) {
			t.Fatalf("Get(missing) error is not IsNotFound (the commands rely on this shape): %v", err)
		}
	})

	t.Run("namespace is routed, not looked up globally", func(t *testing.T) {
		c := &dynamicLoopClient{ns: dynNS, c: newDynFake(t)}
		// A Loop of the same name in another namespace is not the object the
		// client addresses.
		other := seedDynLoop()
		other.SetNamespace("other-ns")
		if _, err := c.c.Resource(loopGVR).Namespace("other-ns").Create(context.Background(), other, metav1.CreateOptions{}); err != nil {
			t.Fatalf("seed other-ns loop: %v", err)
		}
		// The dynNS client still finds its own Loop (name collision across
		// namespaces is not a conflict — the namespace is routed).
		if _, err := c.Get(context.Background(), dynName); err != nil {
			t.Fatalf("Get(%s) unexpectedly errored: %v", dynName, err)
		}
		// A client bound to other-ns (same fake) finds the other-ns Loop.
		c2 := &dynamicLoopClient{ns: "other-ns", c: c.c}
		obj, err := c2.Get(context.Background(), dynName)
		if err != nil {
			t.Fatalf("Get(other-ns): %v", err)
		}
		if got := obj.(*unstructured.Unstructured).GetNamespace(); got != "other-ns" {
			t.Fatalf("Get(other-ns) returned namespace %q, want other-ns", got)
		}
	})
}

// TestDynamicLoopClient_Create pins that a new object is stored (POST) with
// kind/apiVersion auto-filled, in the client's namespace — and that a
// non-*unstructured.Unstructured object is rejected.
func TestDynamicLoopClient_Create(t *testing.T) {
	t.Run("auto-fills kind/apiVersion and lands in the client namespace", func(t *testing.T) {
		c := &dynamicLoopClient{ns: dynNS, c: newDynFake(t)}
		obj := &unstructured.Unstructured{Object: map[string]any{
			"metadata": map[string]any{
				"name":      "new-loop",
				"namespace": dynNS,
			},
			"spec": map[string]any{"suspend": true},
		}}
		if err := c.Create(context.Background(), obj); err != nil {
			t.Fatalf("Create: %v", err)
		}
		stored, err := c.c.Resource(loopGVR).Namespace(dynNS).Get(context.Background(), "new-loop", metav1.GetOptions{})
		if err != nil {
			t.Fatalf("read back created object: %v", err)
		}
		if got := stored.GetKind(); got != "Loop" {
			t.Fatalf("stored kind = %q, want Loop (auto-fill missing)", got)
		}
		if got := stored.GetAPIVersion(); got != "coxswain.wattu.com/v1alpha1" {
			t.Fatalf("stored apiVersion = %q, want coxswain.wattu.com/v1alpha1 (auto-fill missing)", got)
		}
		if got := stored.GetNamespace(); got != dynNS {
			t.Fatalf("stored namespace = %q, want %s (the client's namespace)", got, dynNS)
		}
	})

	t.Run("rejects a non-unstructured object", func(t *testing.T) {
		c := &dynamicLoopClient{ns: dynNS, c: newDynFake(t)}
		err := c.Create(context.Background(), &metav1.CreateOptions{})
		if err == nil {
			t.Fatal("Create(non-unstructured) returned nil error, want rejection")
		}
		if !strings.Contains(err.Error(), "*unstructured.Unstructured") {
			t.Fatalf("Create(non-unstructured) error %q does not name the expected type", err)
		}
	})
}

// TestDynamicLoopClient_Patch pins that the subresource argument is passed
// through verbatim: "" for the main resource, "status" for the status
// subresource. Both directions are asserted so a swapped / dropped subresource
// fails a spec (AC3 mutation: dropping the argument always passes "").
func TestDynamicLoopClient_Patch(t *testing.T) {
	t.Run("main resource (subresource empty)", func(t *testing.T) {
		c := &dynamicLoopClient{ns: dynNS, c: newDynFake(t)}
		patch := map[string]any{"spec": map[string]any{"suspend": true}}
		if err := c.Patch(context.Background(), dynName, "", mustJSON(patch)); err != nil {
			t.Fatalf("Patch(main): %v", err)
		}
		if got := dynPatchSubresource(t, c); got != "" {
			t.Fatalf("Patch main-resource recorded subresource %q, want empty", got)
		}
		// The merge also lands on the object the fake stores.
		if got, _, _ := unstructured.NestedBool(dynGet(t, c, dynNS).Object, "spec", "suspend"); !got {
			t.Fatal("Patch(main) spec.suspend not true after merge")
		}
	})

	t.Run("status subresource", func(t *testing.T) {
		c := &dynamicLoopClient{ns: dynNS, c: newDynFake(t)}
		conds := []map[string]any{
			{"type": "PlanApproved", "status": "True", "reason": "approved"},
		}
		patch := map[string]any{"status": map[string]any{"conditions": conds}}
		if err := c.Patch(context.Background(), dynName, "status", mustJSON(patch)); err != nil {
			t.Fatalf("Patch(status): %v", err)
		}
		if got := dynPatchSubresource(t, c); got != "status" {
			t.Fatalf("Patch status-subresource recorded subresource %q, want %q", got, "status")
		}
	})

	t.Run("main and status subresources are distinct values", func(t *testing.T) {
		// If the statusSubresource constant were ever emptied (or the routing
		// collapsed the two paths), main-resource and status writes would become
		// indistinguishable — this guards the constant the routing depends on.
		if "" == statusSubresource {
			t.Fatal("statusSubresource constant is empty; main-resource and status writes are indistinguishable")
		}
	})
}

// TestDynamicLoopClient_Update pins that the whole object is written to the
// status subresource (the recorded Update action's subresource is "status"),
// that empty kind is auto-filled, and that a non-unstructured object is
// rejected.
func TestDynamicLoopClient_Update(t *testing.T) {
	t.Run("writes the whole object to the status subresource", func(t *testing.T) {
		c := &dynamicLoopClient{ns: dynNS, c: newDynFake(t)}
		obj := seedDynLoop()
		obj.SetKind("") // exercise the auto-fill
		if err := c.Update(context.Background(), obj); err != nil {
			t.Fatalf("Update: %v", err)
		}
		if sub, ok := dynUpdateSubresource(t, c); !ok {
			t.Fatal("no Update action recorded on the fake dynamic client")
		} else if sub != "status" {
			t.Fatalf("Update recorded subresource %q, want %q (the whole-object write goes to the status subresource only)", sub, "status")
		}
	})

	t.Run("auto-fills empty kind", func(t *testing.T) {
		c := &dynamicLoopClient{ns: dynNS, c: newDynFake(t)}
		obj := seedDynLoop()
		obj.SetKind("")
		obj.SetAPIVersion("")
		if err := c.Update(context.Background(), obj); err != nil {
			t.Fatalf("Update: %v", err)
		}
		if obj.GetKind() != "Loop" || obj.GetAPIVersion() != "coxswain.wattu.com/v1alpha1" {
			t.Fatalf("Update auto-fill: kind/apiVersion %q/%q, want Loop/coxswain.wattu.com/v1alpha1", obj.GetKind(), obj.GetAPIVersion())
		}
	})

	t.Run("rejects a non-unstructured object", func(t *testing.T) {
		c := &dynamicLoopClient{ns: dynNS, c: newDynFake(t)}
		err := c.Update(context.Background(), &metav1.UpdateOptions{})
		if err == nil {
			t.Fatal("Update(non-unstructured) returned nil error, want rejection")
		}
		if !strings.Contains(err.Error(), "*unstructured.Unstructured") {
			t.Fatalf("Update(non-unstructured) error %q does not name the expected type", err)
		}
	})
}

var _ runtime.Object = (*unstructured.Unstructured)(nil)
