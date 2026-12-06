package main

import (
	"bytes"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// hunk breaks (#203): a break set from a pattern, one patch for each line
// that matches, its old grown by whole lines until the file holds it once.

// breaksCLI runs hunk breaks in root.
func breaksCLI(t *testing.T, root string, args ...string) (code int, out, errOut string) {
	t.Helper()
	var o, e bytes.Buffer
	code = cli(append([]string{"breaks", "--root", root}, args...), strings.NewReader(""), &o, &e)
	return code, o.String(), e.String()
}

// zigFile is a file with the shapes the growing has to get right: line 2 is
// inside line 4, which is the same text indented further, and line 8 has
// three matches.
const zigFile = "fn a() void {\n" +
	"    if (x) return y(seed);\n" +
	"    while (z) {\n" +
	"        if (x) return y(seed);\n" +
	"    }\n" +
	"}\n" +
	"fn b(seed: u64) void {\n" +
	"    use(seed, seed); // seed\n" +
	"}\n" +
	"test \"t\" {\n" +
	"    use(seed);\n" +
	"}\n"

// setOf reads a set back as --each does: each patch's name and its one hunk.
func setOf(t *testing.T, set string) (names []string, hunks []Hunk) {
	t.Helper()
	secs, err := splitPatchSet([]byte(set), DefaultMarker)
	must(t, err)
	for _, sec := range secs {
		p, err := Parse(sec.src, DefaultMarker)
		must(t, err)
		if len(p.Hunks) != 1 {
			t.Fatalf("%s has %d hunks, want 1", sec.name, len(p.Hunks))
		}
		names, hunks = append(names, sec.name), append(hunks, p.Hunks[0])
	}
	return names, hunks
}

// Each case's set, patch by patch: its name, and the old and new it holds.
func TestBreaksWritesAPatchForEachLine(t *testing.T) {
	type patch struct{ name, old, new string }
	for _, c := range []struct {
		name   string
		file   string
		args   []string
		want   []patch
		report string
	}{
		{
			"a line the file holds once is its own old", "a\nseed\nb\n",
			[]string{"--re", "seed", "--with", "0"},
			[]patch{{"f-2", "seed\n", "0\n"}},
			"f.zig: 1 patch\n",
		},
		{
			"two lines the same grow until each is there once", "one\nseed\ntwo\nseed\nthree\n",
			[]string{"--re", "seed", "--with", "0"},
			[]patch{{"f-2", "one\nseed\ntwo\n", "one\n0\ntwo\n"}, {"f-4", "two\nseed\nthree\n", "two\n0\nthree\n"}},
			"f.zig: 2 patches\n",
		},
		{
			"a line inside a more indented copy grows, and the copy does not", zigFile,
			[]string{"--re", `seed(\s*[^\s:]|$)`, "--with", "0$1", "--stop-at", `^test "`},
			[]patch{
				{"f-2", "fn a() void {\n    if (x) return y(seed);\n    while (z) {\n", "fn a() void {\n    if (x) return y(0);\n    while (z) {\n"},
				{"f-4", "        if (x) return y(seed);\n", "        if (x) return y(0);\n"},
				{"f-8", "    use(seed, seed); // seed\n", "    use(0, 0); // 0\n"},
			},
			"f.zig: 3 patches\n",
		},
		{
			"--each-match gives each match its own patch", "    use(seed, seed); // seed\n",
			[]string{"--re", "seed", "--with", "0", "--each-match"},
			[]patch{
				{"f-1-1", "    use(seed, seed); // seed\n", "    use(0, seed); // seed\n"},
				{"f-1-2", "    use(seed, seed); // seed\n", "    use(seed, 0); // seed\n"},
				{"f-1-3", "    use(seed, seed); // seed\n", "    use(seed, seed); // 0\n"},
			},
			"f.zig: 3 patches\n",
		},
		{
			"--skip-re leaves a line out, which is still context", "// seed\nseed\n",
			[]string{"--re", "seed", "--with", "0", "--skip-re", `^\s*//`},
			[]patch{{"f-2", "// seed\nseed\n", "// seed\n0\n"}},
			"f.zig: 1 patch\n",
		},
		{
			"--stop-at leaves out its line and the rest, which are still context", "x\nseed\ntest seed\nx\nseed\n",
			[]string{"--re", "seed", "--with", "0", "--stop-at", "^test"},
			[]patch{{"f-2", "x\nseed\ntest seed\n", "x\n0\ntest seed\n"}},
			"f.zig: 1 patch\n",
		},
		{
			"a named group, and a dollar that is text", "cost(seed)\n",
			[]string{"--re", `(?P<f>\w+)\(seed\)`, "--with", "${f}($$0)"},
			[]patch{{"f-1", "cost(seed)\n", "cost($0)\n"}},
			"f.zig: 1 patch\n",
		},
		{
			"a match the replacement leaves as it is has no patch", "seed\n0\n",
			[]string{"--re", "seed|0", "--with", "0"},
			[]patch{{"f-1", "seed\n", "0\n"}},
			"f.zig: 1 patch, 1 match left out that --with leaves as it is\n",
		},
		{
			"a last line with no newline", "a\nseed",
			[]string{"--re", "seed$", "--with", "0"},
			[]patch{{"f-2", "seed", "0"}},
			"f.zig: 1 patch\n",
		},
		{
			"a CRLF file is matched without its line endings and keeps them", "a\r\nseed\r\nb\r\n",
			[]string{"--re", "^seed$", "--with", "0"},
			[]patch{{"f-2", "seed\r\n", "0\r\n"}},
			"f.zig: 1 patch\n",
		},
		{
			"an empty line can match", "a\n\nb\n",
			[]string{"--re", "^$", "--with", "x"},
			[]patch{{"f-2", "a\n\nb\n", "a\nx\nb\n"}},
			"f.zig: 1 patch\n",
		},
		{
			"flags may follow the file", "seed\n",
			[]string{"f.zig", "--re", "seed", "--with", "0"},
			[]patch{{"f-1", "seed\n", "0\n"}},
			"f.zig: 1 patch\n",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := cliTree(t, map[string]string{"f.zig": c.file})
			before := snapshot(t, root)
			args := c.args
			if !slices.Contains(args, "f.zig") {
				args = append(args, "f.zig")
			}
			code, out, errOut := breaksCLI(t, root, args...)
			if code != exitOK || errOut != c.report {
				t.Fatalf("exit %d, stderr %q\nwant 0 and    %q\n%s", code, errOut, c.report, out)
			}
			names, hunks := setOf(t, out)
			var got []patch
			for i, h := range hunks {
				if h.Op != OpReplace || h.Path != "f.zig" || h.Count != 1 {
					t.Errorf("%s is %+v, want one replacement in f.zig", names[i], h)
				}
				got = append(got, patch{names[i], string(h.Old), string(h.New)})
			}
			if !slices.Equal(got, c.want) {
				t.Errorf("the set is\n%q\nwant\n%q", got, c.want)
			}
			// Each old is in the file once, and each patch alone leaves the
			// file as its new has it.
			for i, h := range hunks {
				if n := strings.Count(c.file, string(h.Old)); n != 1 {
					t.Errorf("%s: its old is in the file %d times", names[i], n)
				}
				tree := cliTree(t, map[string]string{"f.zig": c.file})
				src := fmt.Sprintf("@@ file f.zig\n@@ old\n%s\n@@ new\n%s\n", h.Old, h.New)
				if code, o, e := runCLI(t, tree, []string{"--eol", "strict"}, src); code != exitOK {
					t.Errorf("%s does not apply alone: exit %d\n%s%s", names[i], code, o, e)
					continue
				}
				b, err := os.ReadFile(filepath.Join(tree, "f.zig"))
				must(t, err)
				if want := strings.Replace(c.file, string(h.Old), string(h.New), 1); string(b) != want {
					t.Errorf("%s leaves the file %q, want %q", names[i], b, want)
				}
			}
			// And --each takes the set as it was printed.
			set := filepath.Join(t.TempDir(), "set.hunk")
			must(t, os.WriteFile(set, []byte(out), 0o644))
			if code, o, e := runCLI(t, root, []string{"--dry-run", "--try", "true", "--each", set}, ""); code != exitOK ||
				!strings.Contains(o, patchCount(len(c.want))+" would apply") {
				t.Errorf("--each refuses the set: exit %d\n%s%s", code, o, e)
			}
			assertUnchanged(t, root, before)
		})
	}
}

