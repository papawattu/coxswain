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

// T-68: the Loop's workspace PVC size is a Loop field
// (spec.workspace.sizeLimit), not a constant. The default stays 1Gi
// (platform default, unchanged when unset); a set value is requested
// verbatim by workspacePVCSpec, which BOTH the bootstrap (ensureWorkspacePVC)
// and the checkpoint restore path (createWorkspacePVCFromSnapshot) reuse —
// so the restore keeps the Loop's size. The immutability (CRD XValidation)
// and the restore-path behaviour have envtest specs
// (loop_restore_envtest_test.go); this file pins the pure-function size
// selection.
package controller

import (
	"testing"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// wsSizeLoop returns a minimal Loop with the given workspace sizeLimit (""
// for the unset default).
func wsSizeLoop(sizeLimit string) *coxv1alpha1.Loop {
	ws := testWorkspace()
	ws.SizeLimit = sizeLimit
	return &coxv1alpha1.Loop{
		ObjectMeta: metav1.ObjectMeta{Name: "ws-loop"},
		Spec: coxv1alpha1.LoopSpec{
			Goal:      loopGoal,
			Workspace: ws,
			Verify:    coxv1alpha1.VerifyConfig{AcceptanceChecks: []string{loopCheckCmd}},
		},
	}
}

// TestWorkspacePVCSpecSizeLimit pins the size selection: unset keeps the 1Gi
// platform default; a set value is requested verbatim (the value is
// pattern-validated at admission, so workspacePVCSpec never sees a malformed
// one).
func TestWorkspacePVCSpecSizeLimit(t *testing.T) {
	cases := []struct {
		name      string
		sizeLimit string
		want      string
	}{
		{"unset keeps the 1Gi platform default", "", "1Gi"},
		{"4Gi override", "4Gi", "4Gi"},
		{"512Mi override", "512Mi", "512Mi"},
		{"2T override (the pattern allows the bare T suffix)", "2T", "2T"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			pvc := workspacePVCSpec(wsSizeLoop(tc.sizeLimit))
			if pvc.Name != "ws-loop-workspace" {
				t.Fatalf("PVC name = %q, want ws-loop-workspace", pvc.Name)
			}
			q := pvc.Spec.Resources.Requests[corev1.ResourceStorage]
			if got := q.String(); got != tc.want {
				t.Fatalf("workspace PVC request = %q, want %q (sizeLimit %q)", got, tc.want, tc.sizeLimit)
			}
			// The shape the operator creates is otherwise unchanged: RWO,
			// default StorageClass (nil).
			if len(pvc.Spec.AccessModes) != 1 || pvc.Spec.AccessModes[0] != corev1.ReadWriteOnce {
				t.Fatalf("AccessModes = %v, want [ReadWriteOnce]", pvc.Spec.AccessModes)
			}
			if pvc.Spec.StorageClassName != nil {
				t.Fatalf("StorageClassName = %v, want nil (cluster default)", pvc.Spec.StorageClassName)
			}
		})
	}
}
