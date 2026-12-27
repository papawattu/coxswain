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
	"crypto/sha256"
	"time"
)

// replayIndexMax bounds the accepted lines one follower remembers (T-135). The
// index is emptied when the latest accepted time moves on, so it stays far
// below this. The limit covers a time that does not move.
const replayIndexMax = 5000

// cutoffMargin covers a small difference between the node's clock, which stamps
// the lines, and the operator's clock, which sets the cut-off.
const cutoffMargin = 5 * time.Second

// lineKey is the hash of a raw log line. The replay state keeps hashes only: a
// raw line can be maxLineBytes long.
type lineKey [sha256.Size]byte

// reattachOutcome is what a line proves about the re-attach it arrived on.
type reattachOutcome int

const (
	// outcomeNone: the line proves nothing new.
	outcomeNone reattachOutcome = iota
	// outcomeResynced: the re-read holds the last accepted line, so it covers
	// the whole disconnect (ADR-0016).
	outcomeResynced
	// outcomeGap: lines may have been lost, so the count is a lower bound.
	outcomeGap
)

// replayState decides, for one follower, whether a log line is new or a re-read
// of a line that an earlier attach accepted (D118, ADR-0016, T-128, T-135).
//
// A re-attach reads from the latest accepted time on. Lines up to that time are
// filtered until the anchor (the last line accepted at that time) or a later
// line arrives. After the anchor come lines that the follower may have accepted
// before the disconnect; the index recognizes them.
type replayState struct {
	// cutoff is later than every line from before the tail. An attach with no
	// accepted line yet reads only the newest lines (firstAttachTailLines), so a
	// later re-read can return lines from before that tail, which the follower
	// never accepted. The latest such attach sets the cut-off.
	cutoff time.Time
	// tailUnread means that this is a tail attach that has not read a line yet.
	tailUnread bool
	// attach counts the attaches; the first one is 1.
	attach int
	// since is the latest accepted time. KubeArmor lines are out of order
	// (D118), so an earlier line never moves it back.
	since *time.Time
	// anchor is the last line accepted at since.
	anchor lineKey
	// accepted maps a line to the attach that accepted it first. It holds the
	// lines accepted since it was last emptied, at most replayIndexMax.
	accepted map[lineKey]int
	// peak is the largest size accepted has had.
	peak int
	// full means that a line was accepted but not recorded, because the index
	// had reached its limit. It ends when a clearing line empties the index.
	full bool
	// boundary is since at the moment of this re-attach. It is nil on the first
	// attach and once the filter has ended.
	boundary *time.Time
	// gapPending means that this re-attach has not yet proved a resync or a gap.
	gapPending bool
}

// startAttach begins a new attach.
func (s *replayState) startAttach() {
	if s.accepted == nil {
		s.accepted = map[lineKey]int{}
	}
	s.attach++
	s.tailUnread = s.since == nil
	s.boundary = s.since
	s.gapPending = s.since != nil
}

// lineRead is called for every line of the stream, before it is parsed. The
// first line of a tail attach sets the cut-off: the kubelet has chosen the start
// of the tail by then, so every line before the tail is older.
func (s *replayState) lineRead(now func() time.Time) {
	if s.tailUnread {
		s.tailUnread = false
		s.cutoff = now().Add(cutoffMargin)
	}
}

// clearing reports whether a line at this time empties the index: no re-read
// from this line on can return a line accepted before it. The time must be later
// than the latest accepted time, and later than the cut-off. Without the cut-off
// a line from before the tail, never accepted and not earlier than the anchor,
// could end the filter in front of lines that were accepted.
func (s *replayState) clearing(at time.Time) bool {
	return (s.since == nil || at.After(*s.since)) && at.After(s.cutoff)
}

// admit reports whether the line is new, and records it if it is. The outcome
// is set on the one line that decides the re-attach.
func (s *replayState) admit(line []byte, at time.Time) (bool, reattachOutcome) {
	key := lineKey(sha256.Sum256(line))
	outcome := outcomeNone
	if s.boundary != nil {
		_, seen := s.accepted[key]
		switch {
		case s.full && !s.clearing(at):
			// The index is incomplete, so this line may be new or a re-read.
			// Skipping it can only make the count too low, and the gap says so.
			return false, s.takeGap()
		case at.After(*s.boundary):
			// The first line after the boundary ends the filter.
			s.boundary = nil
		case at.Before(*s.boundary):
			return false, outcomeNone
		case key == s.anchor:
			// ADR-0016: the file kept the tail from the anchor on, so every line
			// written during the disconnect is in this re-read.
			s.boundary = nil
			s.gapPending = false
			return false, outcomeResynced
		case seen:
			return false, outcomeNone
		}
		outcome = s.takeGap()
	}
	// Only an EARLIER attach makes a line a re-read. The proxies stamp to the
	// second, so two requests in one second can give identical lines within one
	// attach, and both count.
	if first, seen := s.accepted[key]; seen && first < s.attach {
		return false, outcome
	}
	s.record(key, at)
	return true, outcome
}

// takeGap reports this re-attach's gap once.
func (s *replayState) takeGap() reattachOutcome {
	if !s.gapPending {
		return outcomeNone
	}
	s.gapPending = false
	return outcomeGap
}

// record remembers an accepted line.
func (s *replayState) record(key lineKey, at time.Time) {
	if s.clearing(at) {
		clear(s.accepted)
		s.full = false
	}
	switch {
	case s.since == nil || at.After(*s.since):
		s.since = &at
		s.anchor = key
	case at.Equal(*s.since):
		s.anchor = key
	}
	if _, seen := s.accepted[key]; seen {
		return
	}
	if len(s.accepted) >= replayIndexMax {
		s.full = true
		return
	}
	s.accepted[key] = s.attach
	s.peak = max(s.peak, len(s.accepted))
}
