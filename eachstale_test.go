package main

// --skip-stale (#229): a patch of a set that would not apply is listed and
// left out of a --try --each run, and the exit says not every patch was tried.

import (
	"encoding/json"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// staleSet is five patches over staleFixture's tree: caught and missed apply,
// gone and moved are stale, one for its text and one for its file, and last
// applies too.
const staleSet = "@@ patch caught\n@@ file a.txt\n@@ old\nalpha\n@@ new\nX\n" +
	"@@ patch gone\n@@ file a.txt\n@@ old\nno such text here\n@@ new\nX\n" +
	"@@ patch missed\n@@ file c.txt\n@@ old\ngamma\n@@ new\nX\n" +
	"@@ patch moved\n@@ file old/name.txt\n@@ old\nalpha\n@@ new\nX\n" +
	"@@ patch last\n@@ file b.txt\n@@ old\nbeta\n@@ new\nX\n"

// catchesAB passes on the tree as it is and catches a break in a.txt or b.txt.
const catchesAB = "grep -q alpha a.txt && grep -q beta b.txt"

func staleFixture(t *testing.T, set string) (root, file, mark string) {
	t.Helper()
	root = cliTree(t, map[string]string{"a.txt": "alpha\n", "b.txt": "beta\n", "c.txt": "gamma\n"})
	return root, writePatch(t, t.TempDir(), "set.hunk", set), pidFile(t, "ran")
}

func TestSkipStale(t *testing.T) {
	for _, c := range []struct {
		name  string
		args  []string
		named []string // the patches of staleSet given, all where nil
		runs  int      // how often the command ran
		code  int
		end   string // the summary, its time cut off
		out   bool   // the summary is on stdout
	}{
		{
			name: "the rest are tried", runs: 5, code: exitVerifyFailed,
			end: "tried 3 patches and put back every file; 2 exited nonzero, 1 exited 0, 2 stale and not tried",
		},
		{
			// 0 is "every break was caught", which nobody has shown of two.
			name: "every one tried is caught, and it is still 3", named: []string{"caught", "gone", "moved", "last"}, runs: 4, code: exitVerifyFailed,
			end: "tried 2 patches and put back every file; every command exited nonzero, 2 stale and not tried",
		},
		{
			name: "none is stale, and the run is as without it", named: []string{"caught", "last"}, runs: 4, code: exitOK,
			end: "tried 2 patches and put back every file; every command exited nonzero", out: true,
		},
		{
			name: "under --measure", args: []string{"--measure", "--rounds", "2"}, named: []string{"gone", "last"}, runs: 4, code: exitVerifyFailed,
			end: "tried base and 1 patch in 2 rounds and put back every file; 2 exited 0, 2 exited nonzero, 1 stale and not tried",
		},
		{
			name: "in copies, no more of them than patches to try", args: []string{"--isolated", "--jobs", "4"}, named: []string{"gone", "caught", "last"}, runs: 6, code: exitVerifyFailed,
			end: "tried 2 patches in 2 copies of the tree; every command exited nonzero, 1 stale and not tried",
		},
		{
			name: "a dry run counts them", args: []string{"--dry-run"}, runs: 0, code: exitVerifyFailed, out: true,
			end: "3 patches would apply, 3 hunks, +3 -3, 2 stale and not tried (dry run: nothing written, command not run)",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, set, mark := staleFixture(t, staleSet)
			before := snapshot(t, root)
			args := append(append([]string{"--skip-stale"}, c.args...), "--try", counted(mark, catchesAB), "--each")
			names := []string{set}
			if c.named != nil {
				names = nil
				for _, n := range c.named {
					names = append(names, set+":"+n)
				}
			}
			code, out, errOut := runCLI(t, root, append(args, names...), "")
			if code != c.code {
				t.Fatalf("exit %d, want %d:\n%s%s", code, c.code, out, errOut)
			}
			summary := errOut
			if c.out {
				summary = out
			}
			if !strings.Contains(summary, "\n"+c.end) && !strings.HasPrefix(summary, c.end) {
				t.Errorf("no summary\n%s\nin\n%s", c.end, summary)
			}
			if n := markerLines(t, mark); n != c.runs {
				t.Errorf("the command ran %d times, want %d", n, c.runs)
			}
			assertUnchanged(t, root, before)
			// Each stale one has its line and its reason, before any try; a
			// patch that applies has none.
			tried := strings.Index(errOut, "\ntried ")
			for name, why := range map[string]string{"gone": "no anchor found", "moved": "no such file", "caught": "", "missed": "", "last": ""} {
				given := c.named == nil || slices.Contains(c.named, name)
				at := strings.Index(errOut, "stale set.hunk:"+name+" ")
				if (at >= 0) != (given && why != "") {
					t.Errorf("a stale line for %s: %v\n%s", name, at >= 0, errOut)
				}
				if at >= 0 && (!strings.Contains(errOut[at:], why) || tried >= 0 && tried < at) {
					t.Errorf("%s has no %q, or not before the first try:\n%s", name, why, errOut)
				}
			}
		})
	}

	t.Run("a stop names what is left, and the stale ones apart", func(t *testing.T) {
		root, set, mark := staleFixture(t, staleSet)
		// The command that tries caught takes away what last matches.
		code, _, errOut := runCLI(t, root, []string{
			"--skip-stale", "--verify-may-format", "--try", `echo x >> '` + mark + `'; [ "${HUNK_PATCH##*:}" = missed ] && echo BETA > b.txt; ` + catchesAB,
			"--each", set,
		}, "")
		if code != exitNoMatch || !strings.Contains(errOut, "set.hunk:last no longer applies") ||
			!strings.Contains(errOut, "tried 2 of 3 patches; stopped at set.hunk:last, 2 stale and not tried\n") {
			t.Errorf("exit %d:\n%s", code, errOut)
		}
	})

	t.Run("--quiet still says which were left out", func(t *testing.T) {
		root, set, _ := staleFixture(t, staleSet)
		_, _, errOut := runCLI(t, root, []string{"--quiet", "--skip-stale", "--try", catchesAB, "--each", set + ":gone", set + ":last"}, "")
		if !strings.Contains(errOut, "stale set.hunk:gone") || !strings.Contains(errOut, "1 stale and not tried") || strings.Contains(errOut, "tried set.hunk:last") {
			t.Errorf("stderr\n%s", errOut)
		}
	})
}

