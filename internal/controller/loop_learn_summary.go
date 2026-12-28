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

// D119 step 2: the controller persists the relay's per-Loop learn summary
// (held in memory by alerts.Holder since step 1, D119 = (b), R51 I236) into a
// controller-owned ConfigMap so it survives an operator restart and is
// readable by `cox policy suggest` without depending on log retention.
//
// The ConfigMap is <loop>-learn-summary in the Loop's namespace. It carries:
//   - records.jsonl: one alerts.WriteRecord JSON line per distinct record,
//     sorted by alerts.LearnKey (the relay's own key).
//   - dropped: how many times a record was dropped, at least: the relay's
//     count at its memory limits plus the records trimmed at the 900 KiB size
//     bound here. It never decreases.
//
// The ConfigMap is updated (not re-created) on every reconcile for a
// learn-mode Loop. The resolved policy decides the mode (every referenced
// policy is auditOnly), not the PolicyEnforced condition: the condition also
// changes when the engine has a problem. A finished Loop's records are saved
// once more after learnSettleDelay and then freed, because all Loops share one
// memory limit (docs/specs/learn-summary-size.md). The merge is idempotent: existing records are keyed by
// the same alerts.LearnKey, and the count for each key is max(existing,
// new) — the relay's Count is cumulative, so a new reconcile that sees the
// same record with a higher Count wins.

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	logf "sigs.k8s.io/controller-runtime/pkg/log"

	coxv1alpha1 "github.com/papawattu/coxswain/api/v1alpha1"
	"github.com/papawattu/coxswain/internal/alerts"
	"github.com/papawattu/coxswain/internal/policy"
)

// learnSummaryCMName is the ConfigMap name for one Loop's learn summary.
func learnSummaryCMName(loopName string) string {
	return loopName + "-learn-summary"
}

// learnSummaryRecordsKey is the records.jsonl data key.
const learnSummaryRecordsKey = "records.jsonl"

// learnSummaryDroppedKey is the dropped data key (decimal string).
const learnSummaryDroppedKey = "dropped"

// learnSummarySizeBoundBytes caps the rendered records.jsonl at 900 KiB.
// A record that cannot fit is dropped (lowest-count records first; ties by
// key); the number dropped is added to the `dropped` field. The bound keeps
// the ConfigMap small enough for `kubectl get cm -o json` to be fast and for
// the etcd default 1 MiB per-object cap not to be a realistic concern.
const learnSummarySizeBoundBytes = 900 * 1024

const (
	// learnSettleDelay is how long a finished Loop still collects, so that late
	// log lines can arrive.
	learnSettleDelay = 60 * time.Second
	// learnSaveRetry is when a finished Loop's failed save is tried again.
	// Nothing else reconciles a finished Loop.
	learnSaveRetry = 60 * time.Second
)

// learnState is what the operator knows about one Loop's learn summary. It is
// in memory only: after a restart the policy is resolved again, and a finished
// Loop waits learnSettleDelay again.
type learnState struct {
	// learning is true when the resolved policy says learn mode.
	learning bool
	// finishedAt is when the operator first saw the Loop in a terminal phase.
	finishedAt time.Time
	// released is true when the finished Loop's records are saved and freed.
	released bool
}

// noteLearnMode records the mode that the resolved policy gives the Loop, and
// tells the relay whether to keep a summary for it. A Loop that is retried
// collects again.
func (r *LoopReconciler) noteLearnMode(loop *coxv1alpha1.Loop, auditOnly bool) {
	if r.Audit == nil {
		return
	}
	state := learnState{learning: auditOnly}
	if prev, ok := r.learnStates.Load(loop.UID); ok && auditOnly && isTerminalPhase(loop.Status.Phase) {
		state = prev.(learnState)
		state.learning = true
	}
	r.learnStates.Store(loop.UID, state)
	mode := alerts.LearnStopped
	if state.learning && !state.released {
		mode = alerts.LearnCollect
	}
	r.Audit.SetLearnMode(loop.UID, mode)
}

