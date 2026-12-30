// T-216: the KubeArmor posture check.
//
// KubeArmor only ENFORCES a whitelist when the namespace's posture says
// "block". With the default posture "audit" the lists are logged only, and a
// Loop would report PolicyEnforced=True while no list holds (the T-216 defect).
// The operator therefore reads the posture on every pass of an enforcing Loop:
//
//   - the Loop's namespace object (its two posture annotations), and
//   - the kubearmor-config ConfigMap, read BY NAME in the KubeArmor agent
//     namespace (never by label: a look-alike in another namespace must not
//     count — reviewer 3aed7dcb4e point 3), and
//   - the agent's untrackedNs list (a namespace there is skipped entirely).
//
// The decision itself (decidePosture) is a pure function: it does no reads, so
// every branch is testable without a cluster. The reads and the read-failure
// episode (the grace minute, the retry pace) live on the enforcer.
package engine

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/papawattu/coxswain/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// The kubearmor-config ConfigMap and the keys the posture check reads. The
// ConfigMap is read by name in the agent namespace; these key names are the
// KubeArmor v1.7.5 config keys (KubeArmor/config/config.go).
const (
	KubearmorConfigName  = "kubearmor-config"
	cmKeyFilePosture     = "defaultFilePosture"
	cmKeyNetworkPosture  = "defaultNetworkPosture"
	cmKeyUntrackedNs     = "untrackedNs"
	annKeyFilePosture    = "kubearmor-file-posture"
	annKeyNetworkPosture = "kubearmor-network-posture"
	postureBlock         = "block"
	// defaultUntrackedNs is the KubeArmor agent's default untrackedNs list
	// (config.go: the --untracked-namespaces flag default). The agent namespace
	// itself and kube-system are untracked by default.
	defaultUntrackedNs = "kube-system,kubearmor"
)

// kaptListGVK is the GroupVersionKind of a KubeArmorPolicy list, for the
// unstructured List the posture check makes over the Loop's policies.
var kaptListGVK = schema.GroupVersionKind{Group: kaptGroup, Version: kaptVersion, Kind: kaptKind + "List"}

// postureGracePeriod is how long a running agent keeps running while the
// posture read keeps failing (PLAN §2 rule 5: "the agent goes on until the
// reads have failed for a full minute"). postureRetryPace is how often the
// operator retries a failing read during that minute.
const (
	postureGracePeriod = 60 * time.Second
	postureRetryPace   = 15 * time.Second
)

// posturePolicyList is one policy's list shape, used to decide which postures
// an enforcing policy needs (PLAN §2 rule 4: the file posture counts when a
// policy has an exec or files list, the network posture when it has a DNS
// list). Name is the friendly policy name the message cites (agent,
// egress-proxy, model-proxy, judge-proxy, tool-<name>).
type posturePolicyList struct {
	Name     string
	HasExec  bool
	HasFiles bool
	HasDNS   bool
}

// postureDecision is the outcome of the pure posture decision. Reason is empty
// when the posture holds (the Loop runs); otherwise it is one of
// ReasonNamespaceNotTracked / ReasonPostureNotBlocking, and Message is the
// condition / Event message (it names the policy and the list, and the command
// to fix the value).
type postureDecision struct {
	Reason  string
	Message string
}

