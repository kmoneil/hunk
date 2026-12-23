package main

// --try-first (#233): a quick command that runs on each patch before --try's,
// which is left out for the patches the quick one caught.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

// catchesAlpha is a first command for eachFixture: a part of saysAll's suite,
// which catches the alpha patch and says so.
const catchesAlpha = "grep -q alpha a.txt || { echo 'FAIL: alpha'; exit 1; }"

// saysAll is the whole suite: it catches alpha and beta, and lets gamma through.
const saysAll = "grep -q alpha a.txt && grep -q beta b.txt || { echo 'FAIL: all'; exit 1; }"

func TestTryFirst(t *testing.T) {
	const (
		byFirst = "the first command exited 1 (0.0s), 1 line matched"
		byTry   = "the command exited 1 (0.0s), 1 line matched"
		missed  = "the command exited 0 (0.0s), 0 lines matched"
	)
	for _, c := range []struct {
		name  string
		first string
		args  []string
		only  int       // how many of the three patches, 0 for all
		ran   [2]int    // how often the first command and --try's ran
		lines [3]string // each patch's line, "" for one not looked at
		code  int
		end   string // the summary, its time cut off
	}{
		{
			name: "one it catches, one --try catches, one neither does", first: catchesAlpha,
			// 1 before, 1 a patch, 1 after; --try's run on the two it let through.
			ran: [2]int{5, 4}, lines: [3]string{byFirst, byTry, missed}, code: exitVerifyFailed,
			end: "tried 3 patches and put back every file; 2 exited nonzero, 1 of them under the first command, 1 exited 0",
		},
		{
			name: "every patch caught, and --try runs before and after alone", first: catchesAlpha, only: 1,
			ran: [2]int{3, 2}, lines: [3]string{byFirst}, code: exitOK,
			end: "tried 1 patch and put back every file; 1 exited nonzero, 1 of them under the first command",
		},
		{
			// A compile error, or a crash of the tool.
			name: "it exits nonzero and no line matches", first: "grep -q alpha a.txt || { echo oops; exit 2; }",
			ran: [2]int{5, 5}, lines: [3]string{byTry, byTry, missed}, code: exitVerifyFailed,
			end: "tried 3 patches and put back every file; 2 exited nonzero, 0 of them under the first command, 1 exited 0",
		},
		{
			name: "it exits 0 and a line matches", first: "grep -q alpha a.txt || echo 'FAIL: alpha'",
			ran: [2]int{5, 5}, lines: [3]string{byTry, byTry, missed}, code: exitVerifyFailed,
			end: "tried 3 patches and put back every file; 2 exited nonzero, 0 of them under the first command, 1 exited 0",
		},
		{
			name: "it times out, a line matched before", first: "grep -q alpha a.txt || { echo 'FAIL: alpha'; sleep 30; }", args: []string{"--timeout", "2s"}, only: 1,
			ran: [2]int{3, 3}, lines: [3]string{byTry}, code: exitOK,
			end: "tried 1 patch and put back every file; 1 exited nonzero, 0 of them under the first command",
		},
		{
			name: "--try catches with no line matched", first: "true", args: []string{"--count", "FAIL: beta"}, only: 1,
			ran: [2]int{3, 3}, lines: [3]string{"the command exited 1 (0.0s), 0 lines matched"}, code: exitOK,
			end: "tried 1 patch and put back every file; 1 exited nonzero, 0 of them under the first command, 1 with no line matched",
		},
		{
			name: "--runs, every one of its runs catches", first: catchesAlpha, args: []string{"--runs", "2"},
			// A first run that exits 0 has decided nothing, and is not repeated.
			ran: [2]int{8, 8}, lines: [3]string{"the first command exited 1 and 1 (0.0s), 1 and 1 lines matched", "the command exited 1 and 1 (0.0s), 1 and 1 lines matched"}, code: exitVerifyFailed,
			end: "tried 3 patches and put back every file; 2 exited nonzero in each of 2 runs, 1 of them under the first command, 1 exited 0 in each of 2 runs",
		},
		{
			name: "--runs, only its first run catches", first: `[ "$HUNK_ROUND" = 2 ] || ` + catchesAlpha, args: []string{"--runs", "2"}, only: 1,
			ran: [2]int{6, 6}, lines: [3]string{"the command exited 1 and 1 (0.0s), 1 and 1 lines matched"}, code: exitOK,
			end: "tried 1 patch and put back every file; 1 exited nonzero in each of 2 runs, 0 of them under the first command",
		},
		{
			name: "after a build, and not where it fails", first: catchesAlpha, args: []string{"--build", "grep -q beta b.txt"},
			ran: [2]int{4, 3}, lines: [3]string{byFirst, "did not build: the build exited 1 (0.0s)", missed}, code: exitVerifyFailed,
			end: "tried 3 patches and put back every file; 1 exited nonzero, 1 of them under the first command, 1 exited 0, 1 did not build",
		},
		{
			name: "in copies, each checked first and last", first: catchesAlpha, args: []string{"--isolated", "--jobs", "3"},
			ran: [2]int{9, 8}, lines: [3]string{byFirst, byTry, missed}, code: exitVerifyFailed,
			end: "tried 3 patches in 3 copies of the tree; 2 exited nonzero, 1 of them under the first command, 1 exited 0",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, patches := eachFixture(t)
			if c.only > 0 {
				patches = patches[:c.only]
			}
			before := snapshot(t, root)
			marks := [2]string{pidFile(t, "first"), pidFile(t, "try")}
			args := []string{"--try", counted(marks[1], saysAll), "--try-first", counted(marks[0], c.first)}
			if !strings.Contains(strings.Join(c.args, " "), "--count") {
				args = append(args, "--count", "^FAIL")
			}
			code, out, errOut := runCLI(t, root, append(append(append(args, c.args...), "--each"), patches...), "")
			if code != c.code {
				t.Errorf("exit %d, want %d", code, c.code)
			}
			if !strings.Contains("\n"+out+errOut, "\n"+c.end+" (") {
				t.Errorf("no summary\n%s", c.end)
			}
			for i, p := range patches {
				if l := reTenths.ReplaceAllString(eachLine(errOut, p), "(0.0s)"); l != c.lines[i] && c.lines[i] != "" {
					t.Errorf("%s: %q, want %q", short(p), l, c.lines[i])
				}
			}
			for i, who := range []string{"the first command", "--try's command"} {
				if n := markerLines(t, marks[i]); n != c.ran[i] {
					t.Errorf("%s ran %d times, want %d", who, n, c.ran[i])
				}
			}
			assertUnchanged(t, root, before)
			if t.Failed() {
				t.Logf("stdout\n%s\nstderr\n%s", out, errOut)
			}
		})
	}

	t.Run("HUNK_PATCH and HUNK_ROUND are its own run's", func(t *testing.T) {
		root, patches := eachFixture(t)
		mark := pidFile(t, "env")
		runCLI(t, root, []string{"--runs", "2", "--count", "FAIL", "--try", saysAll, "--try-first", `echo "$HUNK_PATCH $HUNK_ROUND" >> '` + mark + "'; " + catchesAlpha, "--each", patches[0]}, "")
		b, err := os.ReadFile(filepath.FromSlash(mark))
		must(t, err)
		if want := "base 1\nbase 2\n" + patches[0] + " 1\n" + patches[0] + " 2\nbase 1\nbase 2\n"; string(b) != want {
			t.Errorf("got\n%swant\n%s", b, want)
		}
	})

	t.Run("--quiet leaves out what it caught, and --verify-lines shows its output", func(t *testing.T) {
		root, patches := eachFixture(t)
		args := []string{"--count", "FAIL", "--try", saysAll, "--try-first", "echo quick; " + catchesAlpha, "--each"}
		_, _, errOut := runCLI(t, root, append([]string{"--quiet"}, append(args, patches[0])...), "")
		if errOut != "" {
			t.Errorf("--quiet printed\n%s", errOut)
		}
		_, _, errOut = runCLI(t, root, append([]string{"--verify-lines", "5"}, append(args, patches[0])...), "")
		if !strings.Contains(errOut, "\nquick\nFAIL: alpha\n(last 2 of 2 lines)\n") {
			t.Errorf("no output of the first command in\n%s", errOut)
		}
	})

	t.Run("its lines are counted in all it printed, once, not in the tail it shows", func(t *testing.T) {
		root, patches := eachFixture(t)
		_, _, errOut := runCLI(t, root, []string{
			"--verify-lines", "1", "--count", "^FAIL", "--try", saysAll,
			"--try-first", "grep -q alpha a.txt || { echo 'FAIL: one'; echo 'FAIL: two'; echo trace; exit 1; }", "--each", patches[0],
		}, "")
		if !strings.Contains(errOut, ", 2 lines matched\n  FAIL: one\n  FAIL: two\n") || !strings.Contains(errOut, "\ntrace\n(last 1 of 3 lines)\n") {
			t.Errorf("stderr\n%s", errOut)
		}
	})

	t.Run("a dry run runs neither, and says which", func(t *testing.T) {
		root, patches := eachFixture(t)
		mark := pidFile(t, "ran")
		cmd := counted(mark, "true")
		code, out, _ := runCLI(t, root, []string{"--dry-run", "--count", "FAIL", "--try", cmd, "--try-first", cmd, "--build", cmd, "--each", patches[0]}, "")
		if code != exitOK || !strings.Contains(out, "(dry run: nothing written, build, first command and command not run)") || markerLines(t, mark) != 0 {
			t.Errorf("exit %d, %d runs\n%s", code, markerLines(t, mark), out)
		}
	})
}