// settleLearnSummary is the D119 step 2 reconcile step: it saves a learn-mode
// Loop's summary, and frees the records of a finished Loop after
// learnSettleDelay. It returns the earlier of requeue and its own timer (0
// means no timer). It is a no-op until the policy has been resolved once.
func (r *LoopReconciler) settleLearnSummary(ctx context.Context, loop *coxv1alpha1.Loop, requeue time.Duration) time.Duration {
	v, ok := r.learnStates.Load(loop.UID)
	if !ok {
		return requeue
	}
	state := v.(learnState)
	if !state.learning || state.released {
		return requeue
	}
	saved := r.saveLearnSummary(ctx, loop)
	if !isTerminalPhase(loop.Status.Phase) {
		return requeue
	}
	now := r.operatorNow().Time
	if state.finishedAt.IsZero() {
		state.finishedAt = now
		r.learnStates.Store(loop.UID, state)
	}
	if wait := state.finishedAt.Add(learnSettleDelay).Sub(now); wait > 0 {
		return earlierRequeue(requeue, wait)
	}
	if !saved {
		return earlierRequeue(requeue, learnSaveRetry)
	}
	state.released = true
	r.learnStates.Store(loop.UID, state)
	r.Audit.SetLearnMode(loop.UID, alerts.LearnStopped)
	return requeue
}

// earlierRequeue returns the shorter of two requeue times, where 0 means none.
func earlierRequeue(a, b time.Duration) time.Duration {
	if a == 0 || b == 0 {
		return max(a, b)
	}
	return min(a, b)
}

// saveLearnSummary reads the relay's in-memory summary for the Loop, merges it
// into the owned ConfigMap (union by key, max counts), applies the size bound,
// and persists it. It NEVER fails the reconcile: on any error it logs and emits
// a Warning Event LearnSummaryWriteFailed so the failure is visible (the AGENTS
// test norm: a fallback surfaces its failure, R26 I90).
//
// It returns false when the records are not saved and a later try can work.
func (r *LoopReconciler) saveLearnSummary(ctx context.Context, loop *coxv1alpha1.Loop) bool {
	recs, newDropped, ok := r.Audit.LearnSummary(loop.UID)
	if !ok {
		// No learns-relevant records observed yet: write nothing.
		return true
	}
	cmName := learnSummaryCMName(loop.Name)
	if r.learnSummaryNameTaken(ctx, loop, cmName) {
		// A foreign object owns the name: keep not writing and surface it
		// (at most one Event per Loop, plus a log) instead of degrading
		// silently (R26 I90: a fallback surfaces its failure).
		return true
	}
	if err := r.mergeIntoLearnSummaryCM(ctx, loop, cmName, recs, newDropped); err != nil {
		logf.FromContext(ctx).Error(err, "LearnSummary write failed", "loop", loop.Name, "configmap", cmName)
		r.emitLearnSummaryEvent(loop, err)
		return false
	}
	return true
}

// mergeIntoLearnSummaryCM writes the union of the ConfigMap's records and recs.
func (r *LoopReconciler) mergeIntoLearnSummaryCM(ctx context.Context, loop *coxv1alpha1.Loop, cmName string, recs []alerts.Record, newDropped int64) error {
	existingCM, existing, err := r.readExistingLearnSummary(ctx, loop, cmName)
	if err != nil {
		return err
	}
	existingDropped := existingDroppedField(existingCM)
	merged := compactLearnFileRecords(mergeLearnRecords(existing, recs), loop.Name)
	setLearnFileCounts(merged, existing, recs)
	boundRecs, boundDropped := boundLearnRecords(merged, learnSummarySizeBoundBytes)
	// The relay refused other records than the ones that do not fit here, so the
	// two counts add up. Each save counts the same records again, so the saved
	// number is not added. After an operator restart or a retry of the Loop the
	// relay counts from 0 and the larger number stays, so the number is a lower
	// limit (T-156).
	dropped := max(existingDropped, newDropped+boundDropped)
	return r.upsertLearnSummaryCM(ctx, loop, cmName, map[string]string{
		learnSummaryRecordsKey: renderLearnRecordsJSONL(boundRecs),
		learnSummaryDroppedKey: strconv.FormatInt(dropped, 10),
	})
}