// decidePosture is the pure posture decision (PLAN §2). It does no reads.
//
//	cmData      the kubearmor-config ConfigMap data
//	annotations the Loop namespace's annotations
//	untrackedNs the agent's untracked namespaces
//	loopNS, agentNS the Loop namespace and the KubeArmor agent namespace
//	policies    the Loop's policies and the lists each carries
func decidePosture(cmData map[string]string, annotations map[string]string, untrackedNs []string, loopNS, agentNS string, policies []posturePolicyList) postureDecision {
	// 1. An untracked namespace is skipped by KubeArmor whatever the posture.
	if slices.Contains(untrackedNs, loopNS) {
		return postureDecision{
			Reason:  ReasonNamespaceNotTracked,
			Message: fmt.Sprintf("the Loop namespace %q is in the KubeArmor agent's untrackedNs list, so KubeArmor does not enforce the policy lists there whatever the posture says; remove %q from untrackedNs to have it enforced", loopNS, loopNS),
		}
	}

	// 4. Which postures the policy actually needs. A posture only counts when a
	// policy carries a list it would enforce. With no list at all there is
	// nothing to enforce, so the posture does not hold the Loop.
	needsFile, needsNetwork := false, false
	for _, p := range policies {
		if p.HasExec || p.HasFiles {
			needsFile = true
		}
		if p.HasDNS {
			needsNetwork = true
		}
	}
	if !needsFile && !needsNetwork {
		return postureDecision{} // no list to enforce: the posture does not matter
	}

	// 2. Annotations win over the cluster, per posture (T-230). KubeArmor v1.7.5
	// (KubeArmor/core/kubeUpdate.go validateDefaultPosture) reads each posture
	// on its own: the namespace annotation when it is set (case-insensitive),
	// else that posture's cluster default (case-sensitive, as the ConfigMap
	// branch below). Only the postures a list needs count (rule 4, above): a
	// posture none of the policy's lists needs cannot hold the Loop, whatever
	// its value.
	fa, hasFa := annotations[annKeyFilePosture]
	na, hasNa := annotations[annKeyNetworkPosture]
	if hasFa || hasNa {
		if needsFile {
			if problem := annotationPostureProblem(annKeyFilePosture, fa, hasFa, cmKeyFilePosture, cmData[cmKeyFilePosture]); problem != "" {
				return postureDecision{
					Reason:  ReasonPostureNotBlocking,
					Message: fmt.Sprintf("the file posture of namespace %q is not block (%s), so %s would not be enforced. Set the annotation to block: %s", loopNS, problem, postureListsNeedingBlock(policies, true, false), annotateFixCmd(loopNS)),
				}
			}
		}
		if needsNetwork {
			if problem := annotationPostureProblem(annKeyNetworkPosture, na, hasNa, cmKeyNetworkPosture, cmData[cmKeyNetworkPosture]); problem != "" {
				return postureDecision{
					Reason:  ReasonPostureNotBlocking,
					Message: fmt.Sprintf("the network posture of namespace %q is not block (%s), so %s would not be enforced. Set the annotation to block: %s", loopNS, problem, postureListsNeedingBlock(policies, false, true), annotateFixCmd(loopNS)),
				}
			}
		}
		// Every posture a list needs is block: the annotations win, the cluster
		// values do not matter.
		return postureDecision{}
	}

	// 3. No annotation: the ConfigMap values must be exactly "block" (the
	// ConfigMap is case-sensitive, unlike the annotations). Only the postures a
	// list needs count (rule 4).
	var bad []string
	if needsFile && cmData[cmKeyFilePosture] != postureBlock {
		bad = append(bad, fmt.Sprintf("defaultFilePosture=%q", cmData[cmKeyFilePosture]))
	}
	if needsNetwork && cmData[cmKeyNetworkPosture] != postureBlock {
		bad = append(bad, fmt.Sprintf("defaultNetworkPosture=%q", cmData[cmKeyNetworkPosture]))
	}
	if len(bad) > 0 {
		return postureDecision{
			Reason: ReasonPostureNotBlocking,
			Message: fmt.Sprintf("the cluster posture in the %s ConfigMap of namespace %q is not block (%s), so %s would not be enforced. Set both to block: %s",
				KubearmorConfigName, agentNS, strings.Join(bad, ", "), postureListsNeedingBlock(policies, needsFile, needsNetwork), configFixCmd(agentNS)),
		}
	}
	return postureDecision{}
}

// postureListsNeedingBlock names the policies and lists that need the posture
// to be block (PLAN §2 rule 4: "the message names the policy and the list").
func postureListsNeedingBlock(policies []posturePolicyList, needsFile, needsNetwork bool) string {
	var parts []string
	for _, p := range policies {
		var lists []string
		if needsFile && p.HasExec {
			lists = append(lists, "exec")
		}
		if needsFile && p.HasFiles {
			lists = append(lists, "files")
		}
		if needsNetwork && p.HasDNS {
			lists = append(lists, "DNS")
		}
		if len(lists) > 0 {
			parts = append(parts, fmt.Sprintf("the %s %s list", p.Name, strings.Join(lists, " and ")))
		}
	}
	if len(parts) == 0 {
		return "the policy lists"
	}
	return strings.Join(parts, ", ")
}

