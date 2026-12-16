package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// --jobs N (#207): under --try --each --isolated, N copies of the tree and
// each patch tried in whichever is free; one report, its lines in the order
// of the patches; the runs with no patch applied in every copy at once.

// jobsSet is four breaks of one file, each caught by a command that wants the
// file as it is.
const jobsSet = "@@ patch a\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken a\n" +
	"@@ patch b\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken b\n" +
	"@@ patch c\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken c\n" +
	"@@ patch d\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken d\n"

// jobsFixture is a tree, the set in a file, a directory of marks for the
// commands to leave, spelled for sh, and the temporary directory the copies
// are made in.
func jobsFixture(t *testing.T, set string) (root, path, marks, tmp string) {
	t.Helper()
	root, path, _ = runsFixture(t, set)
	marks = filepath.ToSlash(t.TempDir())
	return root, path, marks, scratchTemp(t)
}

// copyLines takes the copy lines off the front of stderr, and is the paths
// they name and the rest.
func copyLines(t *testing.T, tmp, stderr string) (paths []string, rest string) {
	t.Helper()
	for rest = stderr; strings.HasPrefix(rest, "copied the tree"); {
		var p string
		p, rest = afterCopied(t, tmp, rest)
		paths = append(paths, p)
	}
	return paths, rest
}

// meets is a command for jobsSet that only passes patches tried at the same
// time. It logs each run, passes with no patch applied, and fails under every
// patch; but a waits to see b started and b to see a started, so a run that
// tries one at a time waits out its timeout at a. a then waits for c to
// start, which is after b ended: a is the first patch and the last of the
// first two to end.
func meets(marks string) string {
	return strings.ReplaceAll(`echo "${HUNK_PATCH##*:}" >> 'M/runs'; pwd -P >> 'M/where'
case "$HUNK_PATCH" in base) exit 0;; esac
n=${HUNK_PATCH##*:}; : > "M/$n.started"
case $n in
a) while [ ! -e 'M/b.started' ] || [ ! -e 'M/c.started' ]; do sleep 0.01; done;;
b) while [ ! -e 'M/a.started' ]; do sleep 0.01; done;;
esac
echo "$n" >> 'M/ended'
exit 1`, "M", marks)
}

func TestJobsTriesPatchesAtTheSameTime(t *testing.T) {
	root, path, marks, tmp := jobsFixture(t, jobsSet)
	before := snapshot(t, root)
	code, out, errOut := runCLI(t, root, []string{
		"--try", meets(marks), "--build", "echo built >> '" + marks + "/built'",
		"--timeout", "30s", "--isolated", "--jobs", "2", "--each", path,
	}, "")
	if code != exitOK {
		t.Fatalf("exit %d, want 0\n%s%s", code, out, errOut)
	}
	if got, want := reTenths.ReplaceAllString(out, "(0.0s)"), "tried 4 patches in 2 copies of the tree; every command exited nonzero (0.0s)\n"; got != want {
		t.Errorf("stdout %q\nwant   %q", got, want)
	}
	// A copy line for each copy, then the patches' lines in the order of the
	// file, whatever order they ended in.
	copies, rest := copyLines(t, tmp, errOut)
	if len(copies) != 2 || copies[0] == copies[1] {
		t.Errorf("the copy lines name %q, want two copies", copies)
	}
	var names []string
	for _, l := range strings.Split(strings.TrimSuffix(withoutHeading(rest), "\n"), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 || f[0] != "tried" || !strings.Contains(l, "the command exited 1 (") {
			t.Errorf("line %q is not a caught patch's", l)
			continue
		}
		names = append(names, f[1])
	}
	if want := []string{"set.hunk:a", "set.hunk:b", "set.hunk:c", "set.hunk:d"}; !slices.Equal(names, want) {
		t.Errorf("the lines are of %q, want %q", names, want)
	}
	if ended := logLines(t, marks+"/ended"); len(ended) != 4 || ended[0] != "b" {
		t.Errorf("the patches ended in the order %q; want b before a, or the lines' order shows nothing", ended)
	}
	// With no patch applied, the build and the command ran in each copy
	// before the first patch and after the last.
	runs := logLines(t, marks+"/runs")
	slices.Sort(runs)
	if want := []string{"a", "b", "base", "base", "base", "base", "c", "d"}; !slices.Equal(runs, want) {
		t.Errorf("the command ran for %q, want %q", runs, want)
	}
	if n := markerLines(t, marks+"/built"); n != 8 {
		t.Errorf("the build ran %d times, want 8: 2 before, 4 patches, 2 after", n)
	}
	if runtime.GOOS != "windows" {
		where := logLines(t, marks+"/where")
		slices.Sort(where)
		where = slices.Compact(where)
		slices.Sort(copies)
		if !slices.Equal(where, copies) {
			t.Errorf("the command ran in %q, want both copies the lines named, %q", where, copies)
		}
	}
	assertUnchanged(t, root, before)
	assertNoCopyLeft(t, tmp)
}

