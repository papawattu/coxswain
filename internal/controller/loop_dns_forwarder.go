package controller

// I284 part 2 / D146 (a): the per-Loop DNS forwarder (docs/I284B-DNS-FORWARDER.md,
// ADR-0007 revision 3). This file is the forwarder's CONTROL PLANE: the per-Loop
// forwarder pod, Service and NetworkPolicy, and the DNSForwarderNotReady
// condition (the ModelProxyNotReady pattern, F84). The forwarder DATA PLANE (the
// cmd/dns-forwarder binary: records every query, forwards the names of its list to
// the cluster DNS and refuses all others) is in cmd/dns-forwarder; the list, the Q4
// audit envelope + coalescer are in internal/dnsforwarder; the relay integration (the
// source, label + parser) is in internal/alerts.
//
// The sandbox and the verify Job resolve through the forwarder: their
// dnsPolicy is None and their dnsConfig carries the forwarder Service's
// ClusterIP as the ONLY nameserver plus the ClusterFirst searches and
// ndots:1 (the kubelet injects nothing under dnsPolicy None). The netpol
// fence makes that the ONLY DNS route — the direct kube-dns route is
// blocked, so the sandbox's DNS is observable (the forwarder records it)
// and the KubeArmorPolicy's matchDNSQueries has a DNS route of its own
// (KubeArmor's audit is not a route).
//
// Readiness is a single fact (dnsForwarderReadiness: the Service's ClusterIP
// plus an owned, Ready forwarder pod with the current list) read by the sandbox gate, the verify
// gate and the DNSForwarderNotReady condition's single write site
// (ensureDNSForwarder) — the condition cannot flap, and the gates cannot
// pass on a ClusterIP whose pod is absent or foreign.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"

	"github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
	"github.com/papawattu/coxswain/internal/dnsforwarder"
	"github.com/papawattu/coxswain/internal/policy"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
)

// The forwarder's ports. The forwarder pod listens on dnsForwarderPort
// (a NON-privileged port, so the pod can run non-root, uid 65534 — consistent
// with every other coxswain pod). The Service exposes the standard DNS port
// (dnsForwarderServicePort, 53) and forwards to the pod's port; the sandbox's
// and verify's dnsConfig names the Service's ClusterIP (the resolver uses
// port 53 by default), so the Service VIP 53 reaches the pod's 5353.
const (
	dnsForwarderPort        = 5353
	dnsForwarderServicePort = 53
)

// dnsForwarderComponent is the forwarder pod's component label value
// (disjoint from the agent, egress-proxy and model-proxy component labels —
// the forwarder must not carry coxswain.io/loop or the agent component label,
// or the agent's exec/network rules would bind to it). It aliases
// policy.ComponentDNSForwarderLabel so the label and the operator's scoped
// cache selector (policy.ProxyComponentSelector) cannot drift apart: the
// forwarder must be in the selector, or the cached Get misses and every
// reconcile falls through to Create (AlreadyExists) — the I42b cache-miss
// storm, re-found for the forwarder in the I284B kind acceptance.
const dnsForwarderComponent = policy.ComponentDNSForwarderLabel

// dnsForwarderBinaryPath is the forwarder binary's path in the operator image
// (the Dockerfile builds it, like coxswain-memory-write). The forwarder pod
// runs it as its entrypoint (the operator image carries every cmd/ binary).
const dnsForwarderBinaryPath = "/usr/local/bin/coxswain-dns-forwarder"

// dnsForwarderPodName returns the forwarder pod name for a Loop
// (coxswain-dns-<loop>, per the design note; truncated+hashed for the
// near-max names via derivedName).
func dnsForwarderPodName(loopName string) string { return derivedName(loopName, "-dns") }

// dnsForwarderServiceName returns the forwarder Service name for a Loop.
func dnsForwarderServiceName(loopName string) string { return derivedName(loopName, "-dns") }

// dnsForwarderLabels returns the forwarder pod + Service labels. Disjoint from
// the agent pod labels (no coxswain.io/loop, no agent component) so the
// agent's exec/network rules never bind to the forwarder. The
// dns-forwarder-for label is the relay's discovery label (internal/alerts
// DNSForwarderLabel) — the relay maps the forwarder pod to the
// dns-forwarder source by this label.
func dnsForwarderLabels(loopName string) map[string]string {
	return map[string]string{
		labelAppName:             "coxswain-dns-forwarder",
		policy.ComponentLabelKey: dnsForwarderComponent,
		alerts.DNSForwarderLabel: loopName,
	}
}

