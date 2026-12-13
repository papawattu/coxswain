// Copyright 2026 papawattu.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/policy"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	clientgoscheme "k8s.io/client-go/kubernetes/scheme"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

// T-72 (refile of T-58): unit specs for the KubeArmor enforcer's
// object-lifecycle branches (the cleanup/create paths in kubearmor_enforcer.go).
// Behaviour-preserving, test-only; fake client only (NO envtest, no kind). The
// branches pin the load-bearing behaviours the I42f/I42c review rounds
// established: the I2 "never take over a foreign object" rule, the D38
// --allow-unenforced gating (a missing KubeArmor CRD is a no-op ONLY under the
// flag; a loud error otherwise), and the foreign-KAP conflict sentinel
// (ErrForeignKapt).
//
// The fixtures reuse the existing fake-client harness (newJproxyTestClient /
// newNoKaptClient) and add small per-test interceptors for the Get/Delete
// error-injection branches.

const (
	branchTestNS       = "branch-ns"
	branchTestLoopName = "branch-loop"
	branchLoopUID      = "branch-loop-uid"
	branchForeignUID   = "branch-foreign-uid"
	branchForeignKind  = "ForeignKind"
)

var branchTrue = true

// branchLoop returns a Loop with a fixed UID (branchLoopUID) so the branch
// specs can build KAPs whose owner reference (Controller:true) is or is not
// controlled by it (metav1.IsControlledBy compares the controller-ref UID to
// loop.GetUID()).
func branchLoop() *coxv1alpha1.Loop {
	return &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: branchTestLoopName, Namespace: branchTestNS, UID: branchLoopUID},
	}
}

// branchTestScheme builds the scheme newJproxyTestClient uses (coxswain +
// client-go; the KubeArmor GVK is NOT registered — unstructured KAPs pass
// through the fake client directly).
func branchTestScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	s := runtime.NewScheme()
	if err := clientgoscheme.AddToScheme(s); err != nil {
		t.Fatalf("add client-go scheme: %v", err)
	}
	if err := coxv1alpha1.AddToScheme(s); err != nil {
		t.Fatalf("add coxswain scheme: %v", err)
	}
	return s
}

// newBranchKapt builds a KubeArmorPolicy at the given name with the KubeArmor
// GVK and (optionally) a single owner reference. owner is nil for an unowned
// KAP.
func newBranchKapt(name string, owner *metav1.OwnerReference) *unstructured.Unstructured {
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(KubeArmorGVK)
	obj.SetName(name)
	obj.SetNamespace(branchTestNS)
	if owner != nil {
		obj.SetOwnerReferences([]metav1.OwnerReference{*owner})
	}
	if err := unstructured.SetNestedMap(obj.Object, map[string]any{
		"action": "Block",
		"selector": map[string]any{
			KaptMatchLabelsKey: map[string]any{branchTestLoopName: "x"},
		},
	}, "spec"); err != nil {
		panic(err)
	}
	return obj
}

// loopKaptOwner builds the owner reference marking a KAP as controlled by the
// branch test Loop.
func loopKaptOwner() *metav1.OwnerReference {
	return &metav1.OwnerReference{
		APIVersion: "coxswain.io/v1alpha1",
		Kind:       "Loop",
		Name:       branchTestLoopName,
		UID:        branchLoopUID,
		Controller: &branchTrue,
	}
}

// foreignKaptOwner builds an owner reference for a KAP NOT controlled by the
// Loop (I2 foreign object).
func foreignKaptOwner() *metav1.OwnerReference {
	return &metav1.OwnerReference{
		APIVersion: "v1",
		Kind:       branchForeignKind,
		Name:       "someone-else",
		UID:        branchForeignUID,
		Controller: &branchTrue,
	}
}

