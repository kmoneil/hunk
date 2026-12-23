package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// The classifier is the artifact of this measurement, not the numbers: every
// boundary here moves a published figure, so each one is a case.
func TestIsHeredocEdit(t *testing.T) {
	for _, c := range []struct {
		name string
		cmd  string
		want bool
	}{
		{"§1's verbatim example", "python3 - <<'PY'\nimport pathlib\np = pathlib.Path(\"docs/x.md\")\np.write_text(t)\nPY", true},
		{"no dash", "python3 <<'PY'\nopen('a','w').write(s)\nPY", true},
		{"python2 spelling", "python <<EOF\nopen('a','w').write(s)\nEOF", true},
		{"unquoted delimiter", "python3 - <<PY\nopen('a','w').write(s)\nPY", true},
		{"a heredoc that only reads", "python3 - <<'PY'\nprint(open('a').read())\nPY", false},
		{"not python", "cat <<'EOF' > a\nx\nEOF", false},
		{"a shell heredoc mentioning python", "cat <<'EOF'\npython3 write_text\nEOF", false},
		{"an inline python -c", "python3 -c \"open('a','w').write(s)\"", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := IsHeredocEdit(c.cmd); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestHasUniquenessGuard(t *testing.T) {
	for _, c := range []struct {
		name string
		cmd  string
		want bool
	}{
		{"assert old in t", "assert old in t", true},
		{"a bare assert", "assert s != s2", true},
		{"if not in, raising", "if old not in t: raise SystemExit(1)", true},
		{"if in, positive", "if old in t:\n    t = t.replace(old, new)", true},
		{"a count check", "assert t.count(old) == 1", true},
		{"a raise", "raise ValueError('missing')", true},
		{"nothing at all", "t = t.replace(old, new)", false},
		{"a count limit is not a guard", "t = t.replace(old, new, 1)", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := HasUniquenessGuard(c.cmd); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// A count limit takes the first match without checking there is only one,
// which is the silent wrong-occurrence edit §1.2 calls the most expensive
// failure in the corpus. It is counted, and counted separately.
func TestLimitsToFirstMatch(t *testing.T) {
	for cmd, want := range map[string]bool{
		"t.replace(old, new, 1)":   true,
		"t.replace(old, new,1)":    true,
		"re.sub(p, r, s, count=1)": true,
		"t.replace(old, new)":      false,
		"t.replace(old, new, 3)":   false,
		"assert old in t":          false,
	} {
		if got := LimitsToFirstMatch(cmd); got != want {
			t.Errorf("LimitsToFirstMatch(%q) = %v, want %v", cmd, got, want)
		}
	}
}

// §1: 66% bundled a verify command, which is the figure --help quotes for why
// --verify exists and is optional. Only what runs after the heredoc counts.
func TestBundlesVerify(t *testing.T) {
	edit := "python3 - <<'PY'\nopen('a','w').write(s)\nPY\n"
	for _, c := range []struct {
		name string
		cmd  string
		want bool
	}{
		{"§1's verbatim example", edit + "make fmt && go test ./internal/...", true},
		{"a plain go test", edit + "go test ./...", true},
		{"pytest", edit + "pytest -q", true},
		{"npm test", edit + "npm test", true},
		{"nothing after", edit, false},
		{"a mention inside the payload only", "python3 - <<'PY'\ns='go test'\nopen('a','w').write(s)\nPY", false},
		{"an unrelated command after", edit + "ls -la", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := BundlesVerify(c.cmd); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

func TestHandRollsBackup(t *testing.T) {
	for cmd, want := range map[string]bool{
		"cp $S/invariants.md.bak docs/invariants.md": true,
		"cp a.go /tmp/a.go":                          true,
		"cp a.go a.go.orig":                          true,
		"cp a.go b.go":                               false,
		"rm -f a.go":                                 false,
	} {
		if got := HandRollsBackup(cmd); got != want {
			t.Errorf("HandRollsBackup(%q) = %v, want %v", cmd, got, want)
		}
	}
}

func TestCountReplaces(t *testing.T) {
	for cmd, want := range map[string]int{
		"":                               0,
		"t.replace(a,b)":                 1,
		"t.replace(a,b)\nt.replace(c,d)": 2,
		"re.sub(a,b,c)":                  1,
		"t.replace (a,b)":                1,
	} {
		if got := CountReplaces(cmd); got != want {
			t.Errorf("CountReplaces(%q) = %d, want %d", cmd, got, want)
		}
	}
}

// The dominant shape in the corpus assigns the path to a variable first. The
// first draft of Paths only saw the literal-in-a-call form and missed 69% of
// the calls, which put file touches at a third of §1's figure.
func TestPaths(t *testing.T) {
	for _, c := range []struct {
		name string
		cmd  string
		want []string
	}{
		{"a literal in Path()", `p = pathlib.Path("docs/invariants.md")`, []string{"docs/invariants.md"}},
		{"a literal in open()", `open('internal/a.go').read()`, []string{"internal/a.go"}},
		{"the variable form", "p='internal/lexer/lexer_test.go'\ns=open(p).read()", []string{"internal/lexer/lexer_test.go"}},
		{"both, deduplicated", "p='a.go'\nopen('a.go','w').write(s)", []string{"a.go"}},
		{"two files", "p='a.go'\nq='b/c.go'", []string{"a.go", "b/c.go"}},
		{"a non-path assignment is not a path", "s='hello world'\nmode='w'", nil},
		{"a bare word is not a path", "x='PY'", nil},
		{"a directory is a path", "d='internal/cli/'", []string{"internal/cli/"}},
		{"order is first appearance", "p='b.go'\nq='a.go'", []string{"b.go", "a.go"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := Paths(c.cmd); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// A failed attempt is read off the tool result, not guessed at. It is what
// §12's calls-per-successful-edit counts.
func TestFailed(t *testing.T) {
	for out, want := range map[string]bool{
		"Traceback (most recent call last):\n  ...\nAssertionError": true,
		"AssertionError":               true,
		"FileNotFoundError: [Errno 2]": true,
		"ok  github.com/x  0.1s":       false,
		"":                             false,
	} {
		if got := Failed(out); got != want {
			t.Errorf("Failed(%q) = %v, want %v", out, got, want)
		}
	}
}

// A synthetic corpus, so the walker's arithmetic is checked against numbers
// that can be counted by hand.
// record is one transcript line as Claude Code writes it: a tool_use in an
// assistant record, a tool_result in a user record. Until 2026-10-15 the
// fixtures had no record type at all, which no real transcript lacks, and the
// walk could not have been taught to read by type without them saying so.
func record(blocks ...map[string]any) map[string]any {
	typ := "assistant"
	for _, b := range blocks {
		if b["type"] == "tool_result" {
			typ = "user"
		}
	}
	return map[string]any{"type": typ, "message": map[string]any{"content": blocks}}
}

func fixtureCorpus(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "-workspace-demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	line := func(blocks ...map[string]any) string {
		b, err := json.Marshal(record(blocks...))
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	use := func(id, name, cmd string) map[string]any {
		return map[string]any{
			"type": "tool_use", "id": id, "name": name,
			"input": map[string]any{"command": cmd},
		}
	}
	res := func(id, out string) map[string]any {
		return map[string]any{"type": "tool_result", "tool_use_id": id, "content": out}
	}

	edit := func(path, body string) string {
		return "python3 - <<'PY'\np='" + path + "'\ns=open(p).read()\n" + body + "\nopen(p,'w').write(s)\nPY"
	}
	var sb strings.Builder
	// 1: a guarded edit that succeeds, bundling a verify.
	sb.WriteString(line(use("t1", "Bash", edit("a.go", "assert 'x' in s\ns=s.replace('x','y')")+"\ngo test ./...")))
	sb.WriteString(line(res("t1", "ok")))
	// 2: an unguarded edit that fails, then a read, then a success. Three calls
	// for one edit, which is what §12 counts.
	sb.WriteString(line(use("t2", "Bash", edit("b.go", "s=s.replace('p','q')"))))
	sb.WriteString(line(res("t2", "Traceback (most recent call last):\nAssertionError")))
	sb.WriteString(line(use("t3", "Read", "")))
	sb.WriteString(line(res("t3", "contents")))
	sb.WriteString(line(use("t4", "Bash", edit("b.go", "assert 'p' in s\ns=s.replace('p','q')"))))
	sb.WriteString(line(res("t4", "ok")))
	// 3: a count limit and a hand-rolled backup, two files in one call.
	sb.WriteString(line(use("t5", "Bash",
		"cp c.go c.go.bak\npython3 - <<'PY'\np='c.go'\nq='d.go'\ns=open(p).read()\ns=s.replace('m','n',1)\nopen(p,'w').write(s)\nopen(q,'w').write(s)\nPY")))
	sb.WriteString(line(res("t5", "ok")))
	// 4: not an edit at all.
	sb.WriteString(line(use("t6", "Bash", "ls -la")))
	sb.WriteString(line(res("t6", "a.go")))
	sb.WriteString(line(use("t7", "Edit", "")))
	sb.WriteString(line(res("t7", "ok")))

	if err := os.WriteFile(filepath.Join(dir, "s.jsonl"), []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// The rule that decides the denominator of every rate in §12. The mention
// cases are not hypothetical: each one is a shape that has already been
// miscounted, here or in the eval grader.
func TestIsHunkCall(t *testing.T) {
	for _, c := range []struct {
		name string
		cmd  string
		want bool
	}{
		{"a bare invocation", "hunk -f p.txt", true},
		{"built in the tree and run from it", "./hunk -f p.txt", true},
		{"from a sibling directory", "cd scripts && ../hunk -f p.txt", true},
		{"an absolute path", "/usr/local/bin/hunk --dry-run -f p.txt", true},
		{"a path that merely ends in the name", "cat /tmp/notes/hunk", false},
		{"with flags", "hunk --verify 'make test' -f p.txt", true},
		{"a heredoc patch", "hunk <<'HUNK'\n@@ file a.go\nHUNK", true},
		{"after a separator", "cd /tmp && hunk -f p.txt", true},
		{"piped into", "cat p.txt | hunk", true},
		{"on its own", "hunk", true},
		{"after a newline", "set -e\nhunk -f p.txt", true},
		{"the workspace path, which the eval grader once counted", "cd /workspace/hunk && ls", false},
		{"a make target", "make hunk", false},
		{"merely spoken of", "echo hunk is a tool", false},
		// The probe written to inspect these very transcripts contained this
		// literal as part of its own matching rule, and counted itself.
		{"the string inside a python payload", "python3 - <<'PY'\nif \"| hunk \" in cmd:\n    pass\nPY", false},
		{"a grep pattern", "grep -rn '| hunk ' .", false},
		{"a quoted mention in an echo", "echo '; hunk -f p.txt'", false},
		{"an unterminated heredoc swallows the rest", "cat <<'EOF'\n; hunk -f p.txt", false},
		// Command position also comes after do, then and else, after
		// assignments, after timeout and its duration, and inside a brace
		// group or a function body. Every one of these was invisible until
		// 2026-09-21, and the field's mutation loops are among them.
		{"in a for loop", "for p in m/*.patch; do hunk -f \"$p\"; done", true},
		{"in a while loop, by path", "while read p; do ./hunk -f $p; done < list", true},
		{"do on its own line", "for p in a b\ndo hunk -f $p\ndone", true},
		{"after then", "if test -f p; then hunk -f p; fi", true},
		{"after else", "if false; then :; else hunk -f p; fi", true},
		{"with an assignment in front", "GODEBUG=gctrace=1 /tmp/hunk -f p.txt", true},
		{"with two", "A=1 B=2 hunk -f p.txt", true},
		{"with an assignment whose quoted value the skeleton drops", "BIN=\"x y\" hunk -f p.txt", true},
		{"inside a substitution, with an assignment", "x=$(GODEBUG=a /tmp/hunk -f p.txt)", true},
		{"behind timeout", "out=$(timeout 600 hunk --verify 'zig build' -f p)", true},
		{"behind timeout, with an assignment for it", "A=1 timeout 60 hunk -f p", true},
		{"in a brace group", "{ hunk -f p.txt; } 2>&1", true},
		{"in a function body", "run() { hunk --verify x -f \"$1\"; }; run a; run b", true},
		// And the rejections that keep the anchor an anchor.
		{"an expansion is not a brace group", "ls ${HOME}/go/bin/hunk", false},
		{"do as an argument", "echo do hunk", false},
		{"a word that ends in do", "echo; todo hunk", false},
		{"a command whose name ends in hunk", "dohunk -f p.txt", false},
		{"the list a for loop walks", "for bin in hunk other; do echo $bin; done", false},
		{"an assignment that is an argument", "make VAR=1 hunk", false},
		{"timeout running something else", "timeout 60 make hunk", false},
		{"a repository argument", "gh release view v0.2.4 --repo kmoneil/hunk", false},
		{"a directory argument", "git -C /workspace/hunk status", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := IsHunkCall(c.cmd); got != c.want {
				t.Errorf("got %v, want %v\nskeleton: %q", got, c.want, commandSkeleton(c.cmd))
			}
		})
	}
}

func TestCommandSkeleton(t *testing.T) {
	for _, c := range []struct {
		name string
		cmd  string
		want string
	}{
		{"nothing to strip", "hunk -f p.txt", "hunk -f p.txt"},
		// The delimiter goes with the quotes, which is why these read oddly.
		// It is the command words that have to survive, and they do.
		{"the line introducing a heredoc survives", "hunk <<'HUNK'\npayload\nHUNK", "hunk <<"},
		{"an unquoted delimiter is a command word and stays", "a <<A\nx\nA", "a <<A"},
		{"a quoted verify keeps its invocation", "hunk --verify 'make test' -f p", "hunk --verify  -f p"},
		{"two heredocs", "a <<'A'\nx\nA\nb <<'B'\ny\nB", "a <<\nb <<"},
		{"an unterminated heredoc takes the rest", "a <<'A'\nx\ny", "a <<"},
		{"an unterminated quote takes the rest", "echo 'x; hunk -f p", "echo "},
		{"a command after a terminated heredoc survives", "a <<'A'\nx\nA\nhunk -f p", "a <<\nhunk -f p"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := commandSkeleton(c.cmd); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// §12 wants an exit-2 rate, an exit-4 rate and a recovery fraction, and the
// transcript records no exit code, so each one is read from hunk's output.
func TestHunkExit(t *testing.T) {
	for _, c := range []struct {
		name   string
		cmd    string
		result string
		want   int
	}{
		{"applied", "hunk -f p", "M a.go +2 -1\n1 file, 1 hunk, +2 -1\n", 0},
		{"applied with a verify", "hunk -f p", "M a.go +2 -1\n1 file, 1 hunk, +2 -1, verify ok (0.7s)\n", 0},
		{"a dry run is still exit 0", "hunk --dry-run -f p", "M a.go +2 -1\n1 file, 1 hunk, +2 -1 (dry run: nothing written)\n", 0},
		{"a parse error", "hunk -f p", "hunk: patch line 17: create a.go is not implemented yet\n", 1},
		{"a usage error", "hunk -f p", "hunk: --eol must be auto or strict, not \"lf\"\n", 1},
		{"an unexpected argument", "hunk x", "hunk: unexpected argument \"x\"; the patch comes from stdin or -f\n", 1},
		{"a hunk did not match", "hunk -f p", "hunk: 1 hunk did not match; nothing was written\n", 2},
		{"several did not match", "hunk -f p", "hunk: 2 of 3 hunks did not match, 1 skipped; nothing was written\n", 2},
		{"verify failed and rolled back", "hunk -f p", "hunk: applied 4 hunks, verify failed, rolled back 3 files\n", 3},
		{"rollback incomplete", "hunk -f p", "hunk: applied 2 hunks, verify failed, rolled back 1 file, 1 file left alone\n", 4},
		{"changed on disk", "hunk -f p", "hunk: a.go changed on disk between being read and being written; nothing was written\n", 6},
		// --timeout and signals, from 2026-10-06. A signal is 128 plus it, read
		// from its name; one hunk does not catch is not guessed at.
		{"a verify timed out", "hunk -f p", "hunk: applied 1 hunk, verify timed out after 90s, rolled back 1 file\n", 3},
		{
			"a verify timed out and a file was left alone", "hunk -f p",
			"hunk: applied 2 hunks, verify timed out after 90s, rolled back 1 file, 1 file left alone\n", 4,
		},
		{"--timeout without a command", "hunk --timeout 5s -f p", "hunk: --timeout does nothing without --verify or --try\n", 1},
		{"SIGINT during a verify", "hunk -f p", "hunk: applied 1 hunk, interrupted by SIGINT during the verify, rolled back 1 file\n", 130},
		{"SIGHUP during a verify", "hunk -f p", "hunk: applied 1 hunk, interrupted by SIGHUP during the verify, rolled back 1 file\n", 129},
		{
			"SIGTERM before the command ran", "hunk -f p",
			"hunk: interrupted by SIGTERM before the --verify command ran; the batch was put back\n", 143,
		},
		{
			"SIGTERM before the command ran, and a file not put back", "hunk -f p",
			"hunk: interrupted by SIGTERM before the --try command ran; 1 file could not be put back\n", 4,
		},
		{"a signal hunk does not catch", "hunk -f p", "hunk: applied 1 hunk, interrupted by SIGUSR1 during the verify, rolled back 1 file\n", ExitUnclassified},
		{"a --try interrupted, in JSON", "hunk --json --try x -f p", "{\n  \"exit\": 143,\n  \"try\": {\n    \"ran\": true,\n    \"interrupted_by\": \"SIGTERM\"\n  }\n}\n", 143},
		// --try exits with its command's status, which is not hunk's verdict.
		{"--try, and the command passed", "hunk --try 'zig build' -f p", "tried 1 hunk and put back 1 file; the command exited 0 (0.4s)\n", 0},
		{"--try, and the command exited 3", "hunk --try 'zig build' -f p", "hunk: tried 1 hunk and put back 1 file; the command exited 3 (0.4s)\n", 0},
		// Before #73's fix the failed form carried the `hunk: ` prefix, and
		// the field's transcripts keep it, so both spellings stay readable.
		{"--try interrupted, an old transcript", "hunk --try x -f p", "hunk: tried 1 hunk and put back 1 file; interrupted by SIGINT, the command was ended (0.0s)\n", 130},
		{"--try, and a file was left alone", "hunk --try x -f p", "hunk: tried 2 hunks and put back 1 file, 1 file left alone; the command exited 0 (0.1s)\n", 4},
		{"--try, and the command could not start", "hunk --try x -f p", "hunk: could not run the --try command: exec: \"sh\": not found; the batch was put back\n", 5},
		{"a verify whose command could not start", "hunk --verify x -f p", "hunk: could not run the verify command: fork/exec sh: exec format error; the batch was rolled back\n", 5},
		{"no sh, found before writing", "hunk --verify x -f p", "hunk: --verify runs its command with sh, which was not found (exec: \"sh\": executable file not found in $PATH); nothing was written\n", 5},
		{"no sh, under --try", "hunk --try x -f p", "hunk: --try runs its command with sh, which was not found (x); nothing was written\n", 5},
		{"--try --json whose command exited 3", "hunk --json --try x -f p", "{\n  \"ok\": false,\n  \"exit\": 3,\n  \"try\": {\n    \"ran\": true,\n    \"status\": 3\n  }\n}\n", 0},
		{"--try --json with a file left alone", "hunk --json --try x -f p", "{\n  \"exit\": 4,\n  \"try\": {\n    \"ran\": true,\n    \"not_restored\": []\n  }\n}\n", 4},
		{"--try --json whose command could not start", "hunk --json --try x -f p", "{\n  \"exit\": 5,\n  \"error\": \"could not run the --try command\",\n  \"try\": {\n    \"ran\": false\n  }\n}\n", 5},
		// A command that exits 5 with the tree back is still hunk's 0.
		{"--try --json whose command exited 5", "hunk --json --try x -f p", "{\n  \"exit\": 5,\n  \"try\": {\n    \"ran\": true,\n    \"status\": 5\n  }\n}\n", 0},
		// --each (§4.3), from 2026-10-13. Its exit is the run's own, read off
		// the summary line, never a command's status: the per-patch "exited 2"
		// below must not read as a refused patch.
		{
			"--each, every command exited nonzero", "hunk --try x --each a.hunk b.hunk",
			"tried a.hunk  the command exited 1 (0.1s)\ntried b.hunk  the command exited 2 (0.1s)\ntried 2 patches and put back every file; every command exited nonzero (0.2s)\n", 0,
		},
		{
			"--each, a command exited 0", "hunk --try x --each a.hunk b.hunk",
			"tried a.hunk  the command exited 1 (0.1s)\ntried b.hunk  the command exited 0 (0.1s)\ntried 2 patches and put back every file; 1 exited nonzero, 1 exited 0 (0.2s)\n", 3,
		},
		{
			"--each, a command timed out", "hunk --try x --timeout 90s --each a.hunk",
			"tried a.hunk  the command timed out after 90s\ntried 1 patch and put back every file; 1 timed out (90.0s)\n", 3,
		},
		{
			"--each stopped, a file not restored", "hunk --try x --each a.hunk b.hunk",
			"tried a.hunk  the command exited 0 (0.1s); 1 file left alone\nnot tried: b.hunk\ntried 0 of 2 patches; stopped at a.hunk: 1 file was not restored; 1 patch not tried\n", 4,
		},
		// --isolated (#130), from 2026-10-28: the run is in a copy, the
		// summary says so where it would say every file was put back, and a
		// file not restored in the copy is 5, the tree never written.
		{
			"--each --isolated, every command exited nonzero", "hunk --try x --isolated --each a.hunk b.hunk",
			"tried a.hunk  the command exited 1 (0.1s)\ntried b.hunk  the command exited 2 (0.1s)\ntried 2 patches in a copy of the tree; every command exited nonzero (0.2s)\n", 0,
		},
		{
			"--each --isolated, a command exited 0", "hunk --try x --isolated --each a.hunk",
			"tried a.hunk  the command exited 0 (0.1s)\ntried 1 patch in a copy of the tree; 1 exited 0 (0.1s)\n", 3,
		},
		// #207: under --jobs the summary counts the copies, and the verdict
		// after it is read as one copy's is.
		{
			"--each --jobs, every command exited nonzero", "hunk --try x --isolated --jobs 2 --each a.hunk b.hunk",
			"tried a.hunk  the command exited 1 (0.1s)\ntried b.hunk  the command exited 2 (0.1s)\ntried 2 patches in 2 copies of the tree; every command exited nonzero (0.2s)\n", 0,
		},
		{
			"--each --jobs, a command exited 0", "hunk --try x --isolated --jobs 2 --each a.hunk b.hunk",
			"tried a.hunk  the command exited 0 (0.1s)\ntried b.hunk  the command exited 1 (0.1s)\ntried 2 patches in 2 copies of the tree; 1 exited nonzero, 1 exited 0 (0.1s)\n", 3,
		},
		{
			"--each --jobs, the command now fails with no patch applied", "hunk --try x --isolated --jobs 2 --each a.hunk b.hunk",
			"tried a.hunk  the command exited 1 (0.1s)\ntried b.hunk  the command exited 1 (0.1s)\ntried 2 patches in 2 copies of the tree; every command exited nonzero, but the command now fails with no patch applied (0.2s)\n", 3,
		},
		{
			"--each --isolated stopped, a file not restored in the copy", "hunk --try x --isolated --each a.hunk b.hunk",
			"tried a.hunk  the command exited 1 (0.1s); 1 file left alone\nnot tried: b.hunk\ntried 0 of 2 patches; stopped at a.hunk: 1 file was not restored in the copy; 1 patch not tried\n", 5,
		},
		{
			"--each --isolated, the copy could not be made", "hunk --try x --isolated --each a.hunk",
			"hunk: could not copy the tree for --isolated: open x: permission denied; nothing was run, and the tree is untouched\n", 5,
		},
		{"--try --isolated, the command exited 1", "hunk --try x --isolated -f p", "tried 1 hunk in a copy of the tree; the command exited 1 (2.0s)\n", 0},
		{"--try --isolated, interrupted", "hunk --try x --isolated -f p", "tried 1 hunk in a copy of the tree; interrupted by SIGINT, the command was ended (0.4s)\n", 130},
		{"--try --isolated, interrupted while copying", "hunk --try x --isolated -f p", "hunk: interrupted by SIGTERM while copying the tree for --isolated; nothing was run, and the tree is untouched\n", 143},
		{"--try --isolated, the copy could not be made", "hunk --try x --isolated -f p", "hunk: could not copy the tree for --isolated: mkdir /tmp/x: no space left on device; nothing was run, and the tree is untouched\n", 5},
		// From 2026-10-28 (#132) the copy, once made, has a line of its own
		// before anything else: it changes no exit.
		{
			"--try --isolated, after the copy line", "hunk --try x --isolated -f p",
			"copied the tree in 0.0s: 1 file, 4 B, all cloned, in /tmp/hunk-isolated-1\ntried 1 hunk in a copy of the tree; the command exited 1 (2.0s)\n", 0,
		},
		{
			"--try --isolated, interrupted, after the copy line", "hunk --try x --isolated -f p",
			"copied the tree in 0.0s: 1 file, 4 B, in /tmp/hunk-isolated-1\ntried 1 hunk in a copy of the tree; interrupted by SIGINT, the command was ended (0.4s)\n", 130,
		},
		{
			"--each --isolated, a command exited 0, after the copy line", "hunk --try x --isolated --each a.hunk",
			"copied the tree in 9.1s: 34,345 files, 61.2 GB, none cloned, in /tmp/hunk-isolated-1\ntried a.hunk  the command exited 0 (0.1s)\ntried 1 patch in a copy of the tree; 1 exited 0 (0.1s)\n", 3,
		},
		{
			"--each --isolated stopped, after the copy line", "hunk --try x --isolated --each a.hunk b.hunk",
			"copied the tree in 0.0s: 2 files, 8 B, all cloned, in /tmp/hunk-isolated-1\ntried a.hunk  the command exited 1 (0.1s); 1 file left alone\nnot tried: b.hunk\ntried 0 of 2 patches; stopped at a.hunk: 1 file was not restored in the copy; 1 patch not tried\n", 5,
		},
		{
			"--each stopped, the tree changed under the run", "hunk --try x --each a.hunk b.hunk",
			"tried a.hunk  the command exited 1 (0.1s)\nhunk: b.hunk no longer applies; the preflight matched every patch, so the tree has changed since the run began: by the command, or by another writer\n\nhunk 1  a.go  (patch line 2)\n  expected 1 occurrence, found 0\ntried 1 of 2 patches; stopped at b.hunk\n", 2,
		},
		{
			"--each stopped, the command could not start", "hunk --try x --each a.hunk b.hunk",
			"tried a.hunk  the command could not start\nhunk: at a.hunk: could not run the --try command: exec: \"sh\": not found; the batch was put back\nnot tried: b.hunk\ntried 0 of 2 patches; stopped at a.hunk; 1 patch not tried\n", 5,
		},
		{
			"--each stopped, an I/O failure is 5 by the summary", "hunk --try x --each a.hunk b.hunk",
			"tried a.hunk  the command exited 1 (0.1s)\nhunk: at b.hunk: open a.go: permission denied\ntried 1 of 2 patches; stopped at b.hunk\n", 5,
		},
		{
			"--each interrupted", "hunk --try x --each a.hunk b.hunk",
			"tried a.hunk  interrupted by SIGTERM, the command was ended (0.1s)\nnot tried: b.hunk\ntried 0 of 2 patches; interrupted by SIGTERM during a.hunk; 1 patch not tried\n", 143,
		},
		{
			"--each refused: a patch could not be read", "hunk --try x --each a.hunk b.hunk",
			"hunk: 1 of 2 patches could not be read; nothing was tried\n\nb.hunk: patch line 2: \"@@ old\" has no \"@@ new\"\n", 1,
		},
		{
			"--each refused: a patch would not apply", "hunk --try x --each a.hunk b.hunk",
			"hunk: 2 patches would not apply; nothing was tried\n", 2,
		},
		{
			"--each refused: a patch could not be checked", "hunk --try x --each a.hunk b.hunk",
			"hunk: 1 of 2 patches could not be checked; nothing was tried\n\na.hunk: open a.txt: permission denied\n", 5,
		},
		// --measure (#154), from 2026-11-09: no status is a catch, so a
		// summary that says "exited 0" is 0, and only a run that timed out or
		// did not build is 3. A stop counts runs; base's lines are runs too.
		{
			"--measure, every command exited 0", "hunk --try x --measure --each a.hunk b.hunk",
			"tried base    the command exited 0 (0.1s)\ntried a.hunk  the command exited 0 (0.1s)\ntried b.hunk  the command exited 0 (0.1s)\ntried base and 2 patches and put back every file; every command exited 0 (0.3s)\n", 0,
		},
		{
			"--measure --rounds, a command exited nonzero", "hunk --try x --measure --rounds 2 --each a.hunk",
			"tried base    round 1  the command exited 0 (0.1s)\ntried a.hunk  round 1  the command exited 2 (0.1s)\ntried base    round 2  the command exited 0 (0.1s)\ntried a.hunk  round 2  the command exited 2 (0.1s)\ntried base and 1 patch in 2 rounds and put back every file; 2 exited 0, 2 exited nonzero (0.4s)\n", 0,
		},
		{
			"--measure, a run timed out", "hunk --try x --measure --timeout 9s --each a.hunk",
			"tried base    the command exited 0 (0.1s)\ntried a.hunk  the command timed out after 9s\ntried base and 1 patch and put back every file; 1 exited 0, 1 timed out (9.1s)\n", 3,
		},
		{
			"--measure --isolated, base did not build", "hunk --try x --build y --measure --isolated --each a.hunk",
			"tried base    did not build: the build exited 1 (0.1s)\ntried a.hunk  the command exited 0 (0.1s)\ntried base and 1 patch in a copy of the tree; 1 exited 0, 1 did not build (0.2s)\n", 3,
		},
		{
			"--measure stopped, a file not restored", "hunk --try x --measure --rounds 2 --each a.hunk",
			"tried base    round 1  the command exited 0 (0.1s)\ntried a.hunk  round 1  the command exited 0 (0.1s); 1 file left alone\ntried 1 of 4 runs; stopped at a.hunk in round 1: 1 file was not restored; 2 runs not tried\n", 4,
		},
		{
			"--measure interrupted during base", "hunk --try x --measure --each a.hunk",
			"tried base    interrupted by SIGINT, the command was ended (0.1s)\ntried 0 of 2 runs; interrupted by SIGINT during base; 1 run not tried\n", 130,
		},
		{
			"--measure stopped, base's command could not start", "hunk --try x --measure --each a.hunk",
			"tried base    the command could not start\nhunk: at base: could not run the --try command: exec: \"sh\": not found; no patch was applied\ntried 0 of 2 runs; stopped at base; 1 run not tried\n", 5,
		},
		// --inverse-to (#155), from 2026-11-09: the undo's file could not be
		// written, which is I/O with nothing applied; and a batch the flag
		// cannot be honoured with, which is 1.
		{
			"--inverse-to, the file could not be written", "hunk --inverse-to /x/undo.hunk -f p",
			"hunk: could not write the inverse to /x/undo.hunk: open /x/undo.hunk: no such file or directory; nothing was written\n", 5,
		},
		{
			"--inverse-to, the batch names it", "hunk --inverse-to n.txt -f p",
			"hunk: --inverse-to cannot write the patch that undoes this batch: it names n.txt, which the batch writes; name a file outside it; nothing was written\n", 1,
		},
		// --build (§4.3), from 2026-10-15: a patch whose build failed is a
		// line and a count, and the summary's "did not build" is 3; the
		// build's own "exited 1" under it never reads as the run's exit. A
		// build that fails before the first patch refuses the run at 1.
		{
			"--each --build, a patch did not build", "hunk --try x --build y --each a.hunk b.hunk",
			"tried a.hunk  the command exited 1 (0.1s)\ntried b.hunk  did not build: the build exited 1 (0.1s)\n\n$ y\na.zig:1:18: error: unused function parameter\n(last 1 of 1 lines)\ntried 2 patches and put back every file; 1 exited nonzero, 1 did not build (0.2s)\n", 3,
		},
		{
			"--each --build, a build timed out", "hunk --try x --build y --timeout 90s --each a.hunk",
			"tried a.hunk  did not build: the build timed out after 90s\n\n$ y\ntried 1 patch and put back every file; 1 did not build (90.0s)\n", 3,
		},
		{
			"--each --build, every patch built and was caught", "hunk --try x --build y --each a.hunk",
			"tried a.hunk  the command exited 1 (0.1s)\ntried 1 patch and put back every file; every command exited nonzero (0.2s)\n", 0,
		},
		// The runs on the tree as it is after the last patch, from 2026-10-22
		// (#110): a clause after the verdict decides, and the story line above
		// it, which says "with no patch applied" too, must not read as the
		// refusal before the first patch, which is 1.
		{
			"--each, the command fails after the last patch", "hunk --try x --each a.hunk b.hunk",
			"tried a.hunk  the command exited 1 (0.1s)\ntried b.hunk  the command exited 1 (0.1s)\nhunk: after the last patch, the command exited 1 with no patch applied, and it passed before the first: something besides the patches makes it fail, so any catch may be that\n\n$ x\nlint: a new rule fires\n(last 1 of 1 lines)\ntried 2 patches and put back every file; every command exited nonzero, but the command now fails with no patch applied (0.3s)\n", 3,
		},
		{
			"--each --build, the build fails after the last patch", "hunk --try x --build y --each a.hunk",
			"tried a.hunk  the command exited 1 (0.1s)\nhunk: after the last patch, the build exited 2 with no patch applied, and it passed before the first: something besides the patches makes it fail, so the command could not run again to confirm the catches\n\n$ y\nerror: hash mismatch\n(last 1 of 1 lines)\ntried 1 patch and put back every file; every command exited nonzero, but the build now fails with no patch applied (0.3s)\n", 3,
		},
		{
			"--each, the command could not start after the last patch", "hunk --try x --each a.hunk",
			"tried a.hunk  the command exited 1 (0.1s)\nhunk: could not run the --try command with no patch applied after the last patch: fork/exec /tmp/sh: exec format error\ntried 1 patch and put back every file; every command exited nonzero, but the --try command could not start with no patch applied (0.2s)\n", 5,
		},
		{
			"--each, interrupted after the last patch", "hunk --try x --each a.hunk",
			"tried a.hunk  the command exited 1 (0.1s)\ntried 1 patch and put back every file; every command exited nonzero, but the check with no patch applied was interrupted by SIGTERM (3.0s)\n", 143,
		},
		{
			"--each --build refused: the build fails with no patch applied", "hunk --try x --build y --each a.hunk",
			"hunk: the build exited 2 with no patch applied, so every patch would read as not built; nothing was tried\n\n$ y\nerror: no step named 'tst'\n(last 1 of 1 lines)\n", 1,
		},
		{
			"--each --build refused: the build times out with no patch applied", "hunk --try x --build y --timeout 90s --each a.hunk",
			"hunk: the build timed out after 90s with no patch applied, so every patch would read as not built; nothing was tried\n\n$ y\n", 1,
		},
		{
			"--each --build refused: the build could not start", "hunk --try x --build y --each a.hunk",
			"hunk: could not run the --build command: fork/exec /bin/sh: exec format error; nothing was tried\n", 5,
		},
		{
			"--each refused: the command fails with no patch applied", "hunk --try 'pytest -k x' --each a.hunk",
			"hunk: the command exited 5 with no patch applied, so every patch would read as caught; nothing was tried\n\n$ pytest -k x\n5 deselected in 0.31s\n(last 1 of 1 lines)\n", 1,
		},
		{
			"--each refused: the command times out with no patch applied", "hunk --try x --timeout 90s --each a.hunk",
			"hunk: the command timed out after 90s with no patch applied, so every patch would read as timed out; nothing was tried\n\n$ x\n", 1,
		},
		{
			"--each --skip-stale: every one tried was caught, one was left out", "hunk --skip-stale --try x --each s.hunk",
			"stale s.hunk:b  would not apply, not tried\n\nhunk 1  a.txt  (patch line 9)\n  expected 1 occurrence, found 0\n\ntried s.hunk:a  the command exited 1 (0.1s)\ntried 1 patch and put back every file; every command exited nonzero, 1 stale and not tried (0.1s)\n", 3,
		},
		{
			"--each --try-first: caught by the two commands between them", "hunk --try x --try-first y --count F --each s.hunk",
			"tried s.hunk:a  the first command exited 1 (0.1s), 1 line matched\n  FAIL: a\ntried 1 patch and put back every file; 1 exited nonzero, 1 of them under the first command (0.1s)\n", 0,
		},
		{
			"--each --try-first refused: it could not start", "hunk --try x --try-first y --count F --each s.hunk",
			"hunk: could not run the --try-first command: fork/exec /bin/sh: exec format error; nothing was tried\n", 5,
		},
		{
			"--each --try-first: it could not start after the last patch", "hunk --try x --try-first y --count F --each s.hunk",
			"tried 1 patch and put back every file; 1 exited nonzero, 0 of them under the first command, but the --try-first command could not start with no patch applied (0.1s)\n", 5,
		},
		{
			"--each --skip-stale --measure: one was left out", "hunk --skip-stale --measure --try x --each s.hunk",
			"tried base and 1 patch and put back every file; every command exited 0, 1 stale and not tried (0.1s)\n", 3,
		},
		{
			"--each refused: the command could not start with no patch applied", "hunk --try x --each a.hunk",
			"hunk: could not run the --try command: fork/exec /bin/sh: exec format error; nothing was tried\n", 5,
		},
		{
			"--each with --verify-lines, a caught patch's tail under its line", "hunk --try x --verify-lines 5 --each a.hunk b.hunk",
			"tried a.hunk  the command exited 1 (0.1s)\n\n$ x\nerror: 'a.test.b' failed:\n(last 1 of 1 lines)\ntried b.hunk  the command exited 1 (0.1s)\n\n$ x\nok\n(last 1 of 1 lines)\ntried 2 patches and put back every file; every command exited nonzero (0.2s)\n", 0,
		},
		{
			"--each --build stopped, a patch's build could not start", "hunk --try x --build y --each a.hunk b.hunk",
			"tried a.hunk  the build could not start\nhunk: at a.hunk: could not run the --build command: exec format error; the batch was put back\nnot tried: b.hunk\ntried 0 of 2 patches; stopped at a.hunk; 1 patch not tried\n", 5,
		},
		{
			"--each dry run", "hunk --dry-run --try x --each a.hunk b.hunk",
			"a.hunk  1 hunk, +1 -1\nb.hunk  2 hunks, +3 -2\n2 patches would apply, 3 hunks, +4 -3 (dry run: nothing written, command not run)\n", 0,
		},
		{
			"--each in JSON carries the run's own exit", "hunk --json --try x --each a.hunk",
			"{\n  \"ok\": false,\n  \"exit\": 3,\n  \"each\": {\n    \"command\": \"x\",\n    \"patches\": [\n      {\n        \"patch\": \"a.hunk\",\n        \"ran\": true,\n        \"status\": 0\n      }\n    ]\n  }\n}\n", 3,
		},
		{"--json says so outright", "hunk --json -f p", "{\n  \"ok\": false,\n  \"exit\": 6,\n}\n", 6},
		{"a probe is not an application", "hunk --help", "hunk applies literal text edits\n", ExitProbe},
		{"so is the grammar", "hunk format", "@@ file PATH\n", ExitProbe},
		{"and --version", "hunk --version", "hunk 0.1.0\n", ExitProbe},
		// The probe rule shares the call rule's anchor. Without that, the call
		// rule would see these and the probe rule would not, and each would be
		// counted as an application.
		{"a probe with an assignment in front", "GODEBUG=x hunk --version", "hunk v0.2.4\n", ExitProbe},
		{"a probe in a loop", "for v in a b; do hunk --help; done", "hunk applies literal text edits\n", ExitProbe},
		// "hunk quote" prints lines as a hunk and applies nothing. Alone, or
		// with other quotes, it is not an application whatever it printed.
		{"a quote alone applies nothing", "hunk quote a.go 4 9", "@@ file a.go\n@@ old\nx\nquoted a.go 4-9, 6 lines: \"x\" to \"y\"\n", ExitProbe},
		{"nor does one that refused", "hunk quote a.go 40 50", "hunk quote: a.go has 9 lines, so there is no line 40\n@@ end refused by hunk quote: a.go has 9 lines, so there is no line 40\n", ExitProbe},
		{
			"nor do several written to a file",
			"{ hunk quote a.go 4 9 --new n.go; ./bin/hunk quote b.go 1 2; } > r.hunk",
			"quoted a.go 4-9, 6 lines: \"x\" to \"y\"\nquoted b.go 1-2, 2 lines: \"a\" to \"b\"\n", ExitProbe,
		},
		{"nor two on two lines", "hunk quote a.go 4 9 > 1.hunk\nhunk quote b.go 1 2 > 2.hunk", "", ExitProbe},
		{"a quote with nothing after it is still only a quote", "hunk quote\nhunk quote b.go 1 2", "", ExitProbe},
		// Piped into an apply it is the apply's call, read off the apply's
		// report, which comes after the quotes' own lines.
		{
			"a quote piped into an apply is an application",
			"{ hunk quote a.go 4 9 --new n.go; } | hunk --dry-run",
			"quoted a.go 4-9, 6 lines: \"x\" to \"y\"\nM a.go +1 -6\n1 file, 1 hunk, +1 -6 (dry run: nothing written)\n", 0,
		},
		{
			"and its refusal is the apply's exit 1",
			"{ hunk quote a.go 40 50; cat rest.hunk; } | hunk",
			"hunk quote: a.go has 9 lines, so there is no line 40\nhunk: patch line 1: \"@@ end\" takes no argument; found: refused by hunk quote: a.go has 9 lines, so there is no line 40\n", 1,
		},
		{
			"an apply on a later line makes it an application too",
			"hunk quote a.go 4 9 --new n.go > r.hunk\nhunk -f r.hunk",
			"quoted a.go 4-9, 6 lines: \"x\" to \"y\"\nhunk: 1 hunk did not match; nothing was written\n", 2,
		},
		{"a file named quote is not the subcommand", "hunk -f quote", "M a.go +1 -1\n1 file, 1 hunk, +1 -1\n", 0},
		{"nor is a word that starts like it", "hunk quoted", "", ExitUnclassified},
		// "hunk invert" prints a patch and applies nothing, as a quote does.
		{"an invert alone applies nothing", "hunk invert -f p.hunk", "@@ file a.go\n@@ old\nA\n@@ new\na\n", ExitProbe},
		{"nor does one written to a file", "hunk invert -f p.hunk > inv.hunk", "", ExitProbe},
		{
			"nor one that refused",
			"hunk invert -f p.hunk",
			"hunk invert: 1 hunk has no inverse, so the patch was not inverted\n\nhunk 1  a.go  (patch line 1)\n  a delete is not inverted: the patch does not hold the bytes to put back\n@@ end refused by hunk invert: 1 hunk has no inverse, so the patch was not inverted\n",
			ExitProbe,
		},
		{"an invert piped into an apply is an application", "hunk invert -f p.hunk | hunk --dry-run", "M a.go +1 -1\n1 file, 1 hunk, +1 -1 (dry run: nothing written)\n", 0},
		{
			"and its refusal is the apply's exit 1",
			"hunk invert -f p.hunk | hunk",
			"hunk invert: 1 hunk has no inverse, so the patch was not inverted\n\nhunk 1  a.go  (patch line 1)\n  a delete is not inverted: the patch does not hold the bytes to put back\nhunk: patch line 1: \"@@ end\" takes no argument; found: refused by hunk invert: 1 hunk has no inverse, so the patch was not inverted\n",
			1,
		},
		{"nor is a word that starts like invert", "hunk inverted", "", ExitUnclassified},
		// A loop is one call, one round trip, and its exit is the worst the
		// text shows (IsHunkCall's comment has the argument).
		{
			"a loop of applications is one call, and the worst exit wins",
			"for p in a b; do hunk -f $p; done",
			"M a.go +1 -1\n1 file, 1 hunk, +1 -1\nhunk: applied 1 hunk, verify failed, rolled back 1 file\n", 3,
		},
		{"an I/O error is not guessed at", "hunk -f p", "hunk: open a.go: permission denied\n", ExitUnclassified},
		{"nor is silence, which --quiet produces", "hunk --quiet -f p", "", ExitUnclassified},
		{"nor is an exit code too large to be one", "hunk --json -f p", "{\n  \"exit\": 99999999999999999999,\n}\n", ExitUnclassified},
		// is_error would have said "success" for this one, which is why it is
		// not consulted: the shell's status is the echo's, not hunk's.
		{
			"the exit is read from the text, not from the shell's status",
			"hunk -f p; echo \"exit=$?\"", "hunk: 1 hunk did not match; nothing was written\nexit=2\n", 2,
		},
		// The verify's own output is agent-written text in the same result.
		{
			"a verify that prints the word rolled back does not become exit 3",
			"hunk -f p", "M a.go +1 -1\n1 file, 1 hunk, +1 -1, verify ok\n  note: applied 4 hunks, verify failed\n", 0,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := HunkExit(c.cmd, c.result); got != c.want {
				t.Errorf("got %d, want %d", got, c.want)
			}
		})
	}
}

// reportGoldens maps every whole-report golden in testdata/ to the exit it
// belongs to. cli-help is the one that is a probe rather than a report.
var reportGoldens = map[string]int{
	"report-success":                                  0,
	"report-success-json":                             0,
	"report-success-spec-example":                     0,
	"report-dry-run":                                  0,
	"cli-all-three-ops":                               0,
	"cli-seam-added":                                  0,
	"cli-one-replacement":                             0,
	"cli-no-final-newline":                            0,
	"cli-no-final-newline-json":                       0,
	"cli-spec-example":                                0,
	"cli-spec-example-full":                           0,
	"report-validation":                               2,
	"report-validation-json":                          2,
	"report-no-anchor":                                2,
	"report-no-anchor-json":                           2,
	"report-no-anchor-near":                           2,
	"report-no-anchor-near-json":                      2,
	"report-no-room":                                  2,
	"report-no-room-json":                             2,
	"report-span-controls":                            2,
	"report-span-controls-json":                       2,
	"report-span-literal-markers":                     2,
	"report-verify-output-controls":                   3,
	"cli-path-refused-link-controls":                  ExitNoMatch,
	"report-near-also":                                2,
	"report-near-also-json":                           2,
	"report-near-also-same":                           2,
	"report-near-also-same-json":                      2,
	"report-near-closest-also":                        2,
	"report-near-cut":                                 2,
	"report-near-cut-json":                            2,
	"report-overlap":                                  2,
	"report-overlap-json":                             2,
	"report-mixed-endings":                            2,
	"report-mixed-endings-json":                       2,
	"report-split-crlf":                               2,
	"report-split-crlf-json":                          2,
	"report-joined-crlf":                              2,
	"report-joined-crlf-json":                         2,
	"report-misread-crlf":                             2,
	"report-misread-crlf-json":                        2,
	"report-taken-crlf":                               2,
	"report-taken-crlf-json":                          2,
	"report-verify-failed":                            3,
	"report-verify-failed-json":                       3,
	"cli-path-refused":                                ExitNoMatch,
	"cli-path-refused-resolves":                       ExitNoMatch,
	"cli-path-refused-link-cannot-be-followed":        ExitNoMatch,
	"cli-path-refused-link-cannot-be-followed-json":   ExitNoMatch,
	"cli-path-refused-dotdot-after-link":              ExitNoMatch,
	"cli-path-refused-dotdot-after-link-json":         ExitNoMatch,
	"cli-path-refused-leaves-the-root":                ExitNoMatch,
	"cli-path-refused-leaves-the-root-json":           ExitNoMatch,
	"cli-path-refused-absolute-outside":               ExitNoMatch,
	"cli-path-refused-absolute-outside-json":          ExitNoMatch,
	"cli-path-refused-root-given-through-a-link":      ExitNoMatch,
	"cli-path-refused-root-given-through-a-link-json": ExitNoMatch,
	"cli-an-absolute-link-in-a-parent":                0,
	"cli-an-absolute-link-in-a-parent-json":           0,
	"cli-a-file-and-a-directory":                      ExitNoMatch,
	"cli-a-path-through-a-file":                       ExitNoMatch,
	"cli-not-a-file":                                  ExitNoMatch,
	"cli-not-a-file-json":                             ExitNoMatch,
	"cli-verify-failed":                               3,
	"cli-verify-failed-created-gone":                  3,
	"report-try-passed":                               0,
	"report-try-passed-json":                          0,
	"report-try-failed":                               0,
	"report-try-failed-json":                          0,
	"report-verify-timed-out":                         3,
	"report-verify-timed-out-json":                    3,
	"report-try-timed-out":                            0,
	"report-try-timed-out-json":                       0,
	"report-verify-interrupted":                       143,
	"report-verify-interrupted-json":                  143,
	"report-try-interrupted":                          130,
	"report-try-interrupted-json":                     130,
	"report-verify-interrupted-left-alone":            4,
	"report-verify-interrupted-left-alone-json":       4,
	"report-verify-ok-output-cut":                     0,
	"report-verify-ok-output-cut-json":                0,
	"report-verify-failed-output-cut":                 3,
	"report-verify-failed-output-cut-json":            3,
	"report-try-output-cut":                           0,
	"report-try-output-cut-json":                      0,
	"report-try-left-alone":                           4,
	"report-try-left-alone-json":                      4,
	"report-rollback-incomplete":                      4,
	"report-rollback-incomplete-json":                 4,
	"report-each-clean":                               0,
	"report-each-mixed":                               3,
	"report-each-stopped":                             4,
	"report-each-drift":                               2,
	"report-each-interrupted":                         143,
	"report-each-refused":                             1,
	"report-each-would-not-apply":                     2,
	"report-each-dry-run":                             0,
	"report-each-json":                                3,
	"report-each-refused-json":                        1,
	"report-each-not-built":                           3,
	"report-each-baseline":                            1,
	"report-each-build-json":                          3,
	"report-each-every-tail":                          3,
	"report-each-command-baseline":                    1,
	"report-each-command-baseline-json":               1,
	"report-each-after":                               3,
	"report-each-after-build":                         3,
	"report-each-after-json":                          3,
	"report-try-isolated":                             0,
	"report-try-isolated-timed-out":                   0,
	"report-try-isolated-interrupted":                 143,
	"report-each-isolated":                            0,
	"report-each-isolated-baseline":                   1,
	"report-each-isolated-stopped":                    5,
	"report-each-measure":                             0,
	"report-each-measure-json":                        0,
	"report-each-count":                               3,
	"report-each-count-json":                          3,
	"report-each-measure-same":                        0,
	"report-each-measure-same-json":                   0,
	"report-each-measure-missing":                     3,
	"report-each-measure-stopped":                     4,
	"report-each-measure-cannot-start":                5,
	"report-inverse-to":                               0,
	"report-inverse-to-json":                          0,
	"cli-inverse-to-exists":                           1,
	"cli-inverse-to-try":                              1,
	"cli-inverse-to-mode":                             1,
	"cli-rollback-incomplete":                         4,
	"cli-try-undo":                                    4,
	"cli-rollback-left-a-directory":                   3,
	"cli-rollback-left-a-directory-json":              3,
	"cli-rollback-left-a-link":                        4,
	"cli-rollback-left-a-link-json":                   4,
	"cli-rollback-a-directory-was-replaced":           4,
	"cli-rollback-a-directory-was-replaced-json":      4,
	"cli-help":                                  ExitProbe,
	"cli-delete-through-a-link":                 ExitNoMatch,
	"cli-delete-through-a-link-json":            2,
	"cli-path-inside-dot-git":                   ExitNoMatch,
	"cli-path-inside-dot-git-json":              2,
	"cli-path-control-character":                ExitNoMatch,
	"cli-path-control-character-json":           2,
	"cli-path-refused-nul":                      ExitNoMatch,
	"cli-path-refused-nul-json":                 2,
	"cli-parse-control-character":               1,
	"cli-parse-control-character-json":          1,
	"cli-mistyped-delimiter-refused":            1,
	"cli-mistyped-delimiter-refused-json":       1,
	"cli-mistyped-delimiter-refused-every-line": 1,
	"cli-each-mistyped-delimiter-refused":       1,
	"cli-each-runs":                             3,
	// #207: a command that failed with no patch applied in one copy of two.
	"cli-each-jobs-beside-itself":           1,
	"cli-parse-missing-space":               1,
	"cli-parse-missing-space-json":          1,
	"cli-parse-not-ascii-space":             1,
	"cli-parse-not-ascii-space-json":        1,
	"cli-parse-unknown-word":                1,
	"cli-parse-unknown-word-json":           1,
	"cli-parse-quoted-patch":                1,
	"cli-parse-quoted-patch-json":           1,
	"cli-parse-not-a-directive":             1,
	"cli-parse-not-a-directive-json":        1,
	"cli-parse-not-a-directive-from-a-file": 1,
	"cli-parse-not-a-directive-line-2":      1,
	"cli-parse-not-a-directive-bom":         1,
	"cli-crlf-payload-on-an-lf-file":        2,
	"cli-crlf-payload-on-an-lf-file-json":   2,
	"cli-verify-piped-into-a-filter":        1,
	"cli-verify-piped-into-a-filter-json":   1,
	"cli-verify-piped-into-grep-v":          1,
	// #101: a command flag given an empty command, and a filter under --each.
	"cli-empty-verify-command":   1,
	"cli-empty-try-command":      1,
	"cli-empty-try-command-json": 1,
	"cli-empty-build-command":    1,
	// #233: --try-first, a run of three patches with one let through, its
	// refusal on the tree as it is, and its guards.
	"cli-each-try-first":                          3,
	"cli-each-try-first-baseline":                 1,
	"cli-empty-try-first-command":                 1,
	"cli-each-try-first-piped-into-a-filter":      1,
	"cli-each-try-first-piped-into-a-filter-json": 1,
	"cli-each-try-piped-into-a-filter":            1,
	"cli-each-try-piped-into-a-filter-json":       1,
	"cli-each-build-piped-into-a-filter":          1,
	"cli-each-build-piped-into-a-filter-json":     1,
	// "hunk quote --help" is asked for by its command, as cli-help is, and a
	// quote's refusal reaches the classifier as the apply's parse error.
	"cli-quote-help":                           ExitProbe,
	"cli-quote-refusal-reaches-the-apply":      1,
	"cli-quote-refusal-reaches-the-apply-json": 1,
	// #119: "hunk invert --help" likewise, and hunk invert's refusal, which
	// on its own applies nothing, as a quote's does not; piped into an apply
	// it reaches the classifier as the apply's parse error, as a quote's does.
	"cli-invert-help": ExitProbe,
	// #203: "hunk breaks --help" likewise.
	"cli-breaks-help":    ExitProbe,
	"cli-invert-refusal": ExitProbe,
	// #92: a report followed by a warning of a mistyped delimiter, which
	// changes no exit.
	"cli-mistyped-delimiter":                     0,
	"cli-mistyped-delimiter-json":                0,
	"cli-mistyped-delimiter-rest-of-the-command": 0,
	"cli-mistyped-delimiter-verify-failed":       3,
	"cli-each-mistyped-delimiter":                3,
	// #111: a report followed by a warning of a replacement whose ends
	// disagree about a newline, which changes no exit either.
	"cli-slip":         0,
	"cli-slip-dry-run": 0,
	"cli-slip-json":    0,
	"cli-each-slip":    0,
	// #118: a report followed by a warning of a hunk that changed nothing,
	// which changes no exit either.
	"cli-no-change":      0,
	"cli-no-change-json": 0,
	"cli-each-no-change": 0,
	// t163: an --each run without --build that caught a patch, followed by a
	// warning that a catch may be a compile error, which changes no exit.
	"cli-each-no-build": 0,
	// #232: the lines --count matched under a run with no patch applied that
	// failed, before the first patch and after the last.
	"cli-each-count-baseline":       1,
	"cli-each-count-baseline-after": 3,
	// #150: a report followed by a warning of an empty new that leaves the
	// line break of the text it took, which changes no exit either.
	"cli-slip-emptied":         0,
	"cli-slip-emptied-dry-run": 0,
	"cli-slip-emptied-json":    0,
	// #169: a warning of text taken out from between two empty lines, which
	// left them touching.
	"cli-slip-joined-empty":         0,
	"cli-slip-joined-empty-dry-run": 0,
	"cli-slip-joined-empty-json":    0,
	// #185: a warning of an empty line taken, where the join's next line was
	// empty, beside the same shape adding lines under it, which has none.
	"cli-slip-taken":         0,
	"cli-slip-taken-dry-run": 0,
	"cli-slip-taken-json":    0,
	// #192: a warning of a replacement whose starts disagree about a newline,
	// the line above joined on or an empty line before, beside the issue's
	// patch where the empty line it names is there, which has none.
	"cli-slip-leading":         0,
	"cli-slip-leading-dry-run": 0,
	"cli-slip-leading-json":    0,
	// #100: a break set, one file of several patches under "@@ patch"
	// headings. A heading fault refuses the run at 1, and a heading outside
	// --each is a parse error.
	"cli-each-break-set-no-name":        1,
	"cli-each-break-set-no-name-json":   1,
	"cli-each-break-set-one-name-twice": 1,
	"cli-each-break-set-content-above":  1,
	"cli-each-break-set-nothing-in-it":  1,
	// #231: a FILE:NAME argument whose file has no patch of that name.
	"cli-each-no-patch-of-that-name": 1,
	// #229: --skip-stale with one patch of three left out.
	"cli-each-skip-stale":          3,
	"cli-each-skip-stale-dry-run":  3,
	"cli-each-skip-stale-json":     3,
	"cli-parse-patch-heading":      1,
	"cli-parse-patch-heading-json": 1,
}

// The classifier reads hunk's diagnostics, and SPEC §8.1 says "a reworded
// diagnostic is a contract change". Asserting against the golden files rather
// than against strings copied out of them means a rewording fails this
// measurement in the same run instead of quietly moving a §12 figure.
func TestHunkExitAgainstTheGoldens(t *testing.T) {
	for name, want := range reportGoldens {
		t.Run(name, func(t *testing.T) {
			b, err := os.ReadFile(filepath.Join("..", "..", "testdata", name+".txt"))
			if err != nil {
				t.Fatalf("%v: the golden this rule is written against is gone", err)
			}
			cmd := "hunk -f p.txt"
			if want == ExitProbe {
				cmd = "hunk --help"
			}
			if got := HunkExit(cmd, string(b)); got != want {
				t.Errorf("got %d, want %d\n--- golden ---\n%s", got, want, b)
			}
		})
	}
}

// A new report golden is a new shape this classifier has to know about, and
// nothing else would say so. The compiler cannot check it, so a test does.
func TestEveryReportGoldenIsClassified(t *testing.T) {
	names, err := filepath.Glob(filepath.Join("..", "..", "testdata", "*.txt"))
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range names {
		name := strings.TrimSuffix(filepath.Base(path), ".txt")
		if !strings.HasPrefix(name, "report-") && !strings.HasPrefix(name, "cli-") {
			continue // a near-miss fragment, not a whole report
		}
		if _, ok := reportGoldens[name]; !ok {
			t.Errorf("testdata/%s.txt is a report golden that HunkExit has no expectation for. "+
				"Add it to reportGoldens, or §12 will count it as unclassified.", name)
		}
	}
}

// Agent-shaped input, so the property is totality: every pair of strings
// produces a category and never a panic.
func FuzzHunkExit(f *testing.F) {
	f.Add("hunk -f p.txt", "1 file, 1 hunk, +1 -1\n")
	f.Add("hunk --help", "")
	f.Add("", "")
	f.Add("hunk <<'H'\n@@ old\nH", "hunk: 1 hunk did not match; nothing was written")
	f.Add("hunk --json -f p", "{\"exit\": 3}")
	f.Add("hunk --try x --measure --rounds 2 --each a.hunk", "tried base and 1 patch in 2 rounds and put back every file; 3 exited 0, 1 timed out (9.1s)\n")
	f.Add("hunk --try x --measure --each a.hunk", "tried 1 of 2 runs; stopped at a.hunk: 1 file was not restored\n")
	f.Fuzz(func(t *testing.T, cmd, result string) {
		code := HunkExit(cmd, result)
		if code < ExitUnclassified {
			t.Fatalf("HunkExit returned %d, which is not a category", code)
		}
		// IsHunkCall and HunkExit read the same skeleton; neither may panic on
		// input the other accepts.
		_ = IsHunkCall(cmd)
	})
}

func TestWalk(t *testing.T) {
	s, err := Walk(fixtureCorpus(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		got  int
		want int
	}{
		{"sessions", s.Sessions, 1},
		{"tool calls", s.ToolCalls, 7},
		{"bash calls", s.BashCalls, 5},
		{"edit tool calls", s.EditToolCalls, 1},
		{"heredoc edits", s.HeredocEdits, 4},
		{"replaces", s.Replaces, 4},
		{"without a guard", s.NoGuard, 2},
		{"limiting to the first match", s.FirstOnly, 1},
		{"with neither", s.NoGuardNorLimit, 1},
		{"bundling a verify", s.BundledVerify, 1},
		{"with a backup", s.HandRolledBackup, 1},
		{"file touches", s.FileTouches, 5},
		{"max files in one call", s.MaxFiles, 2},
		{"failed attempts", s.FailedAttempts, 1},
		// a.go, b.go, c.go and d.go each reach the tree once.
		{"edit episodes", s.Episodes, 4},
		// b.go took three calls: the failure, the read, and the success.
		{"calls in episodes", s.CallsInEpisodes, 1 + 3 + 1 + 1},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
	if got := s.CallsPerSuccessfulEdit(); got != 1.5 {
		t.Errorf("calls per successful edit = %v, want 1.5", got)
	}
	if s.Projects["-workspace-demo"] != 4 {
		t.Errorf("by project = %v", s.Projects)
	}
}

// A tool_result's content is a string in most records and a list of blocks in
// some, and reading it raw is what made every anchored rule match nothing.
func TestResultText(t *testing.T) {
	for _, c := range []struct {
		name string
		raw  string
		want string
	}{
		{
			"a plain string, with its escapes undone", `"hunk: 1 hunk did not match\nnothing was written"`,
			"hunk: 1 hunk did not match\nnothing was written",
		},
		{"a list of blocks, joined", `[{"type":"text","text":"a\n"},{"type":"text","text":"b"}]`, "a\nb"},
		{"an empty list", `[]`, ""},
		{"null", `null`, ""},
		{"a shape this tool does not know is returned raw", `42`, "42"},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := resultText(json.RawMessage(c.raw)); got != c.want {
				t.Errorf("got %q, want %q", got, c.want)
			}
		})
	}
}

// The §12 numbers that had no instrument until 2026-09-05: the exit table, the
// probe split, and the recovery fraction.
func TestWalkCountsHunkExits(t *testing.T) {
	s, err := Walk(fixtureHunkCorpus(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		got  int
		want int
	}{
		{"invocations, probes included", s.HunkCalls, 8},
		{"applications", s.HunkApplications, 7},
		{"probes", s.HunkProbes, 1},
		{"unclassified", s.HunkUnclassified, 1},
		{"refusals", s.HunkExits[2], 4},
		{"successes", s.HunkExits[0], 1},
		{"incomplete rollbacks", s.HunkExits[4], 1},
		// Four refusals, and only two of them can be scored: one followed by a
		// success, one followed by an exit 4, one followed by a call this
		// classifier could not read, and one with nothing after it at all. The
		// last two are in neither the numerator nor the denominator, because
		// calling either a failure to recover would score §7 against a gap in
		// this file.
		{"refusals with a classified next call", s.Exit2Followed, 2},
		{"refusals recovered", s.Exit2Recovered, 1},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
	if got := s.Exit2RecoveryRate(); got != 0.5 {
		t.Errorf("recovery rate = %v, want 0.5", got)
	}
	if got := (Stats{}).Exit2RecoveryRate(); got != 0 {
		t.Errorf("recovery rate with nothing to divide = %v, want 0", got)
	}
	// The block is printed only when there were calls, and the unclassified
	// row is printed even at zero, because a silent zero is what hid an
	// unwritten map behind an omitempty.
	rep := s.Report()
	for _, want := range []string{"applications", "probes", "exit 2", "unclassified", "exit-2 recovery"} {
		if !strings.Contains(rep, want) {
			t.Errorf("the report does not mention %q:\n%s", want, rep)
		}
	}
}

// A session with hunk in it, kept apart from fixtureCorpus so that §1's counts
// and §12's do not have to be read together.
func fixtureHunkCorpus(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "-workspace-demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	line := func(blocks ...map[string]any) string {
		b, err := json.Marshal(record(blocks...))
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	use := func(id, cmd string) map[string]any {
		return map[string]any{
			"type": "tool_use", "id": id, "name": "Bash",
			"input": map[string]any{"command": cmd},
		}
	}
	res := func(id, out string) map[string]any {
		return map[string]any{"type": "tool_result", "tool_use_id": id, "content": out}
	}
	var sb strings.Builder
	add := func(id, cmd, out string) {
		sb.WriteString(line(use(id, cmd)))
		sb.WriteString(line(res(id, out)))
	}
	add("h0", "hunk format", "@@ file PATH\n")
	add("h1", "hunk -f p.txt", "hunk: 1 hunk did not match; nothing was written\n")
	add("h2", "hunk -f p.txt", "M a.go +1 -1\n1 file, 1 hunk, +1 -1\n")
	add("h3", "hunk -f p.txt", "hunk: 1 hunk did not match; nothing was written\n")
	add("h4", "hunk --verify 'make fmt' -f p.txt",
		"hunk: applied 2 hunks, verify failed, rolled back 1 file, 1 file left alone\n")
	add("h5", "hunk -f p.txt", "hunk: 1 hunk did not match; nothing was written\n")
	// An application whose output this classifier does not recognise. The
	// refusal before it cannot be scored either way.
	add("h6", "hunk -f p.txt", "hunk: open a.go: permission denied\n")
	// A refusal with nothing after it: the session ended, which is not a
	// failure to recover.
	add("h7", "hunk -f p.txt", "hunk: 1 hunk did not match; nothing was written\n")
	// Mentions rather than invocations. Neither is a call.
	add("m1", "grep -rn '| hunk ' .", "classify.go:89\n")
	add("m2", "cd /workspace/hunk && ls", "main.go\n")

	if err := os.WriteFile(filepath.Join(dir, "s.jsonl"), []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

// §12 compares two runs. A measurement that does not repeat cannot be compared
// with itself, let alone with a later one.
func TestWalkIsReproducible(t *testing.T) {
	root := fixtureCorpus(t)
	a, err := Walk(root)
	if err != nil {
		t.Fatal(err)
	}
	b, err := Walk(root)
	if err != nil {
		t.Fatal(err)
	}
	ja, _ := json.Marshal(a)
	jb, _ := json.Marshal(b)
	if string(ja) != string(jb) {
		t.Errorf("two runs disagree:\n%s\n%s", ja, jb)
	}
}

func TestReportIsStable(t *testing.T) {
	s, err := Walk(fixtureCorpus(t))
	if err != nil {
		t.Fatal(err)
	}
	s.Root = "<root>" // the temp dir is not stable across runs
	got := s.Report()
	want, err := os.ReadFile(filepath.Join("testdata", "fixture-report.txt"))
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join("testdata", "fixture-report.txt"), []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if err != nil {
		t.Fatalf("%v (UPDATE_GOLDEN=1 go test ./... to create it, then read it)", err)
	}
	if got != string(want) {
		t.Errorf("the report changed. That is a contract change: §12 compares two of these.\n--- want ---\n%s\n--- got ---\n%s", want, got)
	}
}

// A record shape this tool does not know is not an error: transcripts carry
// many, and a measurement that dies on one is a measurement nobody can run.
func TestUnknownRecordsAreSkipped(t *testing.T) {
	root := t.TempDir()
	body := "not json at all\n" +
		`{"type":"summary"}` + "\n" +
		`{"message":{"content":"a string, not a list"}}` + "\n" +
		`{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"ls"}}]}}` + "\n"
	if err := os.WriteFile(filepath.Join(root, "s.jsonl"), []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	s, err := Walk(root)
	if err != nil {
		t.Fatalf("a malformed line stopped the walk: %v", err)
	}
	if s.BashCalls != 1 {
		t.Errorf("bash calls = %d, want 1", s.BashCalls)
	}
}

// The note was printed by v0.1.0 through v0.2.4 and dropped on 2026-09-21, so
// hunk has no golden of it any more. The transcripts those versions wrote still
// carry it, and its rate is how the drop shows in the numbers, so the rule is
// written against the last golden's bytes, frozen here, rather than a copy of
// the sentence. The same bytes are a success, and must still read as one.
func TestPrintsTrivialNote(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("testdata", "historic-trivial-note.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if !PrintsTrivialNote(string(b)) {
		t.Errorf("the frozen golden does not match the rule:\n%s", b)
	}
	if got := HunkExit("hunk -f p.txt", string(b)); got != 0 {
		t.Errorf("the frozen golden reads as exit %d, want 0:\n%s", got, b)
	}
	for _, c := range []struct {
		name string
		out  string
		want bool
	}{
		{"a plain apply", "M a.go +1 -1\n1 file, 1 hunk, +1 -1\n", false},
		{
			"the note", "1 file, 1 hunk, +1 -1\n" +
				"note: one replacement in one file, with no --verify. Edit is cheaper than a patch for this.\n",
			true,
		},
		{
			"a create's note, which names Write instead",
			"note: one replacement in one file, with no --verify. Write is cheaper than a patch for this.\n",
			true,
		},
		// Anchored to the start of a line for the reason the exit rules are: a
		// verify command's output is in the same tool result and this file has
		// no control over it.
		{"the same words indented, inside a verify's output", "$ go test ./...\n  note: one replacement in one file\n", false},
		{"--json says trivial and prints no prose", `{"ok":true,"trivial":true}`, false},
		{"nothing", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := PrintsTrivialNote(c.out); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// Which operations a patch reached for. The zeros this produces are the finding
// the rule exists for, so every way of producing a wrong zero is a case.
func TestDirectives(t *testing.T) {
	for _, c := range []struct {
		name string
		cmd  string
		want []string
	}{
		{
			"a replace patch, in order of first appearance and deduplicated",
			"hunk <<'H'\n@@ file a.go\n@@ old\nx\n@@ new\ny\n@@ old\np\n@@ new\nq\nH",
			[]string{"file", "old", "new"},
		},
		{
			"a create and a delete",
			"hunk <<'H'\n@@ create new.go\npackage x\n\n@@ delete old.go\nH",
			[]string{"create", "delete"},
		},
		{
			"a regex hunk (#161)",
			"hunk <<'H'\n@@ file a.go\n@@ re x3\n\\boldName\\((\\w+)\\)\n@@ new\nnewName($1, ctx)\nH",
			[]string{"file", "re", "new"},
		},
		{
			"--marker moves the prefix, and the @@ lines under it are payload",
			"hunk --marker '%%' <<'H'\n%% file doc.md\n%% old\n@@ create x.go\n%% new\n@@ delete x.go\nH",
			[]string{"file", "old", "new"},
		},
		{
			"--marker without quotes",
			"hunk --marker %% <<'H'\n%% delete doc.md\nH",
			[]string{"delete"},
		},
		{"a unified diff in a payload", "hunk <<'H'\n@@ -1,3 +1,4 @@\nH", nil},
		{"no space after the marker", "hunk <<'H'\n@@old\nH", nil},
		{"a word that is not a directive", "hunk <<'H'\n@@ foo bar\nH", nil},
		{"not at column 0", "hunk <<'H'\n  @@ old\nH", nil},
		{"the marker alone", "hunk <<'H'\n@@\nH", nil},
		{"the patch is in a file, so there is nothing to see", "hunk -f p.txt", nil},
		{"a tab after the directive", "hunk <<'H'\n@@\tdelete a.go\nH", []string{"delete"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := Directives(c.cmd); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// Adoption is per flag per call, and the flags of the command on the other side
// of a && are not hunk's.
func TestHunkFlags(t *testing.T) {
	for _, c := range []struct {
		name string
		cmd  string
		want []string
	}{
		{"flags on the invocation", "hunk --dry-run --json -f p.txt", []string{"--dry-run", "--json"}},
		{
			"another command's flags do not count",
			"cd runtime && zig build --release=safe && hunk --root .. -f p.txt",
			[]string{"--root"},
		},
		{
			"a quoted verify argument is not a list of flags",
			"hunk --verify 'gofmt -l --write-nothing .' -f p.txt",
			[]string{"--verify"},
		},
		{"a payload that looks like flags", "hunk <<'H'\n@@ new\n--dry-run\nH", nil},
		{"the same flag twice is one use", "hunk --json --json -f p", []string{"--json"}},
		{
			"a later line is a later command", "hunk --json -f p.txt\ngo build --tags x ./...",
			[]string{"--json"},
		},
		// The shape that was counting git's flags as hunk's until the first
		// real corpus run: three calls in this repository's own transcripts
		// chained a status check onto the apply.
		{
			"a command chained after it on the same line",
			"hunk -f p.patch && git status --porcelain && git add -A", nil,
		},
		{
			"and one chained with a pipe", "./hunk --json -f p.txt | jq --raw-output .exit",
			[]string{"--json"},
		},
		{"short flags are not counted, and are not adoption", "hunk -f p.txt", nil},
		{"not a hunk call at all", "ls --color=auto", nil},
		// The invocation starts at the name, not at the anchor, so what stands
		// between them is not read as hunk's.
		{"an assignment's value is not a flag", "X=--dry-run hunk -f p.txt", nil},
		{"flags in a loop body", "for p in a b; do hunk --verify x -f $p; done", []string{"--verify"}},
		{"flags behind timeout", "out=$(timeout 600 hunk --json -f p)", []string{"--json"}},
		// A quote's flags are not an application's. The batch's are those of
		// the hunk the quotes are piped into.
		{
			"a quote's flags are passed over for the apply's",
			"{ hunk quote a.go 4 9 --new n.go; hunk quote --marker=%% b.go 1 2; } | hunk --dry-run --verify 'go build ./...'",
			[]string{"--dry-run", "--verify"},
		},
		{"the apply on a later line", "hunk quote a.go 4 9 --new n.go > r.hunk\nhunk --json -f r.hunk", []string{"--json"}},
		{"a command that only quotes passed an application nothing", "hunk quote a.go 4 9 --new n.go --marker %%", nil},
		{"an invert's flags are passed over for the apply's", "hunk invert --allow-mistyped-delimiter -f p.hunk | hunk --dry-run", []string{"--dry-run"}},
		{"a command that only inverts passed an application nothing", "hunk invert --marker %% -f p.hunk", nil},
		// Only the word right after the name is the subcommand.
		{"an apply whose patch file is named quote", "hunk --json -f quote", []string{"--json"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := HunkFlags(c.cmd); !reflect.DeepEqual(got, c.want) {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// A patch in a file is a hole in this measurement, and a hole has to be
// reported rather than counted as a zero.
func TestReadsPatchFromFile(t *testing.T) {
	for _, c := range []struct {
		name string
		cmd  string
		want bool
	}{
		{"-f with a space", "hunk -f p.txt", true},
		{"-f with an equals", "hunk -f=p.txt", true},
		{"a heredoc", "hunk <<'H'\n@@ old\nH", false},
		{"another command's -f", "grep -f pats.txt x && hunk <<'H'\n@@ old\nH", false},
		{"no -f at all", "hunk --dry-run <<'H'\n@@ old\nH", false},
		{"the apply's -f behind a quote", "hunk quote a.go 4 9 > r.hunk; hunk -f r.hunk", true},
		{"a quote has no -f", "hunk quote a.go 4 9 | hunk", false},
		// An inverse is never in the command, whatever the invert read.
		{"an inverse piped into the apply", "hunk invert -f p.hunk | hunk --dry-run", true},
		{"one read from stdin", "hunk invert < p.hunk | hunk", true},
		{"an invert alone is no apply", "hunk invert -f p.hunk", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := ReadsPatchFromFile(c.cmd); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// Exit 4 is only reachable when the verify rewrites what hunk wrote, so this
// rule is the denominator of the open question about --verify-may-format's
// default. A wrong true says the case has arisen when it has not.
func TestVerifyRewritesFiles(t *testing.T) {
	for _, c := range []struct {
		name string
		cmd  string
		want bool
	}{
		{"make fmt", "hunk --verify 'make fmt' -f p.txt", true},
		{"gofmt -w", `hunk --verify "gofmt -w ." -f p.txt`, true},
		{"an equals and a quoted argument", "hunk --verify='cargo fmt' -f p.txt", true},
		{"sed -i", "hunk --verify 'sed -i s/a/b/ x && go build ./...' -f p.txt", true},
		{"prettier --write", "hunk --verify 'npx prettier --write src' -f p.txt", true},
		// The one that must not fire: -l lists and does not rewrite, which is
		// also the example the skill gives of a verify that cannot fail.
		{"gofmt -l does not rewrite", "hunk --verify 'gofmt -l .' -f p.txt", false},
		{"a build", "hunk --verify 'go build ./...' -f p.txt", false},
		{"no verify", "hunk -f p.txt", false},
		{"a formatting word in the patch, not in the verify", "hunk <<'H'\n@@ new\nmake fmt\nH", false},
		// The two that a rule reading the whole command gets wrong. Added
		// because a mutant that did exactly that survived the first suite:
		// every negative case above happened to have no --verify at all, so
		// the early return answered them and the rule under test never ran.
		{
			"the patch inserts a formatting command, the verify is a build",
			"hunk --verify 'go build ./...' <<'H'\n@@ file Makefile\n@@ new\n\tgofmt -w .\nH", false,
		},
		{
			"the shell formats before the call, the verify is a test run",
			"make fmt && hunk --verify 'go test ./...' -f p.txt", false,
		},
		// A formatter's check is not a rewrite. Until 2026-09-21 every one of
		// these counted as one, and the first row is the field's commonest:
		// 11 of the 17 formatting verifies it had were zig fmt --check.
		{"zig fmt --check", "hunk --verify 'zig fmt --check runtime/program/program.zig' -f p.txt", false},
		{"cargo fmt --check", "hunk --verify 'cargo fmt --check' -f p.txt", false},
		{"cargo fmt -- --check, the older spelling", "hunk --verify 'cargo fmt -- --check' -f p.txt", false},
		{"ruff format --check", "hunk --verify 'ruff format --check .' -f p.txt", false},
		{"ruff format --diff", "hunk --verify 'ruff format --diff .' -f p.txt", false},
		{"black --check", "hunk --verify 'black --check .' -f p.txt", false},
		{"black --diff", "hunk --verify 'black --diff .' -f p.txt", false},
		{"a make check target named after the formatter", "hunk --verify 'make fmt-check vet lint gates' -f p.txt", false},
		{"an npm check script named after the formatter", "hunk --verify 'npm run format-check' -f p.txt", false},
		// And the writing forms of the same formatters still count.
		{"zig fmt", "hunk --verify 'zig fmt src' -f p.txt", true},
		{"ruff format", "hunk --verify 'ruff format .' -f p.txt", true},
		{"black", "hunk --verify 'black .' -f p.txt", true},
		{"make fmt, then more targets", "hunk --verify 'make fmt vet' -f p.txt", true},
		{"make format in a subshell", "hunk --verify '(make format)' -f p.txt", true},
		{"npm run fmt", "hunk --verify 'npm run fmt && npm test' -f p.txt", true},
		// Only a rule that reads the verify command by command gets this right.
		{
			"one command checks and the next rewrites",
			"hunk --verify 'zig fmt --check a.zig && gofmt -w b.go' -f p.txt", true,
		},
		{
			"one command rewrites and the next checks",
			"hunk --verify 'gofmt -w b.go; zig fmt --check a.zig' -f p.txt", true,
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := VerifyRewritesFiles(c.cmd); got != c.want {
				t.Errorf("got %v, want %v", got, c.want)
			}
		})
	}
}

// This module cannot import the tool, so its copy of the directive set can go
// stale in silence, and a stale copy reports zero uses of an operation that
// shipped after it. The tool's own map is the source of truth and it is right
// there in the tree.
func TestTheDirectiveSetMatchesTheTool(t *testing.T) {
	b, err := os.ReadFile(filepath.Join("..", "..", "patch.go"))
	if err != nil {
		t.Fatalf("%v: the tool this measurement is about is gone", err)
	}
	block := regexp.MustCompile(`(?s)var directiveWords = map\[string\]bool\{(.*?)\}`).FindSubmatch(b)
	if block == nil {
		t.Fatal("patch.go has no directiveWords literal; this test is reading for a shape that moved")
	}
	want := map[string]bool{}
	for _, m := range regexp.MustCompile(`"(\w+)":\s*true`).FindAllSubmatch(block[1], -1) {
		want[string(m[1])] = true
	}
	if len(want) == 0 {
		t.Fatal("read the literal but found no words in it")
	}
	if !reflect.DeepEqual(want, hunkDirectives) {
		t.Errorf("hunkDirectives = %v, the tool's is %v", hunkDirectives, want)
	}
}

// Adoption over a session, kept apart from fixtureHunkCorpus because that one's
// order encodes the recovery story and a call appended to it changes what the
// refusal at its end means.
func fixtureAdoptionCorpus(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	dir := filepath.Join(root, "-workspace-demo")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	line := func(blocks ...map[string]any) string {
		b, err := json.Marshal(record(blocks...))
		if err != nil {
			t.Fatal(err)
		}
		return string(b) + "\n"
	}
	var sb strings.Builder
	add := func(id, cmd, out string) {
		sb.WriteString(line(map[string]any{
			"type": "tool_use", "id": id, "name": "Bash",
			"input": map[string]any{"command": cmd},
		}))
		sb.WriteString(line(map[string]any{"type": "tool_result", "tool_use_id": id, "content": out}))
	}
	add("a0", "hunk <<'H'\n@@ file a.go\n@@ old\nx\n@@ new\ny\nH",
		"M a.go +1 -1\n1 file, 1 hunk, +1 -1\n"+
			"note: one replacement in one file, with no --verify. Edit is cheaper than a patch for this.\n")
	add("a1", "cd sub && hunk --dry-run --json <<'H'\n@@ create new.go\npackage x\n\n@@ delete old.go\nH",
		"A new.go +1 -0\nD old.go +0 -3\n2 files, 2 hunks, +1 -3 (dry run: nothing written)\n")
	add("a2", "hunk --marker '%%' <<'H'\n%% file doc.md\n%% old\n@@ create x.go\n%% new\n@@ delete x.go\nH",
		"M doc.md +1 -1\n1 file, 1 hunk, +1 -1\n")
	add("a3", "hunk --verify 'make fmt' -f p.txt", "M a.go +1 -1\n1 file, 1 hunk, +1 -1\n")
	add("a4", "hunk --verify 'go build ./...' <<'H'\n@@ file a.go\n@@ append b.go\nhi\n\nH",
		"M a.go +1 -1\nA b.go +1 -0\n2 files, 2 hunks, +2 -1\n")
	if err := os.WriteFile(filepath.Join(dir, "s.jsonl"), []byte(sb.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	return root
}

func TestWalkCountsAdoption(t *testing.T) {
	s, err := Walk(fixtureAdoptionCorpus(t))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		got  int
		want int
	}{
		{"calls", s.HunkCalls, 5},
		{"trivial notes", s.HunkTrivialNotes, 1},
		{"patches in a file", s.HunkPatchFromFile, 1},
		{"verifies that rewrite files", s.HunkFormattingVerify, 1},
		{"file", s.HunkDirectives["file"], 3},
		{"old", s.HunkDirectives["old"], 2},
		{"new", s.HunkDirectives["new"], 2},
		{"create", s.HunkDirectives["create"], 1},
		{"delete", s.HunkDirectives["delete"], 1},
		{"append", s.HunkDirectives["append"], 1},
		{"prepend, which nobody used", s.HunkDirectives["prepend"], 0},
		{"--verify", s.HunkFlagUse["--verify"], 2},
		{"--dry-run", s.HunkFlagUse["--dry-run"], 1},
		{"--json", s.HunkFlagUse["--json"], 1},
		{"--marker", s.HunkFlagUse["--marker"], 1},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
}

// The report is the thing anybody reads, and the zeros in its directive row are
// the finding. A golden is how they stay in it.
func TestAdoptionReportIsStable(t *testing.T) {
	s, err := Walk(fixtureAdoptionCorpus(t))
	if err != nil {
		t.Fatal(err)
	}
	s.Root = "<root>"
	got := s.Report()
	path := filepath.Join("testdata", "fixture-adoption-report.txt")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (UPDATE_GOLDEN=1 go test ./... to create it, then read it)", err)
	}
	if got != string(want) {
		t.Errorf("the report changed. That is a contract change: §12 compares two of these.\n--- want ---\n%s\n--- got ---\n%s", want, got)
	}
}

// A corpus with a field project and a lab. The field's one refusal is followed
// by a success, and the lab refuses twice and fails a verify, which is the
// shape of a session probing the tool on purpose.
func fixtureSplitCorpus(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	write := func(project string, calls ...[2]string) {
		dir := filepath.Join(root, project)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		var sb strings.Builder
		for i, c := range calls {
			id := fmt.Sprintf("%s-%d", project, i)
			for _, rec := range []map[string]any{
				{"type": "tool_use", "id": id, "name": "Bash", "input": map[string]any{"command": c[0]}},
				{"type": "tool_result", "tool_use_id": id, "content": c[1]},
			} {
				b, err := json.Marshal(record(rec))
				if err != nil {
					t.Fatal(err)
				}
				sb.Write(append(b, '\n'))
			}
		}
		if err := os.WriteFile(filepath.Join(dir, "s.jsonl"), []byte(sb.String()), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	refused := "hunk: 1 hunk did not match; nothing was written\n"
	write("-workspace-demo",
		[2]string{"hunk -f p.txt", refused},
		[2]string{"hunk -f p.txt", "M a.go +1 -1\n1 file, 1 hunk, +1 -1\n"},
	)
	write("-workspace-lab",
		[2]string{"./hunk -f p.txt", refused},
		[2]string{"./hunk -f p.txt", refused},
		[2]string{
			"./hunk --verify 'gofmt -w a.go && false' -f p.txt",
			"hunk: applied 1 hunk, verify failed, rolled back 1 file\n",
		},
	)
	return root
}

// §12's figures are kept apart for the field and for this repository, and the
// two arms add up to what the aggregate would have been.
func TestWalkSplitKeepsTheLabApart(t *testing.T) {
	root := fixtureSplitCorpus(t)
	s, err := WalkSplit(root, "-workspace-lab")
	if err != nil {
		t.Fatal(err)
	}
	if s.Field == nil || s.Here == nil || s.Lab != "-workspace-lab" {
		t.Fatalf("no arms: lab %q, field %v, here %v", s.Lab, s.Field, s.Here)
	}
	for _, c := range []struct {
		name             string
		field, here, all int
	}{
		{"sessions", s.Field.Sessions, s.Here.Sessions, s.Sessions},
		{"hunk calls", s.Field.HunkCalls, s.Here.HunkCalls, s.HunkCalls},
		{"applications", s.Field.HunkApplications, s.Here.HunkApplications, s.HunkApplications},
		{"exit 0", s.Field.HunkExits[0], s.Here.HunkExits[0], s.HunkExits[0]},
		{"exit 2", s.Field.HunkExits[2], s.Here.HunkExits[2], s.HunkExits[2]},
		{"exit 3", s.Field.HunkExits[3], s.Here.HunkExits[3], s.HunkExits[3]},
		{"refusals with a classified next call", s.Field.Exit2Followed, s.Here.Exit2Followed, s.Exit2Followed},
		{"refusals recovered", s.Field.Exit2Recovered, s.Here.Exit2Recovered, s.Exit2Recovered},
		{"verify rewrites files", s.Field.HunkFormattingVerify, s.Here.HunkFormattingVerify, s.HunkFormattingVerify},
	} {
		if c.field+c.here != c.all {
			t.Errorf("%s: field %d + this repository %d != all %d", c.name, c.field, c.here, c.all)
		}
	}
	for _, c := range []struct {
		name      string
		got, want int
	}{
		{"field calls", s.Field.HunkCalls, 2},
		{"field refusals", s.Field.HunkExits[2], 1},
		{"field recoveries", s.Field.Exit2Recovered, 1},
		{"lab calls", s.Here.HunkCalls, 3},
		{"lab refusals", s.Here.HunkExits[2], 2},
		{"lab recoveries", s.Here.Exit2Recovered, 0},
		{"lab verifies that rewrite files", s.Here.HunkFormattingVerify, 1},
	} {
		if c.got != c.want {
			t.Errorf("%s = %d, want %d", c.name, c.got, c.want)
		}
	}
	// The point of the card: the aggregate reads 0.33 while the field reads 1.
	if got := s.Field.Exit2RecoveryRate(); got != 1 {
		t.Errorf("field recovery = %v, want 1", got)
	}
	if got := s.Exit2RecoveryRate(); got >= s.Field.Exit2RecoveryRate() {
		t.Errorf("aggregate recovery %v is not below the field's %v; the fixture shows nothing", got, s.Field.Exit2RecoveryRate())
	}

	// No lab, no arms, and the same aggregate.
	plain, err := Walk(root)
	if err != nil {
		t.Fatal(err)
	}
	if plain.Field != nil || plain.Here != nil || plain.Lab != "" {
		t.Error("Walk with no lab kept arms")
	}
	if plain.HunkCalls != s.HunkCalls || plain.Exit2Recovered != s.Exit2Recovered {
		t.Error("splitting changed the aggregate")
	}
}

// The split report prints §12 once per arm, the field first, and not the
// aggregate block, which is the figure the card says not to quote.
func TestSplitReportIsStable(t *testing.T) {
	s, err := WalkSplit(fixtureSplitCorpus(t), "-workspace-lab")
	if err != nil {
		t.Fatal(err)
	}
	s.Root = "<root>"
	got := s.Report()
	field := strings.Index(got, "§12, the field (every project but -workspace-lab, 1 session)")
	here := strings.Index(got, "§12, this repository (-workspace-lab, 1 session)")
	switch {
	case field < 0 || here < 0:
		t.Fatalf("an arm's block is missing:\n%s", got)
	case field > here:
		t.Errorf("the field's block is not first:\n%s", got)
	case strings.Contains(got, "§12, which §1 does not have"):
		t.Errorf("the aggregate block is still printed:\n%s", got)
	}
	path := filepath.Join("testdata", "fixture-split-report.txt")
	if os.Getenv("UPDATE_GOLDEN") != "" {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (UPDATE_GOLDEN=1 go test ./... to create it, then read it)", err)
	}
	if got != string(want) {
		t.Errorf("the report changed. That is a contract change: §12 compares two of these.\n--- want ---\n%s\n--- got ---\n%s", want, got)
	}
}