// readExistingLearnSummary returns the existing ConfigMap's records (parsed
// and key-sorted) or nil when the ConfigMap is absent or is a foreign object
// (the same name, not owned by the Loop — the operator never absorbs a
// foreign object's records; the upsert step re-checks ownership before
// writing). A failed read is an error: to write without the existing records
// would lose them.
func (r *LoopReconciler) readExistingLearnSummary(ctx context.Context, loop *coxv1alpha1.Loop, name string) (*corev1.ConfigMap, []alerts.Record, error) {
	cm := &corev1.ConfigMap{}
	if err := r.Get(ctx, types.NamespacedName{Namespace: loop.Namespace, Name: name}, cm); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, nil, nil
		}
		return nil, nil, fmt.Errorf("read learn-summary ConfigMap %s/%s: %w", loop.Namespace, name, err)
	}
	if !metav1.IsControlledBy(cm, loop) {
		// A foreign object of the same name: treat as absent so the merge
		// does not absorb the foreign object's records.
		return nil, nil, nil
	}
	return cm, parseLearnRecords(cm.Data[learnSummaryRecordsKey]), nil
}

// existingDroppedField reads the dropped field from a (possibly nil) existing
// ConfigMap's data. Returns 0 when the CM is nil or the field is absent or
// unparseable.
func existingDroppedField(cm *corev1.ConfigMap) int64 {
	if cm == nil {
		return 0
	}
	d, err := strconv.ParseInt(cm.Data[learnSummaryDroppedKey], 10, 64)
	if err != nil {
		return 0
	}
	return d
}

// parseLearnRecords parses a records.jsonl body into a slice of
// alerts.Record, sorted by alerts.LearnKey. An empty body returns nil. A
// malformed line is silently skipped (the relay's WriteRecord is the only
// writer; a corrupted line is a best-effort degrade, not a crash).
func parseLearnRecords(body string) []alerts.Record {
	if body == "" {
		return nil
	}
	var recs []alerts.Record
	for line := range strings.SplitSeq(body, "\n") {
		if line == "" {
			continue
		}
		var rec alerts.Record
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		recs = append(recs, rec)
	}
	sortByLearnKey(recs)
	return recs
}

// sortByLearnKey sorts records by alerts.LearnKey (stable for equal keys).
func sortByLearnKey(recs []alerts.Record) {
	slices.SortStableFunc(recs, func(a, b alerts.Record) int { return alerts.CompareLearn(&a, &b) })
}

// mergeLearnRecords returns the union of existing and new records, keyed by
// alerts.LearnKey. For a shared key: Count = max(existing, new); Time = the
// later of the two (the RFC3339Nano strings compare lexicographically, which
// is chronological for the same layout). A key present in only one side is
// copied verbatim. The result is sorted by key.
func mergeLearnRecords(existing, new_ []alerts.Record) []alerts.Record {
	all := slices.Concat(existing, new_)
	sortByLearnKey(all) // stable: an existing record comes before its new version
	out := all[:0]
	for i := range all {
		rec := &all[i]
		if len(out) == 0 || alerts.CompareLearn(&out[len(out)-1], rec) != 0 {
			out = append(out, *rec)
			continue
		}
		prev := &out[len(out)-1]
		prev.Count = max(prev.Count, rec.Count)
		prev.Time = max(prev.Time, rec.Time)
	}
	return out
}