// One job is the run --isolated makes without the flag, and needs no copy at
// all: --jobs 1 without --isolated is today's run in the tree.
func TestOneJobIsARunWithoutTheFlag(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"in a copy", []string{"--isolated", "--jobs", "1"}, "tried 4 patches in a copy of the tree; every command exited nonzero (0.0s)\n"},
		{"in the tree", []string{"--jobs", "1"}, "tried 4 patches and put back every file; every command exited nonzero (0.0s)\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, path, _, tmp := jobsFixture(t, jobsSet)
			before := snapshot(t, root)
			code, out, errOut := runCLI(t, root, append(c.args, "--try", "grep -qx ok f.txt", "--each", path), "")
			if got := reTenths.ReplaceAllString(out, "(0.0s)"); code != exitOK || got != c.want {
				t.Errorf("exit %d, stdout %q\nwant 0 and    %q\n%s", code, got, c.want, errOut)
			}
			if n := strings.Count(errOut, "copied the tree"); n != len(c.args)-2 {
				t.Errorf("%d copy lines, want %d:\n%s", n, len(c.args)-2, errOut)
			}
			assertUnchanged(t, root, before)
			assertNoCopyLeft(t, tmp)
		})
	}
}

func TestJobsIsRefusedWhereItMeansNothing(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
		each bool
		want string
	}{
		{
			"without --each",
			[]string{"--try", "RUN", "--isolated", "--jobs", "2"},
			false,
			"hunk: --jobs tries several patches at a time under --try CMD --isolated --each, and does nothing without --each\n",
		},
		{
			"one job without --each",
			[]string{"--try", "RUN", "--jobs", "1"},
			false,
			"hunk: --jobs tries several patches at a time under --try CMD --isolated --each, and does nothing without --each\n",
		},
		{
			"none",
			[]string{"--try", "RUN", "--isolated", "--jobs", "0"},
			true,
			"hunk: --jobs must be at least 1, not 0\n",
		},
		{
			"fewer than none",
			[]string{"--try", "RUN", "--isolated", "--jobs", "-3"},
			true,
			"hunk: --jobs must be at least 1, not -3\n",
		},
		{
			"with --measure",
			[]string{"--try", "RUN", "--isolated", "--measure", "--jobs", "2"},
			true,
			"hunk: --jobs and --measure cannot both be set; runs timed beside each other are not the measurement\n",
		},
		{
			"one job with --measure",
			[]string{"--try", "RUN", "--measure", "--jobs", "1"},
			true,
			"hunk: --jobs and --measure cannot both be set; runs timed beside each other are not the measurement\n",
		},
		{
			"without --isolated",
			[]string{"--try", "RUN", "--jobs", "4"},
			true,
			"hunk: --jobs 4 tries 4 patches at a time, and two patches cannot be in one tree at once; add --isolated, which gives each its own copy of the tree\n",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, path, marks, tmp := jobsFixture(t, jobsSet)
			ran := marks + "/ran"
			for i, a := range c.args {
				if a == "RUN" {
					c.args[i] = "echo ran >> '" + ran + "'"
				}
			}
			stdin := ""
			if c.each {
				c.args = append(c.args, "--each", path)
			} else {
				stdin = "@@ file f.txt\n@@ old\nok\n@@ new\nbroken\n"
			}
			before := snapshot(t, root)
			code, out, errOut := runCLI(t, root, c.args, stdin)
			if code != exitUsage || out != "" || errOut != c.want {
				t.Errorf("exit %d, stdout %q, stderr %q\nwant 1, none and %q", code, out, errOut, c.want)
			}
			if n := markerLines(t, ran); n != 0 {
				t.Errorf("the command ran %d times before the refusal", n)
			}
			assertUnchanged(t, root, before)
			assertNoCopyLeft(t, tmp)
		})
	}
}