// Several files: each file's patches under its own name, a count for each
// and for the set, and every file's path where two would share a name.
func TestBreaksNamesEachFilesPatches(t *testing.T) {
	root := cliTree(t, map[string]string{
		"src/map.zig": "seed\n", "src/set.zig": "none\n", "lib/map.zig": "x\nseed\n", ".env": "seed\n", "Makefile": "seed\n",
	})
	for _, c := range []struct {
		name   string
		files  []string
		want   []string
		report string
	}{
		{
			"one name each",
			[]string{"src/map.zig", "src/set.zig", ".env", "Makefile"},
			[]string{"map-1", ".env-1", "Makefile-1"},
			"src/map.zig: 1 patch\nsrc/set.zig: no patch\n.env: 1 patch\nMakefile: 1 patch\n3 patches in the set\n",
		},
		{
			"two of one name",
			[]string{"src/map.zig", "lib/map.zig"},
			[]string{"src/map.zig-1", "lib/map.zig-2"},
			"src/map.zig: 1 patch\nlib/map.zig: 1 patch\n2 patches in the set\n",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			code, out, errOut := breaksCLI(t, root, append([]string{"--re", "seed", "--with", "0"}, c.files...)...)
			if code != exitOK || errOut != c.report {
				t.Fatalf("exit %d, stderr %q\nwant 0 and    %q", code, errOut, c.report)
			}
			names, hunks := setOf(t, out)
			if !slices.Equal(names, c.want) {
				t.Errorf("the patches are named %q, want %q", names, c.want)
			}
			for i, h := range hunks {
				if !strings.HasPrefix(names[i], strings.TrimSuffix(filepath.Base(h.Path), filepath.Ext(h.Path))) && !strings.HasPrefix(names[i], h.Path) {
					t.Errorf("%s is a patch of %s", names[i], h.Path)
				}
			}
		})
	}
}