// mutateDNSForwarderService is the mutateFn for the forwarder Service (the
// F11 pattern: only reset Spec.ClusterIP="" on the CREATE path; on the update
// path the apiserver-assigned ClusterIP is left alone so a no-op reconcile is
// "unchanged", not "updated" — the reconcile storm). The Service exposes the
// standard DNS port (53) on UDP + TCP, forwarding to the pod's
// non-privileged port (5353).
func mutateDNSForwarderService(scheme *runtime.Scheme, loop *v1alpha1.Loop, svcDesired *corev1.Service) error {
	svcDesired.Labels = dnsForwarderLabels(loop.Name)
	svcDesired.Spec.Ports = []corev1.ServicePort{
		{
			Name:       "dns-udp",
			Port:       dnsForwarderServicePort,
			TargetPort: intstr.FromInt32(dnsForwarderPort),
			Protocol:   corev1.ProtocolUDP,
		},
		{
			Name:       "dns-tcp",
			Port:       dnsForwarderServicePort,
			TargetPort: intstr.FromInt32(dnsForwarderPort),
			Protocol:   corev1.ProtocolTCP,
		},
	}
	svcDesired.Spec.Selector = dnsForwarderLabels(loop.Name)
	svcDesired.Spec.Type = corev1.ServiceTypeClusterIP
	if svcDesired.ResourceVersion == "" || svcDesired.Spec.ClusterIP == serviceClusterIPNone {
		svcDesired.Spec.ClusterIP = ""
		svcDesired.Spec.IPFamilyPolicy = &ipFamilyPreferDualStack
		svcDesired.Spec.IPFamilies = nil
	}
	return controllerutil.SetControllerReference(loop, svcDesired, scheme)
}

// buildDNSForwarderPod builds the per-Loop forwarder pod (I284 part 2). The
// pod runs the dns-forwarder binary (the operator image's binary) as
// non-root (uid 65534) on the non-privileged port 5353. The env is the
// forwarder's configuration (DNS_FORWARDER_PORT, LOOP_NAME, LOOP_NAMESPACE);
// the forwarder's OWN /etc/resolv.conf (the default ClusterFirst dnsPolicy)
// names the cluster DNS, which the forwarder dials by IP (its audit is
// readable). It records every query (the cmd/dns-forwarder data plane). The list
// of names that it answers comes from desiredDNSForwarderPod.
func (r *LoopReconciler) buildDNSForwarderPod(loopName, ns string) *corev1.Pod {
	falseP := false
	trueP := true
	uid := int64(65534)
	gid := int64(65534)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dnsForwarderPodName(loopName),
			Namespace: ns,
			Labels:    dnsForwarderLabels(loopName),
		},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: &falseP,
			// ClusterFirst (the default): the forwarder's OWN /etc/resolv.conf
			// names the cluster DNS, which it dials by IP. (Unlike the
			// sandbox/verify, whose dnsPolicy is None + dnsConfig names the
			// forwarder.)
			SecurityContext: &corev1.PodSecurityContext{
				RunAsUser:  &uid,
				RunAsGroup: &gid,
			},
			Containers: []corev1.Container{{
				Name:    dnsForwarderComponent,
				Image:   r.dnsForwarderImage(),
				Command: []string{dnsForwarderBinaryPath},
				// A forwarder that cannot read its list writes why to its log and ends.
				TerminationMessagePolicy: corev1.TerminationMessageFallbackToLogsOnError,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:              resource.MustParse("50m"),
						corev1.ResourceMemory:           resource.MustParse("64Mi"),
						corev1.ResourceEphemeralStorage: resource.MustParse("100Mi"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("5m"),
						corev1.ResourceMemory: resource.MustParse("16Mi"),
					},
				},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &falseP,
					RunAsNonRoot:             &trueP,
					RunAsUser:                &uid,
					RunAsGroup:               &gid,
					ReadOnlyRootFilesystem:   &trueP,
					// P2-4: the same hardening the egress proxy pod carries (PSA
					// restricted): drop every capability and pin the runtime
					// seccomp profile. The forwarder needs no capability (it only
					// binds a UDP/TCP socket and writes to stdout).
					Capabilities:   &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
					SeccompProfile: &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
				Env: []corev1.EnvVar{
					{Name: "DNS_FORWARDER_PORT", Value: fmt.Sprintf("%d", dnsForwarderPort)},
					{Name: envLoopName, Value: loopName},
					{Name: envLoopNS, Value: ns},
				},
				// The forwarder listens on UDP + TCP 5353. A TCP readiness
				// probe on the pod's port (the forwarder listens on TCP too).
				ReadinessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						TCPSocket: &corev1.TCPSocketAction{
							Port: intstr.FromInt32(dnsForwarderPort),
						},
					},
					InitialDelaySeconds: 1,
					PeriodSeconds:       5,
				},
				LivenessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						TCPSocket: &corev1.TCPSocketAction{
							Port: intstr.FromInt32(dnsForwarderPort),
						},
					},
					InitialDelaySeconds: 3,
					PeriodSeconds:       10,
				},
			},
			}},
	}
	// C2 + D101: the forwarder pod carries the CURRENT Loop node placement
	// (it is Loop-scoped infrastructure, like the egress proxy).
	r.applyLoopPlacement(&pod.Spec)
	return pod
}