// The golden is the lines and the summary of one patch each way.
func TestTryFirstGolden(t *testing.T) {
	root, patches := eachFixture(t)
	_, out, errOut := runCLI(t, root, append([]string{"--count", "^FAIL", "--try", saysAll, "--try-first", catchesAlpha, "--each"}, patches...), "")
	golden(t, "cli-each-try-first", reTenths.ReplaceAllString(strings.Replace(errOut+out, headingLine(patches[0]), "patches in $DIR/\n", 1), "(0.0s)"))
}

func TestTryFirstRefusals(t *testing.T) {
	for _, c := range []struct {
		name string
		args []string
		says string
	}{
		{"without --each", []string{"--try", "true", "--count", "x", "--try-first", "true"}, "--count counts the matching lines of each patch's output under --try CMD --each, and does nothing without --each"},
		{"without --each or --count", []string{"--try", "true", "--try-first", "true"}, "--try-first runs a quick command on each patch before --try's under --try CMD --each, and does nothing without --each"},
		{"without --count", []string{"--try", "true", "--try-first", "true", "--each", "PATCH"}, "--try-first needs --count RE: a patch counts as caught by the first command only where a line it printed matches, since a compile error or a crash exits nonzero too"},
		{"with --measure", []string{"--try", "true", "--count", "x", "--measure", "--try-first", "true", "--each", "PATCH"}, "--try-first and --measure cannot both be set; --measure scores no run, and --try-first leaves --try out for the patches it catches"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, patches := eachFixture(t)
			before := snapshot(t, root)
			args := append([]string{}, c.args...)
			if last := len(args) - 1; args[last] == "PATCH" {
				args[last] = patches[0]
			}
			code, out, errOut := runCLI(t, root, args, "@@ file a.txt\n@@ old\nalpha\n@@ new\nX\n")
			if code != exitUsage || out != "" || !strings.HasPrefix(errOut, "hunk: "+c.says+"\n") {
				t.Errorf("exit %d, stdout %q, stderr\n%s\nwant\n%s", code, out, errOut, c.says)
			}
			assertUnchanged(t, root, before)
		})
	}

	// With no patch applied it has to pass, as --try's command has to, and
	// --try's does not run.
	for _, c := range []struct {
		name, first string
		args        []string
		code        int
		says        string
	}{
		{"it fails on the tree as it is", "echo 'FAIL: always'; exit 3", nil, exitUsage, "the first command exited 3 with no patch applied, so every patch would read as caught; nothing was tried"},
		{"it fails there in its second run", `[ "$HUNK_ROUND" = 1 ]`, []string{"--runs", "2"}, exitUsage, "the first command exited 1 on run 2 of 2 with no patch applied, so every patch would read as caught; nothing was tried"},
		{"it times out there", "sleep 30", []string{"--timeout", "1s"}, exitUsage, "the first command timed out after 1s with no patch applied, so every patch would read as not caught by it; nothing was tried"},
	} {
		for _, asJSON := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, json %v", c.name, asJSON), func(t *testing.T) {
				root, patches := eachFixture(t)
				before := snapshot(t, root)
				mark := pidFile(t, "try")
				args := append([]string{"--count", "FAIL", "--try", counted(mark, saysAll), "--try-first", c.first}, c.args...)
				if asJSON {
					args = append(args, "--json")
				}
				code, out, errOut := runCLI(t, root, append(append(args, "--each"), patches...), "")
				if code != c.code || markerLines(t, mark) != 0 {
					t.Errorf("exit %d, --try's command ran %d times", code, markerLines(t, mark))
				}
				assertUnchanged(t, root, before)
				if !asJSON {
					if !strings.HasPrefix(errOut, "hunk: "+c.says+"\n") {
						t.Errorf("stderr\n%s\nwant\n%s", errOut, c.says)
					}
					return
				}
				var r firstReport
				must(t, json.Unmarshal([]byte(out), &r))
				if b := r.Each.Before; r.Error != c.says || b == nil || b.OK || !b.Ran || r.Each.TryBefore != nil {
					t.Errorf("error %q, first %+v, try %+v", r.Error, b, r.Each.TryBefore)
				}
			})
		}
	}

	t.Run("the golden", func(t *testing.T) {
		root, patches := eachFixture(t)
		_, out, errOut := runCLI(t, root, []string{"--count", "FAIL", "--try", saysAll, "--try-first", "echo 'FAIL: always'; exit 3", "--each", patches[0]}, "")
		golden(t, "cli-each-try-first-baseline", out+errOut)
	})
}

