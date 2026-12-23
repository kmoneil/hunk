package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"
)

// --runs N (#198): under --try --each the command runs N times back to back
// wherever it ran once, with no patch applied before the first patch and after
// the last, and under each patch; a patch is caught only when every run exits
// nonzero, and one that some runs pass is its own line and count, at exit 3.

// The break set every test here tries: caught, which the command fails every
// time; cached, which it fails the first time and passes after, as a build
// that serves a step's result from its cache does; and missed, which it never
// fails.
const runsSet = "@@ patch caught\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken\n" +
	"@@ patch cached\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken too\n" +
	"@@ patch missed\n@@ file f.txt\n@@ old\nx\n@@ new\ny\n"

// cachedCmd fails a tree without its ok line, except that cached passes from
// its second run on.
const cachedCmd = `case "$HUNK_PATCH:$HUNK_ROUND" in *:cached:[2-9]) exit 0;; esac; grep -qx ok f.txt`

// runsFixture is the tree and a break set file of patches, and the directory
// the set is in, which every line names and a golden leaves out.
func runsFixture(t *testing.T, set string) (root, path, dir string) {
	t.Helper()
	root = cliTree(t, map[string]string{"f.txt": "ok\nx\n"})
	dir = t.TempDir()
	path = filepath.Join(dir, "set.hunk")
	must(t, os.WriteFile(path, []byte(set), 0o644))
	return root, path, dir
}

// runsCLI runs an --each over the set, the set's directory and every time
// taken out of what it printed, and fails the test where the tree is not as
// it began.
func runsCLI(t *testing.T, set string, args ...string) (code int, out, errOut string) {
	t.Helper()
	root, path, dir := runsFixture(t, set)
	before := snapshot(t, root)
	code, out, errOut = runCLI(t, root, append(args, "--each", path), "")
	assertUnchanged(t, root, before)
	// The directory as the text and as --json write it, which escapes a
	// Windows separator.
	quoted, _ := json.Marshal(dir + string(filepath.Separator))
	clean := func(s string) string {
		s = strings.ReplaceAll(s, dir+string(filepath.Separator), "$DIR/")
		s = strings.ReplaceAll(s, string(quoted[1:len(quoted)-1]), "$DIR/")
		return reTenths.ReplaceAllString(s, "(0.0s)")
	}
	return code, clean(out), clean(errOut)
}

// reSeconds is a time in --json, which is the machine's.
var reSeconds = regexp.MustCompile(`"seconds": [0-9.e+-]+`)