// dnsForwarderPodSpecHash computes a stable hash of the forwarder pod's
// desired spec (the D33 pattern: hash the spec, store as an annotation,
// delete+recreate on mismatch).
func dnsForwarderPodSpecHash(pod *corev1.Pod) string {
	data, err := json.Marshal(pod.Spec)
	if err != nil {
		return ""
	}
	h := fnv.New32a()
	_, _ = h.Write(data)
	return fmt.Sprintf("%x", h.Sum32())
}

// ensureDNSForwarder ensures the per-Loop DNS forwarder (the Service + the
// pod + the forwarder NetworkPolicy) exists, and surfaces its readiness as
// the DNSForwarderNotReady condition (the ModelProxyNotReady pattern, F84).
// The forwarder ALWAYS runs (every Loop's sandbox + verify resolve through
// it), unlike the egress proxy (which is skipped when the policy has no
// network allows).
func (r *LoopReconciler) ensureDNSForwarder(ctx context.Context, loop *v1alpha1.Loop) error {
	log := logf.FromContext(ctx)
	ns := loop.Namespace
	loopName := loop.Name

	// --- forwarder Service ---
	svcDesired := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      dnsForwarderServiceName(loopName),
			Namespace: ns,
		},
	}
	svcOp, err := controllerutil.CreateOrUpdate(ctx, r.Client, svcDesired, func() error {
		return mutateDNSForwarderService(r.Scheme, loop, svcDesired)
	})
	if err != nil {
		// A stale cached Get can return NotFound while the Service exists: the
		// forwarder is ensured twice per reconcile (before ensureSandbox AND in
		// ensureProxyAndNetPolicies), so one call's Create can race the other's
		// still-stale CreateOrUpdate into an AlreadyExists. Treat the Create's
		// AlreadyExists as success — re-Get to confirm the Service is present
		// and continue, instead of failing the whole reconcile (which would
		// hold the sandbox Suspended). This mirrors the forwarder pod's Create
		// handling below.
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("ensure dns forwarder service %s/%s: %w", ns, dnsForwarderServiceName(loopName), err)
		}
		// The re-Get must bypass the informer cache — it is the stale cache that
		// made CreateOrUpdate take the Create path, so a cached re-Get would
		// report NotFound even though the apiserver has the Service. Confirm
		// presence against the apiserver via the non-cached apiReader (the F55(2)
		// pattern), falling back to the cached client only when no apiReader is
		// wired (fake-client tests, where the store has no staleness).
		key := client.ObjectKey{Namespace: ns, Name: dnsForwarderServiceName(loopName)}
		getErr := r.Get(ctx, key, svcDesired)
		if getErr != nil && r.apiReader != nil {
			getErr = r.apiReader.Get(ctx, key, svcDesired)
		}
		if getErr != nil {
			return fmt.Errorf("ensure dns forwarder service %s/%s (re-Get after already-exists): %w", ns, key.Name, getErr)
		}
		log.Info("dns forwarder service create raced an already-exists; treating as present",
			"service", dnsForwarderServiceName(loopName), "loop", loopName)
		svcOp = controllerutil.OperationResultNone
	}
	log.V(1).Info("ensured loop dns forwarder service", "op", svcOp, "service", dnsForwarderServiceName(loopName))

	// --- forwarder NetworkPolicy (the forwarder's own fence) ---
	if err := r.ensureDNSForwarderNetpol(ctx, loop); err != nil {
		return err
	}

	// --- forwarder pod (Get/create/delete, never Update a Pod spec) ---
	podDesired, err := r.desiredDNSForwarderPod(ctx, loop)
	if err != nil {
		return err
	}
	specHash := podDesired.Annotations[proxySpecHashAnnotation]
	if ownerErr := controllerutil.SetControllerReference(loop, podDesired, r.Scheme); ownerErr != nil {
		return fmt.Errorf("set owner ref on dns forwarder pod %s/%s: %w", ns, dnsForwarderPodName(loopName), ownerErr)
	}

	existingPod := &corev1.Pod{}
	err = r.Get(ctx, client.ObjectKey{Namespace: ns, Name: dnsForwarderPodName(loopName)}, existingPod)
	// A foreign <loop>-dns pod must not be opened or deleted (the D35b /
	// EgressProxyConflict pattern): the condition write below surfaces
	// DNSForwarderNotReady ("a foreign forwarder pod occupies the name") and
	// the gates hold.
	foreign := err == nil && !metav1.IsControlledBy(existingPod, loop)
	if foreign {
		log.Info("dns forwarder pod is foreign; holding (DNSForwarderNotReady)",
			"forwarder", dnsForwarderPodName(loopName), "loop", loopName)
	} else if apierrors.IsNotFound(err) {
		if createErr := r.Create(ctx, podDesired); createErr != nil && !apierrors.IsAlreadyExists(createErr) {
			// A stale-cached Get can return NotFound while the pod exists (the
			// forwarder is created on every reconcile, so the race is tighter
			// than the egress proxy's); treat the create's AlreadyExists as
			// success (the pod is there).
			return fmt.Errorf("create dns forwarder pod %s/%s: %w", ns, dnsForwarderPodName(loopName), createErr)
		}
		log.Info("ensured loop dns forwarder (created)",
			"forwarder", dnsForwarderPodName(loopName), "namespace", ns, "loop", loopName)
	} else if err != nil {
		return fmt.Errorf("get dns forwarder pod %s/%s: %w", ns, dnsForwarderPodName(loopName), err)
	} else if existingPod.DeletionTimestamp == nil && existingPod.Annotations[proxySpecHashAnnotation] != specHash {
		// Spec drift: delete and recreate (the Owns(Pod) watch re-reconciles).
		log.Info("dns forwarder pod spec drift detected, deleting for recreation",
			"forwarder", dnsForwarderPodName(loopName), "loop", loopName)
		if delErr := r.Delete(ctx, existingPod); delErr != nil && !apierrors.IsNotFound(delErr) {
			return fmt.Errorf("delete drifted dns forwarder pod %s/%s: %w", ns, dnsForwarderPodName(loopName), delErr)
		}
	}

	// --- the DNSForwarderNotReady condition (the SINGLE write site) ---
	// One readiness fact (dnsForwarderReadiness: the Service's ClusterIP +
	// an owned, Ready pod) and one condition write. The sandbox and verify
	// gates hold on the SAME fact and never write the condition, so it
	// cannot flap within a reconcile (the I284B round-1 P1-2 flap:
	// ensureDNSForwarder set True, the sandbox gate cleared it, and the
	// second ensureDNSForwarder call in ensureProxyAndNetPolicies set it
	// True again with a second Warning Event).
	_, notReady, why, rdErr := r.dnsForwarderReadiness(ctx, loop)
	if rdErr != nil {
		return rdErr
	}
	switch {
	case !notReady:
		r.clearDNSForwarderNotReady(loop)
	case !isTerminalPhase(loop.Status.Phase): // nothing in a finished Loop waits for the forwarder
		r.surfaceDNSForwarderNotReady(loop, why)
	}
	return nil
}