// firstReport is what --json printed, the fields these tests read.
type firstReport struct {
	Exit  int    `json:"exit"`
	Error string `json:"error"`
	Each  struct {
		First     string    `json:"try_first"`
		Before    *firstRun `json:"try_first_baseline"`
		After     *firstRun `json:"try_first_baseline_after"`
		TryBefore *firstRun `json:"try_baseline"`
		TryAfter  *firstRun `json:"try_baseline_after"`
		Patches   []struct {
			Ran        bool      `json:"ran"`
			Status     *int      `json:"status"`
			Matched    *int      `json:"matched"`
			RolledBack int       `json:"rolled_back"`
			First      *firstRun `json:"try_first"`
		} `json:"patches"`
	} `json:"each"`
}

type firstRun struct {
	Ran     bool              `json:"ran"`
	OK      bool              `json:"ok"`
	Status  int               `json:"status"`
	Matched *int              `json:"matched"`
	Lines   []string          `json:"matched_lines"`
	Output  []string          `json:"output"`
	Caught  bool              `json:"caught"`
	Runs    []json.RawMessage `json:"runs"`
}

// In --json a patch the first command caught has it in try_first, with caught
// true and its own ran false; one it let through has both, each its own run.
func TestTryFirstJSON(t *testing.T) {
	for _, runs := range []int{1, 2} {
		t.Run(fmt.Sprintf("--runs %d", runs), func(t *testing.T) {
			root, patches := eachFixture(t)
			_, out, _ := runCLI(t, root, append([]string{"--json", "--runs", fmt.Sprint(runs), "--count", "^FAIL", "--try", saysAll, "--try-first", catchesAlpha, "--each"}, patches...), "")
			var r firstReport
			must(t, json.Unmarshal([]byte(out), &r))
			if r.Exit != exitVerifyFailed || r.Each.First != catchesAlpha || len(r.Each.Patches) != 3 {
				t.Fatalf("%s", out)
			}
			listed := 0 // --runs 1 lists no runs
			if runs > 1 {
				listed = runs
			}
			for name, b := range map[string]*firstRun{"before": r.Each.Before, "after": r.Each.After, "--try before": r.Each.TryBefore, "--try after": r.Each.TryAfter} {
				if b == nil || !b.OK || b.Caught || len(b.Runs) != listed {
					t.Errorf("%s: %+v", name, b)
				}
			}
			alpha, beta, gamma := r.Each.Patches[0], r.Each.Patches[1], r.Each.Patches[2]
			if f := alpha.First; alpha.Ran || alpha.Status != nil || alpha.Matched != nil || alpha.RolledBack != 1 ||
				f == nil || !f.Caught || !f.Ran || f.OK || f.Status != 1 || *f.Matched != 1 || len(f.Lines) != 1 || f.Lines[0] != "FAIL: alpha" || len(f.Output) != 1 || len(f.Runs) != listed {
				t.Errorf("alpha: %+v, first %+v", alpha, f)
			}
			if f := beta.First; !beta.Ran || beta.Status == nil || *beta.Status != 1 || *beta.Matched != 1 || beta.RolledBack != 1 || f == nil || f.Caught || !f.OK || f.Status != 0 {
				t.Errorf("beta: %+v, first %+v", beta, f)
			}
			if f := gamma.First; !gamma.Ran || *gamma.Status != 0 || f == nil || f.Caught {
				t.Errorf("gamma: %+v, first %+v", gamma, f)
			}
		})
	}

	t.Run("a patch that did not build has none", func(t *testing.T) {
		root, patches := eachFixture(t)
		_, out, _ := runCLI(t, root, []string{"--json", "--build", "grep -q alpha a.txt", "--count", "^FAIL", "--try", saysAll, "--try-first", catchesAlpha, "--each", patches[0]}, "")
		var r firstReport
		must(t, json.Unmarshal([]byte(out), &r))
		if p := r.Each.Patches[0]; p.First != nil || p.Ran {
			t.Errorf("%+v", p)
		}
	})
}

