package controller

// I284 part 2 / D146 (a): the per-Loop DNS forwarder (docs/I284B-DNS-FORWARDER.md,
// ADR-0007 revision 3). This file is the forwarder's CONTROL PLANE: the per-Loop
// forwarder pod, Service and NetworkPolicy, and the DNSForwarderNotReady
// condition (the ModelProxyNotReady pattern, F84). The forwarder DATA PLANE (the
// cmd/dns-forwarder binary: records every query, forwards to the cluster DNS)
// is in cmd/dns-forwarder; the Q4 audit envelope + coalescer are in
// internal/dnsforwarder; the relay integration (the source, label + parser) is
// in internal/alerts.
//
// The sandbox and the verify Job resolve through the forwarder: their
// dnsPolicy is None and their dnsConfig names the forwarder Service's
// ClusterIP. The netpol fence makes that the ONLY DNS route — the direct
// kube-dns route is blocked, so the sandbox's DNS is observable (the forwarder
// records it) and the KubeArmorPolicy's matchDNSQueries has a DNS route of its
// own (KubeArmor's audit is not a route).
//
// This file is the FORWARDER INFRASTRUCTURE slice. The dnsConfig routing on the
// sandbox + verify pods (the pods actually resolving through the forwarder's
// ClusterIP), the netpol peer changes (replacing the direct kube-dns ipBlock
// with the forwarder podSelector peer), and the kind acceptance are the next
// slice (the forwarder is created and Ready here; the routing that makes the
// sandbox use it is the follow-on).