// annotateFixCmd is the command that sets both posture annotations on a
// namespace (the fix for the annotation cases).
func annotateFixCmd(ns string) string {
	return fmt.Sprintf("kubectl annotate namespace %s %s=block %s=block --overwrite", ns, annKeyFilePosture, annKeyNetworkPosture)
}

// annotationPostureProblem reports the effective posture of one posture the way
// KubeArmor v1.7.5 reads it — the namespace annotation when it is set,
// else the cluster value — and returns the problem text when the effective
// value is not block. An annotation value is case-insensitive (KubeArmor
// compares with EqualFold); the cluster value is exactly "block" (the
// ConfigMap is case-sensitive, as the ConfigMap branch of decidePosture).
func annotationPostureProblem(annKey, annValue string, hasAnn bool, clusterKey, clusterValue string) string {
	if hasAnn {
		if strings.EqualFold(annValue, postureBlock) {
			return ""
		}
		return fmt.Sprintf("the %s annotation is %q", annKey, annValue)
	}
	if clusterValue == postureBlock {
		return ""
	}
	return fmt.Sprintf("the %s annotation is not set and the cluster %s is %q", annKey, clusterKey, clusterValue)
}

// configFixCmd is the command that sets both cluster posture values on the
// KubeArmorConfig (the fix for the ConfigMap case). It matches the notice of
// the v0.3.11 release page.
func configFixCmd(agentNS string) string {
	return fmt.Sprintf("kubectl -n %s patch kubearmorconfig kubearmorconfig-default --type merge -p '{\"spec\":{\"%s\":\"block\",\"%s\":\"block\"}}'", agentNS, cmKeyFilePosture, cmKeyNetworkPosture)
}

// posturePolicyListsFromKapt inspects one live KubeArmorPolicy spec and reports
// the lists it carries. In enforcing mode the emitter adds spec.process only
// when the exec list is non-empty, spec.file only when the files list is
// non-empty, and spec.network.matchDNSQueries only when the DNS list is
// non-empty, so the presence of each key is the presence of the list.
func posturePolicyListsFromKapt(liveSpec map[string]any, name string) posturePolicyList {
	p := posturePolicyList{Name: name}
	if _, ok := liveSpec[KaptProcessKey]; ok {
		p.HasExec = true
	}
	if _, ok := liveSpec[KaptFileKey]; ok {
		p.HasFiles = true
	}
	if net, ok := liveSpec["network"].(map[string]any); ok {
		if dns, ok := net[KaptMatchDNSKey].([]any); ok && len(dns) > 0 {
			p.HasDNS = true
		}
	}
	return p
}

// kaptFriendlyName maps a KubeArmorPolicy object name to the friendly policy
// name the posture message cites.
func kaptFriendlyName(kaptName, loopName string) string {
	prefix := "coxswain-" + loopName
	switch {
	case kaptName == prefix:
		return "agent"
	case kaptName == prefix+"-egress-proxy":
		return "egress-proxy"
	case kaptName == prefix+"-proxy":
		return "model-proxy"
	case kaptName == prefix+"-jproxy":
		return "judge-proxy"
	case strings.HasPrefix(kaptName, prefix+"-tool-"):
		return "tool-" + strings.TrimPrefix(kaptName, prefix+"-tool-")
	default:
		return kaptName
	}
}

// postureEpisode is the state of one Loop's posture-read handling. The start of
// the grace minute is in the memory of the operator: after a restart of the
// operator it begins again (PLAN §2, noted in the PR).
type postureEpisode struct {
	seq        int64     // counts failure episodes; one PostureReadFailed Event per seq
	started    time.Time // when the current failure episode began
	lastGood   time.Time // the time of the last successful posture read
	failing    bool      // a failure episode is open
	lastKnown  string    // the last confirmed posture ("file=block network=block")
	failedRead string    // the read that failed: "namespace", "configmap" or both
	err        string    // the error of the failing read
	message    string    // the condition/Event message for the reported reason
}