// jobsJSON is what --json says of a run under --jobs.
type jobsJSON struct {
	OK       bool        `json:"ok"`
	Exit     int         `json:"exit"`
	Isolated bool        `json:"isolated"`
	Error    string      `json:"error"`
	Copy     *copyJSON   `json:"copy"`
	Copies   []*copyJSON `json:"copies"`
	Each     struct {
		Jobs    int `json:"jobs"`
		Patches []struct {
			Patch  string `json:"patch"`
			Status *int   `json:"status"`
		} `json:"patches"`
	} `json:"each"`
}

// More jobs than patches makes a copy for each patch and no more, and --json
// says how many the run was in, with every copy; without --jobs it has
// neither key.
func TestJobsInJSON(t *testing.T) {
	two := "@@ patch a\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken a\n@@ patch b\n@@ file f.txt\n@@ old\nx\n@@ new\ny\n"
	root, path, _, tmp := jobsFixture(t, two)
	code, out, errOut := runCLI(t, root, []string{"--json", "--try", "grep -qx ok f.txt", "--isolated", "--jobs", "8", "--each", path}, "")
	if code != exitVerifyFailed {
		t.Fatalf("exit %d, want 3: b is not caught\n%s%s", code, out, errOut)
	}
	if n := strings.Count(errOut, "copied the tree"); n != 2 {
		t.Errorf("%d copy lines for 2 patches under --jobs 8, want 2:\n%s", n, errOut)
	}
	var r jobsJSON
	must(t, json.Unmarshal([]byte(out), &r))
	if r.OK || r.Exit != exitVerifyFailed || !r.Isolated || r.Each.Jobs != 2 {
		t.Errorf("json says ok %v, exit %d, isolated %v, jobs %d; want false, 3, true, 2", r.OK, r.Exit, r.Isolated, r.Each.Jobs)
	}
	if len(r.Copies) != 2 || r.Copy == nil || r.Copies[0].Path != r.Copy.Path || r.Copies[0].Path == r.Copies[1].Path {
		t.Fatalf("copy %+v, copies %+v; want two copies, the first of them copy", r.Copy, r.Copies)
	}
	for _, c := range r.Copies {
		assertCopyJSON(t, tmp, c, 1, 5)
	}
	// The patches in the order of the file, each with its own status.
	if len(r.Each.Patches) != 2 || r.Each.Patches[0].Patch != path+":a" || r.Each.Patches[1].Patch != path+":b" ||
		*r.Each.Patches[0].Status != 1 || *r.Each.Patches[1].Status != 0 {
		t.Errorf("patches %+v", r.Each.Patches)
	}
	assertNoCopyLeft(t, tmp)

	t.Run("one copy has neither key", func(t *testing.T) {
		root, path, _, _ := jobsFixture(t, two)
		_, out, _ := runCLI(t, root, []string{"--json", "--try", "grep -qx ok f.txt", "--isolated", "--each", path}, "")
		if strings.Contains(out, `"jobs"`) || strings.Contains(out, `"copies"`) || !strings.Contains(out, `"copy"`) {
			t.Errorf("a run in one copy says jobs or copies, or no copy:\n%s", out)
		}
	})
}