import (
	"context"
	"encoding/json"
	"fmt"
	"hash/fnv"

	"github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/policy"
	corev1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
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

// dnsForwarderServiceFQDN returns the per-Loop forwarder Service FQDN the
// sandbox's and verify's dnsConfig point at (the FQDN is the name the netpol
// peer + the relay use to identify the forwarder). Built from
// dnsForwarderServiceName (the controller's name) — NOT a `-dns.` literal.
func (r *LoopReconciler) dnsForwarderServiceFQDN(loopName, namespace string) string {
	return dnsForwarderServiceName(loopName) + "." + namespace + ".svc." + r.clusterDomain()
}

// dnsForwarderLabels returns the forwarder pod + Service labels. Disjoint from
// the agent pod labels (no coxswain.io/loop, no agent component) so the
// agent's exec/network rules never bind to the forwarder. The
// dns-forwarder-for label is the relay's discovery label (internal/alerts
// DNSForwarderLabel) — the relay maps the forwarder pod to the
// dns-forwarder source by this label.
func dnsForwarderLabels(loopName string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":        "coxswain-dns-forwarder",
		"app.kubernetes.io/component":   dnsForwarderComponent,
		"coxswain.io/dns-forwarder-for": loopName,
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
	if svcDesired.ResourceVersion == "" || svcDesired.Spec.ClusterIP == "None" {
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
// readable). It records every query (the cmd/dns-forwarder data plane) and
// forwards it to the cluster DNS; it never blocks.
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
				},
				Env: []corev1.EnvVar{
					{Name: "DNS_FORWARDER_PORT", Value: fmt.Sprintf("%d", dnsForwarderPort)},
					{Name: "LOOP_NAME", Value: loopName},
					{Name: "LOOP_NAMESPACE", Value: ns},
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
	podDesired := r.buildDNSForwarderPod(loopName, ns)
	if ownerErr := controllerutil.SetControllerReference(loop, podDesired, r.Scheme); ownerErr != nil {
		return fmt.Errorf("set owner ref on dns forwarder pod %s/%s: %w", ns, dnsForwarderPodName(loopName), ownerErr)
	}
	specHash := dnsForwarderPodSpecHash(podDesired)
	podDesired.Annotations = map[string]string{proxySpecHashAnnotation: specHash}

	existingPod := &corev1.Pod{}
	err = r.Get(ctx, client.ObjectKey{Namespace: ns, Name: dnsForwarderPodName(loopName)}, existingPod)
	// A foreign <loop>-dns pod must not be opened or deleted (the D35b /
	// EgressProxyConflict pattern): surface DNSForwarderNotReady and hold.
	if err == nil && !metav1.IsControlledBy(existingPod, loop) {
		r.surfaceDNSForwarderNotReady(loop, "a foreign forwarder pod occupies the name")
		log.Info("dns forwarder pod is foreign; surfacing DNSForwarderNotReady",
			"forwarder", dnsForwarderPodName(loopName), "loop", loopName)
		return nil
	}
	if apierrors.IsNotFound(err) {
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
	} else if existingPod.Annotations[proxySpecHashAnnotation] != specHash {
		// Spec drift: delete and recreate (the Owns(Pod) watch re-reconciles).
		log.Info("dns forwarder pod spec drift detected, deleting for recreation",
			"forwarder", dnsForwarderPodName(loopName), "loop", loopName)
		if delErr := r.Delete(ctx, existingPod); delErr != nil && !apierrors.IsNotFound(delErr) {
			return fmt.Errorf("delete drifted dns forwarder pod %s/%s: %w", ns, dnsForwarderPodName(loopName), delErr)
		}
	}

	// --- readiness: clear DNSForwarderNotReady once the pod is Ready ---
	// The forwarder is Ready when its pod exists, is owned by the Loop, and is
	// Ready (the Service's ClusterIP is assigned by the apiserver on create;
	// the pod's Ready gate is the readiness probe on the pod's port).
	if err == nil && metav1.IsControlledBy(existingPod, loop) && isPodReady(existingPod) {
		r.clearDNSForwarderNotReady(loop)
	} else {
		r.surfaceDNSForwarderNotReady(loop, "the forwarder pod is not Ready yet")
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

	// The forwarder's own PodSelector: the forwarder pod (the component label).
	forwarderSelector := metav1.LabelSelector{
		MatchLabels: map[string]string{"app.kubernetes.io/component": dnsForwarderComponent},
	}
	// The verify pod's selector (coxswain.io/verify-for=<loop>); the sandbox
	// pod's selector is coxswain.io/loop=<loop> (the agent pod label).
	sandboxPeer := networkingv1.NetworkPolicyPeer{
		PodSelector: &metav1.LabelSelector{
			MatchLabels: map[string]string{"coxswain.io/loop": loopName},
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
// the hold is visible on the object, not silent). Surfacing only: it does not
// hold the Loop by itself (the hold is the sandbox Suspended while the
// forwarder is not Ready, which the routing slice wires).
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

// dnsForwarderServiceClusterIP reads the forwarder Service's ClusterIP (the
// address the sandbox's and verify's dnsConfig names as the nameserver).
// Returns the ClusterIP (empty when the Service does not exist or has not yet
// been assigned a ClusterIP), a notReady flag (true when the ClusterIP is not
// yet known — the sandbox/verify hold until it is), and an error (a real read
// failure; the caller fails closed).
//
// The ClusterIP is assigned by the apiserver when the Service is created, but
// the cached Get may return the Service before the ClusterIP is populated (a
// brief window). The hold is therefore on the ClusterIP being non-empty, not
// on the Service existing.
func (r *LoopReconciler) dnsForwarderServiceClusterIP(ctx context.Context, loop *v1alpha1.Loop) (string, bool, error) {
	svc := &corev1.Service{}
	key := client.ObjectKey{Namespace: loop.Namespace, Name: dnsForwarderServiceName(loop.Name)}
	err := r.Get(ctx, key, svc)
	if apierrors.IsNotFound(err) {
		return "", true, nil
	}
	if err != nil {
		return "", true, fmt.Errorf("read dns forwarder Service %s: %w", key.Name, err)
	}
	if svc.Spec.ClusterIP == "" {
		return "", true, nil
	}
	return svc.Spec.ClusterIP, false, nil
}