// After the last patch it runs again with no patch applied, and where it does
// not pass there, any catch may be that: 3, or 5 where it could not start.
func TestTryFirstAfterTheLastPatch(t *testing.T) {
	t.Run("it fails", func(t *testing.T) {
		root, patches := eachFixture(t)
		flag, mark := pidFile(t, "flag"), pidFile(t, "try")
		// --try's command leaves something behind that fails the first.
		code, _, errOut := runCLI(t, root, []string{
			"--count", "^FAIL", "--try", "echo ran >> '" + mark + "'; grep -q alpha a.txt || echo go > '" + flag + "'; " + saysAll,
			"--try-first", "[ ! -e '" + flag + "' ] || { echo 'FAIL: left behind'; exit 4; }", "--each", patches[0],
		}, "")
		for _, want := range []string{
			"hunk: after the last patch, the first command exited 4 with no patch applied, and it passed before the first: something besides the patches makes it fail, so any catch may be that\n  FAIL: left behind\n",
			"1 exited nonzero, 0 of them under the first command, but the first command now fails with no patch applied (",
		} {
			if code != exitVerifyFailed || !strings.Contains(errOut, want) {
				t.Errorf("exit %d, no %q in\n%s", code, want, errOut)
			}
		}
		if n := markerLines(t, mark); n != 2 {
			t.Errorf("--try's command ran %d times, want 2: before, and under the patch", n)
		}
	})

	t.Run("it cannot start", func(t *testing.T) {
		needsShellSwap(t)
		sh, err := exec.LookPath("sh")
		must(t, err)
		root, patches := eachFixture(t)
		dir := t.TempDir()
		must(t, os.Symlink(sh, filepath.Join(dir, "sh")))
		must(t, os.WriteFile(filepath.Join(dir, "sh.broken"), []byte("not a program\n"), 0o755))
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		swap := fmt.Sprintf("grep -q alpha a.txt || mv -f '%s' '%s'; %s", filepath.Join(dir, "sh.broken"), filepath.Join(dir, "sh"), saysAll)
		code, _, errOut := runCLI(t, root, []string{"--count", "^FAIL", "--try", swap, "--try-first", "true", "--each", patches[0]}, "")
		if code != exitIO || !strings.Contains(errOut, "hunk: could not run the --try-first command with no patch applied after the last patch: ") ||
			!strings.Contains(errOut, ", but the --try-first command could not start with no patch applied (") {
			t.Errorf("exit %d:\n%s", code, errOut)
		}
	})
}

