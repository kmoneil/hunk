package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// A modified file that rollback leaves alone, because something rewrote it
// after hunk did, gets the patch that takes the batch's edits back out of it
// (#197): written to the temporary directory, named under the file's block
// with the command that applies it, and in --json as "undo". Applied, it takes
// out what hunk wrote and leaves what the other writer did, or is refused,
// nothing written, where the other writer changed the text hunk wrote.

var (
	undoLine = regexp.MustCompile(`(?m)^  To take the patch back out of it as it is now: hunk (.*) -f (\S+)$`)
	undoName = regexp.MustCompile(`^hunk-undo-\d+\.hunk$`)
)

// undoPlaceholder stands for an undo's path in what runCLI returns, and
// rootPlaceholder for the tree's in the command that applies it.
const (
	undoPlaceholder = "$TMPDIR/hunk-undo-N.hunk"
	rootPlaceholder = "$ROOT"
)

// hideUndo checks every undo a report names and puts undoPlaceholder where its
// name was, which is random, and rootPlaceholder where the tree's was in the
// command, so that a golden can hold the line.
func hideUndo(t *testing.T, root, s string) string {
	t.Helper()
	return undoLine.ReplaceAllStringFunc(s, func(m string) string {
		sub := undoLine.FindStringSubmatch(m)
		checkUndo(t, unquoteShell(sub[2]))
		args := strings.Replace(sub[1], "--root "+shellQuote(root), "--root "+rootPlaceholder, 1)
		return "  To take the patch back out of it as it is now: hunk " + args + " -f " + undoPlaceholder
	})
}

// unquoteShell is a word shellQuote wrote, as it was.
func unquoteShell(s string) string {
	if len(s) >= 2 && s[0] == '\'' && s[len(s)-1] == '\'' {
		return strings.ReplaceAll(s[1:len(s)-1], `'\''`, `'`)
	}
	return s
}

// checkUndo is an undo as it has to be: in the temporary directory, named
// hunk-undo-N.hunk, and its owner's alone where there are modes, since it
// holds the file's text.
func checkUndo(t *testing.T, path string) {
	t.Helper()
	if filepath.Dir(path) != filepath.Clean(os.TempDir()) || !undoName.MatchString(filepath.Base(path)) {
		t.Errorf("the undo is %s, which is not a hunk-undo-N.hunk in %s", path, os.TempDir())
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Errorf("the report names %s as the undo: %v", path, err)
		return
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Errorf("%s is %04o, want 0600: it holds the file's text", path, info.Mode().Perm())
	}
}

// undoReport is the part of a --json report that names files left alone,
// under --try, --verify and --each alike.
type undoReport struct {
	Exit int `json:"exit"`
	Try  *struct {
		NotRestored []jsonRestore `json:"not_restored"`
	} `json:"try"`
	Verify *struct {
		NotRestored []jsonRestore `json:"not_restored"`
	} `json:"verify"`
	Each *struct {
		Patches []struct {
			NotRestored []jsonRestore `json:"not_restored"`
		} `json:"patches"`
	} `json:"each"`
}

// leftAlone is every file the report names as left alone.
func (r undoReport) leftAlone() []jsonRestore {
	var out []jsonRestore
	if r.Try != nil {
		out = append(out, r.Try.NotRestored...)
	}
	if r.Verify != nil {
		out = append(out, r.Verify.NotRestored...)
	}
	if r.Each != nil {
		for _, p := range r.Each.Patches {
			out = append(out, p.NotRestored...)
		}
	}
	return out
}

// jsonUndos runs hunk with args and --json in root and gives what it named.
func jsonUndos(t *testing.T, root string, args []string, patch string) undoReport {
	t.Helper()
	code, out, errOut := keepCLI(t, root, append([]string{"--json"}, args...), patch)
	var r undoReport
	if err := json.Unmarshal([]byte(out), &r); err != nil {
		t.Fatalf("exit %d, --json did not parse: %v\n%s\n%s", code, err, out, errOut)
	}
	if r.Exit != code {
		t.Errorf("exit %d, and --json says %d", code, r.Exit)
	}
	return r
}

type undoCase struct {
	name  string
	files map[string]string
	patch string
	args  []string // --try or --verify and its command, the other writer
	// undos is how many files get one, and apply the exit of applying each.
	undos, apply int
	// after is the tree once every undo is applied, or as it is left where
	// there is none.
	after map[string]string
}