// A command that passes with no patch applied in one copy and fails in
// another at the same time is not failed by the copy, and the refusal says
// what is likelier: it cannot run beside itself. One that fails in every copy
// is refused as one copy's is.
func TestJobsRefusesACommandThatFailsBeforeTheFirstPatch(t *testing.T) {
	// alone passes for the first run to take the lock, which then waits to
	// see another run fail to. The lock is a file the shell itself makes
	// under noclobber, which fails where the file is there: two mkdir at
	// once both exited 0 on the Ubuntu runner.
	alone := func(marks string) string {
		return strings.ReplaceAll(`if (set -C; : > 'M/lock') 2>/dev/null; then
while [ ! -e 'M/lost' ]; do sleep 0.01; done
else : > 'M/lost'; echo "the port is taken"; exit 1; fi`, "M", marks)
	}
	const beside = "hunk: the command exited 1 with no patch applied, so every patch would read as caught; nothing was tried; " +
		"it passed in another of the 2 copies --jobs ran it in at once, so it may not be able to run beside itself: " +
		"look for a port, or a file outside --root, that every copy shares"
	const everywhere = "hunk: the command exited 1 with no patch applied, so every patch would read as caught; nothing was tried; " +
		"it ran in a copy of the tree, where a relative path out of --root, such as ../lib, finds nothing unless --isolated-link names it"

	t.Run("in one copy of two", func(t *testing.T) {
		root, path, marks, tmp := jobsFixture(t, jobsSet)
		code, out, errOut := runCLI(t, root, []string{"--try", alone(marks), "--timeout", "30s", "--isolated", "--jobs", "2", "--each", path}, "")
		_, rest := copyLines(t, tmp, errOut)
		// Without what Git for Windows' bash says of /tmp now and then on
		// the runner, which is the shell's and not the refusal's (t186).
		rest = withoutShellTmpWarning(rest)
		// The refusal, then the run that failed: its command and what it
		// printed.
		if code != exitUsage || out != "" || !strings.HasPrefix(rest, beside+"\n\n$ if (set -C; ") || !strings.HasSuffix(rest, "\nthe port is taken\n(last 1 of 1 lines)\n") {
			t.Errorf("exit %d, stdout %q, stderr after the copy lines %q\nwant 1, none and %q, the command and its output", code, out, rest, beside)
		}
		golden(t, "cli-each-jobs-beside-itself", strings.ReplaceAll(rest, marks, "$MARKS"))
		assertNoCopyLeft(t, tmp)
	})
	t.Run("in one copy of two, in json", func(t *testing.T) {
		root, path, marks, tmp := jobsFixture(t, jobsSet)
		code, out, _ := runCLI(t, root, []string{"--json", "--try", alone(marks), "--timeout", "30s", "--isolated", "--jobs", "2", "--each", path}, "")
		var r jobsJSON
		must(t, json.Unmarshal([]byte(out), &r))
		if code != exitUsage || r.Exit != exitUsage || "hunk: "+r.Error != beside || len(r.Copies) != 2 {
			t.Errorf("exit %d, json exit %d, %d copies, error %q\nwant 1, 1, 2 and %q", code, r.Exit, len(r.Copies), r.Error, strings.TrimPrefix(beside, "hunk: "))
		}
		for _, p := range r.Each.Patches {
			if p.Status != nil {
				t.Errorf("%s has a status, and nothing was tried", p.Patch)
			}
		}
		assertNoCopyLeft(t, tmp)
	})
	t.Run("in every copy", func(t *testing.T) {
		root, path, marks, tmp := jobsFixture(t, jobsSet)
		code, out, errOut := runCLI(t, root, []string{"--try", "echo ran >> '" + marks + "/ran'; exit 1", "--isolated", "--jobs", "2", "--each", path}, "")
		_, rest := copyLines(t, tmp, errOut)
		if want := everywhere + "\n\n$ echo ran >> "; code != exitUsage || out != "" || !strings.HasPrefix(rest, want) {
			t.Errorf("exit %d, stdout %q, stderr after the copy lines %q\nwant 1, none and to start %q", code, out, rest, want)
		}
		if n := markerLines(t, marks+"/ran"); n != 2 {
			t.Errorf("the command ran %d times, want once in each of 2 copies", n)
		}
		assertNoCopyLeft(t, tmp)
	})
}

