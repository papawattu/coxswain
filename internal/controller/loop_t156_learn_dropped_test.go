// Copyright 2026 papawattu.
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//	http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.
package controller

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
)

// t156Save saves the summary with the real save step and returns the dropped
// number and the records in the ConfigMap.
type t156Save func(recs []alerts.Record, refused int64) (dropped int64, saved string)

func t156Saver(t *testing.T) t156Save {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, coxv1alpha1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	loop := &coxv1alpha1.Loop{ObjectMeta: metav1.ObjectMeta{Name: "l1", Namespace: "ns", UID: "t156"}}
	audit := &f62Audit{learnRecs: map[types.UID][]alerts.Record{}, learnDropped: map[types.UID]int64{}}
	r := &LoopReconciler{Client: fake.NewClientBuilder().WithScheme(scheme).Build(), Scheme: scheme, Audit: audit}
	return func(recs []alerts.Record, refused int64) (int64, string) {
		t.Helper()
		audit.SetLearnSummary(loop.UID, recs, refused)
		if !r.saveLearnSummary(context.Background(), loop) {
			t.Fatal("the summary was not saved")
		}
		cm := &corev1.ConfigMap{}
		if err := r.Get(context.Background(), types.NamespacedName{Namespace: "ns", Name: learnSummaryCMName("l1")}, cm); err != nil {
			t.Fatal(err)
		}
		dropped, err := strconv.ParseInt(cm.Data[learnSummaryDroppedKey], 10, 64)
		if err != nil {
			t.Fatal(err)
		}
		return dropped, cm.Data[learnSummaryRecordsKey]
	}
}

// t156Hosts returns n distinct connects with 200-byte hosts.
func t156Hosts(n int) []alerts.Record {
	recs := make([]alerts.Record, n)
	for i := range recs {
		recs[i] = alerts.Record{
			Time: "2026-12-28T10:00:00Z", Loop: "l1", Namespace: "ns", Source: alerts.SourceEgress, Action: "connect",
			Target: fmt.Sprintf("h%06d", i) + strings.Repeat("a", 193) + ":443", Detail: "reason=not-allowed", Count: 1,
		}
	}
	return recs
}

// TestLearnSummaryDroppedAddsBothLimits (T-156, criteria 1 and 2): the records
// that the relay refused and the records that do not fit in the ConfigMap are
// different records, so the dropped number is their sum.
//
// Mutation: the larger of the two instead of the sum -> fails.
func TestLearnSummaryDroppedAddsBothLimits(t *testing.T) {
	save := t156Saver(t)
	const kept, refused = 6000, 5000
	dropped, records := save(t156Hosts(kept), refused)
	saved := len(parseLearnRecords(records))
	if saved >= kept {
		t.Fatalf("all %d records fit in the ConfigMap; the fixture must exceed its limit", saved)
	}
	if notSaved := int64(kept - saved + refused); dropped != notSaved {
		t.Errorf("dropped = %d, want the %d records that are not in the ConfigMap", dropped, notSaved)
	}
}

// TestLearnSummaryDroppedIsStable (T-156, criterion 3): a save without new
// records does not change the number, and it does not change the saved records:
// a longer record would take the place of another one.
func TestLearnSummaryDroppedIsStable(t *testing.T) {
	const busyDirs = 10
	// Busy directories become one entry each. Their counts are the part of a
	// saved record that can change without a new record.
	busy := t156Hosts(6000)
	for d := range busyDirs {
		for f := range 6 {
			rec := learnSummaryTestRecord(fmt.Sprintf("/busy%03d/file%02d", d, f), 1, "2026-12-28T10:00:00Z")
			rec.Namespace = "ns"
			busy = append(busy, rec)
		}
	}
	// A few files with long names pass the limit too. The time of a save grows
	// with the square of the number of files.
	files := slices.Clone(busy[6000:])
	for i := range 400 {
		rec := learnSummaryTestRecord(fmt.Sprintf("/f%06d%s", i, strings.Repeat("a", 3000)), 1, "2026-12-28T10:00:00Z")
		rec.Namespace = "ns"
		files = append(files, rec)
	}
	for name, recs := range map[string][]alerts.Record{"hosts": t156Hosts(6000), "hosts and busy directories": busy, "files and busy directories": files} {
		t.Run(name, func(t *testing.T) {
			save := t156Saver(t)
			first, firstRecords := save(recs, 5000)
			if first <= 5000 {
				t.Fatalf("dropped = %d: all records fit in the ConfigMap; the fixture must exceed its limit", first)
			}
			for n := 2; n <= 3; n++ {
				dropped, records := save(recs, 5000)
				if dropped != first {
					t.Fatalf("save %d changed dropped from %d to %d", n, first, dropped)
				}
				if records != firstRecords {
					t.Fatalf("save %d changed the saved records", n)
				}
			}
		})
	}
}

// TestLearnSummaryFileCountsDoNotGrow (T-156): a save again of the same relay
// records keeps the count of a collapsed directory, and a higher cumulative
// count of the relay replaces it.
func TestLearnSummaryFileCountsDoNotGrow(t *testing.T) {
	file := func(name string, count int64) alerts.Record {
		return learnSummaryTestRecord("/busy/"+name, count, "2026-12-28T10:00:00Z")
	}
	var saved []alerts.Record
	save := func(recs ...alerts.Record) int64 {
		t.Helper()
		merged := compactLearnFileRecords(mergeLearnRecords(saved, recs), "l1")
		setLearnFileCounts(merged, saved, recs)
		if len(merged) != 1 || merged[0].Target != "/busy/" {
			t.Fatalf("targets = %v, want only /busy/", targetsOf(merged))
		}
		saved = merged
		return merged[0].Count
	}
	recs := []alerts.Record{file("a", 1), file("b", 1), file("c", 1), file("d", 1), file("e", 1), file("f", 0)}
	for n := range 3 {
		if got := save(recs...); got != 6 {
			t.Fatalf("save %d: count = %d, want 6", n+1, got)
		}
	}
	recs[0].Count = 5
	if got := save(recs...); got != 10 {
		t.Errorf("count = %d after four more uses, want 10", got)
	}
	// After an operator restart the relay counts from 0.
	if got := save(file("a", 1)); got != 10 {
		t.Errorf("count = %d after a restart, want 10", got)
	}
}

// TestLearnSummaryDroppedKeepsTheNumberOfARestart (T-156): after a restart the
// relay starts at 0, and the saved number stays.
func TestLearnSummaryDroppedKeepsTheNumberOfARestart(t *testing.T) {
	save := t156Saver(t)
	first, _ := save(t156Hosts(6000), 5000)
	if dropped, _ := save(t156Hosts(1), 0); dropped != first {
		t.Errorf("dropped = %d after a restart, want %d", dropped, first)
	}
}