// dnsForwarderAllow is the list of names that the forwarder answers, as JSON
// (docs/specs/dns-name-fence.md). It holds only the names that the operator itself puts
// into the sandbox pod and the verify pod. The hosts of spec.network are not in it: the
// egress proxy looks them up. Both pods share one list, and the NetworkPolicies still
// decide who can connect.
func (r *LoopReconciler) dnsForwarderAllow(ctx context.Context, loop *v1alpha1.Loop) (string, error) {
	domain := r.clusterDomain()
	names := []string{} // not nil: a list without names is a list
	addService := func(service string) {
		names = append(names, service+"."+loop.Namespace+".svc."+domain)
	}
	if loop.Spec.Agent.EndpointSecretRef != "" {
		addService(proxyServiceName(loop.Name))
	}
	_, egressProxy, err := r.egressProxyAllows(ctx, loop)
	if err != nil {
		return "", err
	}
	if egressProxy {
		addService(egressProxyServiceName(loop.Name))
	}
	effective, err := r.effectivePolicy(ctx, loop)
	if err != nil {
		return "", err
	}
	for _, tool := range effective.Tools {
		addService(toolProxyServiceName(loop.Name, tool.Name))
	}
	// Only an in-cluster repository is reached directly; the egress proxy looks up others.
	repoHost := workspaceRepoHost(loop.Spec.Workspace.Repo)
	if _, inCluster := r.serviceNamespaceFromHost(repoHost); inCluster {
		names = append(names, strings.TrimSuffix(repoHost, "."+domain)+"."+domain)
	}
	slices.Sort(names) // the order must not change the spec hash
	data, err := json.Marshal(dnsforwarder.AllowConfig{
		Names:    slices.Compact(names),
		Searches: dnsSearchesClusterFirst(loop.Namespace, domain),
	})
	return string(data), err
}

// desiredDNSForwarderPod is the forwarder pod with the current list and its spec hash.
func (r *LoopReconciler) desiredDNSForwarderPod(ctx context.Context, loop *v1alpha1.Loop) (*corev1.Pod, error) {
	allow, err := r.dnsForwarderAllow(ctx, loop)
	if err != nil {
		return nil, fmt.Errorf("make the list of allowed names of the dns forwarder: %w", err)
	}
	pod := r.buildDNSForwarderPod(loop.Name, loop.Namespace)
	pod.Spec.Containers[0].Env = append(pod.Spec.Containers[0].Env, corev1.EnvVar{Name: dnsforwarder.EnvAllow, Value: allow})
	pod.Annotations = map[string]string{proxySpecHashAnnotation: dnsForwarderPodSpecHash(pod)}
	return pod, nil
}