// newBranchClient builds a fake client seeded with objs and with the given
// Get/Create/Delete interceptors applied to KubeArmorPolicy GVK objects (nil
// = pass through). This is the per-test error-injection stand-in for the
// apiserver's Get/Create/Delete failures the cleanup branches must wrap or
// tolerate. delFn is exercised by the egress/judge "Delete error" and "Delete
// NotFound" specs, which inject the delete failure through the interceptor.
func newBranchClient(t *testing.T, objs []client.Object, getFn, createFn, delFn func(context.Context, client.WithWatch) error) client.Client {
	t.Helper()
	icpt := interceptor.Funcs{}
	if getFn != nil {
		icpt.Get = func(ctx context.Context, c client.WithWatch, key client.ObjectKey, obj client.Object, _ ...client.GetOption) error {
			if isKaptObj(obj) {
				return getFn(ctx, c)
			}
			return c.Get(ctx, key, obj)
		}
	}
	if createFn != nil {
		icpt.Create = func(ctx context.Context, c client.WithWatch, obj client.Object, _ ...client.CreateOption) error {
			if isKaptObj(obj) {
				return createFn(ctx, c)
			}
			return c.Create(ctx, obj)
		}
	}
	if delFn != nil {
		icpt.Delete = func(ctx context.Context, c client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
			if isKaptObj(obj) {
				return delFn(ctx, c)
			}
			return c.Delete(ctx, obj)
		}
	}
	return fake.NewClientBuilder().
		WithScheme(branchTestScheme(t)).
		WithObjects(objs...).
		WithInterceptorFuncs(icpt).
		Build()
}

// withDeleteError wraps a plain fake client so Kapt Deletes return err (the
// Get/Delete/Update/List pass through). Used for the "Delete error -> wrapped"
// and "Delete NotFound -> tolerated" branches.
func withDeleteError(t *testing.T, err error, objs ...client.Object) client.Client {
	t.Helper()
	return fake.NewClientBuilder().
		WithScheme(branchTestScheme(t)).
		WithObjects(objs...).
		WithInterceptorFuncs(interceptor.Funcs{
			Delete: func(ctx context.Context, c client.WithWatch, obj client.Object, _ ...client.DeleteOption) error {
				if isKaptObj(obj) {
					return err
				}
				return c.Delete(ctx, obj)
			},
		}).
		Build()
}

// seedControlled / seedForeign build and create a KAP at name controlled /
// foreign to the branch test Loop.
func seedControlled(t *testing.T, cl client.Client, name string) {
	t.Helper()
	if err := cl.Create(context.Background(), newBranchKapt(name, loopKaptOwner())); err != nil {
		t.Fatalf("seed controlled KAP %s: %v", name, err)
	}
}

func seedForeign(t *testing.T, cl client.Client, name string) {
	t.Helper()
	if err := cl.Create(context.Background(), newBranchKapt(name, foreignKaptOwner())); err != nil {
		t.Fatalf("seed foreign KAP %s: %v", name, err)
	}
}

// kaptExists reports whether a KAP with the given name exists on the client.
func kaptExists(t *testing.T, cl client.Client, name string) bool {
	t.Helper()
	obj := &unstructured.Unstructured{}
	obj.SetGroupVersionKind(KubeArmorGVK)
	return cl.Get(context.Background(), client.ObjectKey{Namespace: branchTestNS, Name: name}, obj) == nil
}

// setToolSelector sets the tool-proxy selector on a KAP so listToolKaptNames
// discovers it (component=tool-proxy + tool-proxy-for=<loop> + tool=<tool>).
func setToolSelector(t *testing.T, obj *unstructured.Unstructured, tool string) {
	t.Helper()
	sel := map[string]any{
		KaptMatchLabelsKey: map[string]any{
			policy.ComponentLabelKey:     policy.ComponentToolProxyLabel,
			"coxswain.io/tool-proxy-for": branchTestLoopName,
			"coxswain.io/tool":           tool,
		},
	}
	if err := unstructured.SetNestedMap(obj.Object, sel, "spec", KaptSelectorKey); err != nil {
		t.Fatalf("set tool selector: %v", err)
	}
}

const modelKaptName = "coxswain-" + branchTestLoopName + "-proxy"

// ---- cleanupModelProxyKapt (0% -> all branches) ----

