package cli

// P5d specs: export/import of the memory dir as a tarball. The fake store is
// an in-memory PVC; export/import run the real tarball + dedup logic.

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

type fakeMemoryStore struct {
	pvcExists bool
	files     map[string][]byte
	writes    []string // every file name passed to WriteFiles, in order
	created   bool
}

func (f *fakeMemoryStore) ListFiles(_ context.Context, _ string) (map[string][]byte, error) {
	if !f.pvcExists {
		return nil, memoryNotFoundErr{}
	}
	out := map[string][]byte{}
	maps.Copy(out, f.files)
	return out, nil
}

func (f *fakeMemoryStore) WriteFiles(_ context.Context, _ string, files map[string][]byte) error {
	if !f.pvcExists {
		f.pvcExists, f.created = true, true
	}
	if f.files == nil {
		f.files = map[string][]byte{}
	}
	for n, b := range files {
		f.writes = append(f.writes, n)
		f.files[n] = b
	}
	return nil
}

func lessonFile(text string) (string, []byte) {
	sum := sha256.Sum256([]byte(text))
	return hex.EncodeToString(sum[:]) + ".txt", []byte(text + "\n")
}

func newStore(lessons ...string) *fakeMemoryStore {
	s := &fakeMemoryStore{pvcExists: true, files: map[string][]byte{}}
	for _, l := range lessons {
		n, b := lessonFile(l)
		s.files[n] = b
	}
	return s
}

func shaSet(files map[string][]byte) []string {
	out := make([]string, 0, len(files))
	for n, b := range files {
		sum := sha256.Sum256(b)
		out = append(out, n+":"+hex.EncodeToString(sum[:]))
	}
	slices.Sort(out)
	return out
}

// sameLessonNames fails when the two stores hold different lesson names, and
// when any of the first store's files is not named by its own content's hash.
// F52 C1: the name is the lesson's identity, and the imported CONTENT is the
// trimmed body the name hashes — not the raw bytes the tarball carried.
func sameLessonNames(t *testing.T, a, b map[string][]byte) {
	t.Helper()
	if got, want := slices.Sorted(maps.Keys(a)), slices.Sorted(maps.Keys(b)); !slices.Equal(got, want) {
		t.Fatalf("lesson sets differ: %v != %v", got, want)
	}
	for n, body := range a {
		sum := sha256.Sum256(body)
		if hex.EncodeToString(sum[:])+".txt" != n {
			t.Fatalf("store holds %q under %q: the name is not the hash of its content (F52 C1)", body, n)
		}
	}
}

func tarballOf(t *testing.T, s *fakeMemoryStore) []byte {
	t.Helper()
	var buf bytes.Buffer
	if _, err := memoryExport(context.Background(), s, memTestRepo, &buf); err != nil {
		t.Fatalf("export: %v", err)
	}
	return buf.Bytes()
}

// Export writes a tarball whose contents are the PVC's bytes; parse returns
// each entry as the lesson body its name hashes (F52 C1: one trailing newline
// trimmed), so the check is the name set plus the trimmed body.
func TestMemoryExportMatchesPVC(t *testing.T) {
	src := newStore("fix internal/a.go build", "error: foo failed in pkg/b")
	tb := tarballOf(t, src)
	got, err := parseMemoryTarball(bytes.NewReader(tb))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	sameLessonNames(t, got, src.files)
	for n, b := range src.files {
		if string(got[n]) != strings.TrimSuffix(string(b), "\n") {
			t.Fatalf("tarball content for %s = %q, want the PVC's bytes minus one trailing newline (%q)", n, got[n], b)
		}
	}
}

func TestMemoryExportMissingOrEmptyIsError(t *testing.T) {
	for _, s := range []*fakeMemoryStore{{}, newStore()} {
		var buf bytes.Buffer
		if _, err := memoryExport(context.Background(), s, memTestRepo, &buf); err == nil {
			t.Fatalf("exporting a missing/empty PVC must be an error")
		}
	}
}