// After the last patch every copy runs the command with no patch applied once
// more, and one that fails there leaves every catch in doubt, at exit 3.
func TestJobsChecksEveryCopyAfterTheLastPatch(t *testing.T) {
	root, path, marks, tmp := jobsFixture(t, jobsSet)
	// Passes with no patch applied until a patch has been tried.
	command := strings.ReplaceAll(`case "$HUNK_PATCH" in base) echo base >> 'M/base'; [ ! -e 'M/tried' ]; exit;; esac; : > 'M/tried'; exit 1`, "M", marks)
	code, out, errOut := runCLI(t, root, []string{"--try", command, "--isolated", "--jobs", "2", "--each", path}, "")
	if code != exitVerifyFailed || out != "" {
		t.Fatalf("exit %d, stdout %q; want 3 and none\n%s", code, out, errOut)
	}
	if want := "tried 4 patches in 2 copies of the tree; every command exited nonzero, but the command now fails with no patch applied (0.0s)\n" + noBuildBlock; !strings.HasSuffix(reTenths.ReplaceAllString(errOut, "(0.0s)"), want) {
		t.Errorf("stderr %q\nwant it to end %q", errOut, want)
	}
	if n := markerLines(t, marks+"/base"); n != 4 {
		t.Errorf("the command ran %d times with no patch applied, want 4: in 2 copies, before and after", n)
	}
	assertNoCopyLeft(t, tmp)
}

// A file not put back in one copy stops the run at 5, as it does in the one
// copy: no further patch is started, the copies are removed, and the tree was
// never written.
func TestJobsStopsWhereACopyIsNotPutBack(t *testing.T) {
	root, path, _, tmp := jobsFixture(t, jobsSet)
	before := snapshot(t, root)
	command := `if grep -q 'broken a' f.txt; then rm f.txt && mkdir f.txt; exit 1; fi; grep -qx ok f.txt`
	code, out, errOut := runCLI(t, root, []string{"--try", command, "--isolated", "--jobs", "2", "--each", path}, "")
	if code != exitIO || out != "" {
		t.Fatalf("exit %d, stdout %q; want 5 and none\n%s", code, out, errOut)
	}
	for _, want := range []string{
		"tried set.hunk:a  the command exited 1 (",
		"; 1 file left alone in the copy\n",
		"\nf.txt was not restored in the copy.\n",
		"; stopped at set.hunk:a: 1 file was not restored in the copy",
	} {
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr %q\nwant it to hold %q", errOut, want)
		}
	}
	assertUnchanged(t, root, before)
	assertNoCopyLeft(t, tmp)
}

// A signal to hunk ends the command in every copy, not in the one whose
// worker happened to read it, and hunk dies of it with the copies removed.
func TestASignalReachesEveryJob(t *testing.T) {
	needsSignals(t)
	// signalAfter sends SIGTERM once every one of marks exists.
	signalAfter := func(t *testing.T, marks ...string) {
		go func() {
			for deadline := time.Now().Add(20 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
				if !slices.ContainsFunc(marks, func(m string) bool { _, err := os.Stat(filepath.FromSlash(m)); return err != nil }) {
					signalSelf(t, syscall.SIGTERM)
					return
				}
			}
		}()
	}
	run := func(t *testing.T, root string, args ...string) string {
		t.Helper()
		var out, errOut bytes.Buffer
		var sig os.Signal
		start := time.Now()
		code := invoke(append([]string{"--root", root}, args...), strings.NewReader(""), &out, &errOut, &sig)
		if code != 143 || sig != syscall.SIGTERM {
			t.Fatalf("exit %d and %v for main to die of, want 143 and SIGTERM: %s%s", code, sig, out.String(), errOut.String())
		}
		if took := time.Since(start); took > 15*time.Second {
			t.Errorf("the run took %s: a command slept on after the signal", took)
		}
		return errOut.String()
	}

	t.Run("under two patches", func(t *testing.T) {
		root, path, marks, tmp := jobsFixture(t, jobsSet)
		before := snapshot(t, root)
		signalAfter(t, marks+"/a", marks+"/b")
		command := strings.ReplaceAll(`case "$HUNK_PATCH" in base) exit 0;; esac; : > "M/${HUNK_PATCH##*:}"; sleep 30`, "M", marks)
		errOut := run(t, root, "--try", command, "--isolated", "--jobs", "2", "--each", path)
		_, rest := copyLines(t, tmp, errOut)
		lines := strings.Split(strings.TrimSuffix(withoutHeading(rest), "\n"), "\n")
		if len(lines) != 4 ||
			!strings.HasPrefix(lines[0], "tried set.hunk:a  interrupted by SIGTERM, the command was ended (") ||
			!strings.HasPrefix(lines[1], "tried set.hunk:b  interrupted by SIGTERM, the command was ended (") ||
			lines[2] != "not tried: set.hunk:c, set.hunk:d" ||
			lines[3] != "tried 0 of 4 patches; interrupted by SIGTERM during set.hunk:a; 2 patches not tried" {
			t.Errorf("stderr after the copy lines:\n%s", rest)
		}
		assertUnchanged(t, root, before)
		assertNoCopyLeft(t, tmp)
	})
	t.Run("with no patch applied yet", func(t *testing.T) {
		root, path, marks, tmp := jobsFixture(t, jobsSet)
		signalAfter(t, marks+"/1", marks+"/2")
		// Each copy's run leaves a mark of its own: the first to make 1,
		// under noclobber, and the other 2.
		command := strings.ReplaceAll(`(set -C; : > 'M/1') 2>/dev/null || : > 'M/2'; sleep 30`, "M", marks)
		errOut := run(t, root, "--try", command, "--isolated", "--jobs", "2", "--each", path)
		_, rest := copyLines(t, tmp, errOut)
		if want := "not tried: set.hunk:a, set.hunk:b, set.hunk:c, set.hunk:d\ntried 0 of 4 patches; interrupted by SIGTERM; 4 patches not tried\n"; withoutHeading(rest) != want {
			t.Errorf("stderr after the copy lines %q\nwant %q", rest, want)
		}
		assertNoCopyLeft(t, tmp)
	})
}