// Every refusal: its exit, its whole message on stderr, the same on stdout
// as a line --each refuses, and nothing else printed.
func TestBreaksRefusals(t *testing.T) {
	const noGroup = `--with has $2, and --re has no group of that name or number, so it would put nothing there; write a $ that is text as $$`
	const fix = ". Leave the line out with --skip-re, or if it reads as a directive, pass --marker with a prefix no line of the file starts with, here and to the hunk that tries the set"
	for _, c := range []struct {
		name  string
		files map[string]string
		args  []string
		code  int
		want  string
	}{
		{"no --re", nil, []string{"--with", "0", "f.zig"}, exitUsage, `breaks needs --re PATTERN and --with TEXT; run "hunk breaks --help"`},
		{"no --with", nil, []string{"--re", "seed", "f.zig"}, exitUsage, `breaks needs --re PATTERN and --with TEXT; run "hunk breaks --help"`},
		{
			"an unknown flag", nil,
			[]string{"--re", "seed", "--with", "0", "--new", "0", "f.zig"},
			exitUsage,
			`flag provided but not defined: -new; run "hunk breaks --help"`,
		},
		{
			"an empty --with", nil,
			[]string{"--re", "seed", "--with", "", "f.zig"},
			exitUsage,
			"--with was given an empty text; if it came from a variable, that variable is empty",
		},
		{"an empty marker", nil, []string{"--re", "seed", "--with", "0", "--marker", "", "f.zig"}, exitUsage, "--marker must not be empty"},
		{
			"a control character in the marker", nil,
			[]string{"--re", "seed", "--with", "0", "--marker", "%\x1b", "f.zig"},
			exitUsage,
			"--marker contains U+001B, a control character, and a directive line could not start with it",
		},
		{
			"a pattern that does not compile", nil,
			[]string{"--re", "se(ed", "--with", "0", "f.zig"},
			exitUsage,
			"--re is not a pattern Go's regexp reads: error parsing regexp: missing closing ): `se(ed`",
		},
		{
			"a lookahead", nil,
			[]string{"--re", `seed(?!\s*:)`, "--with", "0", "f.zig"},
			exitUsage,
			"--re is not a pattern Go's regexp reads: error parsing regexp: invalid or unsupported Perl syntax: `(?!`; " +
				"Go's regular expressions have no lookahead or lookbehind, so capture what must be beside the match and put it back with $1",
		},
		{
			"a --skip-re that does not compile", nil,
			[]string{"--re", "seed", "--with", "0", "--skip-re", "[", "f.zig"},
			exitUsage,
			"--skip-re is not a pattern Go's regexp reads: error parsing regexp: missing closing ]: `[`",
		},
		{
			"a --stop-at that does not compile", nil,
			[]string{"--re", "seed", "--with", "0", "--stop-at", "(?=x)", "f.zig"},
			exitUsage,
			"--stop-at is not a pattern Go's regexp reads: error parsing regexp: invalid or unsupported Perl syntax: `(?=`; " +
				"Go's regular expressions have no lookahead or lookbehind, so capture what must be beside the match and put it back with $1",
		},
		{"a group --re does not have", nil, []string{"--re", "(se)ed", "--with", "$2", "f.zig"}, exitUsage, noGroup},
		{"no file", nil, []string{"--re", "seed", "--with", "0"}, exitUsage, `breaks takes at least one FILE; run "hunk breaks --help"`},
		{"an empty file name", nil, []string{"--re", "seed", "--with", "0", "f.zig", ""}, exitUsage, "a FILE is empty"},
		{
			"a file name that ends in a space", nil,
			[]string{"--re", "seed", "--with", "0", "f.zig "},
			exitUsage,
			`"f.zig " begins or ends with a space or a tab, which a directive line drops, so no patch can name it`,
		},
		{
			"a file twice", nil,
			[]string{"--re", "seed", "--with", "0", "f.zig", "f.zig"},
			exitUsage,
			"f.zig is given twice, and each of its patches would be in the set twice",
		},
		{"a file that is not there", nil, []string{"--re", "seed", "--with", "0", "gone.zig"}, exitNoMatch, "gone.zig: "},
		{"a file in .git", nil, []string{"--re", "seed", "--with", "0", ".git/config"}, exitNoMatch, ".git/config: "},
		{"a directory", map[string]string{"d/x": "seed\n"}, []string{"--re", "seed", "--with", "0", "d"}, exitNoMatch, "d: "},
		{"a path through a file", nil, []string{"--re", "seed", "--with", "0", "f.zig/x"}, exitNoMatch, "f.zig/x: "},
		{
			"no line matches", nil,
			[]string{"--re", "nothing", "--with", "0", "f.zig"},
			exitNoMatch,
			"no line matches --re nothing and is changed by --with, so there is no set",
		},
		{
			"every match is left as it is", nil,
			[]string{"--re", "seed", "--with", "seed", "f.zig"},
			exitNoMatch,
			"no line matches --re seed and is changed by --with, so there is no set",
		},
		{
			"a line that reads as a patch heading with no name",
			map[string]string{"f.zig": "@@ patch\nseed\nseed\n"},
			[]string{"--re", "seed", "--with", "0", "f.zig"},
			exitNoMatch,
			`f.zig line 2 cannot be a patch of the set: patch line 4: "@@ patch" needs a name; every patch of the set is tried and reported by it` + fix,
		},
		{
			"a line that reads as a patch heading",
			map[string]string{"f.zig": "@@ patch seed\n"},
			[]string{"--re", "seed", "--with", "0", "f.zig"},
			exitNoMatch,
			"f.zig line 1 cannot be a patch of the set: a line of it reads as a patch heading" + fix,
		},
		{
			"a line the parser refuses",
			map[string]string{"f.zig": "@@ new\nseed\nseed\n"},
			[]string{"--re", "seed", "--with", "0", "f.zig"},
			exitNoMatch,
			"f.zig line 2 cannot be a patch of the set: ",
		},
		{
			"a replacement that looks like a mistyped delimiter",
			map[string]string{"f.zig": "seed\n"},
			[]string{"--re", "seed", "--with", "HUNKK", "f.zig"},
			exitNoMatch,
			"f.zig line 1 cannot be a patch of the set: ",
		},
		{
			"a line whose patch the apply refuses",
			map[string]string{"f.zig": "a\nb\nseed\r\nc\n"},
			[]string{"--re", "seed", "--with", "0", "f.zig"},
			exitNoMatch,
			"f.zig line 3 cannot be a patch of the set: ",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			files := c.files
			if files == nil {
				files = map[string]string{"f.zig": "seed\n"}
			}
			root := cliTree(t, files)
			before := snapshot(t, root)
			code, out, errOut := breaksCLI(t, root, c.args...)
			exact := !strings.HasSuffix(c.want, ": ")
			msg := strings.TrimSuffix(strings.TrimPrefix(errOut, "hunk breaks: "), "\n")
			if i := strings.LastIndex(errOut, "hunk breaks: "); i > 0 {
				// The count for each file came first.
				msg = strings.TrimSuffix(errOut[i+len("hunk breaks: "):], "\n")
			}
			if code != c.code || (exact && msg != c.want) || !strings.HasPrefix(msg, c.want) {
				t.Errorf("exit %d, stderr %q\nwant %d and    %q", code, errOut, c.code, c.want)
			}
			if !exact && !strings.HasSuffix(msg, fix) && c.code == exitNoMatch && strings.Contains(c.want, "cannot be a patch") {
				t.Errorf("the refusal does not end with what to do: %q", msg)
			}
			// stdout is the refusal alone, as a line that stops --each.
			if want := "@@ end refused by hunk breaks: " + msg + "\n"; out != want && !strings.Contains(c.name, "marker") {
				t.Errorf("stdout %q\nwant   %q", out, want)
			}
			set := filepath.Join(t.TempDir(), "set.hunk")
			must(t, os.WriteFile(set, []byte(out), 0o644))
			if code, _, e := runCLI(t, root, []string{"--try", "true", "--each", set}, ""); code != exitUsage {
				t.Errorf("--each takes the refused set: exit %d\n%s", code, e)
			}
			assertUnchanged(t, root, before)
		})
	}

	t.Run("a root that is not there", func(t *testing.T) {
		code, out, errOut := breaksCLI(t, filepath.Join(t.TempDir(), "gone"), "--re", "seed", "--with", "0", "f.zig")
		if code != exitIO || !strings.HasPrefix(errOut, "hunk breaks: ") || !strings.HasPrefix(out, "@@ end refused by hunk breaks: ") {
			t.Errorf("exit %d, stdout %q, stderr %q; want 5 and the refusal on both", code, out, errOut)
		}
	})
	t.Run("a set that cannot be written", func(t *testing.T) {
		root := cliTree(t, map[string]string{"f.zig": "seed\n"})
		var errOut bytes.Buffer
		code := runBreaks([]string{"--root", root, "--re", "seed", "--with", "0", "f.zig"}, failingWriter{}, &errOut)
		if code != exitIO || errOut.String() != "hunk breaks: the set could not be written: disk gone\n" {
			t.Errorf("exit %d: %q", code, errOut.String())
		}
	})
	t.Run("as an argument after a flag", func(t *testing.T) {
		code, _, errOut := runCLI(t, cliTree(t, nil), []string{"--dry-run", "breaks"}, "")
		if want := "hunk: breaks is a subcommand and comes first, its flags after it; run \"hunk breaks --help\"\n"; code != exitUsage || errOut != want {
			t.Errorf("exit %d, stderr %q\nwant 1 and %q", code, errOut, want)
		}
	})
}

