package controller

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	batchv1 "k8s.io/api/batch/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

var _ = Describe("T-73: the passing verify's check output is recorded", func() {
	ctx := context.Background()
	const name, check1 = "t73loop", "check-1"
	const said = "ok  example/pkg  0.01s\n"

	// verifying drives a two-check Loop to Verifying and plants its verify pod:
	// check-0 silent, check-1 in the given state.
	verifying := func(state corev1.ContainerState) (string, *LoopReconciler) {
		ns := "t73-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		spec := s5aLoopSpec()
		spec.Verify.AcceptanceChecks = []string{"test -f marker", "go test ./..."}
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: spec,
		})).To(Succeed())
		r := s5aDriveToVerifying(ns, name)
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-verify-1", Namespace: ns}, job)).To(Succeed())
		s5aVerifyPod(ctx, ns, name, job.Name, 0)
		pod := &corev1.Pod{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-verify-pod", Namespace: ns}, pod)).To(Succeed())
		pod.Status.InitContainerStatuses = append(s5aVerifyAllPassInitStatuses(0),
			corev1.ContainerStatus{Name: check1, State: state})
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
		return ns, r
	}
	terminated := func(code int32) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: said}}
	}

	It("records each check's output, attributed to the passing iteration and pin", func() {
		ns, r := verifying(terminated(0))
		defer deleteNS(ctx, ns)
		loop := s5aReconcile(r, ns, name)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseSucceeded))
		Expect(loop.Status.Verify.CheckOutputs).To(Equal([]coxv1alpha1.VerifyCheckOutput{
			{Check: s5aCheck0, State: coxv1alpha1.CheckOutputComplete},
			{Check: check1, Output: said, State: coxv1alpha1.CheckOutputComplete},
		}))
		Expect(loop.Status.Verify.VerifiedCommit).To(Equal(s5aHeadCommit))
		Expect(loop.Status.Verify.Iteration).NotTo(BeNil())
		Expect(int(*loop.Status.Verify.Iteration)).To(Equal(loop.Status.Iteration))
	})

	It("bounds every check's termination message by the pod's container count", func() {
		ns, _ := verifying(terminated(0))
		defer deleteNS(ctx, ns)
		job := &batchv1.Job{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name + "-verify-1", Namespace: ns}, job)).To(Succeed())
		spec := job.Spec.Template.Spec
		budget := checkTailBytes(len(spec.InitContainers) + len(spec.Containers))
		got := make([]string, 0, 2)
		for _, c := range spec.InitContainers[len(spec.InitContainers)-2:] {
			got = append(got, c.Command[2])
		}
		Expect(got).To(Equal([]string{
			checkTeed("test -f marker", verifyTerminationLogPath, budget),
			checkTeed("go test ./...", verifyTerminationLogPath, budget),
		}))
	})

	It("records nothing while a check is still running", func() {
		ns, r := verifying(corev1.ContainerState{Running: &corev1.ContainerStateRunning{}})
		defer deleteNS(ctx, ns)
		loop := s5aReconcile(r, ns, name)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying))
		Expect(loop.Status.Verify.CheckOutputs).To(BeEmpty())
	})

	It("records nothing for a verify that fails", func() {
		ns, r := verifying(terminated(1))
		defer deleteNS(ctx, ns)
		loop := s5aReconcile(r, ns, name)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		Expect(loop.Status.Verify.CheckOutputs).To(BeEmpty())
	})

	It("updates the deliver description when the record appears later (I43)", func() {
		ns := "t73-cm-" + nowSuffix()
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		defer deleteNS(ctx, ns)
		r := s6Succeeded(name, ns, "")
		body := func() string {
			s6Reconcile(r, ns, name)
			cm := &corev1.ConfigMap{}
			Expect(k8sClient.Get(ctx, types.NamespacedName{Name: deliverDescriptionConfigName(name), Namespace: ns}, cm)).To(Succeed())
			return cm.Data[deliverDescriptionDataKey]
		}
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		loop.Status.Verify.CheckOutputs = nil
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		Expect(body()).NotTo(ContainSubstring("## Verify output"))
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		loop.Status.Verify.CheckOutputs = []coxv1alpha1.VerifyCheckOutput{
			{Check: s5aCheck0, Output: said, State: coxv1alpha1.CheckOutputComplete},
		}
		Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
		Expect(body()).To(And(ContainSubstring("## Verify output"), ContainSubstring(said)))
	})
})