func TestRunsScoresAPatchByEveryRun(t *testing.T) {
	for _, c := range []struct {
		name  string
		set   string
		args  []string
		exit  int
		lines []string // in stderr, in this order
		sum   string   // the summary line, on stdout at 0 and stderr otherwise
		not   []string
	}{
		{
			name: "#198 as filed: caught, cached and missed under --runs 2",
			set:  runsSet, args: []string{"--try", cachedCmd, "--runs", "2"},
			exit: exitVerifyFailed,
			lines: []string{
				"tried set.hunk:caught  the command exited 1 and 1 (0.0s)\n",
				"tried set.hunk:cached  the command exited 1 and 0 (0.0s); caught by 1 of 2 runs\n",
				"tried set.hunk:missed  the command exited 0 and 0 (0.0s)\n",
			},
			sum: "tried 3 patches and put back every file; 1 exited nonzero in each of 2 runs, " +
				"1 exited nonzero in only some runs, 1 exited 0 in each of 2 runs (0.0s)\n" + noBuildBlock,
		},
		{
			name: "the same set with one run scores cached as caught, as it always did",
			set:  runsSet, args: []string{"--try", cachedCmd},
			exit: exitVerifyFailed,
			lines: []string{
				"tried set.hunk:caught  the command exited 1 (0.0s)\n",
				"tried set.hunk:cached  the command exited 1 (0.0s)\n",
				"tried set.hunk:missed  the command exited 0 (0.0s)\n",
			},
			sum: "tried 3 patches and put back every file; 2 exited nonzero, 1 exited 0 (0.0s)\n" + noBuildBlock,
			not: []string{"runs", "(run "},
		},
		{
			name: "every run of every patch caught: exit 0",
			set:  "@@ patch caught\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken\n", args: []string{"--try", cachedCmd, "--runs", "3"},
			exit:  exitOK,
			lines: []string{"tried set.hunk:caught  the command exited 1, 1 and 1 (0.0s)\n"},
			sum:   "tried 1 patch and put back every file; every command exited nonzero in each of 3 runs (0.0s)\n",
		},
		{
			name: "a break caught by two runs of three",
			set:  runsSet, args: []string{"--try", `case "$HUNK_PATCH:$HUNK_ROUND" in *:cached:3) exit 0;; esac; grep -qx ok f.txt`, "--runs", "3"},
			exit:  exitVerifyFailed,
			lines: []string{"tried set.hunk:cached  the command exited 1, 1 and 0 (0.0s); caught by 2 of 3 runs\n"},
		},
		{
			name: "under --count each run's lines are counted",
			set:  runsSet, args: []string{"--try", `printf 'FAIL\n'; ` + cachedCmd + ` || { printf 'FAIL\n'; exit 1; }`, "--runs", "2", "--count", "^FAIL"},
			exit: exitVerifyFailed,
			lines: []string{
				"tried set.hunk:caught  the command exited 1 and 1 (0.0s), 2 and 2 lines matched\n",
				"tried set.hunk:cached  the command exited 1 and 0 (0.0s), 2 and 1 lines matched; caught by 1 of 2 runs\n",
			},
		},
		{
			name:  "under --count a caught patch with a run that matched no line is counted as such",
			set:   "@@ patch caught\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken\n",
			args:  []string{"--try", `[ "$HUNK_ROUND" = 1 ] && [ "$HUNK_PATCH" != base ] && printf 'FAIL\n'; grep -qx ok f.txt`, "--runs", "2", "--count", "^FAIL"},
			exit:  exitOK,
			lines: []string{"tried set.hunk:caught  the command exited 1 and 1 (0.0s), 1 and 0 lines matched\n"},
			sum:   "tried 1 patch and put back every file; every command exited nonzero in each of 2 runs, 1 with no line matched (0.0s)\n",
		},
		{
			name:  "a timeout ends the patch's runs, and is the line",
			set:   "@@ patch hangs\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken\n",
			args:  []string{"--try", `[ "$HUNK_PATCH" = base ] && exit 0; [ "$HUNK_ROUND" = 1 ] && exit 1; sleep 5`, "--runs", "3", "--timeout", "1s"},
			exit:  exitVerifyFailed,
			lines: []string{"tried set.hunk:hangs  the command timed out after 1s on run 2 of 3\n"},
			sum:   "tried 1 patch and put back every file; 1 timed out (0.0s)\n",
		},
		{
			name: "--verify-lines prints every run's tail under its number",
			set:  "@@ patch caught\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken\n",
			args: []string{"--try", `echo "this is $HUNK_ROUND"; grep -qx ok f.txt`, "--runs", "2", "--verify-lines", "1"},
			exit: exitOK,
			lines: []string{
				"tried set.hunk:caught  the command exited 1 and 1 (0.0s)\n",
				"\n$ echo \"this is $HUNK_ROUND\"; grep -qx ok f.txt\n(run 1 of 2)\nthis is 1\n",
				"\n$ echo \"this is $HUNK_ROUND\"; grep -qx ok f.txt\n(run 2 of 2)\nthis is 2\n",
			},
		},
		{
			name: "--build runs once a patch, the command every run",
			set:  "@@ patch caught\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken\n",
			args: []string{"--try", cachedCmd, "--build", "true", "--runs", "2"},
			exit: exitOK,
			sum:  "tried 1 patch and put back every file; every command exited nonzero in each of 2 runs (0.0s)\n",
		},
		{
			name: "--isolated",
			set:  runsSet, args: []string{"--try", cachedCmd, "--runs", "2", "--isolated"},
			exit:  exitVerifyFailed,
			lines: []string{"tried set.hunk:cached  the command exited 1 and 0 (0.0s); caught by 1 of 2 runs\n"},
			sum: "tried 3 patches in a copy of the tree; 1 exited nonzero in each of 2 runs, " +
				"1 exited nonzero in only some runs, 1 exited 0 in each of 2 runs (0.0s)\n" + noBuildBlock,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, out, errOut := runsCLI(t, c.set, c.args...)
			if code != c.exit {
				t.Fatalf("exit %d, want %d\n%s%s", code, c.exit, errOut, out)
			}
			rest := errOut
			for _, l := range c.lines {
				i := strings.Index(rest, l)
				if i < 0 {
					t.Fatalf("stderr does not hold %q after what came before:\n%s", l, errOut)
				}
				rest = rest[i+len(l):]
			}
			where := out
			if c.exit != exitOK {
				where = errOut
			}
			if c.sum != "" && !strings.HasSuffix(where, c.sum) {
				t.Errorf("want it to end %q:\n%s", c.sum, where)
			}
			for _, s := range c.not {
				if strings.Contains(errOut+out, s) {
					t.Errorf("says %q:\n%s%s", s, errOut, out)
				}
			}
		})
	}
}

