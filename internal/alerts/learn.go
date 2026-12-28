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

package alerts

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"time"

	"k8s.io/apimachinery/pkg/types"
)

// The learn summary (D119 = (b), R51 I236): the relay keeps the distinct
// learns-relevant records of each Loop in memory, so that `cox policy suggest`
// can read the whole learn run without depending on log retention.
//
// The agent chooses the text in a record, so the summary is limited in bytes
// too, not only in records (docs/specs/learn-summary-size.md).

const (
	// learnSummaryMax bounds the distinct records one Loop's learn summary keeps.
	learnSummaryMax = 20000
	// learnLoopMaxBytes bounds the memory of one Loop's learn summary.
	learnLoopMaxBytes = 8 << 20
	// learnTotalMaxBytes bounds the memory of all learn summaries together.
	learnTotalMaxBytes = 24 << 20
)

const (
	// learnSlotBytes is the memory of one map slot (a string key and its
	// value), with the free slots that a map of any size keeps.
	learnSlotBytes = 64
	// learnRecordBytes is the memory of one Record without its text.
	learnRecordBytes = 160
)

// learnDeletedFor is how long the holder refuses the late records of a deleted
// Loop. The relay forgets a pod's Loop at the next discovery pass
// (DefaultDiscoverInterval), so no record can arrive after that.
const learnDeletedFor = 10 * time.Minute

// LearnMode says whether the relay keeps a learn summary for a Loop.
type LearnMode int

const (
	// LearnUnknown is a Loop whose policy is not resolved yet. Its records are
	// kept, so that a learn-mode Loop loses nothing at the start.
	LearnUnknown LearnMode = iota
	// LearnCollect is a Loop in learn mode.
	LearnCollect
	// LearnStopped is a Loop that needs no summary: it is not in learn mode, or
	// it has finished and its records are saved.
	LearnStopped
	// LearnDeleted is a Loop that is being deleted. It is LearnStopped, and the
	// holder forgets the Loop after learnDeletedFor.
	LearnDeleted
)

// learnSummary is one Loop's limited set of distinct learns-relevant records.
type learnSummary struct {
	mode LearnMode
	// deletedAt is when the mode became LearnDeleted.
	deletedAt time.Time
	// recs holds the records by LearnKey.
	recs map[string]*Record
	// texts holds one copy of each text that records share (the detail, the
	// Loop, the iteration and so on).
	texts map[string]string
	// bytes is the counted memory of recs and texts.
	bytes int
	// dropped counts the records refused at a limit.
	dropped int64
	// limitReported is true after the first refused record of the Loop.
	limitReported bool
}

// LearnKey is the summary key for one record: the identity `suggest` needs to
// deduplicate (source, action, the first detail field — KubeArmor's
// "operation=..." — and target). The Record's Time and Count are the summary's
// own bookkeeping, not part of the key.
func LearnKey(rec Record) string {
	return rec.Source + "\x00" + rec.Action + "\x00" + firstDetailField(rec.Detail) + "\x00" + rec.Target
}

// CompareLearn orders records as their LearnKeys do. It builds no strings: a
// save of a full summary compares thousands of long targets (T-136).
func CompareLearn(a, b *Record) int {
	return cmp.Or(
		strings.Compare(a.Source, b.Source),
		strings.Compare(a.Action, b.Action),
		strings.Compare(firstDetailField(a.Detail), firstDetailField(b.Detail)),
		strings.Compare(a.Target, b.Target),
	)
}

// firstDetailField is the record's first ", "-separated detail field ("" for
// an empty detail).
func firstDetailField(detail string) string {
	field, _, _ := strings.Cut(detail, ",")
	return field
}

// learnTextBytes is the memory of one string of n bytes. The allocator rounds
// a size up, by less than a quarter for all but the smallest sizes.
func learnTextBytes(n int) int {
	return n + n/4 + 16
}

// sharedTexts returns the record's fields that repeat between records.
func sharedTexts(rec *Record) [7]*string {
	return [...]*string{&rec.Loop, &rec.Namespace, &rec.Iteration, &rec.Source, &rec.Action, &rec.Verdict, &rec.Detail}
}

// cost returns the memory that a new record adds to the summary.
func (s *learnSummary) cost(key string, rec Record) int {
	n := learnSlotBytes + learnRecordBytes + learnTextBytes(len(key)) + learnTextBytes(len(rec.Time))
	for _, text := range sharedTexts(&rec) {
		if _, ok := s.texts[*text]; !ok {
			n += learnSlotBytes + learnTextBytes(len(*text))
		}
	}
	return n
}

