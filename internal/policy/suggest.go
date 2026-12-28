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

package policy

import (
	"cmp"
	"fmt"
	"maps"
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/papawattu/coxswain/internal/alerts"
)

// suggestLimit is the AgentPolicy's MaxItems for each allow list (D112: run 4's
// 6260 observed file paths overflowed the CRD, and the rendered candidate
// must be valid as-is).
const suggestLimit = 64

// suggestDirCollapse is the per-directory threshold for files: more distinct
// targets in one directory becomes one dir + "/" entry, so a busy tree
// (run 4: 6260 files under few roots) cannot swamp the list (D112).
const suggestDirCollapse = 5

// Suggestion is the candidate allows `cox policy suggest` derives from a Loop's
// recorded activity (P6b-2, ADR-0007 learn mode, D109): only what was observed,
// deduplicated and sorted. It never carries a deny. The Overflow fields hold
// the entries that exceeded the AgentPolicy's 64-entry MaxItems (D112): they
// are rendered as comments, never applied.
type Suggestion struct {
	Exec            []string
	Files           []string
	Network         []string
	ExecOverflow    []string
	FilesOverflow   []string
	NetworkOverflow []string
	// ExecRejected holds the observed exec paths the CRD's exec XValidation
	// would reject (under a writable mount, or not canonical — R15). They are
	// never listed as allows and never counted toward the cap; they are
	// rendered as a comment (D112, kind run 7: the candidate was rejected by
	// `kubectl apply --dry-run=server` because observed go-build paths sit
	// under /workspace).
	ExecRejected []string
}

// suggestPodItem reports whether r names this Loop's agent pod as a whole
// detail item (D112: the sandbox pod also runs verify and checkpoint probes,
// whose paths are not the agent's; the detail carries pod=<loop>-sandbox,
// joined with ", ").
func suggestPodItem(r alerts.Record, loop string) bool {
	want := "pod=" + loop + "-sandbox"
	return slices.Contains(strings.Split(r.Detail, ", "), want)
}

// SuggestFromRecords maps the operator's Q4 audit records for one Loop to
// candidate allows. Only the Loop's agent pod counts (pod=<loop>-sandbox in
// the detail, D112); KubeArmor records name their operation first in the
// detail ("operation=Process|File|Network", P6b-2 step 1): Process with an
// absolute target is an exec allow (the target is the full command line; only
// its first field, the binary path, is kept), File is a files allow (a busy
// directory collapses to dir + "/"), Network is skipped (the egress proxy's
// connect records carry host:port, which an AgentPolicy network allow needs).
// Egress-proxy "connect" records become network allows. Both allowed and
// blocked records count: in learn mode KubeArmor's Audit verdict reads as
// allowed, and a blocked connect is exactly what the policy is missing. Each
// list is capped at suggestLimit (the CRD's MaxItems): the most observed
// entries are kept, the rest go to the Suggestion's Overflow fields. A
// record's weight is max(1, r.Count): the learn summary (D119 = (b)) carries
// one record per distinct key with its occurrence count, and a one-off line
// from the log has no count.
func SuggestFromRecords(records []alerts.Record, loop, namespace string) Suggestion {
	exec, files, network := map[string]int{}, map[string]int{}, map[string]int{}
	var execRejected map[string]bool
	for _, r := range records {
		// The proxy cut the name of a host that it refused for its length.
		if r.Loop != loop || r.Namespace != namespace || r.Target == "" || alerts.HostTooLong(r) {
			continue
		}
		// The summary's occurrence count (0 means one line of the log).
		w := 1
		if r.Count > 1 {
			w = int(r.Count)
		}
		switch r.Source {
		case alerts.SourceKubeArmor:
			if !suggestPodItem(r, loop) {
				continue
			}
			switch {
			case strings.HasPrefix(r.Detail, "operation=Process"):
				// The target is the full command line ("/bin/sh -c echo hi");
				// the binary path is its first field, and only absolute paths
				// are valid AgentPolicy exec entries.
				// A whitespace-only target has no fields; skip it instead of
				// indexing out of range.
				fields := strings.Fields(r.Target)
				if len(fields) == 0 {
					continue
				}
				bin := fields[0]
				if path.IsAbs(bin) && execAllowable(bin) {
					exec[bin] += w
				} else if path.IsAbs(bin) {
					// R15: a binary the agent can write cannot be allowed by
					// path; paths the CRD's exec rule rejects go to
					// ExecRejected, not the exec cap (D112 kind run 7).
					if execRejected == nil {
						execRejected = map[string]bool{}
					}
					execRejected[bin] = true
				}
			case strings.HasPrefix(r.Detail, "operation=File"):
				files[stableFilePath(r.Target)] += w
			}
		case alerts.SourceEgress:
			if r.Action == "connect" {
				network[r.Target] += w
			}
		}
	}
	fileEntries := collapseFileDirs(files)
	execL, execO := capList(exec)
	filesL, filesO := capList(fileEntries)
	netL, netO := capList(network)
	rejected := make([]string, 0, len(execRejected))
	for p := range execRejected {
		rejected = append(rejected, p)
	}
	slices.Sort(rejected)
	return Suggestion{
		Exec:            execL,
		Files:           filesL,
		Network:         netL,
		ExecOverflow:    execO,
		FilesOverflow:   filesO,
		NetworkOverflow: netO,
		ExecRejected:    rejected,
	}
}

