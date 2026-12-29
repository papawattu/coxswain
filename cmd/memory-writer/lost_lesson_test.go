package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/papawattu/coxswain/pkg/memorywrite"
)

// T-198: a lesson that another writer has just written, or that a read returns
// empty or cut, must not be deleted by the re-screen.

func lessonName(lesson string) string {
	sum := sha256.Sum256([]byte(lesson))
	return hex.EncodeToString(sum[:]) + ".txt"
}

func putFile(t *testing.T, dir, name, text string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
	return path
}

// noSync leaves out the wait for the disk in a spec with thousands of writes.
func noSync(t *testing.T) {
	t.Helper()
	orig := syncFile
	syncFile = func(*os.File) error { return nil }
	t.Cleanup(func() { syncFile = orig })
}

func exists(t *testing.T, path string) bool {
	t.Helper()
	_, err := os.Lstat(path)
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return err == nil
}

// A text that does not fit the file name is not the lesson, so no rule about
// its shape, its size or its content may delete the file.
func TestT198RescreenKeepsAFileWhoseTextDoesNotFitItsName(t *testing.T) {
	lesson := "Use the tools in hack/tools.go of this repository"
	for name, text := range map[string]string{
		"empty":                 "",
		"cut before the path":   "Use the tools in",
		"cut inside the path":   "Use the tools in hack/to",
		"more than one line":    "Use the tools in hack/tools.go\nof this repository\n",
		"longer than the limit": strings.Repeat("hack/tools.go ", 60),
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			good := putFile(t, dir, lessonName("internal/cli/memory.go needs go vet"), "internal/cli/memory.go needs go vet\n")
			damaged := putFile(t, dir, lessonName(lesson), text)
			audit, err := rescreenExisting(dir)
			if err != nil {
				t.Fatal(err)
			}
			if !exists(t, good) {
				t.Fatal("control: the good lesson is gone")
			}
			if !exists(t, damaged) {
				t.Errorf("the file was deleted, audit %q", audit)
			}
			if len(audit) != 1 || !strings.HasPrefix(audit[0], "kept "+shaPrefix(lesson)+" ") {
				t.Errorf("audit = %q, want one line that starts with %q", audit, "kept "+shaPrefix(lesson)+" ")
			}
		})
	}
}

// The second read decides: a file that another writer fills in the meantime is a
// good lesson and needs no audit line.
func TestT198RescreenReadsOnceMore(t *testing.T) {
	dir := t.TempDir()
	lesson := "Use the tools in hack/tools.go of this repository"
	path := putFile(t, dir, lessonName(lesson), "")
	timer := time.AfterFunc(50*time.Millisecond, func() { _ = os.WriteFile(path, []byte(lesson+"\n"), 0o644) })
	defer timer.Stop()
	audit, err := rescreenExisting(dir)
	if err != nil || len(audit) != 0 {
		t.Errorf("audit %q, err %v; want no line and no error", audit, err)
	}
	if !exists(t, path) {
		t.Error("the lesson was deleted")
	}
}

// Safety: a secret never stays, also when the text does not fit the name. The
// shape rules come first in Screen, so a text with more than one line needs its
// own check.
func TestT198RescreenDeletesASecretWhoseTextDoesNotFitItsName(t *testing.T) {
	secret := "password: " + "hunter2" + " in config/dev/env"
	for name, text := range map[string]string{
		"one line":           secret,
		"more than one line": "see config/dev/env\n" + secret + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			dir := t.TempDir()
			other := "another lesson about config/dev/env"
			path := putFile(t, dir, lessonName(other), text)
			audit, err := rescreenExisting(dir)
			if err != nil {
				t.Fatal(err)
			}
			if exists(t, path) {
				t.Error("the file with a secret is still in memory")
			}
			if len(audit) != 1 || !strings.HasPrefix(audit[0], "rescreened "+shaPrefix(other)+" secret: ") {
				t.Errorf("audit = %q, want one line for the deleted secret", audit)
			}
			if strings.Contains(strings.Join(audit, " "), "hunter2") {
				t.Errorf("the audit shows the secret: %q", audit)
			}
		})
	}
}

// A secret in the first read is enough, also when the second read is empty.
func TestT198RescreenDeletesASecretOfTheFirstRead(t *testing.T) {
	dir := t.TempDir()
	path := putFile(t, dir, lessonName("another lesson about config/dev/env"), "password: "+"hunter2"+" in config/dev/env")
	timer := time.AfterFunc(rescreenWait/5, func() { _ = os.WriteFile(path, nil, 0o644) })
	defer timer.Stop()
	audit, err := rescreenExisting(dir)
	if err != nil {
		t.Fatal(err)
	}
	if exists(t, path) || len(audit) != 1 || !strings.Contains(audit[0], " secret: ") {
		t.Errorf("there = %v, audit %q; want the file deleted for its secret", exists(t, path), audit)
	}
}