// fenceDNS replaces an outdated forwarder before any step can hold the Loop. Without it, a
// held Loop would go on after an upgrade with a forwarder that answers every name. If such
// a forwarder cannot be replaced, fenceDNS stops the pods that run code of the agent.
//
// It does nothing for a Loop without such a pod, so a Loop that was held from the start
// gets no forwarder.
func (r *LoopReconciler) fenceDNS(ctx context.Context, loop *v1alpha1.Loop) error {
	if terminalQuiescent(loop) {
		return nil
	}
	inUse, err := r.dnsForwarderInUse(ctx, loop)
	if err != nil || !inUse {
		return err
	}
	ensureErr := r.ensureDNSForwarder(ctx, loop)
	pod := &corev1.Pod{}
	key := client.ObjectKey{Namespace: loop.Namespace, Name: dnsForwarderPodName(loop.Name)}
	if err := r.Get(ctx, key, pod); err != nil {
		// T-235: the pod is GONE and its recreation is REFUSED (a LimitRange
		// admission floor, a refused verb, a quota): the fence is dead and no
		// pass can restore it, so the agent is stopped fail-closed exactly as
		// the branches below stop it for a pod that cannot be replaced.
		//
		// The branch returns nil (not ensureErr) so the pass CONTINUES: the
		// PolicyEnforced condition is then rewritten from the live engine
		// observation instead of the pass ending on the stale True (the T-235
		// PART 2: a stopped agent must not keep claiming PolicyEnforced=True).
		// The retry signal still reaches the caller — phaseBootstrap's
		// ensureDNSForwarder refuses the create again and ends the pass with
		// the same error.
		//
		// A GONE pod with ensureErr == nil keeps the old path: the create just
		// succeeded (or the pod was deleted between the two calls), so the
		// pass continues and the next step re-ensures it.
		if apierrors.IsNotFound(err) && ensureErr != nil {
			return r.stopAgentAndSurfaceDNSHold(ctx, loop,
				"the forwarder pod is gone and its recreation is refused: "+ensureErr.Error())
		}
		return cmp.Or(ensureErr, client.IgnoreNotFound(err)) // no forwarder answers no name
	}
	why := ""
	// passContinues reports whether the pass must CONTINUE after the agent is
	// stopped (return nil instead of ensureErr), as T-235's gone-pod branch does.
	passContinues := false
	switch {
	case !metav1.IsControlledBy(pod, loop):
		why = "a foreign forwarder pod occupies the name"
	case ensureErr != nil && !hasDNSAllowList(pod):
		why = "it answers every name and cannot be replaced: " + ensureErr.Error()
	case ensureErr != nil && r.dnsForwarderPartGone(ctx, loop):
		// T-240 (bug against T-210, the same class as T-235): the pod is there,
		// but a part of the forwarder — its Service or its NetworkPolicy — is gone
		// and its recreation is refused (a quota at zero, a refused verb), so the
		// forwarder can no longer be fully restored. The sandbox's dnsConfig names
		// the forwarder Service's ClusterIP (I284 part 2 / D146 (a)) and the
		// NetworkPolicy is the forwarder's only fence, so a refused recreation
		// leaves the agent running without a usable, fenced DNS route. T-235's
		// branch needs a GONE pod; this is the pod-present half of the same class
		// (T-210 criterion 1: every gate that can stop a running sandbox is looked
		// at in each pass).
		//
		// The branch stops the agent and surfaces the hold, then returns nil so the
		// pass CONTINUES: PolicyEnforced is rewritten from the live engine
		// observation instead of the pass ending on the stale True (T-235 PART 2:
		// a stopped agent must not keep claiming PolicyEnforced=True). The retry
		// signal still reaches the caller — phaseBootstrap's ensureDNSForwarder
		// refuses the create again and ends the pass with the same error.
		//
		// The case keys on the parts being GONE (dnsForwarderPartGone), not on
		// any ensure error: ensureDNSForwarder also fails when a REFERENCED
		// AgentPolicy is missing (T-204: "a policy that is gone stops no verify
		// Job") or when an unrelated read errors (T-191: "the agent goes on"),
		// and those must not stop the agent — the forwarder's own infrastructure
		// is intact there.
		why = "the forwarder cannot be fully restored (a part of it is gone and its recreation is refused): " + ensureErr.Error()
		passContinues = true
	default:
		// T-246 (bug against T-210, ruling 7259584ef8 item (c)): the pod is
		// ours and allow-listed and no part is GONE (dnsForwarderPartGone is
		// false), yet ensureDNSForwarder still failed — a Service of the same
		// name owned by another controller, or a NetworkPolicy that admission
		// refuses to repair. The forwarder cannot be fully restored, but this
		// error must not END the pass before the enforcement gate and the
		// spec.suspend gate have run: T-204 (a policy that is gone stops no
		// verify Job) and T-191 (the agent goes on) want the agent to keep
		// running after such errors, and the gates only have to be looked at
		// in the same pass. Return nil so the pass CONTINUES; the gates (D30's
		// live enforcement read and the pause mechanics in ensureSandbox)
		// decide whether the agent is stopped — every ensure error goes
		// through the gates. The retry signal still reaches the caller —
		// phaseBootstrap's ensureDNSForwarder fails again and ends the pass
		// with the same error, DEFERRED until after ensureSandbox (T-246
		// part 2), so the pause/suspend step runs first.
		return nil
	}
	if err := r.stopAgentAndSurfaceDNSHold(ctx, loop, why); err != nil {
		return cmp.Or(ensureErr, err)
	}
	if passContinues {
		return nil
	}
	return ensureErr
}