// execAllowable is a Go copy of the AgentPolicy exec XValidation rule in
// api/v1alpha1/agentpolicy_types.go:66. The two must change together: an
// entry the CRD rejects must not be suggested, or the candidate fails
// `kubectl apply --dry-run=server` (R15, D112 kind run 7).
var execPathRe = regexp.MustCompile(`^(/[A-Za-z0-9._+@-]+)+$`)

func execAllowable(p string) bool {
	return execPathRe.MatchString(p) &&
		!strings.Contains(p, "/./") &&
		!strings.Contains(p, "/../") &&
		!strings.HasSuffix(p, "/.") &&
		!strings.HasSuffix(p, "/..") &&
		p != "/workspace" && !strings.HasPrefix(p, "/workspace/") &&
		p != "/scratch" && !strings.HasPrefix(p, "/scratch/") &&
		p != "/tmp" && !strings.HasPrefix(p, "/tmp/")
}

// stableFilePath maps a file path that changes on every run to the stable
// directory that contains it (R52, reviewer finding 11-09 from I237's run-8
// and run-12 data: the candidate listed names that are different on every
// run, so enforcing it would block the next run):
//   - a Secret volume's atomic-writer directory: a path segment that starts
//     with ".." followed by a digit ("..2026_11_07_21_02_45.2174268029") is
//     rewritten on every mount, so the file under it becomes its directory —
//     unless the segment is the FIRST one under "/", where there is no stable
//     directory to fall back to; such a path is returned unchanged (R52 I248:
//     mapping it to "/" would be a whole-filesystem recursive allow);
//   - the operator's memory mount (COX_MEMORY_DIR, "/memory", in
//     internal/controller/loop_memory_writer_job.go): the lesson files are
//     named by a content hash, so /memory/<hash>.txt becomes /memory/.
//
// Any other path is returned unchanged.
func stableFilePath(p string) string {
	for i, seg := range strings.Split(p, "/") {
		if strings.HasPrefix(seg, "..") && len(seg) > 2 && seg[2] >= '0' && seg[2] <= '9' {
			if i == 1 { // first segment under "/": no stable dir (I248) — return p unchanged
				return p
			}
			// Everything up to this segment, with a trailing "/".
			return strings.TrimRight(strings.Join(strings.Split(p, "/")[:i], "/"), "/") + "/"
		}
	}
	if path.Dir(p) == "/memory" {
		return "/memory/"
	}
	return p
}

// CompactFileTargets is the exported form of the file-target compaction that
// SuggestFromRecords applies to a Loop's File records (D119 step 2c: the
// learn-summary ConfigMap stores ONE record per stable, collapsed target
// instead of every raw path, so the 900 KiB bound does not drop the rare,
// valuable allows in favor of a thousand go-build cache files). It maps each
// target through stableFilePath (summing the counts of the targets that map
// together) and then collapses busy directory trees with collapseFileDirs.
func CompactFileTargets(files map[string]int) map[string]int {
	compacted := make(map[string]int, len(files))
	for target, count := range files {
		compacted[stableFilePath(target)] += count
	}
	return collapseFileDirs(compacted)
}