// put stores a new record. The target is a part of the key and the shared
// texts exist once, so the record holds no other copy of them.
func (s *learnSummary) put(key string, rec Record) {
	if s.recs == nil {
		s.recs = map[string]*Record{}
		s.texts = map[string]string{}
	}
	rec.Target = key[len(key)-len(rec.Target):]
	rec.Time = strings.Clone(rec.Time)
	for _, text := range sharedTexts(&rec) {
		own, ok := s.texts[*text]
		if !ok {
			own = strings.Clone(*text)
			s.texts[own] = own
		}
		*text = own
	}
	s.recs[key] = &rec
}

// learnLimit names the limit that a new record of cost bytes would pass, or
// returns "" when there is room.
func (h *Holder) learnLimit(s *learnSummary, cost int) string {
	switch {
	case len(s.recs) >= learnSummaryMax:
		return fmt.Sprintf("%d records for one Loop", learnSummaryMax)
	case s.bytes+cost > learnLoopMaxBytes:
		return fmt.Sprintf("%d MiB for one Loop", learnLoopMaxBytes>>20)
	case h.learnBytes+cost > learnTotalMaxBytes:
		return fmt.Sprintf("%d MiB for all Loops together", learnTotalMaxBytes>>20)
	}
	return ""
}

// addLearn records one learns-relevant record in the Loop's summary. A known
// key gets a higher Count and the later Time. A new key is stored with Count 1,
// or counted as dropped when it would pass a limit. For a Loop that keeps no
// summary it does nothing.
//
// It returns the name of the limit for the first record it drops, once per
// Loop, and "" otherwise.
func (h *Holder) addLearn(uid types.UID, rec Record) string {
	if h == nil || uid == "" {
		return ""
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s, ok := h.learn[uid]
	if !ok {
		s = &learnSummary{}
		h.learn[uid] = s
	}
	if s.mode == LearnStopped || s.mode == LearnDeleted {
		return ""
	}
	key := LearnKey(rec)
	if prev, ok := s.recs[key]; ok {
		// Only the Count and the Time change, so a known record cannot grow.
		prev.Count++
		// The envelope's RFC3339Nano strings compare lexicographically, which is
		// chronological for the same layout.
		if rec.Time > prev.Time {
			prev.Time = strings.Clone(rec.Time)
		}
		return ""
	}
	cost := s.cost(key, rec)
	if limit := h.learnLimit(s, cost); limit != "" {
		s.dropped++
		if s.limitReported {
			return ""
		}
		s.limitReported = true
		return limit
	}
	rec.Count = 1
	s.put(key, rec)
	s.bytes += cost
	h.learnBytes += cost
	return ""
}

// freeLearn drops the Loop's records and gives their share back. The caller
// holds h.mu.
func (h *Holder) freeLearn(s *learnSummary) {
	h.learnBytes -= s.bytes
	s.recs, s.texts, s.bytes, s.dropped = nil, nil, 0, 0
}

// SetLearnMode tells the holder whether to keep a learn summary for the Loop.
// LearnStopped and LearnDeleted free the records that it holds.
func (h *Holder) SetLearnMode(uid types.UID, mode LearnMode) {
	if h == nil || uid == "" {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	now := time.Now()
	for other, s := range h.learn {
		if s.mode == LearnDeleted && now.Sub(s.deletedAt) > learnDeletedFor {
			delete(h.learn, other)
		}
	}
	s, ok := h.learn[uid]
	if !ok {
		s = &learnSummary{}
		h.learn[uid] = s
	}
	s.mode = mode
	switch mode {
	case LearnDeleted:
		s.deletedAt = now
		h.freeLearn(s)
	case LearnStopped:
		h.freeLearn(s)
	}
}

// LearnSummary returns the Loop's learns-relevant records, sorted by key, as a
// COPY (the caller may keep it; the relay keeps mutating the original), the
// number of records dropped at a limit, and ok — false when the Loop has no
// summary at all (nothing learns-relevant was observed for it). A Loop whose
// records were all dropped has a summary without records.
func (h *Holder) LearnSummary(uid types.UID) (recs []Record, dropped int64, ok bool) {
	if h == nil || uid == "" {
		return nil, 0, false
	}
	recs, dropped, ok = h.copyLearn(uid)
	slices.SortFunc(recs, func(a, b Record) int { return CompareLearn(&a, &b) })
	return recs, dropped, ok
}

// copyLearn returns the Loop's records in any order. The sort is outside the
// lock, because the relay waits for the lock with every line.
func (h *Holder) copyLearn(uid types.UID) (recs []Record, dropped int64, ok bool) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	s, ok := h.learn[uid]
	if !ok || len(s.recs) == 0 && s.dropped == 0 {
		return nil, 0, false
	}
	recs = make([]Record, 0, len(s.recs))
	for _, rec := range s.recs {
		recs = append(recs, *rec)
	}
	return recs, s.dropped, true
}
