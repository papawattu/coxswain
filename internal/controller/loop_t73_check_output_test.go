package controller

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
)

const t73Heading = "## Verify output"

// t73Loop is a4FactsLoop (3 declared checks, pin accepted) carrying the
// operator's record of each check's output.
func t73Loop() *coxv1alpha1.Loop {
	l := a4FactsLoop()
	l.Status.Verify.CheckOutputs = []coxv1alpha1.VerifyCheckOutput{
		{Check: "check-0", Output: "", State: coxv1alpha1.CheckOutputComplete},
		{Check: "check-1", Output: "ok  example/pkg  0.01s\n", State: coxv1alpha1.CheckOutputComplete},
		{Check: "check-2", Output: checkTruncationMarker(900) + "\nthe last lines\n", State: coxv1alpha1.CheckOutputTruncated},
	}
	return l
}

func t73Body(l *coxv1alpha1.Loop) string {
	return renderDeliverDescriptionBody(deliverDescriptionForLoop(l))
}

// TestDeliverDescriptionVerifyOutput (T-73 AC2): the body carries each
// check's recorded output, labelled with its container and declared command,
// under the Last verify line and naming the verified commit.
func TestDeliverDescriptionVerifyOutput(t *testing.T) {
	body := t73Body(t73Loop())
	for _, want := range []string{
		t73Heading,
		"`c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4`",
		"**check-0**",
		"$ test -f handoff/marker.txt\n(no output)\n",
		"**check-1**",
		"$ go test ./...\nok  example/pkg  0.01s\n",
		"**check-2** (truncated: only the end of the output was recorded)",
		"$ grep -q PASS handoff/evidence.txt\n# TRUNCATED:900 showing the last 900 bytes of output\nthe last lines\n",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body does not contain %q:\n%s", want, body)
		}
	}
	last, out, hist := strings.Index(body, "**Last verify:**"), strings.Index(body, t73Heading),
		strings.Index(body, "## Verify results per iteration")
	if last >= out || out >= hist {
		t.Errorf("the section must sit under the Last verify line (last=%d output=%d history=%d)", last, out, hist)
	}
}

// TestDeliverDescriptionVerifyOutputFailClosed (T-73 AC2): a record that does
// not belong to the pin is never shown as evidence, and no record means no
// section.
func TestDeliverDescriptionVerifyOutputFailClosed(t *testing.T) {
	for name, mutate := range map[string]func(*coxv1alpha1.Loop){
		"record names another commit": func(l *coxv1alpha1.Loop) {
			l.Status.Verify.VerifiedCommit = "ffffffffffffffffffffffffffffffffffffffff"
		},
		"no pin":    func(l *coxv1alpha1.Loop) { l.Status.CurrentVerify = nil },
		"no record": func(l *coxv1alpha1.Loop) { l.Status.Verify.CheckOutputs = nil },
	} {
		l := t73Loop()
		mutate(l)
		body := t73Body(l)
		if strings.Contains(body, t73Heading) || strings.Contains(body, "example/pkg") {
			t.Errorf("%s: the body must carry no verify output:\n%s", name, body)
		}
	}
}

// TestDeliverDescriptionVerifyOutputNotRecorded: a check the total cap left
// out says so; it never reads as silent.
func TestDeliverDescriptionVerifyOutputNotRecorded(t *testing.T) {
	l := t73Loop()
	l.Status.Verify.CheckOutputs[0].State = coxv1alpha1.CheckOutputNotRecorded
	body := t73Body(l)
	if !strings.Contains(body, "**check-0** (not recorded)") {
		t.Errorf("an unrecorded output must say so:\n%s", body)
	}
	if strings.Contains(body, "(no output)") {
		t.Errorf("an unrecorded output must not read as silent:\n%s", body)
	}
}