// compactLearnFileRecords compacts the kubearmor operation=File records the
// way `cox policy suggest` compacts them (D119 step 2c: run 13's ConfigMap
// candidate differed from the full-log candidate because 669 raw go-build
// cache paths crowded out the one egress connect and a rare exec at the
// 900 KiB bound): the targets are mapped through stableFilePath and the
// busy-directory collapse (policy.CompactFileTargets) and replaced by ONE
// record per resulting target (the Loop, Namespace and Source are copied
// from an original record, the Detail is operation=File, pod=<loop>-sandbox,
// the Count is the SUM of the originals' counts (not the number of originals:
// the merged input holds the ConfigMap's existing records whose counts are
// already summed, and counting records would reset them to 1 on every write),
// and the Time the latest of the originals that compacted into it: a raw
// target either IS an entry or compacts into the nearest ancestor entry on
// its path.Dir walk (a compacted entry always ends in "/"), so /a/b never
// matches the sibling entry /a/bc. Process and egress records pass through
// unchanged. If the records carry no File records, the input is returned
// as-is.
func compactLearnFileRecords(recs []alerts.Record, loopName string) []alerts.Record {
	targets := map[string]int{}
	// latestRaw[target] is the latest Time of the original records with that
	// target, so the Time of a collapsed entry is the latest of the originals
	// that contributed to it (the same set the collapse sums counts from).
	latestRaw := map[string]string{}
	var fileRecs []alerts.Record
	for _, rec := range recs {
		if rec.Source == alerts.SourceKubeArmor && strings.HasPrefix(rec.Detail, "operation=File") {
			// A stored count of 0 means 1 (alerts.Record.Count: "0 means 1").
			targets[rec.Target] += int(max(rec.Count, 1))
			if rec.Time > latestRaw[rec.Target] {
				latestRaw[rec.Target] = rec.Time
			}
			fileRecs = append(fileRecs, rec)
		}
	}
	if len(fileRecs) == 0 {
		return recs
	}
	compacted := policy.CompactFileTargets(targets)
	// Map each raw target to the entry it compacts into, without an O(raw x
	// compacted) scan: the raw is the entry itself, or — walking its
	// ancestors with path.Dir — the first "/"-terminated ancestor the
	// collapse produced. Walking per-raw also keeps /a/b from matching the
	// sibling entry /a/bc (the old string-prefix rule did).
	latest := map[string]string{}
	for raw := range targets {
		entry := learnFileEntry(raw, compacted)
		if t := latestRaw[raw]; t > latest[entry] {
			latest[entry] = t
		}
	}
	out := make([]alerts.Record, 0, len(recs)-len(fileRecs)+len(compacted))
	for target, count := range compacted {
		base := fileRecs[0]
		out = append(out, alerts.Record{
			Time:      latest[target],
			Loop:      base.Loop,
			Namespace: base.Namespace,
			Source:    alerts.SourceKubeArmor,
			Action:    base.Action,
			Target:    target,
			Detail:    "operation=File, pod=" + loopName + "-sandbox",
			Count:     int64(count),
		})
	}
	for _, rec := range recs {
		if rec.Source == alerts.SourceKubeArmor && strings.HasPrefix(rec.Detail, "operation=File") {
			continue
		}
		out = append(out, rec)
	}
	sortByLearnKey(out)
	return out
}

// learnFileEntry returns the entry that the raw target compacted into: the
// target itself, or its nearest ancestor directory in entries.
func learnFileEntry[V any](raw string, entries map[string]V) string {
	if _, ok := entries[raw]; ok {
		return raw
	}
	for d := path.Dir(strings.TrimSuffix(raw, "/")); d != "/"; d = path.Dir(d) {
		if _, ok := entries[d+"/"]; ok {
			return d + "/"
		}
	}
	return raw
}

// isLearnFile reports whether the record is a kubearmor operation=File record.
func isLearnFile(rec *alerts.Record) bool {
	return rec.Source == alerts.SourceKubeArmor && strings.HasPrefix(rec.Detail, "operation=File")
}

// setLearnFileCounts sets the count of each File record in merged to the larger
// of the ConfigMap's count and the relay's count for that entry. The relay's
// counts are cumulative, so their sum with a directory entry of an earlier save
// would count the same records again at every save (T-156).
func setLearnFileCounts(merged, existing, recs []alerts.Record) {
	entries := map[string]*alerts.Record{}
	for i := range merged {
		if isLearnFile(&merged[i]) {
			merged[i].Count = 0
			entries[merged[i].Target] = &merged[i]
		}
	}
	if len(entries) == 0 {
		return
	}
	for _, side := range [][]alerts.Record{existing, recs} {
		sums := make(map[string]int64, len(entries))
		for i := range side {
			if isLearnFile(&side[i]) {
				// A stored count of 0 means 1.
				sums[learnFileEntry(side[i].Target, entries)] += max(side[i].Count, 1)
			}
		}
		for target, sum := range sums {
			if entry, ok := entries[target]; ok {
				entry.Count = max(entry.Count, sum)
			}
		}
	}
}