// postureEpisodes is the enforcer's per-Loop episode store, keyed by
// "<namespace>/<name>". The mutex guards it because reconciles of different
// Loops run on different goroutines.
type postureEpisodes struct {
	mu sync.Mutex
	m  map[string]*postureEpisode
}

func (pe *postureEpisodes) get(key string) *postureEpisode {
	pe.mu.Lock()
	defer pe.mu.Unlock()
	if pe.m == nil {
		pe.m = map[string]*postureEpisode{}
	}
	ep, ok := pe.m[key]
	if !ok {
		ep = &postureEpisode{}
		pe.m[key] = ep
	}
	return ep
}

// PostureNow is the enforcer's clock for the posture episode. It is injectable
// so the envtest specs can drive the grace minute without real time. When nil
// the enforcer uses time.Now.
func (e *KubeArmorEnforcer) postureNowFn() func() time.Time {
	if e.PostureNow != nil {
		return e.PostureNow
	}
	return time.Now
}

// PostureEpisode implements PostureReporter (enforcer.go): it returns the state
// of the Loop's posture handling so the controller can emit one
// PostureReadFailed Event per episode and build the condition message.
func (e *KubeArmorEnforcer) PostureEpisode(loop *v1alpha1.Loop) PostureEpisodeState {
	ep := e.episodes.get(e.postureKey(loop))
	return PostureEpisodeState{
		Failing:     ep.failing,
		Seq:         ep.seq,
		Started:     ep.started,
		LastGood:    ep.lastGood,
		LastPosture: ep.lastKnown,
		FailedRead:  ep.failedRead,
		Err:         ep.err,
		Message:     ep.message,
	}
}

func (e *KubeArmorEnforcer) postureKey(loop *v1alpha1.Loop) string {
	return loop.Namespace + "/" + loop.Name
}