// Each run gets its number in HUNK_ROUND, base's before the first patch and
// after the last included, and the build runs once a patch: every one of them
// is in the log the commands leave, in the order they ran.
func TestRunsRunsWhatItSays(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	set := "@@ patch caught\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken\n"
	code, _, errOut := runsCLI(t, set,
		"--try", fmt.Sprintf(`echo "try ${HUNK_PATCH##*:} $HUNK_ROUND" >> '%s'; grep -qx ok f.txt`, log),
		"--build", fmt.Sprintf(`echo "build ${HUNK_PATCH##*:} $HUNK_ROUND" >> '%s'`, log),
		"--runs", "3")
	if code != exitOK {
		t.Fatalf("exit %d\n%s", code, errOut)
	}
	b, err := os.ReadFile(log)
	must(t, err)
	want := "build base 1\ntry base 1\ntry base 2\ntry base 3\n" +
		"build caught 1\ntry caught 1\ntry caught 2\ntry caught 3\n" +
		"build base 1\ntry base 1\ntry base 2\ntry base 3\n"
	if string(b) != want {
		t.Errorf("ran\n%s\nwant\n%s", b, want)
	}
}

// The tree as it is has to pass every run: before the first patch, or every
// patch would read as caught, and after the last, or no catch is the patch's.
// Each check stops at the run that failed, and says which.
func TestRunsChecksTheTreeEveryRun(t *testing.T) {
	set := "@@ patch caught\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken\n"
	t.Run("before the first patch", func(t *testing.T) {
		log := filepath.Join(t.TempDir(), "log")
		code, out, errOut := runsCLI(t, set,
			"--try", fmt.Sprintf(`echo "$HUNK_ROUND" >> '%s'; echo "run $HUNK_ROUND"; [ "$HUNK_ROUND" = 1 ]`, log), "--runs", "3")
		want := "hunk: the command exited 1 on run 2 of 3 with no patch applied, so every patch would read as caught; nothing was tried\n" +
			"\n$ echo \"$HUNK_ROUND\" >> '" + log + "'; echo \"run $HUNK_ROUND\"; [ \"$HUNK_ROUND\" = 1 ]\n(run 2 of 3)\nrun 2\n(last 1 of 1 lines)\n"
		if code != exitUsage || out != "" || errOut != want {
			t.Errorf("exit %d, stdout %q, stderr\n%s\nwant\n%s", code, out, errOut, want)
		}
		if b, _ := os.ReadFile(log); string(b) != "1\n2\n" {
			t.Errorf("ran %q, want the first two runs only", b)
		}
	})
	t.Run("a timeout before the first patch", func(t *testing.T) {
		code, _, errOut := runsCLI(t, set, "--try", `[ "$HUNK_ROUND" = 1 ] || sleep 5`, "--runs", "2", "--timeout", "1s")
		if want := "hunk: the command timed out after 1s on run 2 of 2 with no patch applied, so every patch would read as timed out; nothing was tried\n"; code != exitUsage || !strings.HasPrefix(errOut, want) {
			t.Errorf("exit %d, stderr\n%s", code, errOut)
		}
	})
	t.Run("after the last patch", func(t *testing.T) {
		state := filepath.Join(t.TempDir(), "patched")
		// Fails the tree as it is on run 2, once a patch has been tried.
		cmd := fmt.Sprintf(`[ "$HUNK_PATCH" = base ] || touch '%s'; [ "$HUNK_PATCH" = base ] && [ -e '%s' ] && [ "$HUNK_ROUND" = 2 ] && exit 7; grep -qx ok f.txt`, state, state)
		code, out, errOut := runsCLI(t, set, "--try", cmd, "--runs", "2")
		if code != exitVerifyFailed || out != "" {
			t.Fatalf("exit %d, stdout %q\n%s", code, out, errOut)
		}
		for _, s := range []string{
			"hunk: after the last patch, the command exited 7 on run 2 of 2 with no patch applied, and it passed before the first",
			"\n(run 2 of 2)\n",
			"but the command now fails with no patch applied",
		} {
			if !strings.Contains(errOut, s) {
				t.Errorf("stderr does not hold %q:\n%s", s, errOut)
			}
		}
	})
}