const (
	threeLines = "one\ntwo\nthree\n"
	theBreak   = "@@ file f.txt\n@@ old\ntwo\n@@ new\nTWO (the break)\n"
	addFour    = "printf 'four\\n' >> f.txt"
)

func runUndoCases(t *testing.T, cases []undoCase) {
	t.Helper()
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			// The text, the line hidden once checked.
			root := cliTree(t, c.files)
			code, _, errOut := runCLI(t, root, c.args, c.patch)
			if code != exitRollbackFailed {
				t.Fatalf("exit %d, want 4\n%s", code, errOut)
			}
			if n := strings.Count(errOut, "To take the patch back out of it as it is now: hunk --root "+rootPlaceholder+" -f "+undoPlaceholder+"\n"); n != c.undos {
				t.Errorf("%d undo lines, want %d\n%s", n, c.undos, errOut)
			}
			if strings.Contains(errOut, "could not be written") {
				t.Errorf("an undo could not be written\n%s", errOut)
			}

			// Again for --json, whose paths are what is applied.
			root = cliTree(t, c.files)
			var undos []*jsonInverse
			for _, n := range jsonUndos(t, root, c.args, c.patch).leftAlone() {
				if n.UndoError != "" {
					t.Errorf("%s: undo_error %q", n.Path, n.UndoError)
				}
				if n.Undo != nil {
					undos = append(undos, n.Undo)
				}
			}
			if len(undos) != c.undos {
				t.Fatalf("%d undos in --json, want %d", len(undos), c.undos)
			}
			for _, u := range undos {
				checkUndo(t, u.Path)
				if want := []string{"--root", root, "-f", u.Path}; !slices.Equal(u.Args, want) {
					t.Errorf("args %q, want %q", u.Args, want)
				}
				before := snapshot(t, root)
				var out, errOut bytes.Buffer
				if code := cli(u.Args, strings.NewReader(""), &out, &errOut); code != c.apply {
					t.Errorf("applying %s: exit %d, want %d\n%s%s", u.Path, code, c.apply, out.String(), errOut.String())
				}
				if c.apply != exitOK {
					assertUnchanged(t, root, before)
				}
			}
			if got := treeOf(t, root); !maps.Equal(got, c.after) {
				t.Errorf("tree: %s", strings.Join(treeDiff(c.after, got), "; "))
			}
		})
	}
}

func TestAModifiedFileLeftAloneGetsAnUndo(t *testing.T) {
	f := map[string]string{"f.txt": threeLines}
	withFour := map[string]string{"f.txt": threeLines + "four\n"}
	runUndoCases(t, []undoCase{
		{
			name:  "#197 as filed: --try, another writer adds a line after the break",
			files: f, patch: theBreak, args: []string{"--try", addFour},
			undos: 1, apply: exitOK, after: withFour,
		},
		{
			name:  "a --verify that rolls back",
			files: f, patch: theBreak, args: []string{"--verify", addFour + "; false"},
			undos: 1, apply: exitOK, after: withFour,
		},
		{
			name:  "the other writer changed the line the patch wrote: the undo is refused, and writes nothing",
			files: f, patch: theBreak, args: []string{"--try", "printf 'one\\nTWO (theirs)\\nthree\\n' > f.txt"},
			undos: 1, apply: exitNoMatch, after: map[string]string{"f.txt": "one\nTWO (theirs)\nthree\n"},
		},
		{
			name:  "a deletion, undone by the lines around it",
			files: f, patch: "@@ file f.txt\n@@ old\ntwo\n\n@@ new\n", args: []string{"--try", addFour},
			undos: 1, apply: exitOK, after: withFour,
		},
		{
			name:  "every copy of an @@ old x2",
			files: map[string]string{"f.txt": "a\nb\na\n"}, patch: "@@ file f.txt\n@@ old x2\na\n@@ new\nA\n", args: []string{"--try", addFour},
			undos: 1, apply: exitOK, after: map[string]string{"f.txt": "a\nb\na\nfour\n"},
		},
		{
			name:  "an @@ re",
			files: f, patch: "@@ file f.txt\n@@ re x2\nt(wo|hree)\n@@ new\nT$1\n", args: []string{"--try", addFour},
			undos: 1, apply: exitOK, after: withFour,
		},
		{
			name:  "an @@ append, the other writer at the top",
			files: f, patch: "@@ append f.txt\nadded\n", args: []string{"--try", "printf 'zero\\n' > t; cat f.txt >> t; cat t > f.txt; rm t"},
			undos: 1, apply: exitOK, after: map[string]string{"f.txt": "zero\n" + threeLines},
		},
		{
			name:  "an @@ prepend, the other writer at the end",
			files: f, patch: "@@ prepend f.txt\nadded\n", args: []string{"--try", addFour},
			undos: 1, apply: exitOK, after: withFour,
		},
		{
			name:  "two files, each with its own, each taking out only its own",
			files: map[string]string{"a.txt": "a\n", "b.txt": "b\n"},
			patch: "@@ file a.txt\n@@ old\na\n@@ new\nA\n@@ file b.txt\n@@ old\nb\n@@ new\nB\n",
			args:  []string{"--try", "printf 'x\\n' >> a.txt; printf 'y\\n' >> b.txt"},
			undos: 2, apply: exitOK, after: map[string]string{"a.txt": "a\nx\n", "b.txt": "b\ny\n"},
		},
		{
			// The replay of one file's undo looks at that file alone: the
			// other is back as it was, and the undo does not touch it.
			name:  "of two files, the one put back gets none, and the other's leaves it be",
			files: map[string]string{"a.txt": "a\n", "b.txt": "b\n"},
			patch: "@@ file a.txt\n@@ old\na\n@@ new\nA\n@@ file b.txt\n@@ old\nb\n@@ new\nB\n",
			args:  []string{"--try", "printf 'y\\n' >> b.txt"},
			undos: 1, apply: exitOK, after: map[string]string{"a.txt": "a\n", "b.txt": "b\ny\n"},
		},
	})
}