func TestTryFirstCannotStart(t *testing.T) {
	t.Run("before the first patch", func(t *testing.T) {
		root, patches := eachFixture(t)
		t.Setenv("PATH", brokenShell(t))
		code, _, errOut := runCLI(t, root, []string{"--count", "x", "--try", "true", "--try-first", "true", "--each", patches[0]}, "")
		if code != exitIO || !strings.HasPrefix(errOut, "hunk: could not run the --try-first command: ") || !strings.Contains(errOut, "; nothing was tried") {
			t.Errorf("exit %d:\n%s", code, errOut)
		}
	})

	t.Run("under a patch: exit 5, put back, the rest not tried", func(t *testing.T) {
		// As the build's own such test breaks the shell: between the runs
		// before the first patch and that patch's commit.
		broken := brokenShell(t)
		t.Setenv("PATH", os.Getenv("PATH"))
		orig := notifyInterrupts
		t.Cleanup(func() { notifyInterrupts = orig })
		calls := 0
		notifyInterrupts = func(c chan<- os.Signal) {
			orig(c)
			if calls++; calls == 2 {
				must(t, os.Setenv("PATH", broken))
			}
		}
		root, patches := eachFixture(t)
		before := snapshot(t, root)
		code, _, errOut := runCLI(t, root, []string{"--count", "x", "--try", "true", "--try-first", "true", "--each", patches[0], patches[1]}, "")
		for _, want := range []string{
			"tried " + short(patches[0]) + "  the first command could not start",
			"hunk: at " + short(patches[0]) + ": could not run the --try-first command: ",
			"; the batch was put back",
			"tried 0 of 2 patches; stopped at " + short(patches[0]) + "; 1 patch not tried",
		} {
			if code != exitIO || !strings.Contains(errOut, want) {
				t.Errorf("exit %d, no %q in\n%s", code, want, errOut)
			}
		}
		assertUnchanged(t, root, before)
	})
}