// --quiet prints only what needs reading: a patch caught by every run is
// quiet, and one some runs passed is not.
func TestRunsUnderQuiet(t *testing.T) {
	code, out, errOut := runsCLI(t, runsSet, "--try", cachedCmd, "--runs", "2", "--quiet")
	if code != exitVerifyFailed || out != "" {
		t.Fatalf("exit %d, stdout %q", code, out)
	}
	if strings.Contains(errOut, "set.hunk:caught") || !strings.Contains(errOut, "tried set.hunk:cached  ") || !strings.Contains(errOut, "tried set.hunk:missed  ") {
		t.Errorf("stderr\n%s", errOut)
	}
}

// --json has each run, of each patch and of the tree as it is before and
// after, and a patch's own fields are the run that decides it: the first that
// exited 0, or else the last.
func TestRunsJSON(t *testing.T) {
	type run struct {
		Status int `json:"status"`
	}
	type check struct {
		Status int   `json:"status"`
		Runs   []run `json:"runs"`
	}
	var r struct {
		Exit int `json:"exit"`
		Each struct {
			Runs             int    `json:"runs"`
			TryBaseline      *check `json:"try_baseline"`
			TryBaselineAfter *check `json:"try_baseline_after"`
			Patches          []struct {
				Patch  string `json:"patch"`
				Status *int   `json:"status"`
				Runs   []run  `json:"runs"`
			} `json:"patches"`
		} `json:"each"`
	}
	statuses := func(runs []run) []int {
		var s []int
		for _, r := range runs {
			s = append(s, r.Status)
		}
		return s
	}
	t.Run("under --runs 2", func(t *testing.T) {
		set := "@@ patch caught\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken\n" +
			"@@ patch cached\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken too\n" +
			"@@ patch late\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken last\n"
		cmd := `case "$HUNK_PATCH:$HUNK_ROUND" in *:cached:2) exit 0;; *:late:1) exit 0;; esac; grep -qx ok f.txt`
		code, out, _ := runsCLI(t, set, "--try", cmd, "--runs", "2", "--json")
		must(t, json.Unmarshal([]byte(out), &r))
		if code != exitVerifyFailed || r.Exit != code || r.Each.Runs != 2 {
			t.Fatalf("exit %d, json %s", code, out)
		}
		if b := r.Each.TryBaseline; b == nil || !slices.Equal(statuses(b.Runs), []int{0, 0}) {
			t.Errorf("try_baseline %+v", b)
		}
		if b := r.Each.TryBaselineAfter; b == nil || !slices.Equal(statuses(b.Runs), []int{0, 0}) {
			t.Errorf("try_baseline_after %+v", b)
		}
		want := []struct {
			status int
			runs   []int
		}{{1, []int{1, 1}}, {0, []int{1, 0}}, {0, []int{0, 1}}}
		for i, p := range r.Each.Patches {
			if p.Status == nil || *p.Status != want[i].status || !slices.Equal(statuses(p.Runs), want[i].runs) {
				t.Errorf("%s: status %v, runs %v; want %d, %v", p.Patch, p.Status, statuses(p.Runs), want[i].status, want[i].runs)
			}
		}
	})
	t.Run("without --runs there are none, as before", func(t *testing.T) {
		_, out, _ := runsCLI(t, runsSet, "--try", cachedCmd, "--json")
		if strings.Contains(out, `"runs"`) {
			t.Errorf("--json has runs:\n%s", out)
		}
	})
	t.Run("--runs 1 is no --runs", func(t *testing.T) {
		code1, out1, err1 := runsCLI(t, runsSet, "--try", cachedCmd, "--runs", "1", "--json")
		code0, out0, err0 := runsCLI(t, runsSet, "--try", cachedCmd, "--json")
		strip := func(s string) string { return reSeconds.ReplaceAllString(s, `"seconds": 0`) }
		if code1 != code0 || strip(out1) != strip(out0) || err1 != err0 {
			t.Errorf("--runs 1:\n%s\n%s\nwithout:\n%s\n%s", out1, err1, out0, err0)
		}
	})
}

