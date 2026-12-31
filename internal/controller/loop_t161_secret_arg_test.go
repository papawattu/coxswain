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
	"io"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
)

// t161Stream is a KubeArmor agent whose log holds one line, and the cluster
// around it: one sandbox pod that belongs to the Loop ns/l.
type t161Stream struct{ line string }

func (s t161Stream) Follow(ctx context.Context, _, _, _ string, _ *time.Time) (io.ReadCloser, error) {
	pr, pw := io.Pipe()
	go func() {
		_, _ = io.WriteString(pw, s.line+"\n")
		<-ctx.Done()
		_ = pw.CloseWithError(ctx.Err())
	}()
	return pr, nil
}

func (t161Stream) Discover(context.Context) ([]alerts.Peer, error) {
	return []alerts.Peer{
		{Namespace: "kubearmor", Pod: "agent", Kind: alerts.PeerEngine, Source: alerts.SourceKubeArmor},
		{Namespace: "ns", Pod: "l-sandbox", Kind: alerts.PeerWorkload},
	}, nil
}

func (t161Stream) PodLoop(context.Context, string, string) (string, string, bool) {
	return "ns", "l", true
}

func (t161Stream) LoopUID(context.Context, string, string) (types.UID, bool) {
	return "uid-t161", true
}

// TestConditionHoldsNoSecretArg is T-161 criterion 2 for the condition: a
// blocked command with a secret argument goes through the real relay, and the
// PolicyBlocked message shows the command without the secret.
func TestConditionHoldsNoSecretArg(t *testing.T) {
	const secret = "made-up-Pa55w0rd"
	stream := t161Stream{line: `{"updatedTime":"` + time.Now().Add(time.Second).UTC().Format(time.RFC3339Nano) +
		`","operation":"Process","namespaceName":"ns","podName":"l-sandbox","action":"Block",` +
		`"resource":"/usr/bin/tool login --password ` + secret + ` --email x"}`}
	holder := alerts.NewHolder()
	relay := &alerts.Relay{Source: stream, Discoverer: stream, Attributor: stream, Holder: holder, Interval: time.Hour}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- relay.Start(ctx) }()
	defer func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("relay: %v", err)
		}
	}()

	loop := &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: "l", Namespace: "ns", UID: "uid-t161"}}
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(2 * time.Millisecond) {
		if snap, ok := holder.Snapshot(loop.UID); ok && snap.Count == 1 && snap.Health == alerts.HealthHealthy {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the relay did not count the blocked action")
		}
	}

	changed := false
	(&LoopReconciler{Audit: holder}).recordBlockedActions(loop, &changed, visibilityState{})
	cond := meta.FindStatusCondition(loop.Status.Conditions, PolicyBlockedCondition)
	if !changed || cond == nil {
		t.Fatalf("no PolicyBlocked condition (changed=%v)", changed)
	}
	if want := "latest target /usr/bin/tool login --password [REDACTED] --email x"; !strings.Contains(cond.Message, want) {
		t.Errorf("the message does not show %q: %s", want, cond.Message)
	}
	if strings.Contains(cond.Message, secret) {
		t.Errorf("the message holds the secret: %s", cond.Message)
	}
}