// Where taking the batch back out would need more than replacing the text it
// wrote, no undo is written: a create's is its text taken out and a delete,
// which deletes the other writer's text with it (t120), and a delete's is a
// create, which the file now there refuses. The block is as it was.
func TestNoUndoWhereItWouldNeedMoreThanReplacements(t *testing.T) {
	f := map[string]string{"f.txt": threeLines}
	runUndoCases(t, []undoCase{
		{
			name:  "a file the batch created",
			files: f, patch: "@@ create n.txt\nnew\n\n", args: []string{"--try", "printf 'theirs\\n' >> n.txt"},
			after: map[string]string{"f.txt": threeLines, "n.txt": "new\ntheirs\n"},
		},
		{
			name:  "a file the batch deleted, made again",
			files: f, patch: "@@ delete f.txt\n", args: []string{"--try", "printf 'theirs\\n' > f.txt"},
			after: map[string]string{"f.txt": "theirs\n"},
		},
		{
			name:  "a file the batch emptied, undone by a delete and a create",
			files: f, patch: "@@ file f.txt\n@@ old\n" + threeLines + "\n@@ new\n", args: []string{"--try", addFour},
			after: map[string]string{"f.txt": "four\n"},
		},
		{
			name:  "a file the batch deleted and made again",
			files: f, patch: "@@ delete f.txt\n@@ create f.txt\nnew\n\n", args: []string{"--try", addFour},
			after: map[string]string{"f.txt": "new\nfour\n"},
		},
		{
			name:  "a file whose change a later hunk took back: nothing to take out",
			files: f, patch: theBreak + "@@ old\nTWO (the break)\n@@ new\ntwo\n", args: []string{"--try", addFour},
			after: map[string]string{"f.txt": threeLines + "four\n"},
		},
	})
}

// The undo is applied with what the batch was: its marker, and its root as
// the caller gave it, a relative one included, so that its paths lead where
// the batch's did.
func TestAnUndoCarriesTheBatchsFlags(t *testing.T) {
	t.Run("--marker", func(t *testing.T) {
		root := cliTree(t, map[string]string{"f.txt": threeLines})
		r := jsonUndos(t, root, []string{"--marker", "%%", "--try", addFour}, strings.ReplaceAll(theBreak, "@@", "%%"))
		n := r.leftAlone()
		if len(n) != 1 || n[0].Undo == nil {
			t.Fatalf("left alone %+v", n)
		}
		want := []string{"--root", root, "--marker", "%%", "-f", n[0].Undo.Path}
		if !slices.Equal(n[0].Undo.Args, want) {
			t.Fatalf("args %q, want %q", n[0].Undo.Args, want)
		}
		var out, errOut bytes.Buffer
		if code := cli(n[0].Undo.Args, strings.NewReader(""), &out, &errOut); code != exitOK {
			t.Fatalf("exit %d\n%s", code, errOut.String())
		}
		if b, _ := os.ReadFile(filepath.Join(root, "f.txt")); string(b) != threeLines+"four\n" {
			t.Errorf("f.txt = %q", b)
		}
	})

	t.Run("a relative --root", func(t *testing.T) {
		parent := t.TempDir()
		must(t, os.Mkdir(filepath.Join(parent, "tree"), 0o755))
		must(t, os.WriteFile(filepath.Join(parent, "tree", "f.txt"), []byte(threeLines), 0o644))
		t.Chdir(parent)
		var out, errOut bytes.Buffer
		code := cli([]string{"--root", "tree", "--try", addFour}, strings.NewReader(theBreak), &out, &errOut)
		m := undoLine.FindStringSubmatch(errOut.String())
		if code != exitRollbackFailed || m == nil || m[1] != "--root tree" {
			t.Fatalf("exit %d, undo %q\n%s", code, m, errOut.String())
		}
		out.Reset()
		errOut.Reset()
		if code := cli([]string{"--root", "tree", "-f", unquoteShell(m[2])}, strings.NewReader(""), &out, &errOut); code != exitOK {
			t.Fatalf("exit %d\n%s", code, errOut.String())
		}
		if b, _ := os.ReadFile(filepath.Join(parent, "tree", "f.txt")); string(b) != threeLines+"four\n" {
			t.Errorf("f.txt = %q", b)
		}
	})
}