// Import into an empty PVC restores the same SHA-256 set.
func TestMemoryImportRestores(t *testing.T) {
	src := newStore("fix internal/a.go build", "error: foo failed in pkg/b")
	tb := tarballOf(t, src)
	dst := newStore()
	w, s, _, err := memoryImport(context.Background(), dst, memTestRepo, bytes.NewReader(tb))
	if err != nil || w != 2 || s != 0 {
		t.Fatalf("import = (%d,%d,%v), want (2,0,nil)", w, s, err)
	}
	sameLessonNames(t, dst.files, src.files)
}

// F52 C1: the importer validated the hash over the TRIMMED body and stored the
// RAW one, so an entry whose content ends with a newline (the shape export
// round-trips) was written with bytes whose SHA-256 is not its name — and the
// name is the lesson's identity for dedup (`cox memory show` reads the file
// under its hash name).
func TestMemoryImportStoresTheBytesItsNameHashes(t *testing.T) {
	text := "fix internal/a.go build"
	name, body := lessonFile(text) // name = sha256(text), content = text + "\n"
	tb := tarballOf(t, newStore(text))
	if !bytes.HasSuffix(body, []byte("\n")) {
		t.Fatalf("fixture drift: the entry content must end with a newline (got %q)", body)
	}

	files, err := parseMemoryTarball(bytes.NewReader(tb))
	if err != nil {
		t.Fatalf("parse: %v", err)
	}
	for n, b := range files {
		sum := sha256.Sum256(b)
		if got := hex.EncodeToString(sum[:]) + ".txt"; got != n {
			t.Fatalf("parse stored %q under %q but its hash names it %q (F52 C1)", b, n, got)
		}
	}

	dst := newStore()
	if _, _, _, err := memoryImport(context.Background(), dst, memTestRepo, bytes.NewReader(tb)); err != nil {
		t.Fatalf("import: %v", err)
	}
	if got := string(dst.files[name]); got != text {
		t.Fatalf("imported content = %q, want the hashed body %q", got, text)
	}
	sum := sha256.Sum256(dst.files[name])
	if got := hex.EncodeToString(sum[:]) + ".txt"; got != name {
		t.Fatalf("the written file %q does not hash to its name (%q)", name, got)
	}
}

// Import into a missing PVC creates it.
func TestMemoryImportCreatesMissingPVC(t *testing.T) {
	tb := tarballOf(t, newStore("fix internal/a.go build"))
	dst := &fakeMemoryStore{}
	if _, _, _, err := memoryImport(context.Background(), dst, memTestRepo, bytes.NewReader(tb)); err != nil || !dst.created {
		t.Fatalf("import into missing PVC: err=%v created=%v", err, dst.created)
	}
}

// Idempotent import: a lesson already in the PVC is skipped; a re-import
// writes nothing and leaves the SHA-256 set unchanged. (Mutation "skip the
// dedup on import" must FAIL this spec.)
func TestMemoryImportIdempotent(t *testing.T) {
	tb := tarballOf(t, newStore("fix internal/a.go build", "error: foo failed in pkg/b"))
	dst := newStore("fix internal/a.go build") // one already present
	w, s, _, err := memoryImport(context.Background(), dst, memTestRepo, bytes.NewReader(tb))
	if err != nil || w != 1 || s != 1 {
		t.Fatalf("first import = (%d,%d,%v), want (1,1,nil)", w, s, err)
	}
	before := strings.Join(shaSet(dst.files), ",")
	dst.writes = nil
	w, s, _, err = memoryImport(context.Background(), dst, memTestRepo, bytes.NewReader(tb))
	if err != nil || w != 0 || s != 2 {
		t.Fatalf("re-import = (%d,%d,%v), want (0,2,nil)", w, s, err)
	}
	if len(dst.writes) != 0 {
		t.Fatalf("re-import wrote %v; a duplicate must be skipped", dst.writes)
	}
	if strings.Join(shaSet(dst.files), ",") != before {
		t.Fatalf("re-import changed the SHA-256 set")
	}
}