// dnsForwarderPartGone reports whether one of the forwarder's own
// infrastructure parts — its Service or its NetworkPolicy — is absent from the
// cluster. T-240: the stop decision must key on the parts being GONE, not on
// any ensureDNSForwarder error (a missing referenced AgentPolicy or an
// unrelated read error also fails the ensure and must not stop the agent).
// Uses the same cached client as fenceDNS's own pod Get; a stale cache delays
// the stop by one pass (the error requeues), it never skips it.
func (r *LoopReconciler) dnsForwarderPartGone(ctx context.Context, loop *v1alpha1.Loop) bool {
	svc := &corev1.Service{}
	if apierrors.IsNotFound(r.Get(ctx, client.ObjectKey{
		Namespace: loop.Namespace, Name: dnsForwarderServiceName(loop.Name),
	}, svc)) {
		return true
	}
	np := &networkingv1.NetworkPolicy{}
	return apierrors.IsNotFound(r.Get(ctx, client.ObjectKey{
		Namespace: loop.Namespace, Name: dnsForwarderNetpolName(loop.Name),
	}, np))
}

// stopAgentAndSurfaceDNSHold stops the pods that run the agent's code (the
// sandbox and the verify Job) and surfaces the DNS hold on the Loop, naming
// why the forwarder cannot be used. Shared by fenceDNS's cannot-replace
// branches and T-235's gone-and-unreplaceable branch, so all of them stop
// the agent the same way and the DNSForwarderNotReady condition keeps its
// writers: ensureDNSForwarder (the readiness write site) and these hold
// branches (the I284B round-1 P1-2 rule — the gates read the same
// readiness fact and never write the condition).
func (r *LoopReconciler) stopAgentAndSurfaceDNSHold(ctx context.Context, loop *v1alpha1.Loop, why string) error {
	if running, err := r.sandboxRunning(ctx, loop); err == nil && running {
		r.markStoppedSandboxPod(ctx, loop) // no Event says that something else deleted it
	}
	if err := cmp.Or(r.suspendSandboxIfRunning(ctx, loop), r.deleteOwnVerifyJob(ctx, loop)); err != nil {
		r.surfaceDNSForwarderNotReady(loop, why+"; the sandbox and the verify Job could not be stopped: "+err.Error())
		return err
	}
	r.surfaceDNSForwarderNotReady(loop, why+"; the sandbox and the verify Job are stopped")
	return nil
}

// hasDNSAllowList reports whether the pod got a list. A forwarder of an operator without
// this list answers every name.
func hasDNSAllowList(pod *corev1.Pod) bool {
	for i := range pod.Spec.Containers {
		for _, e := range pod.Spec.Containers[i].Env {
			if e.Name == dnsforwarder.EnvAllow {
				return true
			}
		}
	}
	return false
}

// dnsForwarderInUse reports whether the Loop has a running sandbox or a verify Job.
func (r *LoopReconciler) dnsForwarderInUse(ctx context.Context, loop *v1alpha1.Loop) (bool, error) {
	sb := &sandboxv1beta1.Sandbox{}
	err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: sandboxName(loop.Name)}, sb)
	if err == nil && sb.Spec.OperatingMode != sandboxv1beta1.SandboxOperatingModeSuspended {
		return true, nil
	}
	if client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("get sandbox %s/%s: %w", loop.Namespace, sandboxName(loop.Name), err)
	}
	err = r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: verifyJobName(loop)}, &batchv1.Job{})
	if client.IgnoreNotFound(err) != nil {
		return false, fmt.Errorf("get verify job %s/%s: %w", loop.Namespace, verifyJobName(loop), err)
	}
	return err == nil, nil
}

// deleteOwnVerifyJob deletes the verify Job of the current iteration with its pods. The
// operator makes a new one when the gates allow it.
func (r *LoopReconciler) deleteOwnVerifyJob(ctx context.Context, loop *v1alpha1.Loop) error {
	job := &batchv1.Job{}
	err := r.Get(ctx, client.ObjectKey{Namespace: loop.Namespace, Name: verifyJobName(loop)}, job)
	if err == nil && !foreignVerifyJob(job, loop) {
		err = r.Delete(ctx, job, client.PropagationPolicy(metav1.DeletePropagationBackground))
	}
	if client.IgnoreNotFound(err) != nil {
		return fmt.Errorf("delete verify job %s/%s: %w", loop.Namespace, verifyJobName(loop), err)
	}
	return nil
}