// Under --each the line of the patch that stopped the run names the undo, and
// --json has it on that patch.
func TestEachNamesTheUndo(t *testing.T) {
	cmd := `[ "$HUNK_PATCH" = base ] && exit 0; ` + addFour + `; exit 1`
	t.Run("the text", func(t *testing.T) {
		root := cliTree(t, map[string]string{"f.txt": threeLines})
		set := filepath.Join(t.TempDir(), "set.hunk")
		must(t, os.WriteFile(set, []byte(theBreak), 0o644))
		code, _, errOut := runCLI(t, root, []string{"--try", cmd, "--each", set}, "")
		if code != exitRollbackFailed {
			t.Fatalf("exit %d\n%s", code, errOut)
		}
		want := "  hunk did not write its original bytes back, and keeps no copy of them.\n" +
			"  To take the patch back out of it as it is now: hunk --root " + rootPlaceholder + " -f " + undoPlaceholder + "\n"
		if !strings.Contains(errOut, want) {
			t.Errorf("stderr %q, want it to hold %q", errOut, want)
		}
	})
	t.Run("--json, and the undo applies", func(t *testing.T) {
		root := cliTree(t, map[string]string{"f.txt": threeLines})
		set := filepath.Join(t.TempDir(), "set.hunk")
		must(t, os.WriteFile(set, []byte(theBreak), 0o644))
		n := jsonUndos(t, root, []string{"--try", cmd, "--each", set}, "").leftAlone()
		if len(n) != 1 || n[0].Undo == nil {
			t.Fatalf("left alone %+v", n)
		}
		var out, errOut bytes.Buffer
		if code := cli(n[0].Undo.Args, strings.NewReader(""), &out, &errOut); code != exitOK {
			t.Fatalf("exit %d\n%s", code, errOut.String())
		}
		if b, _ := os.ReadFile(filepath.Join(root, "f.txt")); string(b) != threeLines+"four\n" {
			t.Errorf("f.txt = %q", b)
		}
	})
}