func TestCleanupModelProxyKaptBranches(t *testing.T) {
	t.Run("KAP absent (NotFound): nil, no delete", func(t *testing.T) {
		e := &KubeArmorEnforcer{Client: newJproxyTestClient(t)}
		if err := e.cleanupModelProxyKapt(context.Background(), branchLoop()); err != nil {
			t.Fatalf("absent KAP must be a no-op, got: %v", err)
		}
	})

	t.Run("Get no-match + AllowUnenforced=true: tolerated (nil)", func(t *testing.T) {
		e := &KubeArmorEnforcer{Client: newNoKaptClient(t), AllowUnenforced: true}
		if err := e.cleanupModelProxyKapt(context.Background(), branchLoop()); err != nil {
			t.Fatalf("no-match under --allow-unenforced must be tolerated, got: %v", err)
		}
	})

	t.Run("Get no-match + AllowUnenforced=false: loud error", func(t *testing.T) {
		e := &KubeArmorEnforcer{Client: newNoKaptClient(t), AllowUnenforced: false}
		err := e.cleanupModelProxyKapt(context.Background(), branchLoop())
		if err == nil {
			t.Fatal("no-match without --allow-unenforced must be a loud error")
		}
		if !strings.Contains(err.Error(), "get model proxy KubeArmorPolicy") || !meta.IsNoMatchError(errors.Unwrap(err)) {
			t.Fatalf("expected a wrapped get-model-proxy no-match error, got: %v", err)
		}
	})

	t.Run("other Get error: wrapped", func(t *testing.T) {
		boom := errors.New("get exploded")
		e := &KubeArmorEnforcer{Client: newBranchClient(t, nil, func(context.Context, client.WithWatch) error { return boom }, nil, nil)}
		err := e.cleanupModelProxyKapt(context.Background(), branchLoop())
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), "get model proxy KubeArmorPolicy") {
			t.Fatalf("expected wrapped get error %v, got: %v", boom, err)
		}
	})

	t.Run("KAP foreign (not controlled): left alone, nil", func(t *testing.T) {
		cl := newJproxyTestClient(t)
		seedForeign(t, cl, modelKaptName)
		e := &KubeArmorEnforcer{Client: cl}
		if err := e.cleanupModelProxyKapt(context.Background(), branchLoop()); err != nil {
			t.Fatalf("foreign KAP must be left alone (nil), got: %v", err)
		}
		if !kaptExists(t, cl, modelKaptName) {
			t.Fatal("foreign KAP must NOT be deleted")
		}
	})

	t.Run("KAP controlled: deleted", func(t *testing.T) {
		cl := newJproxyTestClient(t)
		seedControlled(t, cl, modelKaptName)
		e := &KubeArmorEnforcer{Client: cl}
		if err := e.cleanupModelProxyKapt(context.Background(), branchLoop()); err != nil {
			t.Fatalf("controlled KAP must be deleted (nil), got: %v", err)
		}
		if kaptExists(t, cl, modelKaptName) {
			t.Fatal("controlled KAP must be deleted")
		}
	})

	t.Run("Delete error (non-NotFound): wrapped", func(t *testing.T) {
		boom := errors.New("delete exploded")
		e := &KubeArmorEnforcer{Client: withDeleteError(t, boom, newBranchKapt(modelKaptName, loopKaptOwner()))}
		err := e.cleanupModelProxyKapt(context.Background(), branchLoop())
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), "delete model proxy KubeArmorPolicy") {
			t.Fatalf("expected wrapped delete error %v, got: %v", boom, err)
		}
	})

	t.Run("Delete NotFound: tolerated", func(t *testing.T) {
		nf := apierrors.NewNotFound(kaptGVR, modelKaptName)
		e := &KubeArmorEnforcer{Client: withDeleteError(t, nf, newBranchKapt(modelKaptName, loopKaptOwner()))}
		if err := e.cleanupModelProxyKapt(context.Background(), branchLoop()); err != nil {
			t.Fatalf("Delete NotFound must be tolerated, got: %v", err)
		}
	})
}

// ---- cleanupStaleToolKapt (11.8% -> branches) ----

const staleToolName = "staletool"