// dnsForwarderNetpolName returns the forwarder's own NetworkPolicy name.
func dnsForwarderNetpolName(loopName string) string { return derivedName(loopName, "-dns-netpol") }

// ensureDNSForwarderNetpol ensures the forwarder's OWN NetworkPolicy: the
// forwarder may be queried (ingress) only by the Loop's sandbox pod and the
// verify pod (both via podSelector — the sandbox by coxswain.io/loop, the
// verify by coxswain.io/verify-for), and may reach (egress) only the cluster
// DNS (kube-system/kube-dns) on port 53. This is the netpol fence the design
// note describes: the forwarder is the sandbox's only DNS route, and the
// forwarder's only egress is the cluster DNS.
func (r *LoopReconciler) ensureDNSForwarderNetpol(ctx context.Context, loop *v1alpha1.Loop) error {
	ns := loop.Namespace
	loopName := loop.Name

	// The forwarder's own PodSelector: the forwarder pod, PER-LOOP (the component
	// label alone matches every Loop's forwarder in the namespace; the per-Loop
	// label is set by dnsForwarderLabels).
	forwarderSelector := metav1.LabelSelector{
		MatchLabels: map[string]string{
			policy.ComponentLabelKey: dnsForwarderComponent,
			alerts.DNSForwarderLabel: loopName,
		},
	}
	// The verify pod's selector (coxswain.io/verify-for=<loop>); the sandbox
	// pod's selector is the full agent label set (coxswain.io/loop=<loop> PLUS
	// the component label) — coxswain.io/loop alone also matches the judge and
	// memory-writer pods (P3).
	sandboxPeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{
			MatchLabels: agentPodLabels(loopName),
		},
	}
	verifyPeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{verifyForLabel: loopName},
		},
	}

	spec := networkingv1.NetworkPolicySpec{
		PodSelector: forwarderSelector,
		PolicyTypes: []networkingv1.PolicyType{
			networkingv1.PolicyTypeIngress,
			networkingv1.PolicyTypeEgress,
		},
		Ingress: []networkingv1.NetworkPolicyIngressRule{{
			From:  []networkingv1.NetworkPolicyPeer{sandboxPeer, verifyPeer},
			Ports: dnsForwarderIngressPorts(),
		}},
		Egress: []networkingv1.NetworkPolicyEgressRule{{
			To:    []networkingv1.NetworkPolicyPeer{dnsPeer()},
			Ports: dnsPorts(),
		}},
	}

	polName := dnsForwarderNetpolName(loopName)
	pol := &networkingv1.NetworkPolicy{
		ObjectMeta: metav1.ObjectMeta{
			Name:      polName,
			Namespace: ns,
			Labels:    dnsForwarderLabels(loopName),
		},
		Spec: spec,
	}
	if ownerErr := controllerutil.SetControllerReference(loop, pol, r.Scheme); ownerErr != nil {
		return fmt.Errorf("set owner ref on dns forwarder netpol %s/%s: %w", ns, polName, ownerErr)
	}
	op, err := controllerutil.CreateOrUpdate(ctx, r.Client, pol, func() error {
		pol.Spec = spec
		return nil
	})
	if err != nil {
		return fmt.Errorf("ensure dns forwarder netpol %s/%s: %w", ns, polName, err)
	}
	logf.FromContext(ctx).V(1).Info("ensured loop dns forwarder netpol", "op", op, "netpol", polName)
	return nil
}

// dnsForwarderIngressPorts returns the ports the forwarder admits (its own
// non-privileged port, 5353, on UDP + TCP — the Service forwards 53 to this).
func dnsForwarderIngressPorts() []networkingv1.NetworkPolicyPort {
	udp := corev1.ProtocolUDP
	tcp := corev1.ProtocolTCP
	return []networkingv1.NetworkPolicyPort{
		{Port: intstrPtr32(dnsForwarderPort), Protocol: &udp},
		{Port: intstrPtr32(dnsForwarderPort), Protocol: &tcp},
	}
}