// A copy that cannot be made, while others are, leaves none of them.
func TestACopyThatFailsLeavesNoEarlierCopy(t *testing.T) {
	root, path, _, tmp := jobsFixture(t, jobsSet)
	must(t, os.Mkdir(filepath.Join(filepath.Dir(root), "lib"), 0o755))
	// The copies are made at once (#213), so whichever asks second for its
	// link cannot have it. The others' are not made, since nothing here
	// reads them.
	orig := makeLink
	var made atomic.Int32
	t.Cleanup(func() { makeLink = orig })
	makeLink = func(string, string) error {
		if made.Add(1) == 2 {
			return errors.New("no more links")
		}
		return nil
	}
	code, out, errOut := runCLI(t, root, []string{"--try", "true", "--isolated", "--isolated-link", "../lib", "--jobs", "3", "--each", path}, "")
	if want := "hunk: could not copy the tree for --isolated: --isolated-link ../lib: no more links; nothing was run, and the tree is untouched\n"; code != exitIO || out != "" || errOut != want {
		t.Errorf("exit %d, stdout %q, stderr %q\nwant 5, none and %q", code, out, errOut, want)
	}
	if made.Load() != 3 {
		t.Errorf("%d links were tried, want every copy's, since they are made at once", made.Load())
	}
	assertNoCopyLeft(t, tmp)
}

// endedTurn is a turn that ended as its fields say: a command's run, or err.
func endedTurn(sig os.Signal, notRestored bool, err error) (*eachPatch, turnEnd) {
	v := &Verify{Ran: true, Status: 1, Signal: sig}
	if notRestored {
		v.NotRestored = []NotRestored{{}}
	}
	ep := &eachPatch{v: v, runs: []*Verify{v}}
	if err != nil {
		return &eachPatch{}, turnEnd{done: true, err: err}
	}
	return ep, turnEnd{done: true, line: true}
}