func TestCleanupStaleToolKaptBranches(t *testing.T) {
	staleName := "coxswain-" + branchTestLoopName + "-tool-" + staleToolName

	t.Run("stale controlled tool KAP: deleted", func(t *testing.T) {
		obj := newBranchKapt(staleName, loopKaptOwner())
		setToolSelector(t, obj, staleToolName)
		e := &KubeArmorEnforcer{Client: newBranchClient(t, []client.Object{obj}, nil, nil, nil)}
		// expected has no entry for staleToolName -> it is stale.
		if err := e.cleanupStaleToolKapt(context.Background(), branchLoop(), map[string]bool{}); err != nil {
			t.Fatalf("stale controlled tool KAP must be deleted (nil), got: %v", err)
		}
		if kaptExists(t, e.Client, staleName) {
			t.Fatal("stale controlled tool KAP must be deleted")
		}
	})

	t.Run("stale foreign tool KAP: left alone", func(t *testing.T) {
		obj := newBranchKapt(staleName, foreignKaptOwner())
		setToolSelector(t, obj, staleToolName)
		e := &KubeArmorEnforcer{Client: newBranchClient(t, []client.Object{obj}, nil, nil, nil)}
		if err := e.cleanupStaleToolKapt(context.Background(), branchLoop(), map[string]bool{}); err != nil {
			t.Fatalf("stale foreign tool KAP must be left alone (nil), got: %v", err)
		}
		if !kaptExists(t, e.Client, staleName) {
			t.Fatal("stale foreign tool KAP must NOT be deleted")
		}
	})

	t.Run("non-stale tool KAP (in expected): not deleted", func(t *testing.T) {
		obj := newBranchKapt(staleName, loopKaptOwner())
		setToolSelector(t, obj, staleToolName)
		e := &KubeArmorEnforcer{Client: newBranchClient(t, []client.Object{obj}, nil, nil, nil)}
		// expected HAS the tool -> not stale -> skipped.
		if err := e.cleanupStaleToolKapt(context.Background(), branchLoop(), map[string]bool{staleToolName: true}); err != nil {
			t.Fatalf("non-stale tool KAP must be skipped (nil), got: %v", err)
		}
		if !kaptExists(t, e.Client, staleName) {
			t.Fatal("non-stale (expected) tool KAP must NOT be deleted")
		}
	})

	t.Run("Get NotFound: skipped (nil)", func(t *testing.T) {
		// The lister names the tool (so the Get is reached) but the KAP object
		// is a no-op NotFound: pin the "Get NotFound -> continue" branch by
		// returning a NotFound Get for the KAP GVK while leaving List working.
		obj := newBranchKapt(staleName, loopKaptOwner())
		setToolSelector(t, obj, staleToolName)
		nf := apierrors.NewNotFound(kaptGVR, staleName)
		cl := newBranchClient(t, []client.Object{obj},
			func(context.Context, client.WithWatch) error { return nf },
			nil, nil)
		e := &KubeArmorEnforcer{Client: cl}
		if err := e.cleanupStaleToolKapt(context.Background(), branchLoop(), map[string]bool{}); err != nil {
			t.Fatalf("Get NotFound must be skipped (nil), got: %v", err)
		}
	})

	t.Run("Get no-match + AllowUnenforced: skipped (nil)", func(t *testing.T) {
		obj := newBranchKapt(staleName, loopKaptOwner())
		setToolSelector(t, obj, staleToolName)
		noKindMatch := &meta.NoKindMatchError{GroupKind: KubeArmorGVK.GroupKind(), SearchedVersions: []string{KubeArmorGVK.Version}}
		cl := newBranchClient(t, []client.Object{obj},
			func(context.Context, client.WithWatch) error { return noKindMatch },
			nil, nil)
		e := &KubeArmorEnforcer{Client: cl, AllowUnenforced: true}
		if err := e.cleanupStaleToolKapt(context.Background(), branchLoop(), map[string]bool{}); err != nil {
			t.Fatalf("Get no-match under --allow-unenforced must be skipped (nil), got: %v", err)
		}
	})

	t.Run("second distinct stale controlled tool KAP: deleted (tool param)", func(t *testing.T) {
		// A second, DISTINCT tool name (not the staleToolName const) proves the
		// setToolSelector tool param is load-bearing (the unparam finding at
		// L214): a distinct stale controlled tool is also caught and deleted.
		secondTool := "secondtool"
		secondName := "coxswain-" + branchTestLoopName + "-tool-" + secondTool
		obj := newBranchKapt(secondName, loopKaptOwner())
		setToolSelector(t, obj, secondTool)
		e := &KubeArmorEnforcer{Client: newBranchClient(t, []client.Object{obj}, nil, nil, nil)}
		if err := e.cleanupStaleToolKapt(context.Background(), branchLoop(), map[string]bool{}); err != nil {
			t.Fatalf("second stale controlled tool KAP must be deleted (nil), got: %v", err)
		}
		if kaptExists(t, e.Client, secondName) {
			t.Fatal("second stale controlled tool KAP must be deleted")
		}
	})
}

// ---- cleanupEgressProxyKapt / cleanupJudgeProxyKapt: missing branches ----

const egressKaptName = "coxswain-" + branchTestLoopName + "-egress-proxy"
const judgeKaptName = "coxswain-" + branchTestLoopName + "-jproxy"