// surfaceDNSForwarderNotReady records the DNSForwarderNotReady hold as a
// condition (True) + one Warning Event on the transition (the F84 pattern:
// the hold is visible on the object, not silent). The condition is surfaced
// ONLY from ensureDNSForwarder (the single write site — the sandbox/verify
// gates hold on dnsForwarderReadiness() and do NOT write the condition,
// which is what stopped the True/False/True flap + duplicate Warning Events
// per reconcile, I284B review round 1 P1-2). It does not hold the Loop by
// itself: the hold is the sandbox Suspended / the verify Job not created
// while the forwarder is not Ready (the gates read the same readiness fact).
func (r *LoopReconciler) surfaceDNSForwarderNotReady(loop *v1alpha1.Loop, why string) {
	msg := fmt.Sprintf("the dns forwarder %s is not Ready: %s",
		dnsForwarderPodName(loop.Name), why)
	was := conditionTruePresent(loop, v1alpha1.DNSForwarderNotReadyCondition)
	setCondition(loop, v1alpha1.DNSForwarderNotReadyCondition, metav1.ConditionTrue,
		"DNSForwarderNotReady", msg)
	if !was && r.Recorder != nil {
		r.Recorder.Eventf(loop, corev1.EventTypeWarning, "DNSForwarderNotReady", "%s", msg)
	}
}

// clearDNSForwarderNotReady clears the recorded hold once the forwarder pod is
// Ready (the ModelProxyNotReady clear pattern).
func (r *LoopReconciler) clearDNSForwarderNotReady(loop *v1alpha1.Loop) {
	if conditionTruePresent(loop, v1alpha1.DNSForwarderNotReadyCondition) {
		setCondition(loop, v1alpha1.DNSForwarderNotReadyCondition, metav1.ConditionFalse, "Ready",
			fmt.Sprintf("the dns forwarder %s is Ready", dnsForwarderPodName(loop.Name)))
	}
}

// dnsForwarderEndMessage says why the forwarder ended, for example because it could not read
// its list.
func dnsForwarderEndMessage(pod *corev1.Pod) string {
	for _, cs := range pod.Status.ContainerStatuses {
		for _, end := range []*corev1.ContainerStateTerminated{cs.State.Terminated, cs.LastTerminationState.Terminated} {
			if end != nil && end.Message != "" {
				return ": " + strings.TrimSpace(end.Message[:min(len(end.Message), 500)])
			}
		}
	}
	return ""
}

// dnsForwarderReadiness is the SINGLE readiness fact the sandbox gate, the
// verify Job gate and the condition all read (I284B review round 1 P1-2):
// the forwarder is Ready when its Service has a ClusterIP (the resolver
// target) AND its pod exists, is owned by the Loop, has the current spec hash (so it has
// the current list of names), is not being deleted, and is Ready (the readiness probe on
// the pod's port). Waiting on the ClusterIP alone was
// unsafe (a ClusterIP routes through kube-proxy DNAT to whatever pod the
// Service selects at query time — and a ClusterIP can be assigned while the
// pod is absent, restarting, or foreign), and each gate reading its own
// partial fact is what produced the condition flap.
//
// Returns the ClusterIP (empty when unknown), notReady (the caller holds)
// and why (the condition message). An error is a real read failure; the
// caller fails closed.
func (r *LoopReconciler) dnsForwarderReadiness(ctx context.Context, loop *v1alpha1.Loop) (clusterIP string, notReady bool, why string, err error) {
	svc := &corev1.Service{}
	svcKey := client.ObjectKey{Namespace: loop.Namespace, Name: dnsForwarderServiceName(loop.Name)}
	if getErr := r.Get(ctx, svcKey, svc); apierrors.IsNotFound(getErr) {
		return "", true, "the forwarder Service does not exist yet", nil
	} else if getErr != nil {
		return "", true, "", fmt.Errorf("read dns forwarder Service %s: %w", svcKey.Name, getErr)
	}
	if svc.Spec.ClusterIP == "" {
		return "", true, "the forwarder Service's ClusterIP is not yet assigned", nil
	}

	pod := &corev1.Pod{}
	podKey := client.ObjectKey{Namespace: loop.Namespace, Name: dnsForwarderPodName(loop.Name)}
	if getErr := r.Get(ctx, podKey, pod); apierrors.IsNotFound(getErr) {
		return svc.Spec.ClusterIP, true, "the forwarder pod does not exist yet", nil
	} else if getErr != nil {
		return svc.Spec.ClusterIP, true, "", fmt.Errorf("read dns forwarder pod %s: %w", podKey.Name, getErr)
	}
	if !metav1.IsControlledBy(pod, loop) {
		return svc.Spec.ClusterIP, true, "a foreign forwarder pod occupies the name", nil
	}
	if pod.DeletionTimestamp != nil {
		return svc.Spec.ClusterIP, true, "the forwarder pod is being deleted", nil
	}
	desired, err := r.desiredDNSForwarderPod(ctx, loop)
	if err != nil {
		return svc.Spec.ClusterIP, true, "", err
	}
	if pod.Annotations[proxySpecHashAnnotation] != desired.Annotations[proxySpecHashAnnotation] {
		return svc.Spec.ClusterIP, true, "the forwarder pod is older than the current list of names or operator; it is being replaced", nil
	}
	if !isPodReady(pod) {
		return svc.Spec.ClusterIP, true, "the forwarder pod is not Ready yet" + dnsForwarderEndMessage(pod), nil
	}
	return svc.Spec.ClusterIP, false, "", nil
}
