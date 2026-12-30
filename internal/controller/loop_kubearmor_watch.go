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
	"context"
	"fmt"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/sets"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/controller-runtime/pkg/source"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/engine"
	"github.com/papawattu/coxswain/internal/policy"
)

// NewKubeArmorPods returns a cluster whose cache holds only the KubeArmor agent
// pods. The pod cache of the manager holds only the proxies of the Loops. The
// caller adds it to the manager, which starts it.
func NewKubeArmorPods(cfg *rest.Config, scheme *runtime.Scheme, namespace, label string) (cluster.Cluster, error) {
	selector, err := labels.Parse(label)
	if err != nil {
		return nil, fmt.Errorf("parse the label of the KubeArmor pods %q: %w", label, err)
	}
	return cluster.New(cfg, func(o *cluster.Options) {
		o.Scheme = scheme
		o.Cache.DefaultNamespaces = map[string]cache.Config{namespace: {LabelSelector: selector}}
	})
}

// kubeArmorPodSource gives the Loops a pass when a KubeArmor pod changes (T-212).
// Without it nothing at KubeArmor starts a pass, and an agent could go on for long
// after a restart.
func (r *LoopReconciler) kubeArmorPodSource(c cache.Cache) source.Source {
	return source.Kind(c, client.Object(&corev1.Pod{}), handler.EnqueueRequestsFromMapFunc(r.kubeArmorPodToLoopRequests))
}

// kubeArmorPodToLoopRequests names the Loops that a change of a KubeArmor pod
// concerns: those with a sandbox pod on its node, and those that the operator holds
// because the engine does not enforce. The others get no pass, because the gate
// holds every Loop that has a pass while KubeArmor on any node is not Ready. A Loop
// that runs in learn mode is one of the others: its condition is False too, but with
// the reason AuditOnly, and a held one has another reason.
func (r *LoopReconciler) kubeArmorPodToLoopRequests(ctx context.Context, obj client.Object) []reconcile.Request {
	log := logf.FromContext(ctx)
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return nil
	}
	loops := sets.New[types.NamespacedName]()
	if pod.Spec.NodeName != "" {
		var reader client.Reader = r
		if r.apiReader != nil {
			reader = r.apiReader // the cache of the manager has no sandbox pods
		}
		sandboxPods := &corev1.PodList{}
		list := func() error {
			return reader.List(ctx, sandboxPods, client.MatchingFields{"spec.nodeName": pod.Spec.NodeName},
				client.MatchingLabels{policy.ComponentLabelKey: policy.ComponentAgentLabel})
		}
		// A running Loop has no regular pass, so a failed list gets a second try.
		err := list()
		if err != nil {
			err = list()
		}
		if err != nil {
			log.Error(err, "Could not list the sandbox pods on the node of a KubeArmor pod", "node", pod.Spec.NodeName)
		}
		for i := range sandboxPods.Items {
			if name := sandboxPods.Items[i].Labels["coxswain.io/loop"]; name != "" {
				loops.Insert(types.NamespacedName{Namespace: sandboxPods.Items[i].Namespace, Name: name})
			}
		}
	}
	list := &coxv1alpha1.LoopList{}
	if err := r.List(ctx, list); err != nil {
		log.Error(err, "Could not list the Loops for a change of a KubeArmor pod", "pod", pod.Name)
	}
	for i := range list.Items {
		loop := &list.Items[i]
		cond := meta.FindStatusCondition(loop.Status.Conditions, PolicyEnforcedCondition)
		if cond != nil && cond.Status != metav1.ConditionTrue && cond.Reason != engine.ReasonAuditOnly && !isTerminalPhase(loop.Status.Phase) {
			loops.Insert(client.ObjectKeyFromObject(loop))
		}
	}
	requests := make([]reconcile.Request, 0, loops.Len())
	for name := range loops {
		requests = append(requests, reconcile.Request{NamespacedName: name})
	}
	return requests
}

// NewKubeArmorConfigMaps returns a cluster whose cache holds only the
// ConfigMaps of the KubeArmor agent namespace (T-216, PLAN §1 part e): the
// posture lives in the kubearmor-config ConfigMap, and a change to it must
// start a pass. The caller adds it to the manager, which starts it. The cache
// is namespace-scoped because the posture ConfigMap is read by name in the
// agent namespace; only the ConfigMap informer starts, because that is the
// only kind the watch below registers.
func NewKubeArmorConfigMaps(cfg *rest.Config, scheme *runtime.Scheme, namespace string) (cluster.Cluster, error) {
	return cluster.New(cfg, func(o *cluster.Options) {
		o.Scheme = scheme
		o.Cache.DefaultNamespaces = map[string]cache.Config{namespace: {}}
	})
}

// kubeArmorConfigMapSource gives the enforcing Loops a pass when the posture
// ConfigMap changes (T-216, PLAN §1 part e, spec 14). Without it a posture flip
// to a non-blocking value is only seen on an unrelated reconcile or on the
// per-minute floor, and a running agent goes on enforcing a posture the cluster
// no longer holds.
func (r *LoopReconciler) kubeArmorConfigMapSource(c cache.Cache) source.Source {
	return source.Kind(c, client.Object(&corev1.ConfigMap{}), handler.EnqueueRequestsFromMapFunc(r.kubeArmorConfigMapToLoopRequests))
}

// kubeArmorConfigMapToLoopRequests names the Loops that a change of the posture
// ConfigMap concerns: the non-terminal Loops whose PolicyEnforced condition is
// True. Those are the Loops whose posture check runs on every pass, so a flip
// to a non-blocking posture must stop them at once. The held Loops (condition
// False with a posture reason) have their own bounded window, and the
// learn-mode Loops (reason AuditOnly) skip the posture check, so neither needs
// the pass.
func (r *LoopReconciler) kubeArmorConfigMapToLoopRequests(ctx context.Context, obj client.Object) []reconcile.Request {
	cm, ok := obj.(*corev1.ConfigMap)
	if !ok || cm.Name != engine.KubearmorConfigName {
		return nil
	}
	list := &coxv1alpha1.LoopList{}
	if err := r.List(ctx, list); err != nil {
		logf.FromContext(ctx).Error(err, "Could not list the Loops for a change of the posture ConfigMap", "configmap", cm.Name)
	}
	requests := make([]reconcile.Request, 0, len(list.Items))
	for i := range list.Items {
		loop := &list.Items[i]
		if isTerminalPhase(loop.Status.Phase) {
			continue
		}
		cond := meta.FindStatusCondition(loop.Status.Conditions, PolicyEnforcedCondition)
		if cond != nil && cond.Status == metav1.ConditionTrue {
			requests = append(requests, reconcile.Request{NamespacedName: client.ObjectKeyFromObject(loop)})
		}
	}
	return requests
}