// A kept file that is damaged for good must not block its lesson: the name
// alone does not make a lesson a duplicate.
func TestT198WriteReplacesADamagedFileOfTheSameLesson(t *testing.T) {
	dir := t.TempDir()
	damaged := "Use the tools in hack/tools.go of this repository"
	whole := "internal/cli/memory.go needs go vet"
	putFile(t, dir, lessonName(damaged), "")
	putFile(t, dir, lessonName(whole), whole+"\n")
	written, names, _, err := writeLessons(dir, []string{damaged, whole})
	if err != nil {
		t.Fatal(err)
	}
	if written != 1 || len(names) != 1 || names[0] != lessonName(damaged) {
		t.Errorf("written %d %v, want only the damaged lesson", written, names)
	}
	if got := readMemoryFiles(t, dir)[lessonName(damaged)]; strings.TrimSpace(got) != damaged {
		t.Errorf("the file holds %q", got)
	}
}

// Every lesson file is complete from the moment that it has its name.
func TestT198ALessonFileIsNeverPartlyWritten(t *testing.T) {
	noSync(t)
	dir := t.TempDir()
	var stop atomic.Bool
	type result struct{ reads, partial int }
	done := make(chan result)
	go func() {
		var r result
		for !stop.Load() {
			entries, _ := os.ReadDir(dir)
			for _, e := range entries {
				if !isLessonFileName(e.Name()) {
					continue
				}
				data, err := os.ReadFile(filepath.Join(dir, e.Name()))
				if err != nil {
					continue
				}
				r.reads++
				if lessonName(strings.TrimSuffix(string(data), "\n")) != e.Name() {
					r.partial++
				}
				_ = os.Remove(filepath.Join(dir, e.Name()))
			}
		}
		done <- r
	}()
	for i := range 3000 {
		if _, _, _, err := writeLessons(dir, []string{fmt.Sprintf("lesson %d: internal/cli/memory.go", i)}); err != nil {
			t.Error(err)
			break
		}
	}
	stop.Store(true)
	r := <-done
	if r.reads == 0 {
		t.Fatal("control: the reader saw no lesson")
	}
	if r.partial > 0 {
		t.Errorf("%d of %d reads saw a lesson file without its whole text", r.partial, r.reads)
	}
}

// Two writers on one memory: one writes, the other re-screens without a pause.
func TestT198TwoWritersKeepEveryLesson(t *testing.T) {
	noSync(t)
	const rounds = 400
	lost, deleted := 0, 0
	for round := range rounds {
		dir := t.TempDir()
		var stop atomic.Bool
		done := make(chan int)
		go func() {
			n := 0
			for !stop.Load() {
				audit, _ := rescreenExisting(dir)
				n += len(audit)
			}
			done <- n
		}()
		lessons := make([]string, 0, 5)
		for i := range 5 {
			lessons = append(lessons, fmt.Sprintf("Lesson %d of round %d: internal/cli/memory.go needs go vet", i, round))
		}
		if ok, why := memorywrite.Screen(lessons); len(ok) != len(lessons) {
			t.Fatalf("control: the lessons must pass the rules: %q", why)
		}
		written, names, _, err := writeLessons(dir, lessons)
		stop.Store(true)
		deleted += <-done
		if err != nil || written != len(lessons) {
			t.Fatalf("written %d, err %v", written, err)
		}
		for _, n := range names {
			if !exists(t, filepath.Join(dir, n)) {
				lost++
			}
		}
	}
	t.Logf("%d rounds with 5 lessons: %d lost, %d audit lines of the re-screen", rounds, lost, deleted)
	if lost > 0 {
		t.Errorf("%d of %d lessons that were reported as written are gone", lost, rounds*5)
	}
}

// A temporary file that a stopped writer left goes away; the file of a writer
// that still works stays. The writer Job may run for 5 minutes.
func TestT198OldTemporaryFilesGoAway(t *testing.T) {
	dir := t.TempDir()
	base := lessonName("internal/cli/memory.go needs go vet")
	at := func(name string, age time.Duration) string {
		p := putFile(t, dir, name, "half a les")
		when := time.Now().Add(-age)
		if err := os.Chtimes(p, when, when); err != nil {
			t.Fatal(err)
		}
		return p
	}
	oldTemp := at(".tmp-"+base+"-1", 2*time.Hour)
	oldImport := at(base+".tmp", 2*time.Hour) // the name that cox memory import used before
	working := at(".tmp-"+base+"-2", 6*time.Minute)
	foreign := at("notes.md", 2*time.Hour)
	if _, err := rescreenExisting(dir); err != nil {
		t.Fatal(err)
	}
	for path, want := range map[string]bool{oldTemp: false, oldImport: false, working: true, foreign: true} {
		if got := exists(t, path); got != want {
			t.Errorf("%s: there = %v, want %v", filepath.Base(path), got, want)
		}
	}
}

// A failed write leaves no temporary file and no lesson file.
func TestT198AFailedWriteLeavesNothing(t *testing.T) {
	dir := t.TempDir()
	lesson := "internal/cli/memory.go needs go vet"
	// a directory with the name of the lesson: the last step of the write fails
	if err := os.MkdirAll(filepath.Join(dir, lessonName(lesson), "x"), 0o755); err != nil {
		t.Fatal(err)
	}
	err := writeFile(filepath.Join(dir, lessonName(lesson)), []byte(lesson+"\n"), 0o644)
	if err == nil {
		t.Fatal("want an error")
	}
	entries, _ := os.ReadDir(dir)
	if len(entries) != 1 {
		t.Errorf("left behind: %v", entries)
	}
}