func TestCleanupEgressProxyKaptBranches(t *testing.T) {
	t.Run("KAP foreign: left alone, nil", func(t *testing.T) {
		cl := newJproxyTestClient(t)
		seedForeign(t, cl, egressKaptName)
		e := &KubeArmorEnforcer{Client: cl}
		if err := e.cleanupEgressProxyKapt(context.Background(), branchLoop()); err != nil {
			t.Fatalf("foreign egress KAP must be left alone (nil), got: %v", err)
		}
		if !kaptExists(t, cl, egressKaptName) {
			t.Fatal("foreign egress KAP must NOT be deleted")
		}
	})

	t.Run("KAP controlled: deleted", func(t *testing.T) {
		cl := newJproxyTestClient(t)
		seedControlled(t, cl, egressKaptName)
		e := &KubeArmorEnforcer{Client: cl}
		if err := e.cleanupEgressProxyKapt(context.Background(), branchLoop()); err != nil {
			t.Fatalf("controlled egress KAP must be deleted (nil), got: %v", err)
		}
		if kaptExists(t, cl, egressKaptName) {
			t.Fatal("controlled egress KAP must be deleted")
		}
	})

	t.Run("other Get error: wrapped", func(t *testing.T) {
		boom := errors.New("get exploded")
		e := &KubeArmorEnforcer{Client: newBranchClient(t, nil, func(context.Context, client.WithWatch) error { return boom }, nil, nil)}
		err := e.cleanupEgressProxyKapt(context.Background(), branchLoop())
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), "get egress proxy KubeArmorPolicy") {
			t.Fatalf("expected wrapped get error %v, got: %v", boom, err)
		}
	})

	t.Run("Delete error (non-NotFound): wrapped", func(t *testing.T) {
		boom := errors.New("delete exploded")
		// delFn interceptor injects the Delete error the branch must wrap
		// (exercises the newBranchClient delFn param, the unparam finding at
		// L135).
		e := &KubeArmorEnforcer{Client: newBranchClient(t,
			[]client.Object{newBranchKapt(egressKaptName, loopKaptOwner())},
			nil, nil, func(context.Context, client.WithWatch) error { return boom })}
		err := e.cleanupEgressProxyKapt(context.Background(), branchLoop())
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), "delete egress proxy KubeArmorPolicy") {
			t.Fatalf("expected wrapped delete error %v, got: %v", boom, err)
		}
	})

	t.Run("Delete NotFound: tolerated", func(t *testing.T) {
		nf := apierrors.NewNotFound(kaptGVR, egressKaptName)
		e := &KubeArmorEnforcer{Client: withDeleteError(t, nf, newBranchKapt(egressKaptName, loopKaptOwner()))}
		if err := e.cleanupEgressProxyKapt(context.Background(), branchLoop()); err != nil {
			t.Fatalf("Delete NotFound must be tolerated, got: %v", err)
		}
	})
}

func TestCleanupJudgeProxyKaptBranches(t *testing.T) {
	t.Run("KAP foreign: left alone, nil", func(t *testing.T) {
		cl := newJproxyTestClient(t)
		seedForeign(t, cl, judgeKaptName)
		e := &KubeArmorEnforcer{Client: cl}
		if err := e.cleanupJudgeProxyKapt(context.Background(), branchLoop()); err != nil {
			t.Fatalf("foreign judge KAP must be left alone (nil), got: %v", err)
		}
		if !kaptExists(t, cl, judgeKaptName) {
			t.Fatal("foreign judge KAP must NOT be deleted")
		}
	})

	t.Run("KAP controlled: deleted", func(t *testing.T) {
		cl := newJproxyTestClient(t)
		seedControlled(t, cl, judgeKaptName)
		e := &KubeArmorEnforcer{Client: cl}
		if err := e.cleanupJudgeProxyKapt(context.Background(), branchLoop()); err != nil {
			t.Fatalf("controlled judge KAP must be deleted (nil), got: %v", err)
		}
		if kaptExists(t, cl, judgeKaptName) {
			t.Fatal("controlled judge KAP must be deleted")
		}
	})

	t.Run("other Get error: wrapped", func(t *testing.T) {
		boom := errors.New("get exploded")
		e := &KubeArmorEnforcer{Client: newBranchClient(t, nil, func(context.Context, client.WithWatch) error { return boom }, nil, nil)}
		err := e.cleanupJudgeProxyKapt(context.Background(), branchLoop())
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), "get Judge proxy KubeArmorPolicy") {
			t.Fatalf("expected wrapped get error %v, got: %v", boom, err)
		}
	})

	t.Run("Delete error (non-NotFound): wrapped", func(t *testing.T) {
		boom := errors.New("delete exploded")
		e := &KubeArmorEnforcer{Client: withDeleteError(t, boom, newBranchKapt(judgeKaptName, loopKaptOwner()))}
		err := e.cleanupJudgeProxyKapt(context.Background(), branchLoop())
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), "delete Judge proxy KubeArmorPolicy") {
			t.Fatalf("expected wrapped delete error %v, got: %v", boom, err)
		}
	})

	t.Run("Delete NotFound: tolerated (delFn interceptor)", func(t *testing.T) {
		// A second, distinct non-nil delFn injection (a NotFound delete, which
		// the branch tolerates) so the newBranchClient delFn param has a
		// second exercising call site (unparam finding at L135).
		nf := apierrors.NewNotFound(kaptGVR, judgeKaptName)
		e := &KubeArmorEnforcer{Client: newBranchClient(t,
			[]client.Object{newBranchKapt(judgeKaptName, loopKaptOwner())},
			nil, nil, func(context.Context, client.WithWatch) error { return nf })}
		if err := e.cleanupJudgeProxyKapt(context.Background(), branchLoop()); err != nil {
			t.Fatalf("Delete NotFound must be tolerated, got: %v", err)
		}
	})
}

