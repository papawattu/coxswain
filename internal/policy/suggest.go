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
	"unicode/utf8"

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
	// FilesRelative holds the observed file paths that are not absolute (T-164).
	// The AgentPolicy accepts only absolute paths, so they are rendered as a
	// comment.
	FilesRelative []string
	// FilesRejected holds the observed absolute paths that the CRD refuses
	// (fileRefusal, T-174). They are rendered as a comment with the reason.
	FilesRejected []string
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
	filesRelative := map[string]bool{}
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
				if !path.IsAbs(r.Target) {
					filesRelative[r.Target] = true
					continue
				}
				files[r.Target] += w
			}
		case alerts.SourceEgress:
			if r.Action == "connect" {
				network[r.Target] += w
			}
		}
	}
	fileEntries, filesRejected := fileAllows(files)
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
		FilesRelative:   slices.Sorted(maps.Keys(filesRelative)),
		FilesRejected:   filesRejected,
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

// maxFileChars is the CRD's length limit of a files entry. It counts characters,
// not bytes.
const maxFileChars = 512

// fileRefusal returns why the AgentPolicy CRD refuses p as a files entry, or ""
// when it accepts p. It follows the files XValidation rule and the length limit in
// api/v1alpha1/agentpolicy_types.go: one refused entry makes the cluster refuse
// the whole policy (T-174). TestFileRefusalMatchesTheCRDRule compares the two.
func fileRefusal(p string) string {
	switch {
	case !path.IsAbs(p):
		return "is not absolute"
	case !canonicalFile(p):
		if strings.Contains(p, "//") {
			return "has //"
		}
		return "has a . or .. segment"
	case strings.Contains(p, " "):
		return "has a space"
	case utf8.RuneCountInString(p) > maxFileChars:
		return fmt.Sprintf("longer than %d characters", maxFileChars)
	}
	return ""
}

// canonicalFile reports whether p has no "//" and no "." or ".." segment.
func canonicalFile(p string) bool {
	return !strings.Contains(p, "//") &&
		!strings.Contains(p, "/./") && !strings.Contains(p, "/../") &&
		!strings.HasSuffix(p, "/.") && !strings.HasSuffix(p, "/..")
}