// A patch that reads back as another hunk than the one written is refused,
// whatever line made it so: the check is on what --each would try.
func TestABreakIsHeldToWhatItReadsBackAs(t *testing.T) {
	root := cliTree(t, map[string]string{"f.zig": "seed\n"})
	tree, err := OpenTree(root, false)
	must(t, err)
	defer func() { _ = tree.Close() }()
	written := breakPatch{name: "f-1", line: 1, hunk: Hunk{Op: OpReplace, Path: "f.zig", Count: 1, Old: []byte("seed\n"), New: []byte("0\n")}}
	must(t, checkBreak(tree, written.print(DefaultMarker), written, DefaultMarker))
	for _, meant := range []Hunk{
		{Op: OpReplace, Path: "f.zig", Count: 1, Old: []byte("seed\n"), New: []byte("1\n")},
		{Op: OpReplace, Path: "f.zig", Count: 1, Old: []byte("see"), New: []byte("0\n")},
	} {
		err := checkBreak(tree, written.print(DefaultMarker), breakPatch{name: "f-1", line: 1, hunk: meant}, DefaultMarker)
		if err == nil || err.Error() != "a line of it reads as a directive, so the patch read back is not the one written" {
			t.Errorf("a patch read back as another hunk: %v", err)
		}
	}
}

