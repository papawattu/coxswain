package main

import (
	"fmt"
	"strings"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
)

// runnerLimitsFlag is the non-repeatable --runner-limits flag:
//
//	--runner-limits memory=<quantity>[,cpu=<quantity>]
//
// It raises the agent container's memory and CPU limits for the REFERENCE
// runner (a Loop whose spec.agent.harness is unset), whose limits are
// otherwise fixed at 512Mi and 500m (loop_controller.go, agentLimits). Named
// harnesses override their limits per harness via --agent-harness
// name=image,memory=Q,cpu=Q instead. Unset keeps today's 512Mi and 500m.
type runnerLimitsFlag struct {
	limits corev1.ResourceList
	set    bool
}

func newRunnerLimitsFlag() *runnerLimitsFlag {
	return &runnerLimitsFlag{}
}

func (f *runnerLimitsFlag) String() string {
	if f == nil {
		return ""
	}
	parts := make([]string, 0, 2)
	if q, ok := f.limits[corev1.ResourceMemory]; ok {
		parts = append(parts, "memory="+q.String())
	}
	if q, ok := f.limits[corev1.ResourceCPU]; ok {
		parts = append(parts, "cpu="+q.String())
	}
	return strings.Join(parts, ",")
}

// Set parses one memory=Q[,cpu=Q] entry. It is non-repeatable: a second call
// errors, so the flag names the reference runner's limits exactly once.
func (f *runnerLimitsFlag) Set(v string) error {
	if f.set {
		return fmt.Errorf("--runner-limits %q: given twice", v)
	}
	if v == "" {
		return nil
	}
	limits := corev1.ResourceList{}
	for _, kv := range strings.Split(v, ",") {
		k, val, ok := strings.Cut(kv, "=")
		var res corev1.ResourceName
		switch k {
		case "memory":
			res = corev1.ResourceMemory
		case "cpu":
			res = corev1.ResourceCPU
		default:
			return fmt.Errorf("--runner-limits %q: unknown option %q (want memory= or cpu=)", v, kv)
		}
		q, err := resource.ParseQuantity(val)
		if !ok || err != nil || q.Sign() <= 0 {
			return fmt.Errorf("--runner-limits %q: %s needs a positive quantity", v, k)
		}
		if _, dup := limits[res]; dup {
			return fmt.Errorf("--runner-limits %q: %s is given twice", v, k)
		}
		limits[res] = q
	}
	f.limits = limits
	f.set = true
	return nil
}