// A tampered entry (content does not hash to its name) rejects the whole
// import before anything is written.
func TestMemoryImportRejectsHashMismatch(t *testing.T) {
	name, _ := lessonFile("fix internal/a.go build")
	bad := &fakeMemoryStore{pvcExists: true, files: map[string][]byte{name: []byte("different text\n")}}
	tb := tarballOf(t, bad)
	dst := newStore()
	if _, _, _, err := memoryImport(context.Background(), dst, memTestRepo, bytes.NewReader(tb)); err == nil {
		t.Fatalf("a hash-mismatched lesson must be rejected")
	}
	if len(dst.writes) != 0 {
		t.Fatalf("nothing may be written on a rejected import")
	}
}

// A path-traversal or odd-named entry is rejected.
func TestMemoryImportRejectsBadNames(t *testing.T) {
	bad := &fakeMemoryStore{pvcExists: true, files: map[string][]byte{"../evil.txt": []byte("x")}}
	tb := tarballOf(t, bad)
	if _, _, _, err := memoryImport(context.Background(), newStore(), memTestRepo, bytes.NewReader(tb)); err == nil {
		t.Fatalf("a non-<sha256>.txt entry must be rejected")
	}
}

func TestMemoryImportRejectsNonTarball(t *testing.T) {
	if _, _, _, err := memoryImport(context.Background(), newStore(), memTestRepo, strings.NewReader("junk")); err == nil {
		t.Fatalf("junk must be rejected")
	}
}

// End to end through the file-based commands: export, wipe, import.
func TestMemoryExportImportFiles(t *testing.T) {
	src := newStore("fix internal/a.go build", "error: foo failed in pkg/b")
	path := filepath.Join(t.TempDir(), "m.tar.gz")
	out := &strings.Builder{}
	if err := memoryExportToFile(context.Background(), Deps{MemoryStore: src}, "default", memTestRepo, path, out); err != nil {
		t.Fatalf("export: %v", err)
	}
	if err := memoryExportToFile(context.Background(), Deps{MemoryStore: src}, "default", memTestRepo, path, out); err == nil {
		t.Fatalf("export must not overwrite an existing file")
	}
	dst := &fakeMemoryStore{} // PVC deleted
	if err := memoryImportFromFile(context.Background(), Deps{MemoryStore: dst}, "default", memTestRepo, path, "", out); err != nil {
		t.Fatalf("import: %v", err)
	}
	sameLessonNames(t, dst.files, src.files)
	if !strings.Contains(out.String(), "Imported 2 lesson(s), skipped 0") {
		t.Fatalf("output: %s", out.String())
	}
}

// The real script pair, run against a temp dir with only the path substituted.
func TestMemoryScriptsExecute(t *testing.T) {
	runMemoryScriptsTest(t)
}

// Regression (found on kind): the real create path must pass the command args
// ("create -f -") after the global flags; it once passed only the globals, so
// no peek pod was ever created. Runs the REAL peekKubectlCreate against a fake
// kubectl on PATH that records its argv and stdin.
func TestPeekKubectlCreatePassesArgs(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "argv")
	script := "#!/bin/sh\necho \"$*\" > " + log + "\ncat > " + log + ".stdin\n"
	if err := os.WriteFile(filepath.Join(dir, "kubectl"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	old := Namespace
	Namespace = "ns1"
	defer func() { Namespace = old }()
	p := &peekMemoryReader{ns: "ns1"}
	if _, err := p.peekKubectlCreate(context.Background(), "kind: Pod\n", "create", "-f", "-"); err != nil {
		t.Fatalf("create: %v", err)
	}
	got, _ := os.ReadFile(log)
	if strings.TrimSpace(string(got)) != "--namespace ns1 create -f -" {
		t.Fatalf("kubectl argv = %q, want the globals then create -f -", got)
	}
	if in, _ := os.ReadFile(log + ".stdin"); string(in) != "kind: Pod\n" {
		t.Fatalf("stdin = %q", in)
	}
}