// Each way the undo cannot be written is said in its place, in the text and
// in --json's undo_error, and the exit is still 4: the file is as it was
// either way.
func TestAnUndoThatCannotBeWritten(t *testing.T) {
	boom := errors.New("no space left on device")
	for _, c := range []struct {
		name   string
		files  map[string]string
		patch  string
		create func(name string) func(string) (keptFile, error)
		// says reads on from "The patch to take it back out could not be
		// written ", NAME standing for the file the create made.
		says string
	}{
		{
			name: "the file cannot be made", files: map[string]string{"f.txt": threeLines}, patch: theBreak,
			create: func(string) func(string) (keptFile, error) {
				return func(string) (keptFile, error) {
					return nil, &os.PathError{Op: "open", Path: "x", Err: os.ErrPermission}
				}
			},
			says: "in TMPDIR: permission denied",
		},
		{
			name: "a write fails, and the part written is removed", files: map[string]string{"f.txt": threeLines}, patch: theBreak,
			create: func(name string) func(string) (keptFile, error) {
				return func(string) (keptFile, error) {
					f, err := os.Create(name)
					return &failingFile{File: f, writeErr: boom}, err
				}
			},
			says: "in NAME: no space left on device",
		},
		{
			name: "a close fails", files: map[string]string{"f.txt": threeLines}, patch: theBreak,
			create: func(name string) func(string) (keptFile, error) {
				return func(string) (keptFile, error) {
					f, err := os.Create(name)
					return &failingFile{File: f, closeErr: boom}, err
				}
			},
			says: "in NAME: no space left on device",
		},
		{
			name: "every marker is a directive in the text it quotes", files: map[string]string{"d.md": markerBlock() + "v\n" + markerBlock() + "w\n"},
			patch: "@@ file d.md\n@@ old\nw\n@@ new\nv\n",
			says:  "because the files hold lines that read as directives under every marker from @@ to @@@@@@@@@",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			name := filepath.Join(t.TempDir(), "hunk-undo-1.hunk")
			if c.create != nil {
				orig := createKept
				t.Cleanup(func() { createKept = orig })
				createKept = c.create(name)
			}
			says := strings.NewReplacer("TMPDIR", os.TempDir(), "NAME", name).Replace(c.says)
			for path := range c.files {
				args := []string{"--try", "printf 'x\\n' >> " + path}

				root := cliTree(t, c.files)
				code, _, errOut := keepCLI(t, root, args, c.patch)
				want := "  hunk did not write its original bytes back, and keeps no copy of them.\n" +
					"  The patch to take it back out could not be written " + says + ".\n"
				if code != exitRollbackFailed || !strings.HasSuffix(errOut, want) {
					t.Errorf("exit %d, stderr %q, want it to end %q", code, errOut, want)
				}
				if strings.Contains(errOut, "To take the patch back out") {
					t.Errorf("an undo is named\n%s", errOut)
				}
				if _, err := os.Stat(name); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("the undo that could not be written is still there: %v", err)
				}

				root = cliTree(t, c.files)
				n := jsonUndos(t, root, args, c.patch).leftAlone()
				if len(n) != 1 || n[0].Undo != nil || n[0].UndoError != "the patch to take it back out could not be written "+says {
					t.Errorf("left alone %+v", n)
				}
			}
		})
	}
}

func markerBlock() string {
	var b strings.Builder
	for i := range markerTries {
		b.WriteString(DefaultMarker + strings.Repeat("@", i) + " old\n")
	}
	return b.String()
}

// withoutControls is text with every control character taken out but tab and
// newline: C0, DEL, C1, and a lone byte 0x80 to 0x9F that is not part of a
// UTF-8 sequence. A line that is a directive once they are gone is refused
// under that marker, "the line would be the directive ... but for U+0003", so
// it takes the marker as a line that begins with it does (#211, #220). Written
// from unicode.IsControl rather than from the parser's own test, so that the
// property does not borrow the code it checks.
func withoutControls(text []byte) []byte {
	out := make([]byte, 0, len(text))
	for len(text) > 0 {
		r, w := utf8.DecodeRune(text)
		lone := r == utf8.RuneError && w == 1 && text[0] >= 0x80 && text[0] <= 0x9f
		if !lone && (r == '\t' || r == '\n' || !unicode.IsControl(r)) {
			out = append(out, text[:w]...)
		}
		text = text[w:]
	}
	return out
}

// TestWithoutControls is the property's reading of a control character, which
// has to agree with the parser's (isControlAt) for the property to know a
// refusal by the input.
func TestWithoutControls(t *testing.T) {
	for _, c := range []struct{ name, in, want string }{
		{"no control", "@@ old\nabc", "@@ old\nabc"},
		{"a C0 among the @s, the nightly's", "@@@@\x03@@@@@ old", "@@@@@@@@@ old"},
		{"a form feed, the other find", "@@@@\f@@@@@ old v", "@@@@@@@@@ old v"},
		{"tab and newline stay", "a\tb\nc", "a\tb\nc"},
		{"a CR goes, as a control", "a\rb\r\n", "ab\n"},
		{"DEL", "@\x7f@", "@@"},
		{"a C1 code point", "@\xc2\x85@", "@@"},
		{"a lone C1 byte", "@\x85@", "@@"},
		{"a lone byte above C1 stays", "@\xa0@", "@\xa0@"},
		{"a character whose sequence holds 0x80 stays", "@\xc4\x80@", "@\xc4\x80@"},
		{"é stays", "caf\xc3\xa9", "caf\xc3\xa9"},
		{"empty", "", ""},
	} {
		if got := string(withoutControls([]byte(c.in))); got != c.want {
			t.Errorf("%s: withoutControls(%q) = %q, want %q", c.name, c.in, got, c.want)
		}
	}
	// Each byte or character the parser calls a control, the property drops,
	// and the rest it keeps.
	for r := rune(0); r < 0x100; r++ {
		s := string(r)
		_, isCtl := isControlAt(s, 0)
		dropped := len(withoutControls([]byte(s))) == 0
		if r != '\t' && r != '\n' && dropped != isCtl {
			t.Errorf("U+%04X: dropped %v, the parser's control %v", r, dropped, isCtl)
		}
		if r >= 0x80 {
			b := []byte{byte(r)}
			_, isCtl = isControlAt(string(b), 0)
			if dropped = len(withoutControls(b)) == 0; dropped != isCtl {
				t.Errorf("byte 0x%02X: dropped %v, the parser's control %v", r, dropped, isCtl)
			}
		}
	}
}