// boundLearnRecords trims the records so the rendered records.jsonl fits the
// size bound. Eviction is class-ordered (D119 step 2c: run 13's
// lowest-count-first eviction dropped exactly the allows `suggest` exists to
// find — the one egress connect and a rare exec — while keeping a thousand
// go-build cache paths): kubearmor operation=File records first (lowest
// count, ties by key), then Process records (rank 1), and egress-proxy
// connects LAST (rank 2, only when nothing else is left) — connects are a
// separate class from Process because a count-1 connect is the most valuable
// allow in the summary and must never lose a lowest-count tie to a Process
// record. `dropped` counts every evicted record. The kept records stay in
// key order.
func boundLearnRecords(recs []alerts.Record, bound int) ([]alerts.Record, int64) {
	if bound <= 0 {
		return nil, int64(len(recs))
	}
	sizes := make([]int, 0, len(recs))
	total := 0
	var buf bytes.Buffer
	for _, rec := range recs {
		buf.Reset()
		if err := alerts.WriteRecord(&buf, rec); err != nil {
			sizes = append(sizes, 0)
			continue
		}
		sizes = append(sizes, buf.Len())
		total += buf.Len()
	}
	if total <= bound {
		return recs, 0
	}
	type cand struct {
		idx  int
		cnt  int64
		size int
		rank int
	}
	cands := make([]cand, 0, len(recs))
	for i, rec := range recs {
		cnt := rec.Count
		if cnt == 0 {
			cnt = 1
		}
		// Class rank: File records evicted first (0), then Process (1),
		// connects last (2).
		rank := 1
		if rec.Source == alerts.SourceKubeArmor && strings.HasPrefix(rec.Detail, "operation=File") {
			rank = 0
		}
		if rec.Source == alerts.SourceEgress {
			rank = 2
		}
		cands = append(cands, cand{idx: i, cnt: cnt, size: sizes[i], rank: rank})
	}
	slices.SortFunc(cands, func(a, b cand) int {
		if a.rank != b.rank {
			return a.rank - b.rank
		}
		if a.cnt != b.cnt {
			if a.cnt < b.cnt {
				return -1
			}
			return 1
		}
		return alerts.CompareLearn(&recs[a.idx], &recs[b.idx])
	})
	dropSet := make([]bool, len(recs))
	dropped := int64(0)
	for _, c := range cands {
		if total <= bound {
			break
		}
		total -= c.size
		dropSet[c.idx] = true
		dropped++
	}
	kept := make([]alerts.Record, 0, len(recs)-int(dropped))
	for i, rec := range recs {
		if !dropSet[i] {
			kept = append(kept, rec)
		}
	}
	return kept, dropped
}

// renderLearnRecordsJSONL renders the records as one WriteRecord line each,
// in the order given (the caller passes a key-sorted slice).
func renderLearnRecordsJSONL(recs []alerts.Record) string {
	if len(recs) == 0 {
		return ""
	}
	var buf bytes.Buffer
	for _, rec := range recs {
		_ = alerts.WriteRecord(&buf, rec)
	}
	return buf.String()
}