// checkPosture reads the posture and decides whether the Loop's lists are
// enforced. It is called from Enforcing after fact 3 (the policy check) and
// before the T-212 start-time check. It returns (true, "") when the posture
// holds or the check does not apply, and (false, reason) when the posture holds
// the Loop. agentLiveSpec is the agent Kapt's spec (already read by Enforcing),
// used to know which lists the agent policy carries.
//
// A read that fails does not stop a running agent at once: a failing read gets
// the grace minute (PLAN §2 rule 5). An absent ConfigMap or a forbidden read is
// a definitive state and holds at once.
func (e *KubeArmorEnforcer) checkPosture(ctx context.Context, loop *v1alpha1.Loop, agentNS string, agentLiveSpec map[string]any) (bool, string) {
	if e.AllowUnenforced {
		return true, "" // nothing is refused with the escape hatch
	}

	// A posture only matters when a policy carries a list it would enforce
	// (PLAN §2 rule 4). With no list at all there is nothing to enforce, so the
	// posture does not hold the Loop and the posture is not even read. This also
	// keeps the check out of the way of a Loop whose policy carries no list (the
	// A1 static-check specs read a Kapt with only a selector).
	proxies := e.proxyPolicyLists(ctx, loop)
	policies := make([]posturePolicyList, 0, 1+len(proxies))
	policies = append(policies, posturePolicyListsFromKapt(agentLiveSpec, "agent"))
	policies = append(policies, proxies...)
	needsFile, needsNetwork := false, false
	for _, p := range policies {
		if p.HasExec || p.HasFiles {
			needsFile = true
		}
		if p.HasDNS {
			needsNetwork = true
		}
	}
	if !needsFile && !needsNetwork {
		return true, "" // no list to enforce: the posture does not matter
	}

	// Read the kubearmor-config ConfigMap BY NAME in the agent namespace, and
	// the Loop's namespace object (its annotations). Both go through a1Reader
	// (the direct API reader), past any cache.
	cm := &corev1.ConfigMap{}
	cmErr := e.a1Reader().Get(ctx, client.ObjectKey{Namespace: agentNS, Name: KubearmorConfigName}, cm)
	nsObj := &corev1.Namespace{}
	nsErr := e.a1Reader().Get(ctx, client.ObjectKey{Name: loop.Namespace}, nsObj)

	now := e.postureNowFn()()
	ep := e.episodes.get(e.postureKey(loop))

	// A successful read of BOTH closes any open episode and records the last
	// confirmed posture.
	if cmErr == nil && nsErr == nil {
		ep.failing = false
		ep.lastGood = now
		ep.lastKnown = fmt.Sprintf("file=%s network=%s", cm.Data[cmKeyFilePosture], cm.Data[cmKeyNetworkPosture])
		ep.failedRead = ""
		ep.err = ""

		decision := decidePosture(cm.Data, nsObj.Annotations, untrackedNsFromCm(cm.Data), loop.Namespace, agentNS, policies)
		ep.message = decision.Message
		if decision.Reason != "" {
			return false, decision.Reason
		}
		return true, ""
	}

	// A read failed. A forbidden or absent read is definitive: hold at once and
	// the message names the missing right or the object (PLAN §2 rule 5). A
	// transient failure gets the grace minute.
	if cmDef := isDefinitive(cmErr); cmDef {
		ep.failing = false
		ep.message = definitiveReadMsg("the "+KubearmorConfigName+" ConfigMap", cmErr, agentNS)
		return false, ReasonPostureUnknown
	}
	if nsDef := isDefinitive(nsErr); nsDef {
		ep.failing = false
		ep.message = definitiveReadMsg(fmt.Sprintf("the namespace object %q", loop.Namespace), nsErr, agentNS)
		return false, ReasonPostureUnknown
	}

	// Transient failure of at least one read: record it on the episode.
	ep.failedRead = failedReadDesc(cmErr, nsErr)
	ep.err = firstErrStr(cmErr, nsErr)

	// No agent runs (before the first start, spec 10): hold at once. The grace
	// minute below keeps a RUNNING agent from being stopped by a transient API
	// failure; with no agent running there is nothing to protect, so the failed
	// read holds the Loop at once. No episode opens: the PostureReadFailed Event
	// is the grace minute's visibility, and the condition carries this failure.
	if !e.sandboxAgentRunning(ctx, loop) {
		ep.message = fmt.Sprintf("the posture read (%s) failed (%s); no agent of this Loop is running, so the grace minute does not apply and the sandbox is held at once (D30 fail-closed)", ep.failedRead, ep.err)
		return false, ReasonPostureUnknown
	}

	if !ep.failing {
		ep.failing = true
		ep.seq++
		ep.started = now
	}

	// A failing read with a running agent: the agent goes on until the reads
	// have failed for a full minute. Within the grace minute the posture is
	// tolerated (the condition stays as it was); after it, PostureUnknown.
	if now.Sub(ep.started) >= postureGracePeriod {
		lastGoodText := "the posture has never been confirmed"
		if !ep.lastGood.IsZero() {
			lastGoodText = fmt.Sprintf("the last confirmed posture was %s at %s", ep.lastKnown, ep.lastGood.UTC().Format(time.RFC3339))
		}
		ep.message = fmt.Sprintf("the posture read (%s) has been failing for %s (%s); %s; the operator retries every %s and cannot confirm the lists are enforced, so the sandbox is held (D30 fail-closed)",
			ep.failedRead, durationText(now.Sub(ep.started)), ep.err, lastGoodText, postureRetryPace)
		return false, ReasonPostureUnknown
	}
	ep.message = ""
	return true, ""
}

// sandboxAgentRunning reports whether the agent container of the Loop's
// sandbox pod is running now. A failed posture read holds the Loop at once
// when no agent runs (PLAN §2 rule 5, spec 10): the grace minute protects a
// RUNNING agent, and before the first start nothing is running. A pod list
// that fails cannot show that no agent runs, so it counts as running (the
// grace minute applies, as with any other transient failure).
func (e *KubeArmorEnforcer) sandboxAgentRunning(ctx context.Context, loop *v1alpha1.Loop) bool {
	sandboxPods := &corev1.PodList{}
	if err := e.a1Reader().List(ctx, sandboxPods, client.InNamespace(loop.Namespace),
		client.MatchingLabels(sandboxPodTemplateLabels(loop.Name))); err != nil {
		return true // a failed list cannot show that no agent runs
	}
	for i := range sandboxPods.Items {
		if _, running := lastContainerStart(&sandboxPods.Items[i], agentContainer); running {
			return true
		}
	}
	return false
}

