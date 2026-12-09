/*
Copyright 2026 papawattu.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package deliverytitle derives the delivery PR title (and the matching
// runner implement-commit subject) from a Loop's spec.goal. It is a pure,
// operator-side helper: the operator computes it once and hands the result to
// both the runner (the COX_DELIVERY_TITLE env) and the deliver Job (the
// PR_TITLE script var) so the commit subject and the PR title are identical.
package deliverytitle

import (
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// titleMaxRunes is the first-line cap before the derived title is truncated.
const titleMaxRunes = 72

// Title derives the delivery PR title from goal. It takes the first line of
// goal (split on "\n"), trims surrounding whitespace, and returns:
//   - "coxswain: implement" when the trimmed first line is empty;
//   - otherwise "coxswain: " + that line, where an over-long line (more than
//     titleMaxRunes runes) is cut and suffixed with "…" (the "coxswain: "
//     prefix is still present).
//
// An over-long line is first cut to its titleMaxRunes-1 runes. If the rune
// that just fell off (the titleMaxRunes-th rune) is whitespace, all
// titleMaxRunes-1 runes are kept. Otherwise the cut drops back to the last
// whitespace within those runes, but only if at least 40 runes remain before
// it; if there is no such whitespace the hard titleMaxRunes-1-rune cut stands.
// The kept text is trimmed of trailing whitespace before "…" is appended.
//
// Special characters (quotes, <, >, &) pass through unchanged.
func Title(goal string) string {
	line := goal
	if i := strings.IndexByte(line, '\n'); i >= 0 {
		line = line[:i]
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return "coxswain: implement"
	}
	if utf8.RuneCountInString(line) > titleMaxRunes {
		runes := []rune(line)
		keep := runes[:titleMaxRunes-1]
		if !unicode.IsSpace(runes[titleMaxRunes-1]) {
			// Drop back to the last whitespace within the kept runes that
			// leaves at least 40 runes before it.
			for i := range slices.Backward(keep) {
				if unicode.IsSpace(keep[i]) && i >= 40 {
					keep = keep[:i]
					break
				}
			}
		}
		line = strings.TrimSpace(string(keep)) + "…"
	}
	return "coxswain: " + line
}
