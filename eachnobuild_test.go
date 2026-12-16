package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// noBuildBlock is how a run's stderr ends once it caught a patch without
// --build or --count (t163): a blank line, then the warning.
const noBuildBlock = "\nwarning: " + noBuildWarning + "\n"

// missesGamma is a suite for eachFixture that the third patch gets past: it
// fails under the alpha and beta patches and passes under gamma's.
const missesGamma = "grep -q alpha a.txt && grep -q beta b.txt"

// TestBuildUnchecked is the rule (t163): a run warns that a catch may be a
// compile error when it caught a patch with nothing to say the patch
// compiled. --build says so, --count's summary counts a catch with no line
// matched already, and under --measure nothing is a catch.
func TestBuildUnchecked(t *testing.T) {
	caught := eachOutcome{tried: 2, zeros: 1}
	for _, c := range []struct {
		name string
		cfg  eachConfig
		o    eachOutcome
		want bool
	}{
		{"a catch with nothing built", eachConfig{}, caught, true},
		{"every patch caught", eachConfig{}, eachOutcome{tried: 3}, true},
		{"nothing tried", eachConfig{}, eachOutcome{}, false},
		{"every patch passed", eachConfig{}, eachOutcome{tried: 2, zeros: 2}, false},
		{"a timeout is no catch", eachConfig{}, eachOutcome{tried: 1, timeouts: 1}, false},
		{"a patch some runs passed is no catch", eachConfig{}, eachOutcome{tried: 1, partial: 1}, false},
		{"--build", eachConfig{build: "go vet ./..."}, caught, false},
		{"--count", eachConfig{count: regexp.MustCompile("FAIL")}, caught, false},
		{"--measure", eachConfig{measure: true}, caught, false},
	} {
		if got := c.cfg.buildUnchecked(c.o); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}

// TestEachWarnsWhenNothingWasBuilt (t163): a break that does not compile
// makes the command exit nonzero as a failing test does, so a run without
// --build scores it as caught. A run that caught something with nothing to
// say it compiled ends with a warning on stderr after the summary, the exit
// as it was: the warning is advice, not a verdict.
func TestEachWarnsWhenNothingWasBuilt(t *testing.T) {
	for _, c := range []struct {
		name  string
		args  []string
		exit  int
		warns bool
	}{
		{"every patch caught: exit 0, the summary on stdout, the warning on stderr", []string{"--try", catchesAll}, exitOK, true},
		{"a patch got past: exit 3, the warning after the summary", []string{"--try", missesGamma}, exitVerifyFailed, true},
		{"in a copy of the tree", []string{"--isolated", "--try", catchesAll}, exitOK, true},
		{"under --runs", []string{"--runs", "2", "--try", catchesAll}, exitOK, true},
		{"--quiet keeps it out of a clean run, as it does the summary", []string{"--quiet", "--try", catchesAll}, exitOK, false},
		{"--quiet prints it where it prints the summary", []string{"--quiet", "--try", missesGamma}, exitVerifyFailed, true},
		{"--build says each patch compiled", []string{"--build", "true", "--try", catchesAll}, exitOK, false},
		{"--count counts a catch with no line matched itself", []string{"--count", "FAIL", "--try", catchesAll}, exitOK, false},
		{"--measure scores no catch", []string{"--measure", "--try", catchesAll}, exitOK, false},
		{"nothing caught", []string{"--try", "true"}, exitVerifyFailed, false},
		{"a dry run tries nothing", []string{"--dry-run", "--try", catchesAll}, exitOK, false},
		{"a run refused with no patch applied tries nothing", []string{"--try", "false"}, exitUsage, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			scratchTemp(t)
			root, patches := eachFixture(t)
			code, out, errOut := runCLI(t, root, append(append(c.args, "--each"), patches...), "")
			if code != c.exit {
				t.Fatalf("exit %d, want %d\n%s%s", code, c.exit, errOut, out)
			}
			if !c.warns {
				if strings.Contains(errOut+out, "without --build") {
					t.Errorf("warns:\n%s%s", errOut, out)
				}
				return
			}
			if n := strings.Count(errOut+out, noBuildWarning); n != 1 {
				t.Errorf("the warning is there %d times, want once:\n%s%s", n, errOut, out)
			}
			before, ok := strings.CutSuffix(errOut, noBuildBlock)
			if !ok {
				t.Fatalf("stderr does not end in a blank line and the warning:\n%s", errOut)
			}
			summary := out
			if code != exitOK {
				// The summary is stderr's at any exit but 0, and the warning
				// is under it.
				summary = before[strings.LastIndex(strings.TrimSuffix(before, "\n"), "\n")+1:]
			}
			if !strings.HasPrefix(summary, "tried 3 patches ") || strings.Count(summary, "\n") != 1 {
				t.Errorf("the summary is %q, want one line, tried 3 patches\n%s%s", summary, errOut, out)
			}
		})
	}
}