// The replay is what refuses an undo that does not put the file back:
// unreachable from a batch, so the file's bytes before it are changed here
// after it validated.
func TestAnUndoThatDoesNotReplayIsABug(t *testing.T) {
	tree, _ := fixture(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"})
	x := NewTxn(tree, Options{})
	x.inverseMarker, x.undoLeftAlone = DefaultMarker, true
	p := &Patch{Hunks: []Hunk{
		{Op: OpReplace, Path: "a.txt", Line: 1, Count: 1, Old: []byte("a"), New: []byte("A")},
		{Op: OpReplace, Path: "b.txt", Line: 2, Count: 1, Old: []byte("b"), New: []byte("B")},
	}}
	must(t, x.Load(p))
	if f := x.Validate(p); len(f) > 0 {
		t.Fatal(f)
	}
	a, b := x.files[0], x.files[1]
	b.orig = []byte("not b\n")
	if u, err := x.writeUndo(b); u != nil || err != errUndoReplay {
		t.Errorf("b: undo %+v, err %v", u, err)
	}
	want := "the patch to take it back out could not be written because it did not put the file back as it was, which is a bug in hunk"
	if got := jsonRestores([]NotRestored{{Path: "b.txt", UndoErr: errUndoReplay}})[0].UndoError; got != want {
		t.Errorf("undo_error %q, want %q", got, want)
	}
	// The other file's replay is its own, and passes.
	u, err := x.writeUndo(a)
	if err != nil || u == nil {
		t.Fatalf("a: undo %+v, err %v", u, err)
	}
	t.Cleanup(func() { _ = os.Remove(u.Path) })
	t.Run("and none is asked for outside a rollback that can write one", func(t *testing.T) {
		x.undoLeftAlone = false
		if u, err := x.writeUndo(a); u != nil || err != nil {
			t.Errorf("undo %+v, err %v", u, err)
		}
	})
}

// The exit-4 report as the issue filed it.
func TestUndoGolden(t *testing.T) {
	root := cliTree(t, map[string]string{"f.txt": threeLines})
	_, _, errOut := runCLI(t, root, []string{"--try", addFour}, theBreak)
	// The command's time is the machine's.
	golden(t, "cli-try-undo", reTenths.ReplaceAllString(errOut, "(0.0s)"))
}

// Validate records an edit only where it is asked to, and is asked to under
// every rollback that can write an undo: each append to x.edits is under
// recordEdits, never under --inverse-to's own test, which until #197 every one
// was. A new kind of edit recorded the old way would leave its undo empty.
func TestEditsAreRecordedWhereverAnUndoCanBeWritten(t *testing.T) {
	appends := 0
	for _, name := range []string{"apply.go", "regex.go"} {
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, name, nil, 0)
		must(t, err)
		var stack []ast.Node
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return true
			}
			stack = append(stack, n)
			as, ok := n.(*ast.AssignStmt)
			if !ok || len(as.Lhs) != 1 {
				return true
			}
			sel, ok := as.Lhs[0].(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "edits" {
				return true
			}
			appends++
			for i := len(stack) - 1; i >= 0; i-- {
				if is, ok := stack[i].(*ast.IfStmt); ok {
					if !callsRecordEdits(is.Cond) {
						t.Errorf("%s: x.edits is appended to under an if whose condition is not x.recordEdits()", fset.Position(as.Pos()))
					}
					return true
				}
			}
			t.Errorf("%s: x.edits is appended to under no if", fset.Position(as.Pos()))
			return true
		})
	}
	if appends != 3 {
		t.Errorf("%d appends to x.edits, want 3: one each for a whole-file hunk, a replacement and a regex", appends)
	}
}