// Where several turns stopped the run, its stop is the earliest a signal
// ended, or else the entry a waiting signal kept from being taken, or else
// the earliest that stopped; and every turn that did not stop is scored,
// wherever it is.
func TestTheStopOfSeveralTurns(t *testing.T) {
	gone := errors.New("sh is gone")
	type turn struct {
		sig         os.Signal
		notRestored bool
		err         error
	}
	for _, c := range []struct {
		name      string
		turns     []turn
		between   os.Signal
		at        int
		wantAt    int
		wantSig   os.Signal
		wantErr   error
		wantTried int
	}{
		{"none stopped", []turn{{}, {}, {}}, nil, 0, -1, nil, nil, 3},
		{"one file not put back", []turn{{}, {notRestored: true}, {}}, nil, 0, 1, nil, nil, 2},
		{"two stops, no signal: the earlier", []turn{{err: gone}, {notRestored: true}, {}}, nil, 0, 0, nil, gone, 1},
		{"two stops, no signal: the earlier, the other way", []turn{{notRestored: true}, {err: gone}}, nil, 0, 0, nil, nil, 0},
		{"a signal after another stop: the signal's", []turn{{err: gone}, {}, {sig: syscall.SIGTERM}}, nil, 0, 2, syscall.SIGTERM, nil, 1},
		{"two signals: the earlier", []turn{{}, {sig: syscall.SIGINT}, {sig: syscall.SIGINT}}, nil, 0, 1, syscall.SIGINT, nil, 1},
		{"a signal between turns", []turn{{}, {}}, syscall.SIGHUP, 2, 2, syscall.SIGHUP, nil, 2},
		{"a signal between turns, after a stop", []turn{{err: gone}, {}}, syscall.SIGHUP, 2, 2, syscall.SIGHUP, nil, 1},
		{"a signal between turns and one that ended a turn", []turn{{sig: syscall.SIGHUP}, {}}, syscall.SIGHUP, 2, 0, syscall.SIGHUP, nil, 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			turns := &eachTurns{between: c.between, at: c.at, next: len(c.turns)}
			for _, tn := range c.turns {
				ep, end := endedTurn(tn.sig, tn.notRestored, tn.err)
				turns.todo, turns.ends = append(turns.todo, ep), append(turns.ends, end)
			}
			// One never taken, which is neither scored nor a stop.
			turns.todo, turns.ends = append(turns.todo, &eachPatch{}), append(turns.ends, turnEnd{})
			o := turns.outcome()
			if o.stopAt != c.wantAt || o.sig != c.wantSig || !errors.Is(o.stopErr, c.wantErr) || (c.wantErr == nil) != (o.stopErr == nil) || o.tried != c.wantTried {
				t.Errorf("stop at %d, signal %v, error %v, %d tried\nwant    %d, %v, %v, %d", o.stopAt, o.sig, o.stopErr, o.tried, c.wantAt, c.wantSig, c.wantErr, c.wantTried)
			}
		})
	}
}

// The runs after the last patch that speak for the run: a signal's before one
// that could not start, that before one that failed, and the first copy's
// where every copy's passed.
func TestWhichCopySpeaksAfterTheLastPatch(t *testing.T) {
	passed := func() *eachWorker {
		return &eachWorker{bases: eachBaselines{commandAfter: &Verify{Ran: true, OK: true}}}
	}
	failed := func() *eachWorker {
		return &eachWorker{bases: eachBaselines{commandAfter: &Verify{Ran: true, Status: 1}}}
	}
	signalled := func() *eachWorker { return &eachWorker{sig: syscall.SIGINT} }
	cannot := func() *eachWorker { return &eachWorker{afterErr: &afterCannotStart{}} }
	for _, c := range []struct {
		name    string
		workers []*eachWorker
		want    int
	}{
		{"every copy passed", []*eachWorker{passed(), passed()}, 0},
		{"one failed", []*eachWorker{passed(), failed(), failed()}, 1},
		{"one could not start, after one that failed", []*eachWorker{failed(), cannot()}, 1},
		{"one a signal ended, after the others", []*eachWorker{failed(), cannot(), signalled()}, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := slices.Index(c.workers, afterOf(c.workers)); got != c.want {
				t.Errorf("worker %d speaks, want %d", got, c.want)
			}
		})
	}
}