// ---- createOrUpdateKapt (68.2% -> missing branches) ----

func TestCreateOrUpdateKaptBranches(t *testing.T) {
	agentKaptName := "coxswain-" + branchTestLoopName

	t.Run("Get no-match + AllowUnenforced=true: nil no-op", func(t *testing.T) {
		e := &KubeArmorEnforcer{Client: newNoKaptClient(t), AllowUnenforced: true}
		if err := e.createOrUpdateKapt(context.Background(), branchLoop(), newBranchKapt(agentKaptName, nil)); err != nil {
			t.Fatalf("no-match create under --allow-unenforced must be a no-op, got: %v", err)
		}
	})

	t.Run("Get no-match + AllowUnenforced=false: loud error naming the CRD", func(t *testing.T) {
		e := &KubeArmorEnforcer{Client: newNoKaptClient(t), AllowUnenforced: false}
		err := e.createOrUpdateKapt(context.Background(), branchLoop(), newBranchKapt(agentKaptName, nil))
		if err == nil {
			t.Fatal("no-match create without --allow-unenforced must be a loud error")
		}
		if !strings.Contains(err.Error(), "KubeArmor CRD not installed") {
			t.Fatalf("error must name the missing KubeArmor CRD, got: %v", err)
		}
	})

	t.Run("existing foreign object: ErrForeignKapt sentinel", func(t *testing.T) {
		cl := newJproxyTestClient(t)
		seedForeign(t, cl, agentKaptName)
		e := &KubeArmorEnforcer{Client: cl}
		err := e.createOrUpdateKapt(context.Background(), branchLoop(), newBranchKapt(agentKaptName, nil))
		if !errors.Is(err, ErrForeignKapt) {
			t.Fatalf("expected ErrForeignKapt sentinel, got: %v", err)
		}
		if !kaptExists(t, cl, agentKaptName) {
			t.Fatal("foreign object must be left untouched")
		}
	})

	t.Run("create path sets the controller reference", func(t *testing.T) {
		cl := newJproxyTestClient(t)
		e := &KubeArmorEnforcer{Client: cl}
		loop := branchLoop()
		obj := newBranchKapt(agentKaptName, nil)
		if err := e.createOrUpdateKapt(context.Background(), loop, obj); err != nil {
			t.Fatalf("createOrUpdateKapt create path: %v", err)
		}
		got := &unstructured.Unstructured{}
		got.SetGroupVersionKind(KubeArmorGVK)
		if err := cl.Get(context.Background(), client.ObjectKey{Namespace: branchTestNS, Name: agentKaptName}, got); err != nil {
			t.Fatalf("get created KAP: %v", err)
		}
		if !metav1.IsControlledBy(got, loop) {
			t.Fatal("created KAP must carry the Loop controller reference (owner ref)")
		}
	})

	t.Run("create error: wrapped (createFn interceptor)", func(t *testing.T) {
		// Empty client (no seeded KAP) so the Create path is taken; the
		// createFn interceptor injects the Create error the branch must wrap.
		// This pins the load-bearing create-error wrap AND uses the
		// newBranchClient createFn param (the unparam finding at L135).
		boom := errors.New("create exploded")
		e := &KubeArmorEnforcer{Client: newBranchClient(t, nil, nil, func(context.Context, client.WithWatch) error { return boom }, nil)}
		err := e.createOrUpdateKapt(context.Background(), branchLoop(), newBranchKapt(agentKaptName, nil))
		if !errors.Is(err, boom) || !strings.Contains(err.Error(), "create KubeArmorPolicy "+agentKaptName) {
			t.Fatalf("expected wrapped create error %v, got: %v", boom, err)
		}
	})
}