// collapseFileDirs turns busy directory trees into one "dir/" entry,
// recursively (R49 I228, R51 I237): a directory (never "/") with more
// than suggestDirCollapse distinct IMMEDIATE children is replaced by its
// dir + "/" (the sum of every entry under it), then the collapsed tree is
// re-counted and re-collapsed until a full pass changes nothing — so a
// busy subtree stays collapsed to its deepest busy ancestor, not one
// level. A child is either an entry directly in the directory or the
// first path segment below it of any deeper entry (R51 I237: a wide,
// shallow tree — many small subdirectories each with a few files —
// collapses the parent, not just a directory full of file entries). The
// root "/" is never collapsed itself: a parent of "/" stays as distinct
// entries (D112). A bare "/" target (an agent that opened the root
// directory) is the root directory only (I287): it stays one entry and
// covers nothing below it.
func collapseFileDirs(files map[string]int) map[string]int {
	entries := map[string]int{}
	maps.Copy(entries, files)
	for {
		// children[d] is the set of d's distinct immediate children: an
		// entry directly in d names its base name, a deeper entry names
		// its first segment below d, and a "d/" collapsed entry under d
		// names its first segment below d too.
		// cover[d] is the sum of every entry under d.
		children := map[string]map[string]bool{}
		cover := map[string]int{}
		for entry, count := range entries {
			// Walk up from entry's parent to the root (exclusive).
			// For each ancestor dir, record the first segment of entry
			// below dir as a child, and add entry's count to cover[dir].
			// A bare "/" (I287) has no ancestor below the root: it is
			// nobody's child and never a busy directory.
			if entry == "/" {
				continue
			}
			trimmed := strings.TrimSuffix(entry, "/")
			for dir := path.Dir(trimmed); dir != "/"; dir = path.Dir(dir) {
				if children[dir] == nil {
					children[dir] = map[string]bool{}
				}
				// entry is under dir: entry starts with dir + "/".
				// The child is the first path segment after dir + "/".
				after := entry[len(dir)+1:]
				child := after
				for i := 0; i < len(after); i++ {
					if after[i] == '/' {
						child = after[:i]
						break
					}
				}
				children[dir][child] = true
				cover[dir] += count
			}
		}
		out := map[string]int{}
		changed := false
		for entry, count := range entries {
			// An entry directly in a busy directory (more than
			// suggestDirCollapse distinct immediate children) is replaced by
			// the directory's collapsed "dir/" entry: a file entry's count
			// rolls into out[dir+"/"] (which equals cover[dir], the sum of
			// every entry under dir, once built), and a collapsed entry under
			// a busy parent is dropped — its count already reached that parent
			// via cover, so rolling it again would double-count it. A pass
			// changes the tree only when a busy directory is not already
			// covered by a collapsed entry (entries[dir+"/"] exists).
			dir := path.Dir(strings.TrimSuffix(entry, "/"))
			if dir != "/" && len(children[dir]) > suggestDirCollapse {
				if !strings.HasSuffix(entry, "/") {
					out[dir+"/"] += count
				}
				if _, ok := entries[dir+"/"]; !ok {
					changed = true
				}
				continue
			}
			out[entry] = count
		}
		for dir, n := range children {
			if dir == "/" || len(n) <= suggestDirCollapse {
				continue
			}
			// A busy directory's parent that is also busy absorbs the
			// parent's collapsed entry (its count is already in the parent's
			// cover), so only emit a collapsed entry when the parent is not
			// itself busy. The count is recomputed from out — not from
			// cover[dir] — because cover[dir] includes entries that were
			// dropped into a deeper collapsed directory this pass (the
			// original /a/ = 9 = 8 + the 1 count of /a/d/ that was folded
			// into /a/ but is no longer a distinct entry under /a/).
			parent := path.Dir(dir)
			if parent != "/" && len(children[parent]) > suggestDirCollapse {
				continue
			}
			deleteCovered(out, dir)
		}
		entries = out
		if !changed {
			break
		}
	}
	// A collapsed "dir/" entry is recursive (D113): every entry under it is
	// covered by it — including another collapsed "dir/" entry. Drop each
	// entry (file or directory) in favor of its OUTERMOST strict ancestor
	// "dir/" entry, rolling the count into that ancestor (R49 I228, review on
	// #420: run 8 listed /scratch/.cache/go-build/ next to 1122 entries under
	// it, and /usr/local/go/src/ next to /usr/local/go/src/crypto/cipher/).
	// The drops are computed from a snapshot of the keys first, so the map is
	// never mutated while it is read.
	keys := make([]string, 0, len(entries))
	for k := range entries {
		keys = append(keys, k)
	}
	for _, e := range keys {
		ancestor := ""
		for _, a := range keys {
			// "/" is the root directory itself, not a recursive entry
			// (I287): it covers nothing, so it never absorbs another entry.
			if a == e || a == "/" || !strings.HasSuffix(a, "/") || !strings.HasPrefix(e, a) {
				continue
			}
			if ancestor == "" || len(a) < len(ancestor) {
				ancestor = a
			}
		}
		if ancestor != "" {
			entries[ancestor] += entries[e] // read BEFORE delete
			delete(entries, e)
		}
	}
	return entries
}