// --runs is a way of running --each that scores, so it is refused where
// there is no --each or where --measure scores nothing, and a count below one
// is refused as --rounds' is. --rounds without --measure names it.
func TestRunsIsRefusedWhereItMeansNothing(t *testing.T) {
	_, path, _ := runsFixture(t, runsSet)
	plain := filepath.Join(t.TempDir(), "p.hunk")
	must(t, os.WriteFile(plain, []byte("@@ file f.txt\n@@ old\nok\n@@ new\nbroken\n"), 0o644))
	for _, c := range []struct {
		name string
		args []string
		says string
	}{
		{"without --each", []string{"--try", "true", "--runs", "2", "-f", plain}, "hunk: --runs runs each patch's command several times under --try CMD --each, and does nothing without --each\n"},
		{"without --try", []string{"--runs", "2", "-f", plain}, "hunk: --runs runs each patch's command several times under --try CMD --each, and does nothing without --each\n"},
		{"with --measure", []string{"--try", "true", "--measure", "--runs", "2", "--each", path}, "hunk: --runs and --measure cannot both be set; --rounds repeats a --measure run\n"},
		{"--runs 0", []string{"--try", "true", "--runs", "0", "--each", path}, "hunk: --runs must be at least 1, not 0\n"},
		{"--runs -2", []string{"--try", "true", "--runs", "-2", "--each", path}, "hunk: --runs must be at least 1, not -2\n"},
		{"--rounds without --measure names --runs", []string{"--try", "true", "--rounds", "2", "--each", path}, "hunk: --rounds repeats a --measure run, and does nothing without --measure; --runs N runs each patch's command N times under --try CMD --each\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := cliTree(t, map[string]string{"f.txt": "ok\nx\n"})
			before := snapshot(t, root)
			code, out, errOut := runCLI(t, root, c.args, "")
			if code != exitUsage || out != "" || errOut != c.says {
				t.Errorf("exit %d, stdout %q, stderr %q, want %q", code, out, errOut, c.says)
			}
			assertUnchanged(t, root, before)
		})
	}
}

// The lines no run of the CLI reaches without a signal or a shell that
// vanishes between runs: each names the run that ended the patch's runs.
func TestRunsLineNamesTheRunThatEnded(t *testing.T) {
	cfg := eachConfig{runs: 3, verifyLines: 40}
	ran := &Verify{Ran: true, Status: 1, Seconds: 1, Run: 1, Runs: 3}
	for _, c := range []struct {
		name string
		last *Verify
		want string
	}{
		{"interrupted before it ran", &Verify{Signal: syscall.SIGINT, Run: 2, Runs: 3}, "interrupted by SIGINT before the command ran on run 2 of 3\n"},
		{"interrupted as it ran", &Verify{Ran: true, Signal: syscall.SIGTERM, Seconds: 2, Run: 2, Runs: 3}, "interrupted by SIGTERM, the command was ended on run 2 of 3 (2.0s)\n"},
		{"could not start", &Verify{Run: 3, Runs: 3}, "the command could not start on run 3 of 3\n"},
		{"timed out", &Verify{Ran: true, TimedOut: time.Second, Status: exitTimedOut, Run: 2, Runs: 3}, "the command timed out after 1s on run 2 of 3\n"},
	} {
		t.Run(c.name, func(t *testing.T) {
			ep := &eachPatch{name: "p.hunk", runs: []*Verify{ran, c.last}, v: c.last}
			var b bytes.Buffer
			writeEachLine(cfg, &b, 6, ep)
			if got, _, _ := strings.Cut(b.String(), "\n"); got+"\n" != "tried p.hunk  "+c.want {
				t.Errorf("line %q, want %q", got, "tried p.hunk  "+c.want)
			}
		})
	}
}

func TestEachVerdictUnderRuns(t *testing.T) {
	for _, c := range []struct {
		tried, zeros, timeouts, notBuilt, unmatched, partial, runs int
		want                                                       string
	}{
		{3, 0, 0, 0, 0, 0, 2, "every command exited nonzero in each of 2 runs"},
		{3, 0, 0, 0, 1, 0, 2, "every command exited nonzero in each of 2 runs, 1 with no line matched"},
		{3, 1, 0, 0, 0, 1, 2, "1 exited nonzero in each of 2 runs, 1 exited nonzero in only some runs, 1 exited 0 in each of 2 runs"},
		{2, 0, 0, 0, 0, 2, 3, "2 exited nonzero in only some runs"},
		{4, 0, 1, 1, 0, 1, 2, "1 exited nonzero in each of 2 runs, 1 exited nonzero in only some runs, 1 timed out, 1 did not build"},
		{2, 1, 0, 0, 0, 0, 1, "1 exited nonzero, 1 exited 0"},
	} {
		if got := eachVerdict(c.tried, c.zeros, c.timeouts, c.notBuilt, c.unmatched, c.partial, c.runs, -1); got != c.want {
			t.Errorf("eachVerdict%v = %q, want %q", c, got, c.want)
		}
	}
}