// upsertLearnSummaryCM creates or updates the ConfigMap. The merge has
// already folded the existing data in; this step only persists. A foreign
// ConfigMap (the same name, not owned by the Loop) is left alone.
func (r *LoopReconciler) upsertLearnSummaryCM(ctx context.Context, loop *coxv1alpha1.Loop, name string, data map[string]string) error {
	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{Namespace: loop.Namespace, Name: name}, cm)
	if apierrors.IsNotFound(err) {
		cm = &corev1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{
				Name:      name,
				Namespace: loop.Namespace,
				Labels: map[string]string{
					managedByLabel: partOfCoxswain,
					loopLabelKey:   loop.Name,
				},
			},
			Data: data,
		}
		if err := controllerutil.SetControllerReference(loop, cm, r.Scheme); err != nil {
			return fmt.Errorf("set owner ref on learn-summary ConfigMap %s: %w", name, err)
		}
		if err := r.Create(ctx, cm); err != nil {
			return fmt.Errorf("create learn-summary ConfigMap %s: %w", name, err)
		}
		return nil
	}
	if err != nil {
		return fmt.Errorf("get learn-summary ConfigMap %s/%s: %w", loop.Namespace, name, err)
	}
	if !metav1.IsControlledBy(cm, loop) {
		// A foreign object of the same name: leave it alone.
		return nil
	}
	if cm.Data == nil {
		cm.Data = map[string]string{}
	}
	changed := false
	for k, v := range data {
		if cm.Data[k] != v {
			changed = true
			break
		}
	}
	if !changed {
		return nil
	}
	cm.Data = data
	if err := r.Update(ctx, cm); err != nil {
		return fmt.Errorf("update learn-summary ConfigMap %s: %w", name, err)
	}
	return nil
}

// learnSummaryNameTaken reports whether the learn-summary name is already
// taken by a ConfigMap the Loop does NOT control (a foreign object). When it
// is, the operator logs it and emits a Warning Event LearnSummaryNameTaken —
// at most once per Loop (loopNameTakenSummaryEvents, keyed by Loop UID; the
// recordAuditOnlyIgnored "status changed" pattern cannot fit here because
// nothing in the Loop's status records the collision, and the AGENTS test
// norm is that a fallback surfaces its failure). It is checked BEFORE any
// write, so the foreign object is never touched.
func (r *LoopReconciler) learnSummaryNameTaken(ctx context.Context, loop *coxv1alpha1.Loop, name string) bool {
	cm := &corev1.ConfigMap{}
	err := r.Get(ctx, types.NamespacedName{Namespace: loop.Namespace, Name: name}, cm)
	if err != nil {
		return false // absent or unreadable: the upsert step reports it
	}
	if metav1.IsControlledBy(cm, loop) {
		return false // ours: normal create/update path
	}
	logf.FromContext(ctx).Info("Learn summary name is taken by a foreign ConfigMap; the operator will not write the summary there",
		"loop", loop.Name, "configmap", name)
	// At most one Event per Loop (R26 I90: surface once, not every
	// reconcile): LoadOrStore reports whether this reconcile is the first to
	// see the UID.
	_, seen := r.loopNameTakenSummaryEvents.LoadOrStore(loop.UID, struct{}{})
	if r.Recorder != nil && !seen {
		r.Recorder.Eventf(loop, corev1.EventTypeWarning, "LearnSummaryNameTaken",
			"ConfigMap %s/%s already exists and is not controlled by this Loop; the operator will not write the learn summary there", loop.Namespace, name)
	}
	return true
}

// emitLearnSummaryEvent emits a Warning Event LearnSummaryWriteFailed with the
// error. A nil Recorder (most unit tests) is a no-op.
func (r *LoopReconciler) emitLearnSummaryEvent(loop *coxv1alpha1.Loop, err error) {
	if r.Recorder == nil {
		return
	}
	r.Recorder.Eventf(loop, corev1.EventTypeWarning, "LearnSummaryWriteFailed",
		"could not persist the learn summary: %v", err)
}

// forgetAuditState is the D119 step 2 deleting-path step: forget the deleted
// Loop's relay state (both the learn summary and the F62 snapshot — R52 I249
// notes neither was ever pruned before; a deleted Loop's in-memory state
// lived on until the operator restarted). It is a no-op when the relay is not
// installed (r.Audit nil). No return value: Reconcile is at its gocyclo
// budget, so the call site is a bare line.
func (r *LoopReconciler) forgetAuditState(loop *coxv1alpha1.Loop) {
	r.loopNameTakenSummaryEvents.Delete(loop.UID)
	r.learnStates.Delete(loop.UID)
	if r.Audit == nil {
		return
	}
	r.Audit.Forget(loop.UID)
	// Late log lines must not start a summary that nothing frees.
	r.Audit.SetLearnMode(loop.UID, alerts.LearnDeleted)
}