// ---- BPFNodeAffinity / KaptSpecHash (0% -> table specs) ----

func TestBPFNodeAffinityBranches(t *testing.T) {
	t.Run("AllowUnenforced: nil", func(t *testing.T) {
		e := &KubeArmorEnforcer{AllowUnenforced: true}
		if a := e.BPFNodeAffinity(); a != nil {
			t.Fatalf("AllowUnenforced must yield a nil affinity, got: %v", a)
		}
	})

	t.Run("default: required nodeSelectorTerms with the bpf-lsm label", func(t *testing.T) {
		e := &KubeArmorEnforcer{}
		a := e.BPFNodeAffinity()
		if a == nil || a.NodeAffinity == nil {
			t.Fatal("expected a non-nil NodeAffinity")
		}
		req := a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution
		if req == nil || len(req.NodeSelectorTerms) != 1 {
			t.Fatalf("expected exactly one required nodeSelectorTerm, got: %+v", req)
		}
		terms := req.NodeSelectorTerms[0].MatchExpressions
		if len(terms) != 1 {
			t.Fatalf("expected one match expression, got %d", len(terms))
		}
		if terms[0].Key != "kubearmor.io/enforcer" || terms[0].Operator != "In" || len(terms[0].Values) != 1 || terms[0].Values[0] != "bpf" {
			t.Fatalf("default affinity = %+v, want kubearmor.io/enforcer In [bpf]", terms[0])
		}
	})

	t.Run("custom BPFLabel/BPFLabelValue honoured", func(t *testing.T) {
		e := &KubeArmorEnforcer{BPFLabel: "custom/bpf", BPFLabelValue: "on"}
		a := e.BPFNodeAffinity()
		terms := a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms[0].MatchExpressions
		if terms[0].Key != "custom/bpf" || terms[0].Values[0] != "on" {
			t.Fatalf("custom affinity = %+v, want custom/bpf In [on]", terms[0])
		}
	})
}

func TestKaptSpecHashBranches(t *testing.T) {
	t.Run("same spec in -> same hash; changed spec -> different hash", func(t *testing.T) {
		h1 := kaptSpecHash(map[string]any{"a": 1})
		h2 := kaptSpecHash(map[string]any{"a": 1})
		h3 := kaptSpecHash(map[string]any{"a": 2})
		if h1 != h2 {
			t.Fatalf("same spec must hash identically: %q vs %q", h1, h2)
		}
		if h1 == h3 {
			t.Fatalf("changed spec must hash differently: %q", h1)
		}
	})

	t.Run("unhashable spec -> 'unhashable'", func(t *testing.T) {
		if got := kaptSpecHash(make(chan int)); got != "unhashable" {
			t.Fatalf("unhashable spec must return 'unhashable', got: %q", got)
		}
	})

	t.Run("KaptSpecHash wrapper stable across identical inputs", func(t *testing.T) {
		e := newJproxyEnforcer(t, newJproxyTestClient(t))
		p := policy.EffectivePolicy{Exec: []string{"git"}, Network: []string{"example.com:443"}}
		a := e.KaptSpecHash(branchLoop(), p)
		b := e.KaptSpecHash(branchLoop(), p)
		if a == "" || a != b {
			t.Fatalf("KaptSpecHash must be non-empty and stable for identical inputs: %q vs %q", a, b)
		}
	})
}

// kaptGVR is the GroupVersionResource of a KubeArmorPolicy (used to build
// NotFound errors for the Delete-NotFound branch specs).
var kaptGVR = schema.GroupResource{Group: KubeArmorGVK.Group, Resource: strings.ToLower(KubeArmorGVK.Kind) + "s"}
