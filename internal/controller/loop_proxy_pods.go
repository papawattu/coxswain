/*
Copyright 2026 papawattu.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package controller

import (
	"encoding/json"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/policy"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/intstr"
)

// proxyNdotsOneDNSConfig returns the pod dnsConfig both operator-owned proxy
// pods carry (review P1, R16 D39): ndots:1 so the proxy resolvers send
// absolute names for in-cluster names without search-suffix expansion. With
// the default ndots:5, the first query for a bare single-label name is the
// search-expanded <name>.<ns>.svc.cluster.local form; the KubeArmorPolicy
// allowlist carries the expanded form (EmitModelProxyKubeArmorPolicy) but
// ndots:1 keeps the resolver's primary candidate on the absolute name.
func proxyNdotsOneDNSConfig() *corev1.PodDNSConfig {
	ndotsVal := "1"
	return &corev1.PodDNSConfig{
		Options: []corev1.PodDNSConfigOption{{Name: "ndots", Value: &ndotsVal}},
	}
}

// buildModelProxyPod builds the model-proxy pod shape shared by the Loop's
// own proxy (buildProxyPod, D33) and the Judge's proxy (J5b, D132). It reads
// ONLY its parameters for the endpoint and the credential Secret — the
// caller decides which endpoint and which Secret the pod carries, so the
// Judge's proxy can never carry the agent's endpoint or Secret (the label
// trap: the Loop's proxy Service selects proxyLabels, so the Judge's pod
// must NOT carry them or the Loop's Service would route agent calls to the
// Judge's endpoint).
func (r *LoopReconciler) buildModelProxyPod(loop *coxv1alpha1.Loop, podName, ns string, labels map[string]string, endpoint, secretRef, image string) *corev1.Pod {
	loopName := loop.Name
	secretMode := readOnlyMode
	falseP := false
	trueP := true
	readOnlyRootfs := true
	proxyUID := int64(65533)
	proxyGID := int64(65533)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      podName,
			Namespace: ns,
			Labels:    labels,
		},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: &falseP,
			DNSConfig:                    proxyNdotsOneDNSConfig(),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsUser:  &proxyUID,
				RunAsGroup: &proxyGID,
			},
			Containers: []corev1.Container{{
				Name:  "proxy",
				Image: image,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:              resource.MustParse("100m"),
						corev1.ResourceMemory:           resource.MustParse("128Mi"),
						corev1.ResourceEphemeralStorage: resource.MustParse("100Mi"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10m"),
						corev1.ResourceMemory: resource.MustParse("32Mi"),
					},
				},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &falseP,
					RunAsNonRoot:             &trueP,
					RunAsUser:                &proxyUID,
					RunAsGroup:               &proxyGID,
					ReadOnlyRootFilesystem:   &readOnlyRootfs,
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
					SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
				// (D33 acceptance) and forwards to MODEL_ENDPOINT. The metering proxy
				// (P2b, ADR-0009) reads the 0444 model-creds Secret at startup and
				// exits 1 if no readable key file is found (the ..data atomic-mount
				// entry is skipped), then forwards to MODEL_ENDPOINT, metering the
				// usage into the proxy-usage emptyDir file and serving it on the usage
				// port (9090).
				Env: []corev1.EnvVar{
					{
						Name:  "MODEL_ENDPOINT",
						Value: endpoint,
					},
					{
						Name:  "MODEL_CRED_FILE",
						Value: "/model-creds/.data/model-key",
					},
					{
						Name:  "PROXY_PORT_USAGE",
						Value: "9090",
					},
					{
						Name:  "PROXY_USAGE_FILE",
						Value: proxyUsageFile,
					},
					{
						Name:  envLoopName,
						Value: loopName,
					},
					{
						Name:  envLoopNS,
						Value: ns,
					},
				},
				VolumeMounts: []corev1.VolumeMount{
					{Name: modelCredsVolume, MountPath: "/model-creds", ReadOnly: true},
					// The cumulative usage counter lives here (emptyDir, per-pod);
					// the proxy writes atomically (temp + rename) so a read never
					// sees a torn file. It does NOT carry the credential.
					{Name: proxyUsageVolume, MountPath: "/var/lib/proxy-usage"},
				},
			}},
			Volumes: []corev1.Volume{
				{
					Name: modelCredsVolume,
					VolumeSource: corev1.VolumeSource{
						Secret: &corev1.SecretVolumeSource{
							SecretName:  secretRef,
							DefaultMode: &secretMode,
						},
					},
				},
				// The cumulative usage counter (P2b, ADR-0009): an emptyDir the proxy
				// writes atomically (temp + rename). Per-pod (a pod recreation
				// starts a fresh boot — the operator treats a new bootID as a fresh
				// start).
				{
					Name: proxyUsageVolume,
					VolumeSource: corev1.VolumeSource{
						EmptyDir: &corev1.EmptyDirVolumeSource{},
					},
				},
			},
		},
	}
	// fence-wait (D38): the proxy holds the model credential, so nothing in
	// it starts before its own NetworkPolicy is up.
	r.prependFenceWait(&pod.Spec, proxyUID, proxyGID)
	// C2 + D101: the model proxy pod carries the CURRENT Loop node placement
	// (D101: it is Loop-scoped infrastructure — leaving it on the default
	// pool is an invisible surprise). The pod's spec-hash delete+recreate
	// contract (ensureModelProxyPod) covers the placement, so a flag change
	// recreates the pod on the new pool.
	r.applyLoopPlacement(&pod.Spec)
	return pod
}

// buildEgressProxyPod builds the egress proxy pod spec (I42b). The pod carries
// the effective policy's network allows as EGRESS_POLICY_JSON, the effective
// policy hash as EGRESS_POLICY_HASH, and the operator's pod/service CIDRs as
// POD_CIDR / SERVICE_CIDR. UID/GID 65534 (nobody); no SA token; no model
// creds; no HTTPS_PROXY / HTTP_PROXY (I42d sets those on the agent container).
func (r *LoopReconciler) buildEgressProxyPod(loopName, ns, image string, networkAllows []string, policyHash string, podCIDR, serviceCIDR string) *corev1.Pod {
	falseP := false
	trueP := true
	readOnlyRootfs := true
	uid := int64(65534)
	gid := int64(65534)

	// Serialize the network allows as a JSON array for the egress proxy.
	policyJSON, _ := json.Marshal(networkAllows)

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      egressProxyPodName(loopName),
			Namespace: ns,
			Labels:    egressProxyLabels(loopName),
		},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: &falseP,
			DNSConfig:                    proxyNdotsOneDNSConfig(),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsUser:  &uid,
				RunAsGroup: &gid,
			},
			Containers: []corev1.Container{{
				Name:  netpolEgressProxyComponent,
				Image: image,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:              resource.MustParse("100m"),
						corev1.ResourceMemory:           resource.MustParse("128Mi"),
						corev1.ResourceEphemeralStorage: resource.MustParse("100Mi"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10m"),
						corev1.ResourceMemory: resource.MustParse("32Mi"),
					},
				},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &falseP,
					RunAsNonRoot:             &trueP,
					RunAsUser:                &uid,
					RunAsGroup:               &gid,
					ReadOnlyRootFilesystem:   &readOnlyRootfs,
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
					SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
				Env: []corev1.EnvVar{
					{Name: "EGRESS_POLICY_JSON", Value: string(policyJSON)},
					{Name: "EGRESS_POLICY_HASH", Value: policyHash},
					{Name: envLoopName, Value: loopName},
					{Name: envLoopNS, Value: ns},
					{Name: envPodCIDR, Value: podCIDR},
					{Name: envServiceCIDR, Value: serviceCIDR},
				},
				ReadinessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						TCPSocket: &corev1.TCPSocketAction{
							Port: intstr.FromInt32(egressProxyPort),
						},
					},
					InitialDelaySeconds: 1,
					PeriodSeconds:       5,
				},
				LivenessProbe: &corev1.Probe{
					ProbeHandler: corev1.ProbeHandler{
						TCPSocket: &corev1.TCPSocketAction{
							Port: intstr.FromInt32(egressProxyPort),
						},
					},
					InitialDelaySeconds: 3,
					PeriodSeconds:       10,
				},
			},
			}},
	}
	// fence-wait (D38): the egress proxy's policy is 0.0.0.0/0 minus the
	// carve-outs; nothing in it starts before that policy is up.
	r.prependFenceWait(&pod.Spec, uid, gid)
	// C2 + D101: the egress proxy pod carries the CURRENT Loop node
	// placement (it is Loop-scoped infrastructure, like the model proxy).
	r.applyLoopPlacement(&pod.Spec)
	return pod
}

// buildToolProxyPod builds the desired tool proxy pod for one tool (D41c):
// the model proxy pod shape (buildProxyPod) with the D41c differences —
// image from toolProxyImage, UID/GID 65535, the TOOL_* env, the credential
// Secret mounted read-only into THIS container only (when set, /tool-cred/
// <name> mode 0444 + TOOL_CREDENTIAL_FILE), and TCP 8080 liveness /
// readiness. The agent sandbox pod never carries the credential (asserted
// by the envtest spec 3).
func (r *LoopReconciler) buildToolProxyPod(loopName, ns, image string, tool coxv1alpha1.ToolSpec, policyHash, podCIDR, serviceCIDR string) *corev1.Pod {
	falseP := false
	trueP := true
	readOnlyRootfs := true
	uid := toolProxyUID
	gid := toolProxyGID
	secretMode := readOnlyMode

	rulesJSON, _ := json.Marshal(tool.Rules)

	env := []corev1.EnvVar{
		{Name: "TOOL_NAME", Value: tool.Name},
		{Name: "TOOL_UPSTREAM", Value: tool.Upstream},
		{Name: "TOOL_RULES_JSON", Value: string(rulesJSON)},
		{Name: "TOOL_POLICY_HASH", Value: policyHash},
		{Name: envLoopName, Value: loopName},
		{Name: envLoopNS, Value: ns},
		{Name: "POD_CIDR", Value: podCIDR},
		{Name: "SERVICE_CIDR", Value: serviceCIDR},
	}
	var mounts []corev1.VolumeMount
	var volumes []corev1.Volume
	if tool.CredentialSecretRef.Name != "" {
		// The credential Secret is mounted read-only into the tool proxy
		// container ONLY (D41c). The volume projects only the referenced
		// key (Items: [{Key: <ref.key>, Path: "credential"}]) so the proxy
		// sees exactly one file at /tool-cred/credential, never the
		// Secret's other keys. No SubPath: a SubPath on a Secret volume
		// selects an entry INSIDE the volume (whose top level is the
		// keys), so subPath: <secret-name> would mount an empty directory
		// and the proxy would log.Fatalf on a missing credential. The
		// projected-key mount updates on rotation (subPath mounts never
		// do).
		//
		// It is never a volume or env on the sandbox pod (the
		// zero-credential property, ADR-0006/0008 — asserted by the
		// envtest spec 3).
		env = append(env, corev1.EnvVar{
			Name:  "TOOL_CREDENTIAL_FILE",
			Value: toolCredsMountPath + "/credential",
		})
		mounts = append(mounts, corev1.VolumeMount{
			Name:      toolCredsVolumeName,
			MountPath: toolCredsMountPath,
			ReadOnly:  true,
		})
		volumes = append(volumes, corev1.Volume{
			Name: toolCredsVolumeName,
			VolumeSource: corev1.VolumeSource{
				Secret: &corev1.SecretVolumeSource{
					SecretName:  tool.CredentialSecretRef.Name,
					Items:       []corev1.KeyToPath{{Key: tool.CredentialSecretRef.Key, Path: "credential"}},
					DefaultMode: &secretMode,
				},
			},
		})
	}

	tcpProbe := func() corev1.ProbeHandler {
		return corev1.ProbeHandler{TCPSocket: &corev1.TCPSocketAction{Port: intstr.FromInt32(toolProxyPort)}}
	}

	pod := &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      toolProxyPodName(loopName, tool.Name),
			Namespace: ns,
			Labels:    toolProxyLabels(loopName, tool.Name),
		},
		Spec: corev1.PodSpec{
			AutomountServiceAccountToken: &falseP,
			DNSConfig:                    proxyNdotsOneDNSConfig(),
			SecurityContext: &corev1.PodSecurityContext{
				RunAsUser:    &uid,
				RunAsGroup:   &gid,
				RunAsNonRoot: &trueP,
			},
			Containers: []corev1.Container{{
				Name:  policy.ComponentToolProxyLabel,
				Image: image,
				Resources: corev1.ResourceRequirements{
					Limits: corev1.ResourceList{
						corev1.ResourceCPU:              resource.MustParse("100m"),
						corev1.ResourceMemory:           resource.MustParse("128Mi"),
						corev1.ResourceEphemeralStorage: resource.MustParse("100Mi"),
					},
					Requests: corev1.ResourceList{
						corev1.ResourceCPU:    resource.MustParse("10m"),
						corev1.ResourceMemory: resource.MustParse("32Mi"),
					},
				},
				SecurityContext: &corev1.SecurityContext{
					AllowPrivilegeEscalation: &falseP,
					RunAsNonRoot:             &trueP,
					RunAsUser:                &uid,
					RunAsGroup:               &gid,
					ReadOnlyRootFilesystem:   &readOnlyRootfs,
					Capabilities:             &corev1.Capabilities{Drop: []corev1.Capability{allCaps}},
					SeccompProfile:           &corev1.SeccompProfile{Type: corev1.SeccompProfileTypeRuntimeDefault},
				},
				Env:            env,
				VolumeMounts:   mounts,
				ReadinessProbe: &corev1.Probe{ProbeHandler: tcpProbe(), InitialDelaySeconds: 1, PeriodSeconds: 5},
				LivenessProbe:  &corev1.Probe{ProbeHandler: tcpProbe(), InitialDelaySeconds: 3, PeriodSeconds: 10},
			}},
			Volumes: volumes,
		},
	}
	// fence-wait (D38): the tool proxy holds the tool credential and its
	// policy is 0.0.0.0/0 minus the carve-outs; nothing in it starts before
	// that policy is up.
	r.prependFenceWait(&pod.Spec, uid, gid)
	// C2 + D101: the tool proxy pod carries the CURRENT Loop node placement
	// (it is Loop-scoped infrastructure, like the model proxy).
	r.applyLoopPlacement(&pod.Spec)
	return pod
}