// The issue's run as the text gives it.
func TestRunsGolden(t *testing.T) {
	_, out, errOut := runsCLI(t, runsSet, "--try", cachedCmd, "--runs", "2")
	golden(t, "cli-each-runs", errOut+out)
}

// Every run of the command on the tree as it is goes through baseRuns, which
// repeats it --runs times, but --measure's base entry, where --runs is
// refused: a new check that ran the command once would score under --runs as
// though every run had passed it. So does --try-first's (#233), whose other
// call is the one with a patch on disk, repeated by runFirst itself.
func TestTheTreeIsRunThroughBaseRuns(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "each.go", nil, 0)
	must(t, err)
	runs, err := parser.ParseFile(fset, "runs.go", nil, 0)
	must(t, err)
	first, err := parser.ParseFile(fset, "eachfirst.go", nil, 0)
	must(t, err)
	calls := map[string]int{}
	for _, f := range []*ast.File{file, runs, first} {
		for _, d := range f.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if !ok {
				continue
			}
			ast.Inspect(fn, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok || len(call.Args) == 0 {
					return true
				}
				if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "runOnTheTree" {
					if sel, ok := call.Args[0].(*ast.SelectorExpr); !ok || sel.Sel.Name != "build" {
						calls[fn.Name.Name]++
					}
				}
				return true
			})
		}
	}
	if want := map[string]int{"baseRuns": 1, "tryBase": 1, "runFirst": 1}; fmt.Sprint(calls) != fmt.Sprint(want) {
		t.Errorf("runOnTheTree of anything but --build is called from %v, want %v", calls, want)
	}
}

// FuzzRunsLine renders a patch's line from any runs, and holds it to what it
// says: every status in order, "caught by k of N" exactly where some runs and
// not all passed, and a verdict that agrees.
func FuzzRunsLine(f *testing.F) {
	for _, s := range []string{"\x01\x01", "\x01\x00", "\x00\x00", "\x00\x01\x02", "\x07", ""} {
		f.Add([]byte(s), false)
		f.Add([]byte(s), true)
	}
	f.Fuzz(func(t *testing.T, statuses []byte, counted bool) {
		if len(statuses) == 0 || len(statuses) > 50 {
			return
		}
		var runs []*Verify
		for i, s := range statuses {
			v := &Verify{Ran: true, Status: int(s), Seconds: 0.25, Run: i + 1, Runs: len(statuses)}
			if counted {
				m := int(s) % 3
				v.Matched = &m
			}
			runs = append(runs, v)
		}
		if len(runs) == 1 {
			runs[0].Run, runs[0].Runs = 0, 0
		}
		ep := &eachPatch{name: "p", runs: runs, v: runs[len(runs)-1]}
		var b bytes.Buffer
		writeEachLine(eachConfig{runs: len(runs), verifyLines: 40}, &b, 1, ep)
		line, _, _ := strings.Cut(b.String(), "\n")
		strs := make([]string, len(statuses))
		for i, s := range statuses {
			strs[i] = fmt.Sprint(int(s))
		}
		if want := "tried p  the command exited " + andList(strs) + " ("; !strings.HasPrefix(line, want) {
			t.Fatalf("line %q, want it to begin %q", line, want)
		}
		passes := bytes.Count(statuses, []byte{0})
		caughtBy := fmt.Sprintf("; caught by %d of %d runs", len(statuses)-passes, len(statuses))
		if partial := passes > 0 && passes < len(statuses); partial != strings.HasSuffix(line, caughtBy) {
			t.Fatalf("line %q, partial %v", line, partial)
		}
		decides := ep.v
		if i := bytes.IndexByte(statuses, 0); i >= 0 {
			decides = runs[i]
		}
		if ep.passes() != passes || ep.decider() != decides {
			t.Fatalf("passes %d, want %d; decider %+v, want %+v", ep.passes(), passes, ep.decider(), decides)
		}
	})
}