// fileAllows splits the observed absolute paths into the entries for the files
// list, with their counts, and the paths that the CRD refuses (T-174).
func fileAllows(files map[string]int) (entries map[string]int, rejected []string) {
	stable := make(map[string]int, len(files))
	for p, count := range files {
		// The text of a path that is not canonical does not show its real
		// directory, so it must not make that directory busy.
		if !canonicalFile(p) {
			rejected = append(rejected, p)
			continue
		}
		stable[stableFilePath(p)] += count
	}
	// The other refused paths are taken out after the collapse: a busy directory
	// that can be allowed covers them.
	entries = collapseFileDirs(stable)
	for p := range entries {
		if fileRefusal(p) != "" {
			rejected = append(rejected, p)
			delete(entries, p)
		}
	}
	slices.Sort(rejected)
	return entries, rejected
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
// Any other path is returned unchanged, also a relative one: its directory is
// not known (T-164).
func stableFilePath(p string) string {
	if !path.IsAbs(p) {
		return p
	}
	const dots = "/.."
	for from := 0; ; {
		i := strings.Index(p[from:], dots)
		if i < 0 {
			break
		}
		i += from
		from = i + len(dots)
		if from == len(p) || p[from] < '0' || p[from] > '9' {
			continue
		}
		if dir := strings.TrimRight(p[:i], "/"); strings.Contains(p[:i], "/") {
			return dir + "/"
		}
		return p // the first segment under "/": no stable dir (I248)
	}
	if strings.HasPrefix(p, "/memory/") && path.Dir(p) == "/memory" {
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
	entries, _ := CompactFileEntries(files)
	return entries
}

// CompactFileEntries is CompactFileTargets, and it also returns the entry that
// each target compacted into.
//
// A path that is not canonical stays as it is and makes no directory busy. Its
// text does not show its real directory: "/opt/../etc/shadow" is not in /opt,
// and a symbolic link in front of the ".." can lead to any directory (T-182).
func CompactFileEntries(files map[string]int) (entries map[string]int, entryOf map[string]string) {
	stable := make(map[string]int, len(files))
	entryOf = make(map[string]string, len(files))
	for target, count := range files {
		if !canonicalPath(target) {
			continue
		}
		p := stableFilePath(target)
		stable[p] += count
		entryOf[target] = p
	}
	entries, stableEntryOf := collapseFileEntries(stable)
	for target, p := range entryOf {
		entryOf[target] = stableEntryOf[p]
	}
	for target, count := range files {
		if !canonicalPath(target) {
			entries[target] = count
			entryOf[target] = target
		}
	}
	return entries, entryOf
}

// canonicalPath reports whether p has no "//" and no "." or ".." segment.
func canonicalPath(p string) bool {
	return !strings.Contains(p, "//") &&
		!strings.Contains(p, "/./") && !strings.Contains(p, "/../") &&
		!strings.HasSuffix(p, "/.") && !strings.HasSuffix(p, "/..")
}

// collapseFileDirs turns each busy directory tree into one "dir/" entry with
// the sum of the counts under it (R49 I228, R51 I237). A directory is busy when
// it has more than suggestDirCollapse distinct immediate children. A child is a
// file in the directory, or the first path segment of a deeper file, so a wide
// and shallow tree collapses too.
//
// A "dir/" entry is recursive (D113): it covers every entry under it, so only
// the outermost entry stays. This is also true for a "dir/" in the input.
//
// The root is never busy, and a bare "/" is the root directory only (D112,
// I287): it stays one entry and covers nothing. A target that is not an
// absolute path stays as it is, because its directory is not known (T-164).
func collapseFileDirs(files map[string]int) map[string]int {
	entries, _ := collapseFileEntries(files)
	return entries
}

// collapseFileEntries is collapseFileDirs, and it also returns the entry of
// each target.
//
// It runs in the reconcile, which all Loops share, and the agent chooses the
// paths. So it sorts the paths once and reads them in that order: its time must
// not grow with the square of the number or of the length of the paths, and it
// must not hold data for each directory (T-164).
func collapseFileEntries(files map[string]int) (entries map[string]int, entryOf map[string]string) {
	paths := make([]string, 0, len(files))
	for target := range files {
		if strings.HasPrefix(target, "/") && target != "/" {
			paths = append(paths, target)
		}
	}
	slices.SortFunc(paths, comparePaths)

	// covers holds the "dir/" entries that are busy or in the input.
	covers := busyDirs(paths)
	busy := make(map[string]bool, len(covers))
	for _, dir := range covers {
		busy[dir] = true
	}
	for _, p := range paths {
		if strings.HasSuffix(p, "/") {
			covers = append(covers, p)
		}
	}
	slices.SortFunc(covers, comparePaths)

	entryOf = make(map[string]string, len(files))
	cover := "" // the outermost entry that covered the last path
	for _, p := range paths {
		if cover == "" || !strings.HasPrefix(p, cover) {
			// Every cover sorts in front of the paths under it.
			for len(covers) > 0 && !strings.HasPrefix(p, covers[0]) && comparePaths(covers[0], p) < 0 {
				covers = covers[1:]
			}
			cover = ""
			if len(covers) > 0 && strings.HasPrefix(p, covers[0]) {
				cover = covers[0]
			}
		}
		entryOf[p] = cmp.Or(cover, p)
	}

	entries = make(map[string]int)
	for target, count := range files {
		entry, ok := entryOf[target]
		if !ok {
			entry = target
			entryOf[target] = target
		}
		if dir, isDir := strings.CutSuffix(target, "/"); isDir && busy[dir[:strings.LastIndexByte(dir, '/')+1]] {
			// The count of a "dir/" entry of an earlier pass is not added to
			// its busy parent.
			count = 0
		}
		entries[entry] += count
	}
	return entries, entryOf
}

// busyDirs returns the busy directories of the sorted paths, each with a "/" at
// its end.
func busyDirs(paths []string) []string {
	// open holds the directories that contain the last path and have more than
	// one child so far, the outermost first.
	type dir struct{ length, children int }
	var open []dir
	var busy []string
	for i := 1; i < len(paths); i++ {
		last, p := strings.TrimSuffix(paths[i-1], "/"), strings.TrimSuffix(paths[i], "/")
		if last == p {
			continue // "/a" and "/a/" are one child
		}
		// p adds one child to the deepest directory that holds both paths. The
		// first child of each directory below it is counted with the second.
		same := commonPrefixLen(last, p)
		length, children := 0, 2
		if same == len(last) && p[same] == '/' {
			length, children = same, 1 // last is the directory itself
		} else {
			length = strings.LastIndexByte(p[:same], '/')
		}
		for len(open) > 0 && open[len(open)-1].length > length {
			open = open[:len(open)-1]
		}
		if len(open) > 0 && open[len(open)-1].length == length {
			open[len(open)-1].children++
		} else {
			open = append(open, dir{length, children})
		}
		if length > 0 && open[len(open)-1].children == suggestDirCollapse+1 {
			busy = append(busy, p[:length+1])
		}
	}
	return busy
}

// comparePaths orders paths so that a directory comes first and everything
// under it follows without a gap: "/a", "/a/b", "/a-b". The byte order would
// put "/a-b" between "/a" and "/a/b".
func comparePaths(a, b string) int {
	n := commonPrefixLen(a, b)
	switch {
	case n == len(a) || n == len(b):
		return cmp.Compare(len(a), len(b))
	case a[n] == '/':
		return -1
	case b[n] == '/':
		return 1
	}
	return cmp.Compare(a[n], b[n])
}

// commonPrefixLen returns the number of bytes at the start that are the same.
func commonPrefixLen(a, b string) int {
	n := min(len(a), len(b))
	for i := range n {
		if a[i] != b[i] {
			return i
		}
	}
	return n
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

// filesKey is the AgentPolicy's list of file paths.
const filesKey = "files"

const (
	// unlistedFilesShown is how many paths a comment under the files list names.
	unlistedFilesShown = 20
	// unlistedFileMaxBytes is how much of one path such a comment shows.
	unlistedFileMaxBytes = 200
)

// renderUnlistedFiles writes file paths that cannot be allowed as a comment, each
// with its reason if reason is not nil (T-164, T-174). The agent chooses the text,
// so each path is quoted: a newline in it cannot add a line to the policy.
func renderUnlistedFiles(b *strings.Builder, title string, paths []string, reason func(string) string) {
	if len(paths) == 0 {
		return
	}
	fmt.Fprintf(b, "  # %d %s:\n", len(paths), title)
	for _, p := range paths[:min(len(paths), unlistedFilesShown)] {
		if len(p) > unlistedFileMaxBytes {
			fmt.Fprintf(b, "  #   %q (cut, %d bytes)", p[:unlistedFileMaxBytes], len(p))
		} else {
			fmt.Fprintf(b, "  #   %q", p)
		}
		if reason != nil {
			b.WriteString(": " + reason(p))
		}
		b.WriteString("\n")
	}
	if more := len(paths) - unlistedFilesShown; more > 0 {
		fmt.Fprintf(b, "  #   and %d more\n", more)
	}
}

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
	}{{AllowExec, s.Exec, s.ExecOverflow}, {filesKey, s.Files, s.FilesOverflow}, {"network", s.Network, s.NetworkOverflow}} {
		if len(sec.vals) == 0 && len(sec.overflow) == 0 && (sec.key != AllowExec || len(s.ExecRejected) == 0) && (sec.key != filesKey || len(s.FilesRelative)+len(s.FilesRejected) == 0) {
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
		if sec.key == filesKey {
			renderUnlistedFiles(&b, "relative file paths were observed but cannot be allowed (their directory is not known)", s.FilesRelative, nil)
			renderUnlistedFiles(&b, "file paths were observed but cannot be allowed (the AgentPolicy refuses them)", s.FilesRejected, fileRefusal)
		}
	}
	return b.String()
}