// callsRecordEdits reports whether cond is x.recordEdits(), alone or as one
// side of an &&.
func callsRecordEdits(cond ast.Expr) bool {
	switch e := cond.(type) {
	case *ast.CallExpr:
		sel, ok := e.Fun.(*ast.SelectorExpr)
		return ok && sel.Sel.Name == "recordEdits"
	case *ast.BinaryExpr:
		return e.Op == token.LAND && (callsRecordEdits(e.X) || callsRecordEdits(e.Y))
	}
	return false
}

// FuzzAnUndoTakesOutOnlyThePatch applies a batch, adds text at the end of the
// file as another writer would, rolls back, and applies the undo rollback
// wrote. Every input ends one of three ways: the file put back, since it
// holds its original bytes again; an undo refused, nothing written; or an
// undo that leaves exactly the original with the other writer's text after
// it. Without a carriage return anywhere, that is byte for byte; with one,
// --eol auto may write the line endings the file has most of by then. back
// adds a hunk that puts b back to a, which can take the change back whole.
func FuzzAnUndoTakesOutOnlyThePatch(f *testing.F) {
	for _, c := range [][5]string{
		{threeLines, "two\n", "TWO (the break)\n", "four\n", ""},
		{"a\nb\na\n", "a", "A", "c\n", ""},
		{"a\nb\n", "b\n", "", "A\n", ""},
		{"x\nX\nx\n", "x", "X", "X", ""},
		{"a\r\nb\r\n", "a", "A", "c\n", "d\r\n"},
		{"@@ old\nv\n@@ old\nw\n", "w", "v", "x\n", "@@ old\n"},
		{"ab", "b", "", "b", ""},
		{"keep", "keep", "kept", "", "k"},
		{"a\n", "a\n", "", "x\n", ""},
	} {
		for end := range byte(3) {
			f.Add([]byte(c[0]), []byte(c[1]), []byte(c[2]), []byte(c[3]), []byte(c[4]), end, false)
		}
		f.Add([]byte(c[0]), []byte(c[1]), []byte(c[2]), []byte(c[3]), []byte(c[4]), byte(0), true)
	}
	f.Add([]byte(markerBlock()+"v\n"+markerBlock()+"w\n"), []byte("w"), []byte("v"), []byte("x\n"), []byte(""), byte(0), false)
	// Every marker but the last is taken, so the undo is written under the
	// last one, which a search that stopped a marker short would refuse.
	short := strings.TrimSuffix(markerBlock(), DefaultMarker+strings.Repeat("@", markerTries-1)+" old\n")
	f.Add([]byte(short+"v\n"+short+"w\n"), []byte("w"), []byte("v"), []byte("x\n"), []byte(""), byte(0), false)
	// #205, the nightly's find: back turned every space into @ and then every
	// @ into a space, and between the two the file held a line beginning with
	// nine @s, which the undo of the first quotes. Neither the file before the
	// batch nor after it held one.
	f.Add([]byte("@@@@@@ old\n@@@@@@@@ old\n@@ old\n@@@@ old"), []byte(" "), []byte("@"), []byte("0"), []byte(""), byte(30), true)
	// #211 and #220, the nightly's finds: each marker to the eighth begins a
	// line, and the ninth is in a line but for a control character among its
	// @s, which the parser refuses as a directive with one stuck in it.
	f.Add([]byte("@@@@old\n@@@@@old \n@@@@\x03@@@@@ old\n@@o\n@@@old 0\n@@@@@@old\n@@@@@@@old\n@@@@@@@@old"), []byte("o"), []byte("0"), []byte("0"), []byte("0"), byte('Z'), true)
	f.Add([]byte("@@@@\f@@@@@ old v\n@@A\n@@@@old\n@@@@@old\n@@@@@@old\n@@@@@@@old\n@@@@@@@@old\n@@@old"), []byte("@"), []byte("A"), []byte("0"), []byte(""), byte(0), false)
	f.Fuzz(func(t *testing.T, start, a, b, more, d []byte, end byte, back bool) {
		var hunks []Hunk
		between := start // the file as a leaves it, before back
		if n := bytes.Count(start, a); len(a) > 0 && n > 0 {
			hunks = append(hunks, Hunk{Op: OpReplace, Path: "a.txt", Line: 1, Count: n, Old: a, New: b})
			between = bytes.Replace(start, a, b, n)
			if m := bytes.Count(between, b); back && len(b) > 0 && m > 0 {
				hunks = append(hunks, Hunk{Op: OpReplace, Path: "a.txt", Line: 2, Count: m, Old: b, New: a})
			}
		}
		switch end % 3 {
		case 1:
			hunks = append(hunks, Hunk{Op: OpAppend, Path: "a.txt", Line: 2, Body: d})
		case 2:
			hunks = append(hunks, Hunk{Op: OpPrepend, Path: "a.txt", Line: 2, Body: d})
		}
		if len(hunks) == 0 {
			return
		}
		if len(more) == 0 {
			more = []byte("x")
		}
		tree, root := fixture(t, map[string]string{"a.txt": string(start)})
		name := filepath.Join(root, "a.txt")
		x := NewTxn(tree, Options{})
		x.inverseMarker, x.undoLeftAlone = DefaultMarker, true
		if _, err := x.Run(&Patch{Hunks: hunks}); err != nil {
			return // the batch itself was refused
		}
		wrote, err := os.ReadFile(name)
		must(t, err)
		out, err := os.OpenFile(name, os.O_WRONLY|os.O_APPEND, 0)
		must(t, err)
		_, err = out.Write(more)
		must(t, out.Close())
		must(t, err)
		theirs := slices.Concat(wrote, more)

		_, left, _, _ := x.Rollback(false)
		now, err := os.ReadFile(name)
		must(t, err)
		switch {
		case !x.files[0].committed:
			// A batch that changed nothing wrote nothing, and has nothing to
			// put back.
			if len(left) > 0 || !bytes.Equal(now, theirs) {
				t.Fatalf("nothing written, and left %+v, a.txt %q, theirs %q", left, now, theirs)
			}
			return
		case len(left) == 0:
			// Only a file holding its original bytes again is put back.
			if !bytes.Equal(theirs, start) || !bytes.Equal(now, start) {
				t.Fatalf("put back: a.txt is %q, theirs %q, start %q", now, theirs, start)
			}
			return
		}
		if len(left) != 1 || !bytes.Equal(now, theirs) {
			t.Fatalf("left %+v, a.txt %q, theirs %q", left, now, theirs)
		}
		n := left[0]
		if n.UndoErr != nil {
			// Known by the input, not by the words: every marker up to the
			// last one tried has to begin a line the undo would quote: a line
			// of the file before the batch, after it, or as a leaves it, which
			// the undo of a quotes when back has changed it since. The file
			// before an append or a prepend is wrote without the lines it adds.
			// A line begins with a marker once its control characters are out
			// (#211, #220).
			last := []byte("\n" + DefaultMarker + strings.Repeat("@", markerTries-1))
			if !bytes.Contains(withoutControls(slices.Concat([]byte("\n"), start, []byte("\n"), between, []byte("\n"), wrote)), last) {
				t.Fatalf("no undo: %v", n.UndoErr)
			}
			return
		}
		// One where the batch changed the file, read from the bytes rather
		// than asked of changedByBatch, and its undo is all replacements.
		wantOne := !bytes.Equal(wrote, start)
		for _, h := range x.fileUndo(x.files[0]) {
			wantOne = wantOne && h.Op == OpReplace
		}
		if (n.Undo != nil) != wantOne {
			t.Fatalf("undo %+v, want one: %v", n.Undo, wantOne)
		}
		if n.Undo == nil {
			return
		}
		defer func() { _ = os.Remove(n.Undo.Path) }()
		src, err := os.ReadFile(n.Undo.Path)
		must(t, err)
		marker, uopt := DefaultMarker, Options{}
		for i, arg := range n.Undo.Args {
			switch arg {
			case "--marker":
				marker = n.Undo.Args[i+1]
			case "strict":
				uopt.EOL = EOLStrict
			}
		}
		p, err := Parse(src, marker)
		if err != nil {
			t.Fatalf("the undo does not parse: %v\n%q", err, src)
		}
		_, err = NewTxn(tree, uopt).Run(p)
		after, rerr := os.ReadFile(name)
		must(t, rerr)
		var ve *ValidationError
		switch {
		case errors.As(err, &ve):
			if !bytes.Equal(after, theirs) {
				t.Fatalf("refused, and a.txt is %q, was %q", after, theirs)
			}
		case err != nil:
			t.Fatalf("the undo failed otherwise: %v\n%q", err, src)
		case !bytes.ContainsRune(theirs, '\r') && !bytes.ContainsRune(start, '\r') && !bytes.Equal(after, slices.Concat(start, more)):
			t.Fatalf("a.txt is %q, want %q\nundo %q", after, slices.Concat(start, more), src)
		}
	})
}