// A line that reads as a directive under @@ is written under another marker,
// which the set then needs too.
func TestBreaksUnderAnotherMarker(t *testing.T) {
	root := cliTree(t, map[string]string{"f.zig": "@@ new\nseed\nseed\n"})
	code, out, errOut := breaksCLI(t, root, "--re", "seed", "--with", "0", "--marker", "%%", "f.zig")
	if want := "%% patch f-2\n%% file f.zig\n%% old\n@@ new\nseed\nseed\n\n%% new\n@@ new\n0\nseed\n\n"; code != exitOK || !strings.HasPrefix(out, want) || errOut != "f.zig: 2 patches\n" {
		t.Fatalf("exit %d, stdout %q, stderr %q\nwant 0 and to start %q", code, out, errOut, want)
	}
	set := filepath.Join(t.TempDir(), "set.hunk")
	must(t, os.WriteFile(set, []byte(out), 0o644))
	if code, o, e := runCLI(t, root, []string{"--marker", "%%", "--dry-run", "--try", "true", "--each", set}, ""); code != exitOK {
		t.Errorf("--each refuses the set under its marker: exit %d\n%s%s", code, o, e)
	}
}

// Without --root, a FILE is read from the working directory.
func TestBreaksReadsTheWorkingDirectory(t *testing.T) {
	t.Chdir(cliTree(t, map[string]string{"f.zig": "seed\n"}))
	var out, errOut bytes.Buffer
	code := cli([]string{"breaks", "--re", "seed", "--with", "0", "f.zig"}, strings.NewReader(""), &out, &errOut)
	if want := "@@ patch f-1\n@@ file f.zig\n@@ old\nseed\n\n@@ new\n0\n\n"; code != exitOK || out.String() != want || errOut.String() != "f.zig: 1 patch\n" {
		t.Errorf("exit %d, stdout %q, stderr %q\nwant 0 and  %q", code, out.String(), errOut.String(), want)
	}
}