// TestDeliverDescriptionVerifyOutputCannotEscapeFence: a check runs the
// agent's code, so its output is untrusted text. A ``` line in it must not
// close the fence.
func TestDeliverDescriptionVerifyOutputCannotEscapeFence(t *testing.T) {
	l := t73Loop()
	l.Status.Verify.CheckOutputs[1].Output = "```\n## injected heading\n````\n"
	body := t73Body(l)
	const fence = "`````"
	want := fence + "\n$ go test ./...\n```\n## injected heading\n````\n" + fence + "\n"
	if !strings.Contains(body, want) {
		t.Errorf("the fence must be longer than any backtick run in the output:\n%s", body)
	}
}

// TestClearTamperRecordClearsCheckOutputs: the outputs belong to the pin, so
// they go where the pin's other evidence goes.
func TestClearTamperRecordClearsCheckOutputs(t *testing.T) {
	l := t73Loop()
	clearTamperRecord(l.Status.Verify)
	if l.Status.Verify.CheckOutputs != nil {
		t.Errorf("clearTamperRecord left check outputs behind: %+v", l.Status.Verify.CheckOutputs)
	}
}

// TestRecordCheckOutputsTotalCap: outputs fill the 16 KiB total in check
// order; one that does not fit is marked, never cut, and a later one that
// fits is still kept.
func TestRecordCheckOutputsTotalCap(t *testing.T) {
	sizes := []int{4000, 4000, 4000, 4000, 4000, 100}
	pod := &corev1.Pod{}
	for i, n := range sizes {
		pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, corev1.ContainerStatus{
			Name: fmt.Sprintf("check-%d", i),
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
				Message: strings.Repeat("x", n),
			}},
		})
	}
	loop := &coxv1alpha1.Loop{Status: coxv1alpha1.LoopStatus{Verify: &coxv1alpha1.VerifyStatus{}}}
	(&LoopReconciler{}).recordCheckOutputs(loop, pod, len(sizes))
	got := loop.Status.Verify.CheckOutputs
	if len(got) != len(sizes) {
		t.Fatalf("recorded %d entries, want %d", len(got), len(sizes))
	}
	for i, o := range got {
		wantState, wantLen := coxv1alpha1.CheckOutputComplete, sizes[i]
		if i == 4 {
			wantState, wantLen = coxv1alpha1.CheckOutputNotRecorded, 0
		}
		if o.State != wantState || len(o.Output) != wantLen {
			t.Errorf("%s: state=%s len=%d, want %s/%d", o.Check, o.State, len(o.Output), wantState, wantLen)
		}
	}
}

// TestRecordCheckOutputsState: the state is read from the script's marker
// line, never guessed from the length; a check with no record says so.
func TestRecordCheckOutputsState(t *testing.T) {
	cut := checkTruncationMarker(900) + "\nthe end\n"
	messages := []string{cut, "# TRUNCATED: is just what this check prints\n", strings.Repeat("x", 4096), ""}
	pod := &corev1.Pod{}
	for i, m := range messages {
		pod.Status.InitContainerStatuses = append(pod.Status.InitContainerStatuses, corev1.ContainerStatus{
			Name:  fmt.Sprintf("check-%d", i),
			State: corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{Message: m}},
		})
	}
	loop := &coxv1alpha1.Loop{Status: coxv1alpha1.LoopStatus{Verify: &coxv1alpha1.VerifyStatus{}}}
	(&LoopReconciler{}).recordCheckOutputs(loop, pod, len(messages)+1)
	got := loop.Status.Verify.CheckOutputs
	want := []coxv1alpha1.VerifyCheckOutput{
		{Check: "check-0", Output: cut, State: coxv1alpha1.CheckOutputTruncated},
		{Check: "check-1", Output: messages[1], State: coxv1alpha1.CheckOutputComplete},
		{Check: "check-2", Output: messages[2], State: coxv1alpha1.CheckOutputComplete},
		{Check: "check-3", State: coxv1alpha1.CheckOutputComplete},
		{Check: "check-4", State: coxv1alpha1.CheckOutputNotRecorded},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %+v\nwant %+v", got, want)
	}
}