func TestTryFirstInterrupted(t *testing.T) {
	needsSignals(t)
	for _, c := range []struct {
		name, first string // %s is a file whose being there sends the signal
		delay       time.Duration
		says        string
	}{
		// The delay lets sh start the sleep: one forked as the signal lands
		// misses it, and hunk waits out its grace.
		{"while it runs under a patch", "grep -q alpha a.txt || { echo go > '%s'; sleep 30; }", 200 * time.Millisecond, "interrupted by SIGTERM, the first command was ended"},
		// It exits while something it started holds its output, so hunk is
		// still reading when the signal lands.
		{"after it, before --try's", "grep -q alpha a.txt || { echo go > '%s'; sleep 3 & exit 0; }", 500 * time.Millisecond, "interrupted by SIGTERM before the command ran"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, patches := eachFixture(t)
			flag, mark := pidFile(t, "go"), pidFile(t, "try")
			before := snapshot(t, root)
			go func() {
				for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(time.Millisecond) {
					if _, err := os.Stat(filepath.FromSlash(flag)); err == nil {
						time.Sleep(c.delay)
						signalSelf(t, syscall.SIGTERM)
						return
					}
				}
			}()
			var out, errOut bytes.Buffer
			var sig os.Signal
			code := invoke([]string{
				"--root", root, "--count", "x", "--try", counted(mark, "true"), "--try-first", fmt.Sprintf(c.first, flag),
				"--each", patches[0], patches[1],
			}, strings.NewReader(""), &out, &errOut, &sig)
			if code != 143 || sig != syscall.SIGTERM {
				t.Errorf("exit %d and %v to die of, want 143 and SIGTERM", code, sig)
			}
			for _, want := range []string{
				"tried " + short(patches[0]) + "  " + c.says,
				"tried 0 of 2 patches; interrupted by SIGTERM during " + short(patches[0]) + "; 1 patch not tried",
			} {
				if !strings.Contains(errOut.String(), want) {
					t.Errorf("no %q in\n%s", want, errOut.String())
				}
			}
			if n := markerLines(t, mark); n != 1 {
				t.Errorf("--try's command ran %d times, want 1: on the tree as it is alone", n)
			}
			assertUnchanged(t, root, before)
		})
	}
}