// The first signal to hunk is handed to every worker, each on a channel of
// its own, and one worker reads the handler's channel itself.
func TestASignalIsHandedToEveryWorker(t *testing.T) {
	t.Run("several", func(t *testing.T) {
		sigs := make(chan os.Signal, 1)
		workers := []*eachWorker{{}, {}, {}}
		end := fanOut(sigs, workers, 7*time.Second)
		defer end()
		sigs <- syscall.SIGTERM
		for i, w := range workers {
			if w.stop.Timeout != 7*time.Second || w.stop.Signals != (<-chan os.Signal)(w.sigs) {
				t.Errorf("worker %d stops on %+v, want its own channel and the timeout", i, w.stop)
			}
			select {
			case s := <-w.sigs:
				if s != syscall.SIGTERM {
					t.Errorf("worker %d got %v", i, s)
				}
			case <-time.After(5 * time.Second):
				t.Fatalf("worker %d never got the signal", i)
			}
		}
	})
	t.Run("several, and no signal", func(t *testing.T) {
		workers := []*eachWorker{{}, {}}
		fanOut(make(chan os.Signal, 1), workers, 0)()
		if len(workers[0].sigs)+len(workers[1].sigs) != 0 {
			t.Error("a worker has a signal nobody sent")
		}
	})
	t.Run("one", func(t *testing.T) {
		sigs := make(chan os.Signal, 1)
		workers := []*eachWorker{{}}
		fanOut(sigs, workers, time.Second)()
		if workers[0].sigs != sigs || workers[0].stop.Signals != (<-chan os.Signal)(sigs) || workers[0].stop.Timeout != time.Second {
			t.Errorf("one worker stops on %+v, want the handler's own channel", workers[0].stop)
		}
	})
}

// A patch's line is printed by ended alone, which holds the lock and prints
// in order: a line written from anywhere else could land between two halves
// of another, or out of the file's order.
func TestALineIsPrintedInOrderOrNotAtAll(t *testing.T) {
	entries, err := os.ReadDir(".")
	must(t, err)
	fset := token.NewFileSet()
	var callers []string
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".go") || strings.HasSuffix(e.Name(), "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, e.Name(), nil, 0)
		must(t, err)
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "writeEachLine" {
						callers = append(callers, fn.Name.Name)
					}
				}
				return true
			})
		}
	}
	if want := []string{"ended"}; !slices.Equal(callers, want) {
		t.Errorf("writeEachLine is called from %q, want %q", callers, want)
	}
}

// FuzzTurnsPrintInOrder ends the turns of a run in any order, any of them a
// stop or one with no line, and holds the lines to the order of the patches:
// after each turn ends, exactly the lines of the turns before the first not
// yet ended are out, and once all have, every line is, once.
func FuzzTurnsPrintInOrder(f *testing.F) {
	f.Add([]byte{0, 1, 2, 3})
	f.Add([]byte{3, 2, 1, 0})
	f.Add([]byte{2, 0x40 | 1, 0x80 | 3, 0})
	f.Add([]byte{})
	f.Add([]byte{0xff, 0xff, 0x7f})
	f.Fuzz(func(t *testing.T, order []byte) {
		if len(order) > 64 {
			order = order[:64]
		}
		n := len(order)
		var out bytes.Buffer
		turns := &eachTurns{cfg: eachConfig{heading: &heading{}}, ends: make([]turnEnd, n), next: n, w: &out}
		for i := range n {
			v := &Verify{Ran: true, Status: 1}
			turns.todo = append(turns.todo, &eachPatch{name: fmt.Sprintf("p%02d", i), v: v, runs: []*Verify{v}})
		}
		// Each byte picks which of the turns still running ends next, and
		// its top bits how: with no line, or with an error.
		left := make([]int, n)
		for i := range left {
			left[i] = i
		}
		lines := make([]bool, n)
		for _, b := range order {
			k := int(b&0x3f) % len(left)
			i := left[k]
			left = slices.Delete(left, k, k+1)
			var err error
			if b&0x80 != 0 {
				err = io.ErrUnexpectedEOF
			}
			lines[i] = b&0x40 == 0
			turns.ended(i, lines[i], err)
			if (err != nil) && !turns.stopped {
				t.Fatalf("turn %d ended in an error and the run goes on", i)
			}
			var want strings.Builder
			for j := 0; j < n && turns.ends[j].done; j++ {
				if lines[j] {
					fmt.Fprintf(&want, "tried p%02d  the command exited 1 (0.0s)\n", j)
				}
			}
			if out.String() != want.String() {
				t.Fatalf("after turn %d ended the lines are\n%swant\n%s", i, out.String(), want.String())
			}
		}
		if turns.printed != n {
			t.Fatalf("%d of %d turns are printed past", turns.printed, n)
		}
		if o := turns.outcome(); o.tried > n || (o.stopAt >= 0) != turns.stopped {
			t.Fatalf("%d tried of %d, stop at %d, stopped %v", o.tried, n, o.stopAt, turns.stopped)
		}
	})
}