// What is not staleness still refuses the run, --skip-stale or not, and so
// does a run with nothing left to try: nothing run, nothing written.
func TestSkipStaleRefusals(t *testing.T) {
	stale := "@@ patch gone\n@@ file a.txt\n@@ old\nno such text here\n@@ new\nX\n"
	good := "@@ patch good\n@@ file a.txt\n@@ old\nalpha\n@@ new\nX\n"
	for _, c := range []struct {
		name, set string
		args      []string
		code      int
		says      string
	}{
		{"every patch is stale", stale, []string{"--skip-stale"}, exitNoMatch, "hunk: 1 patch would not apply; nothing was tried\n"},
		{"without the flag", stale + good, nil, exitNoMatch, "hunk: 1 of 2 patches would not apply; nothing was tried\n"},
		{"a patch that does not parse", stale + good + "@@ patch bad\n@@ file a.txt\n@@ old\nalpha\n", []string{"--skip-stale"}, exitUsage, "hunk: 1 of 3 patches could not be read; nothing was tried\n"},
		{
			"a path out of the root", stale + good + "@@ patch out\n@@ file ../a.txt\n@@ old\nalpha\n@@ new\nX\n",
			[]string{"--skip-stale"},
			exitNoMatch, "hunk: 2 of 3 patches would not apply; nothing was tried\n",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, set, mark := staleFixture(t, c.set)
			before := snapshot(t, root)
			code, out, errOut := runCLI(t, root, append(append([]string{}, c.args...), "--try", counted(mark, catchesAB), "--each", set), "")
			if code != c.code || out != "" || !strings.HasPrefix(errOut, c.says) {
				t.Errorf("exit %d, stdout %q, stderr\n%s\nwant %d and\n%s", code, out, errOut, c.code, c.says)
			}
			if strings.Contains("\n"+errOut, "\nstale ") {
				t.Errorf("a refused run calls a patch stale:\n%s", errOut)
			}
			if n := markerLines(t, mark); n != 0 {
				t.Errorf("the command ran %d times", n)
			}
			assertUnchanged(t, root, before)
		})
	}

	t.Run("without --each", func(t *testing.T) {
		code, out, errOut := runCLI(t, cliTree(t, nil), []string{"--skip-stale", "--try", "true"}, good)
		if want := "hunk: --skip-stale leaves the patches that would not apply out of a --try CMD --each run, and does nothing without --each\n"; code != exitUsage || out != "" || !strings.HasPrefix(errOut, want) {
			t.Errorf("exit %d, stdout %q, stderr %q", code, out, errOut)
		}
	})
}

