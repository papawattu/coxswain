package controller

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	sandboxv1beta1 "sigs.k8s.io/agent-sandbox/api/v1beta1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

// t119RunPhaseInit runs the real phase-init binary on an argv taken from the
// pod, after the kubelet's $ rewriting. Only the --dest path is substituted.
func t119RunPhaseInit(t d154TB, command []string, dest string) {
	t.Helper()
	args := make([]string, 0, len(command))
	for _, a := range command[1:] {
		if strings.HasPrefix(a, "--dest=") {
			a = "--dest=" + dest
		}
		args = append(args, kubeletRewrite(a, map[string]string{"HOME": "/scratch"}))
	}
	if out, err := exec.Command(d154InitBinaryT(t), args...).CombinedOutput(); err != nil {
		t.Fatalf("phase-init binary failed: %v\n%s", err, out)
	}
}

var _ = Describe("T-119: a failed check's output reaches the next Implementing run", func() {
	ctx := context.Background()
	const first = "FAIL 'one' \"x\"\n$$ $(HOME) $HOME\n"

	var (
		ns, name string
		r        *LoopReconciler
	)

	getLoop := func() *coxv1alpha1.Loop {
		GinkgoHelper()
		loop := &coxv1alpha1.Loop{}
		Expect(k8sClient.Get(ctx, types.NamespacedName{Name: name, Namespace: ns}, loop)).To(Succeed())
		return loop
	}
	recorded := func() string {
		GinkgoHelper()
		if v := getLoop().Status.Verify; v != nil {
			return v.LastCheckFailure
		}
		return ""
	}
	// setCheck gives the current verify Job's pod this check-0 state.
	setCheck := func(state corev1.ContainerState) {
		GinkgoHelper()
		pod := &corev1.Pod{}
		key := types.NamespacedName{Name: name + "-verify-pod", Namespace: ns}
		if k8sClient.Get(ctx, key, pod) != nil {
			s5aVerifyPodInProg(ctx, ns, name, verifyJobName(getLoop()))
			Expect(k8sClient.Get(ctx, key, pod)).To(Succeed())
		}
		inits := pod.Status.InitContainerStatuses
		inits[len(inits)-1].State = state
		Expect(k8sClient.Status().Update(ctx, pod)).To(Succeed())
	}
	exited := func(code int32, output string) corev1.ContainerState {
		return corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{ExitCode: code, Message: output}}
	}
	// nextVerify drives the current Implementing run to a new verify.
	nextVerify := func() {
		GinkgoHelper()
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &corev1.Pod{
			ObjectMeta: metav1.ObjectMeta{Name: name + "-verify-pod", Namespace: ns},
		}, client.GracePeriodSeconds(0)))).To(Succeed())
		iteration := getLoop().Status.Iteration
		s5aEnsureSandbox(ns, name)
		r.readPhaseClaim = func(context.Context, *coxv1alpha1.Loop) (*PhaseClaim, error) {
			return &PhaseClaim{ObservedPhase: coxv1alpha1.LoopPhaseImplementing, Status: "success",
				Iteration: iteration, HeadCommit: s5aHeadCommit}, nil
		}
		loop := s5aReconcile(r, ns, name)
		r.readPhaseClaim = func(context.Context, *coxv1alpha1.Loop) (*PhaseClaim, error) { return nil, nil }
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying))
	}
	// feedbackFile recreates the sandbox and returns what its phase-init writes
	// ("" when it writes no file).
	feedbackFile := func() string {
		GinkgoHelper()
		key := types.NamespacedName{Name: name + "-sandbox", Namespace: ns}
		Expect(client.IgnoreNotFound(k8sClient.Delete(ctx, &sandboxv1beta1.Sandbox{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: ns},
		}))).To(Succeed())
		var command []string
		for range 5 {
			s5aReconcile(r, ns, name)
			sb := &sandboxv1beta1.Sandbox{}
			if k8sClient.Get(ctx, key, sb) != nil {
				continue
			}
			for _, c := range sb.Spec.PodTemplate.Spec.InitContainers {
				if c.Name == phaseInitContainerName {
					command = c.Command
				}
			}
			break
		}
		Expect(command).NotTo(BeEmpty(), "the operator made no sandbox with a phase-init container")
		dest := GinkgoT().TempDir()
		t119RunPhaseInit(GinkgoT(), command, dest)
		b, err := os.ReadFile(filepath.Join(dest, ".coxswain", coxVerifyFeedbackFile))
		if os.IsNotExist(err) {
			return ""
		}
		Expect(err).NotTo(HaveOccurred())
		return string(b)
	}

	BeforeEach(func() {
		ns, name = "t119-"+nowSuffix(), "t119"
		Expect(k8sClient.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})).To(Succeed())
		DeferCleanup(func() {
			_ = k8sClient.Delete(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: ns}})
		})
		Expect(k8sClient.Create(ctx, &coxv1alpha1.Loop{
			ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}, Spec: s5aLoopSpec(),
		})).To(Succeed())
		r = s5aDriveToVerifying(ns, name)
		Expect(s5aReconcile(r, ns, name).Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying))
	})

	It("records nothing while the check is Waiting or Running", func() {
		for _, state := range []corev1.ContainerState{
			{Waiting: &corev1.ContainerStateWaiting{Reason: "PodInitializing"}},
			{Running: &corev1.ContainerStateRunning{}},
		} {
			setCheck(state)
			Expect(s5aReconcile(r, ns, name).Status.Phase).To(Equal(coxv1alpha1.LoopPhaseVerifying))
			Expect(recorded()).To(BeEmpty())
		}
		// The positive control: the same pod, once the check has failed.
		setCheck(exited(1, first))
		s5aReconcile(r, ns, name)
		Expect(recorded()).NotTo(BeEmpty())
	})

	It("carries each failure to the next run, survives a sandbox restart, and clears on a pass", func() {
		setCheck(exited(3, first))
		loop := s5aReconcile(r, ns, name)
		Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		want := "Check command:\n" + loopCheckCmd + "\nExit code: 3\nOutput (the end, at most 2048 bytes):\n" + first
		Expect(feedbackFile()).To(Equal(want))
		Expect(feedbackFile()).To(Equal(want), "a recreated sandbox in the same iteration")

		By("replacing it with a second, different failure")
		nextVerify()
		setCheck(exited(4, "FAIL two\n"))
		Expect(s5aReconcile(r, ns, name).Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
		Expect(feedbackFile()).To(And(ContainSubstring("Exit code: 4"), HaveSuffix("FAIL two\n"), Not(ContainSubstring("one"))))

		By("clearing it when the verify passes")
		nextVerify()
		setCheck(exited(0, "ok\n"))
		Expect(s5aReconcile(r, ns, name).Status.Phase).To(Equal(coxv1alpha1.LoopPhaseSucceeded))
		Expect(recorded()).To(BeEmpty())
	})

	// The new plan already answers the failure, in both approval modes. The
	// earlier Implement-path failure is there to prove that it goes too.
	for _, mode := range []coxv1alpha1.ApprovalMode{coxv1alpha1.ApprovalModeAuto, coxv1alpha1.ApprovalModeManual} {
		It("sends nothing to the Implementing run after a re-plan, approval mode "+string(mode), func() {
			setCheck(exited(1, first))
			s5aReconcile(r, ns, name)
			Expect(recorded()).NotTo(BeEmpty())
			nextVerify()
			loop := getLoop()
			loop.Spec.Verify.OnVerifyFail = coxv1alpha1.OnVerifyFailPlan
			loop.Spec.Approval = &coxv1alpha1.Approval{Mode: mode}
			Expect(k8sClient.Update(ctx, loop)).To(Succeed())
			setCheck(exited(1, "FAIL two\n"))
			loop = s5aReconcile(r, ns, name)
			Expect(loop.Status.Phase).To(Equal(coxv1alpha1.LoopPhasePlanning))
			Expect(loop.Status.Verify.LastFailureSummary).To(ContainSubstring("FAIL two"), "the planner still gets it")

			if mode == coxv1alpha1.ApprovalModeManual {
				setCondition(loop, coxv1alpha1.PlanApprovedCondition, metav1.ConditionTrue, "Approved",
					"Approved: "+strings.Repeat("1234567890abcdef", 4))
				Expect(k8sClient.Status().Update(ctx, loop)).To(Succeed())
			}
			s5aEnsureSandbox(ns, name)
			r.readPhaseClaim = func(context.Context, *coxv1alpha1.Loop) (*PhaseClaim, error) {
				return &PhaseClaim{ObservedPhase: coxv1alpha1.LoopPhasePlanning, Status: "success",
					Iteration: loop.Status.Iteration, PlanAttempt: loop.Status.PlanAttempt}, nil
			}
			after := s5aReconcile(r, ns, name)
			r.readPhaseClaim = func(context.Context, *coxv1alpha1.Loop) (*PhaseClaim, error) { return nil, nil }
			Expect(after.Status.Phase).To(Equal(coxv1alpha1.LoopPhaseImplementing))
			Expect(feedbackFile()).To(BeEmpty())
		})
	}
})