// TestEachWarnsWhenNothingWasBuiltInJSON: --json carries the warning among
// the warnings, kind no_build, about the run and not a line of a patch, so
// patch_line is 0 and path and text are empty; and nothing of it on stderr.
func TestEachWarnsWhenNothingWasBuiltInJSON(t *testing.T) {
	for _, c := range []struct {
		name  string
		args  []string
		warns bool
	}{
		{"without --build", nil, true},
		{"with --build", []string{"--build", "true"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, patches := eachFixture(t)
			args := append(append([]string{"--json", "--try", catchesAll}, c.args...), "--each")
			code, out, errOut := runCLI(t, root, append(args, patches...), "")
			if code != exitOK {
				t.Fatalf("exit %d\n%s%s", code, errOut, out)
			}
			var r struct {
				Warnings []map[string]any `json:"warnings"`
			}
			must(t, json.Unmarshal([]byte(out), &r))
			if strings.Contains(errOut, "without --build") {
				t.Errorf("the text's warning is on stderr beside the object:\n%s", errOut)
			}
			if !c.warns {
				if len(r.Warnings) != 0 {
					t.Errorf("warnings: %v", r.Warnings)
				}
				return
			}
			want := map[string]any{"kind": "no_build", "patch_line": 0.0, "path": "", "text": "", "message": noBuildWarning}
			if len(r.Warnings) != 1 || !reflect.DeepEqual(r.Warnings[0], want) {
				t.Errorf("warnings: %v\nwant one, %v", r.Warnings, want)
			}
		})
	}
}

// TestNoBuildWarningNamesRealFlags: the remedies the warning gives are flags
// hunk has, as its --help lists them, so a renamed flag cannot leave the
// warning naming one that is gone.
func TestNoBuildWarningNamesRealFlags(t *testing.T) {
	help, err := os.ReadFile(filepath.Join("testdata", "cli-help.txt"))
	must(t, err)
	flags := regexp.MustCompile(`--[a-z][a-z-]*`).FindAllString(noBuildWarning, -1)
	if len(flags) != 3 {
		t.Fatalf("the warning names %q, want --build twice and --count", flags)
	}
	for _, f := range flags {
		if !regexp.MustCompile(`(?m)^ +` + regexp.QuoteMeta(f) + ` `).Match(help) {
			t.Errorf("the warning names %s, which --help does not list", f)
		}
	}
}

// TestEachNoBuildGolden is what a terminal shows: the lines on stderr, the
// summary on stdout, then the warning on stderr.
func TestEachNoBuildGolden(t *testing.T) {
	root, patches := eachFixture(t)
	var both bytes.Buffer
	args := append([]string{"--root", root, "--try", catchesAll, "--each"}, patches...)
	if code := cli(args, strings.NewReader(""), &both, &both); code != exitOK {
		t.Fatalf("exit %d: %s", code, both.String())
	}
	golden(t, "cli-each-no-build", reTenths.ReplaceAllString(strings.ReplaceAll(both.String(), filepath.Dir(patches[0])+string(filepath.Separator), "$DIR/"), "(0.0s)"))
}
