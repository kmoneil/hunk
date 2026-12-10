package main

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// Issue #213: a copy's files are copied several at a time, and the copies
// --jobs makes are made at once and removed at once. On a tree of 60,000
// files, four copies one after another put the first command 29 s into the
// run, and removing them one after another kept hunk 6 s past its summary.

// meeting stands in for a call that is to be seen under way beside another.
// Each call waits until one with another key is under way at the same time,
// or until patience runs out, so calls made one at a time wait out the
// patience each and never meet. Once two have met, every call goes straight
// on.
type meeting struct {
	mu       sync.Mutex
	under    map[string]int // calls under way, by key
	met      chan struct{}
	happened bool
	patience time.Duration
}

func newMeeting() *meeting {
	return &meeting{under: map[string]int{}, met: make(chan struct{}), patience: 2 * time.Second}
}

// arrive is one call, keyed key.
func (m *meeting) arrive(key string) {
	m.mu.Lock()
	m.under[key]++
	if !m.happened && len(m.under) >= 2 {
		m.happened = true
		close(m.met)
	}
	m.mu.Unlock()
	select {
	case <-m.met:
	case <-time.After(m.patience):
	}
	m.mu.Lock()
	if m.under[key]--; m.under[key] == 0 {
		delete(m.under, key)
	}
	m.mu.Unlock()
}

// didMeet reports whether two calls with different keys were ever under way
// at the same time.
func (m *meeting) didMeet() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.happened
}

// cloneMeeting puts a meeting in front of every clone, keyed by key of the
// path cloned to, and the clone goes on as it would have.
func cloneMeeting(t *testing.T, key func(to string) string) *meeting {
	t.Helper()
	m, orig := newMeeting(), cloneFile
	cloneFile = func(in *os.File, to string) error {
		m.arrive(key(to))
		return orig(in, to)
	}
	t.Cleanup(func() { cloneFile = orig })
	return m
}

// openTree is root opened as a Tree, closed at the end of the test.
func openTree(t *testing.T, root string) *Tree {
	t.Helper()
	tree, err := OpenTree(root, false)
	must(t, err)
	t.Cleanup(func() { _ = tree.Close() })
	return tree
}

func noStop() os.Signal { return nil }