// isDefinitive reports whether err is a definitive read failure (forbidden or
// absent object): a permanent cluster fact that holds the Loop at once.
func isDefinitive(err error) bool {
	return err != nil && (errors.IsForbidden(err) || errors.IsNotFound(err))
}

// definitiveReadMsg builds the PostureUnknown message for a definitive read
// failure, naming the missing right or the object (PLAN §2 rule 5).
func definitiveReadMsg(what string, err error, agentNS string) string {
	if errors.IsForbidden(err) {
		return fmt.Sprintf("the operator cannot read %s (of namespace %q): the read is forbidden, so the missing right is named in the error (%s); the posture cannot be confirmed and the sandbox is held (D30 fail-closed)", what, agentNS, err.Error())
	}
	return fmt.Sprintf("the operator cannot read %s (of namespace %q): the object does not exist (%s); the posture cannot be confirmed and the sandbox is held (D30 fail-closed)", what, agentNS, err.Error())
}

// failedReadDesc names which read failed (for the PostureReadFailed message).
func failedReadDesc(cmErr, nsErr error) string {
	cm, ns := cmErr != nil, nsErr != nil
	switch {
	case cm && ns:
		return "the ConfigMap get and the namespace get"
	case cm:
		return "the ConfigMap get"
	default:
		return "the namespace get"
	}
}

// firstErrStr returns the first non-nil error's message.
func firstErrStr(errs ...error) string {
	for _, err := range errs {
		if err != nil {
			return err.Error()
		}
	}
	return ""
}

// durationText renders a duration in whole seconds (for messages).
func durationText(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	return fmt.Sprintf("%dm%s", int(d.Minutes()), func() string {
		if s := int(d.Seconds()) % 60; s > 0 {
			return fmt.Sprintf("%ds", s)
		}
		return ""
	}())
}

// untrackedNsFromCm parses the agent's untrackedNs list from the ConfigMap. The
// key is absent by default (the agent uses its flag default), so an absent key
// falls back to the KubeArmor default list.
func untrackedNsFromCm(cmData map[string]string) []string {
	raw, ok := cmData[cmKeyUntrackedNs]
	if !ok || strings.TrimSpace(raw) == "" {
		return strings.Split(defaultUntrackedNs, ",")
	}
	var out []string
	for s := range strings.SplitSeq(raw, ",") {
		if t := strings.TrimSpace(s); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// proxyPolicyLists lists the Loop's proxy KubeArmorPolicies and reports the
// lists each carries (the agent Kapt is handled by the caller, which already
// has its spec). A read failure is not fatal: it returns nil and the decision
// runs on the agent Kapt alone.
func (e *KubeArmorEnforcer) proxyPolicyLists(ctx context.Context, loop *v1alpha1.Loop) []posturePolicyList {
	kaptList := &unstructured.UnstructuredList{}
	kaptList.SetGroupVersionKind(kaptListGVK)
	if err := e.a1Reader().List(ctx, kaptList, client.InNamespace(loop.Namespace)); err != nil {
		return nil
	}
	prefix := "coxswain-" + loop.Name
	var out []posturePolicyList
	for i := range kaptList.Items {
		item := &kaptList.Items[i]
		name := item.GetName()
		// The agent Kapt (name == prefix) is handled by the caller; skip it.
		if name == prefix || !strings.HasPrefix(name, prefix+"-") {
			continue
		}
		spec, found, _ := unstructured.NestedMap(item.Object, KaptSpecKey)
		if !found {
			continue
		}
		out = append(out, posturePolicyListsFromKapt(spec, kaptFriendlyName(name, loop.Name)))
	}
	return out
}