// deleteCovered emits the busy directory's collapsed "dir/" entry and deletes
// every entry under dir/ from out in the same step (R51 I237 fix-up): they
// are covered by dir/, and leaving them lets the later outermost-ancestor
// drop roll their counts into dir/ a second time.
func deleteCovered(out map[string]int, dir string) {
	prefix := dir + "/"
	collapsedCount := 0
	for e, c := range out {
		if strings.HasPrefix(e, prefix) {
			collapsedCount += c
		}
	}
	out[prefix] = collapsedCount
	for e := range out {
		if e != prefix && strings.HasPrefix(e, prefix) {
			delete(out, e)
		}
	}
}

// capList keeps the suggestLimit entries with the highest counts (ties broken
// by name) and returns them sorted by name with the remainder (also sorted by
// name) as the overflow (D112).
func capList(counts map[string]int) (kept, overflow []string) {
	type entry struct {
		name  string
		count int
	}
	all := make([]entry, 0, len(counts))
	for name, count := range counts {
		all = append(all, entry{name, count})
	}
	slices.SortFunc(all, func(a, b entry) int {
		if c := cmp.Compare(b.count, a.count); c != 0 {
			return c
		}
		return cmp.Compare(a.name, b.name)
	})
	if len(all) > suggestLimit {
		all = all[:suggestLimit]
	}
	keptNames := map[string]bool{}
	kept = make([]string, 0, len(all))
	for _, e := range all {
		keptNames[e.name] = true
		kept = append(kept, e.name)
	}
	slices.Sort(kept)
	for name := range counts {
		if !keptNames[name] {
			overflow = append(overflow, name)
		}
	}
	slices.Sort(overflow)
	return kept, overflow
}

// suggestHeader is the platform minimum the operator always adds itself (D109:
// listed, never duplicated as allows).
const suggestHeader = `# Candidate AgentPolicy from recorded activity (cox policy suggest, P6b-2).
# Review before applying: these are the allows the agent USED, not what it needs.
# Platform minimum, added by the operator and NOT listed below: the model-proxy
# and egress-proxy Service FQDNs, DNS (udp/tcp 53), and the agent entrypoint.
`

// RenderSuggestion renders s as an AgentPolicy YAML named name (no auditOnly:
// the candidate is meant to enforce). Lists beyond the 64-entry cap are
// rendered as commented-out entries, so the candidate stays a valid
// AgentPolicy while still showing what was observed (D112).
func RenderSuggestion(s Suggestion, name, namespace string) string {
	var b strings.Builder
	b.WriteString(suggestHeader)
	fmt.Fprintf(&b, "apiVersion: coxswain.wattu.com/v1alpha1\nkind: AgentPolicy\nmetadata:\n  name: %s\n  namespace: %s\nspec:\n", name, namespace)
	for _, sec := range []struct {
		key      string
		vals     []string
		overflow []string
	}{{AllowExec, s.Exec, s.ExecOverflow}, {"files", s.Files, s.FilesOverflow}, {"network", s.Network, s.NetworkOverflow}} {
		if len(sec.vals) == 0 && len(sec.overflow) == 0 && (sec.key != AllowExec || len(s.ExecRejected) == 0) {
			continue
		}
		if len(sec.vals) > 0 {
			fmt.Fprintf(&b, "  %s:\n", sec.key)
			for _, v := range sec.vals {
				fmt.Fprintf(&b, "    - %q\n", v)
			}
		}
		if len(sec.overflow) > 0 {
			fmt.Fprintf(&b, "  # %d more %s entries were observed but not listed (AgentPolicy allows at most 64):\n", len(sec.overflow), sec.key)
			for _, v := range sec.overflow {
				fmt.Fprintf(&b, "  #   %q\n", v)
			}
		}
		if sec.key == AllowExec && len(s.ExecRejected) > 0 {
			fmt.Fprintf(&b, "  # %d exec paths were observed but cannot be allowed (under a writable mount, or not canonical: R15):\n", len(s.ExecRejected))
			for _, v := range s.ExecRejected {
				fmt.Fprintf(&b, "  #   %q\n", v)
			}
		}
	}
	return b.String()
}