// Two files of one copy are copied at the same time. One at a time, a tree
// of many small files is a call after a call: 60,000 files took 7.5 s.
func TestACopysFilesAreCopiedTogether(t *testing.T) {
	root := cliTree(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"})
	tmp := scratchTemp(t)
	m := cloneMeeting(t, func(to string) string { return to })
	c, made, remove, err := isolate(openTree(t, root), nil, nil, noStop)
	must(t, err)
	if !m.didMeet() {
		t.Error("the two files were copied one after the other")
	}
	if made.Files != 2 || made.Bytes != 4 || clones && made.Cloned != 2 {
		t.Errorf("made %+v, want 2 files of 4 bytes, both cloned where hunk clones", made)
	}
	for name, want := range map[string]string{"a.txt": "a\n", "b.txt": "b\n"} {
		if b, err := os.ReadFile(filepath.Join(c.Root(), name)); err != nil || string(b) != want {
			t.Errorf("%s in the copy reads %q, %v", name, b, err)
		}
	}
	must(t, closeAndRemove(c, remove))
	assertNoCopyLeft(t, tmp)
}

// Every file is counted once in the copy line, however many are copied at
// the same time: run under -race, a count made outside the lock is caught.
func TestEveryFileOfACopyIsCountedOnce(t *testing.T) {
	files := map[string]string{}
	var size int64
	for i := range 300 {
		body := strings.Repeat("x", i%7)
		files[fmt.Sprintf("d%d/f%03d.txt", i%5, i)] = body
		size += int64(len(body))
	}
	root := cliTree(t, files)
	tmp := scratchTemp(t)
	c, made, remove, err := isolate(openTree(t, root), nil, nil, noStop)
	must(t, err)
	if made.Files != 300 || made.Bytes != size || clones && made.Cloned != 300 {
		t.Errorf("made %+v, want 300 files of %d bytes, every one cloned where hunk clones", made, size)
	}
	must(t, closeAndRemove(c, remove))
	assertNoCopyLeft(t, tmp)
}

// A directory gets its mode and time once every file is in it, though the
// walk has left it long before: a mode without write permission set first
// would refuse a file still to come, and a file copied after would change
// the time.
func TestADirectoryIsFinishedAfterItsFiles(t *testing.T) {
	needsPOSIXPerms(t)
	root := cliTree(t, map[string]string{"ro/a.txt": "a\n", "ro/b.txt": "b\n", "z.txt": "z\n"})
	ro := filepath.Join(root, "ro")
	when := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	must(t, os.Chmod(ro, 0o555))
	t.Cleanup(func() { _ = os.Chmod(ro, 0o755) })
	must(t, os.Chtimes(ro, time.Time{}, when))
	tmp := scratchTemp(t)
	// The files in ro are copied after the walk has made ro and gone on to
	// z.txt, and the end of it.
	orig := cloneFile
	cloneFile = func(in *os.File, to string) error {
		if filepath.Base(filepath.Dir(to)) == "ro" {
			time.Sleep(300 * time.Millisecond)
		}
		return orig(in, to)
	}
	t.Cleanup(func() { cloneFile = orig })
	c, _, remove, err := isolate(openTree(t, root), nil, nil, noStop)
	must(t, err)
	fi, err := os.Stat(filepath.Join(c.Root(), "ro"))
	must(t, err)
	if fi.Mode().Perm() != 0o555 || !fi.ModTime().Equal(when) {
		t.Errorf("ro in the copy is %v at %v, want 0555 at %v", fi.Mode().Perm(), fi.ModTime().UTC(), when)
	}
	for _, name := range []string{"a.txt", "b.txt"} {
		if _, err := os.Stat(filepath.Join(c.Root(), "ro", name)); err != nil {
			t.Errorf("ro/%s is not in the copy: %v", name, err)
		}
	}
	must(t, closeAndRemove(c, remove))
	assertNoCopyLeft(t, tmp)
}

// A file that cannot be copied ends the walk soon after, rather than at the
// end of a tree it would go on copying only to remove: here at once, where
// all 52 entries would be asked about otherwise.
func TestAFileThatCannotBeCopiedEndsTheWalk(t *testing.T) {
	needsPOSIXPerms(t)
	if os.Geteuid() == 0 {
		t.Skip("root reads a file whatever its mode")
	}
	files := map[string]string{"a.txt": "a\n"}
	for i := range 50 {
		files[fmt.Sprintf("b%02d.txt", i)] = "b\n"
	}
	root := cliTree(t, files)
	must(t, os.Chmod(filepath.Join(root, "a.txt"), 0))
	tmp := scratchTemp(t)
	// Asked about each entry, the root first; from the third on, a pause
	// that gives a.txt's copy the time to fail.
	asked := 0
	_, _, _, err := isolate(openTree(t, root), nil, nil, func() os.Signal {
		if asked++; asked > 2 {
			time.Sleep(10 * time.Millisecond)
		}
		return nil
	})
	var ce *copyError
	if !errors.As(err, &ce) || ExitCode(err) != exitIO || !strings.Contains(err.Error(), "a.txt") || !strings.Contains(err.Error(), "permission denied") {
		t.Errorf("err = %v, want exit 5 naming a.txt", err)
	}
	if asked >= 52 {
		t.Errorf("the walk was asked about all %d entries: it went on after a.txt failed", asked)
	}
	assertNoCopyLeft(t, tmp)
}

// copyOf is the hunk-isolated- directory a path in a copy is under.
func copyOf(path string) string {
	for d := path; filepath.Dir(d) != d; d = filepath.Dir(d) {
		if strings.HasPrefix(filepath.Base(d), "hunk-isolated-") {
			return d
		}
	}
	return ""
}

// --jobs makes its copies at the same time: files of two copies are copied
// side by side. One after another, the first command waited for every copy.
func TestJobsMakesItsCopiesTogether(t *testing.T) {
	root := cliTree(t, map[string]string{"a.txt": "a\n"})
	tmp := scratchTemp(t)
	m := cloneMeeting(t, copyOf)
	var stderr bytes.Buffer
	workers, made, clean, err := copiesFor(eachConfig{}, openTree(t, root), 2, make(chan os.Signal, 1), &stderr)
	must(t, err)
	if !m.didMeet() {
		t.Error("the two copies were made one after the other")
	}
	if len(workers) != 2 || len(made) != 2 || workers[0].tree.Root() == workers[1].tree.Root() {
		t.Fatalf("%d workers and %d copies, want 2 of each in two places", len(workers), len(made))
	}
	for i, w := range workers {
		if made[i].Dir != w.tree.Root() || made[i].Files != 1 {
			t.Errorf("copy %d: made %+v for a tree at %s, want its one file there", i, made[i], w.tree.Root())
		}
	}
	clean()
	if stderr.Len() > 0 {
		t.Errorf("stderr %q, want nothing", stderr.String())
	}
	assertNoCopyLeft(t, tmp)
}

// --jobs removes its copies at the same time, and a copy that could not all
// be removed is a warning each, in the order the copies were made.
func TestJobsRemovesItsCopiesTogether(t *testing.T) {
	root := cliTree(t, map[string]string{"a.txt": "a\n"})
	tmp := scratchTemp(t)
	m, orig := newMeeting(), removeTheCopy
	removeTheCopy = func(dir string) error {
		m.arrive(dir)
		if err := orig(dir); err != nil {
			return err
		}
		return &fs.PathError{Op: "unlinkat", Path: dir, Err: syscall.EBUSY}
	}
	t.Cleanup(func() { removeTheCopy = orig })
	var stderr bytes.Buffer
	_, made, clean, err := copiesFor(eachConfig{}, openTree(t, root), 3, make(chan os.Signal, 1), &stderr)
	must(t, err)
	clean()
	if !m.didMeet() {
		t.Error("the copies were removed one after the other")
	}
	var want string
	for _, c := range made {
		want += fmt.Sprintf("warning: the copy of the tree --isolated made could not all be removed: unlinkat %s: %v\n", c.Dir, syscall.EBUSY)
	}
	if stderr.String() != want {
		t.Errorf("stderr\n%s\nwant\n%s", stderr.String(), want)
	}
	assertNoCopyLeft(t, tmp)
}

// A signal while the copies are being made ends every one of them, leaves
// none, and is still there for hunk to die of.
func TestASignalWhileJobsMakesItsCopies(t *testing.T) {
	root := cliTree(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"})
	tmp := scratchTemp(t)
	sigs := make(chan os.Signal, 1)
	sigs <- syscall.SIGINT
	var stderr bytes.Buffer
	workers, made, clean, err := copiesFor(eachConfig{}, openTree(t, root), 3, sigs, &stderr)
	clean()
	var ci *copyInterrupted
	if !errors.As(err, &ci) || ci.sig != syscall.SIGINT || workers != nil || made != nil {
		t.Errorf("err = %v, %d workers, %d copies; want SIGINT's interruption and nothing made", err, len(workers), len(made))
	}
	if len(sigs) != 1 {
		t.Error("the signal was taken off the channel hunk dies of")
	}
	if stderr.Len() > 0 {
		t.Errorf("stderr %q, want nothing", stderr.String())
	}
	assertNoCopyLeft(t, tmp)
}

// What making several copies at once ends on: a signal's, wherever it came,
// since hunk dies of it; else the first copy's error; else nothing.
func TestWhichEndACopyOfSeveralSays(t *testing.T) {
	full := &copyError{errors.New("no space left on device")}
	gone := &copyError{errors.New("no such file or directory")}
	sigint := &copyInterrupted{syscall.SIGINT}
	sigterm := &copyInterrupted{syscall.SIGTERM}
	for _, c := range []struct {
		name string
		errs []error
		want error
	}{
		{"every copy made", []error{nil, nil, nil}, nil},
		{"one copy", []error{full}, full},
		{"the first copy's error", []error{nil, full, gone}, full},
		{"a signal after an error", []error{full, sigint}, sigint},
		{"a signal before an error", []error{sigint, full}, sigint},
		{"the first signal", []error{nil, sigterm, sigint}, sigterm},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := copiesError(c.errs); got != c.want {
				t.Errorf("copiesError(%v) = %v, want %v", c.errs, got, c.want)
			}
		})
	}
}