// breaksHelpFlags is the flags "hunk breaks --help" lists.
func breaksHelpFlags(t *testing.T) []string {
	t.Helper()
	_, section, ok := strings.Cut(breaksUsage, "\nFLAGS\n")
	if !ok {
		t.Fatal("hunk breaks --help has no FLAGS section")
	}
	section, _, _ = strings.Cut(section, "\nREFUSALS\n")
	var flags []string
	for _, m := range reHelpFlag.FindAllStringSubmatch(section, -1) {
		flags = append(flags, m[1])
	}
	return flags
}

func TestBreaksHelp(t *testing.T) {
	for _, arg := range []string{"--help", "-h"} {
		var out, errOut bytes.Buffer
		if code := cli([]string{"breaks", arg}, strings.NewReader(""), &out, &errOut); code != exitOK || out.String() != breaksUsage || errOut.String() != "" {
			t.Errorf("%s: exit %d, stderr %q, or not the usage", arg, code, errOut.String())
		}
	}
	golden(t, "cli-breaks-help", breaksUsage)

	// The flags it documents are the flags it takes, both ways.
	var defined []string
	newBreaksFlags().fs.VisitAll(func(f *flag.Flag) {
		if f.Name != "help" && f.Name != "h" {
			defined = append(defined, "--"+f.Name)
		}
	})
	listed := breaksHelpFlags(t)
	slices.Sort(defined)
	slices.Sort(listed)
	if !slices.Equal(defined, listed) {
		t.Errorf("hunk breaks takes %q and its help lists %q", defined, listed)
	}
	flat := strings.Join(strings.Fields(breaksUsage), " ")
	for _, want := range []string{"exactly once", "no lookahead", "$1", "--try CMD", "checked before any is printed", "Nothing is written to the tree"} {
		if !strings.Contains(flat, want) {
			t.Errorf("hunk breaks --help does not say %q", want)
		}
	}
	for _, code := range []string{"1", "2", "5"} {
		if !strings.Contains(breaksUsage, "\n  "+code+"  ") {
			t.Errorf("hunk breaks --help does not list exit %s", code)
		}
	}
	// The example in it is a pattern and a replacement the command takes.
	root := cliTree(t, map[string]string{"src/map.zig": "x(hash_seed)\nhash_seed: u64,\n"})
	code, out, errOut := breaksCLI(t, root, "--re", `hash_seed(\s*[^\s:]|$)`, "--with", "0$1", "src/map.zig")
	if names, hunks := setOf(t, out); code != exitOK || len(names) != 1 || names[0] != "map-1" || string(hunks[0].New) != "x(0)\n" {
		t.Errorf("the help's example gives exit %d, %q\n%s%s", code, names, out, errOut)
	}
}