// In --json a stale patch is in its place with "stale": true and has not run,
// and why is in failures under its name; under --measure, whose entries are
// runs, it is before them all, once.
func TestSkipStaleJSON(t *testing.T) {
	type report struct {
		OK       bool `json:"ok"`
		Exit     int  `json:"exit"`
		Failures []struct {
			Patch string `json:"patch"`
		} `json:"failures"`
		Each struct {
			Patches []struct {
				Patch string `json:"patch"`
				Stale bool   `json:"stale"`
				Ran   bool   `json:"ran"`
				Hunks int    `json:"hunks"`
			} `json:"patches"`
		} `json:"each"`
	}
	for _, c := range []struct {
		name string
		args []string
		want string
	}{
		{"a run", nil, "caught:ran gone:stale missed:ran moved:stale last:ran"},
		{"a dry run", []string{"--dry-run"}, "caught:1 gone:stale missed:1 moved:stale last:1"},
		{"--measure", []string{"--measure", "--rounds", "2"}, "gone:stale moved:stale base:ran caught:ran missed:ran last:ran base:ran caught:ran missed:ran last:ran"},
		{"a dry run of --measure", []string{"--measure", "--dry-run"}, "caught:1 gone:stale missed:1 moved:stale last:1"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, set, _ := staleFixture(t, staleSet)
			code, out, errOut := runCLI(t, root, append(append([]string{"--json", "--skip-stale"}, c.args...), "--try", catchesAB, "--each", set), "")
			var r report
			must(t, json.Unmarshal([]byte(out), &r))
			dry := slices.Contains(c.args, "--dry-run")
			if code != exitVerifyFailed || r.Exit != code || r.OK || dry != (errOut == "") {
				t.Errorf("exit %d, %+v, stderr %q", code, r, errOut)
			}
			// The lines a run streams to stderr have the stale ones too.
			if n := strings.Count("\n"+errOut, "\nstale set.hunk:"); !dry && n != 2 {
				t.Errorf("%d stale lines, want 2:\n%s", n, errOut)
			}
			var got, why []string
			for _, p := range r.Each.Patches {
				how := "0"
				switch {
				case p.Stale && p.Ran:
					how = "stale and ran"
				case p.Stale:
					how = "stale"
				case p.Ran:
					how = "ran"
				case p.Hunks == 1:
					how = "1"
				}
				got = append(got, p.Patch[strings.LastIndex(p.Patch, ":")+1:]+":"+how)
			}
			if s := strings.Join(got, " "); s != c.want {
				t.Errorf("patches\n%s\nwant\n%s", s, c.want)
			}
			for _, f := range r.Failures {
				why = append(why, f.Patch)
			}
			if want := []string{set + ":gone", set + ":moved"}; !slices.Equal(why, want) {
				t.Errorf("failures of %q, want %q", why, want)
			}
		})
	}
}

func TestSkipStaleGoldens(t *testing.T) {
	set := staleSet[:strings.Index(staleSet, "@@ patch moved")]
	for name, args := range map[string][]string{"cli-each-skip-stale": nil, "cli-each-skip-stale-dry-run": {"--dry-run"}, "cli-each-skip-stale-json": {"--json", "--dry-run"}} {
		t.Run(name, func(t *testing.T) {
			root, file, _ := staleFixture(t, set)
			_, out, errOut := runCLI(t, root, append(append([]string{"--skip-stale"}, args...), "--try", catchesAB, "--count", "x", "--each", file), "")
			dir := filepath.Dir(file) + string(filepath.Separator)
			got := strings.Replace(errOut+out, "patches in "+dir, "patches in $DIR/", 1)
			golden(t, name, reTenths.ReplaceAllString(stripDirs(got, file), "(0.0s)"))
		})
	}
}