// --help, the README and the skill each name the subcommand.
func TestTheDocsNameBreaks(t *testing.T) {
	readme, err := os.ReadFile("README.md")
	must(t, err)
	skill, err := os.ReadFile(filepath.Join(".agents", "skills", "hunk", "SKILL.md"))
	must(t, err)
	for name, doc := range map[string]string{"--help": usage, "README.md": string(readme), "SKILL.md": string(skill)} {
		if !strings.Contains(doc, "hunk breaks --re") {
			t.Errorf("%s does not show hunk breaks --re", name)
		}
	}
}

// hunk breaks has no way to write the tree: breaks.go does not import os,
// and calls nothing that commits a batch.
func TestBreaksHasNoWayToWrite(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "breaks.go", nil, 0)
	must(t, err)
	for _, imp := range file.Imports {
		if p, _ := strconv.Unquote(imp.Path.Value); p == "os" || p == "os/exec" {
			t.Errorf("breaks.go imports %s", p)
		}
	}
	ast.Inspect(file, func(n ast.Node) bool {
		if call, ok := n.(*ast.CallExpr); ok {
			if sel, ok := call.Fun.(*ast.SelectorExpr); ok && slices.Contains([]string{"Run", "Commit", "Rollback", "Apply"}, sel.Sel.Name) {
				t.Errorf("breaks.go calls %s at %s", sel.Sel.Name, fset.Position(call.Pos()))
			}
		}
		return true
	})
}

// FuzzBreaks gives hunk breaks any file, pattern and replacement. It refuses,
// at 1 or 2 with the refusal on both streams, or it prints a set that --each
// takes whole: as many patches as it counted, each applying alone.
func FuzzBreaks(f *testing.F) {
	f.Add([]byte(zigFile), "seed", "0", false)
	f.Add([]byte(zigFile), `seed(\s*[^\s:]|$)`, "0$1", true)
	f.Add([]byte("a\r\nseed\r\nb\r\n"), "^seed$", "0", false)
	f.Add([]byte("a\nb\nseed\r\nc\n"), "seed", "0", false)
	f.Add([]byte("@@ new\nseed\n@@ new\n"), "seed", "0", false)
	f.Add([]byte("HUNKK\nseed\nHUNKK\n"), "seed", "0", false)
	f.Add([]byte("seed\nseed\nseed\n"), "", "x", true)
	f.Add([]byte("seed"), "e*", "$$", true)
	f.Add([]byte("\xff\x00seed\n\n\n"), ".", "\n", false)
	reCount := regexp.MustCompile(`^f\.txt: (\d+) patch`)
	f.Fuzz(func(t *testing.T, file []byte, re, with string, eachMatch bool) {
		if len(file) > 1<<12 || len(re) > 64 || len(with) > 64 {
			t.Skip()
		}
		root := cliTree(t, nil)
		must(t, os.WriteFile(filepath.Join(root, "f.txt"), file, 0o644))
		args := []string{"--re", re, "--with", with, "f.txt"}
		if eachMatch {
			args = append(args, "--each-match")
		}
		code, out, errOut := breaksCLI(t, root, args...)
		switch code {
		case exitUsage, exitNoMatch:
			if !strings.Contains(errOut, "hunk breaks: ") || !strings.Contains(out, "@@ end refused by hunk breaks: ") {
				t.Fatalf("exit %d without the refusal on both streams: %q %q", code, out, errOut)
			}
			return
		case exitOK:
		default:
			t.Fatalf("exit %d: %q", code, errOut)
		}
		m := reCount.FindStringSubmatch(errOut)
		if m == nil {
			t.Fatalf("exit 0 and no count: %q", errOut)
		}
		set := filepath.Join(t.TempDir(), "set.hunk")
		must(t, os.WriteFile(set, []byte(out), 0o644))
		code, o, e := runCLI(t, root, []string{"--dry-run", "--try", "true", "--each", set}, "")
		if want := "\n" + m[1] + " patch"; code != exitOK || !strings.Contains("\n"+o, want) {
			t.Fatalf("--each does not take the %s patches of the set: exit %d\n%s%s\nthe set:\n%s", m[1], code, o, e, out)
		}
	})
}
