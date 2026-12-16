package main

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// short is how the text of an --each run names a patch file a test made
// (#200): the tests put every patch of a run in one directory of their own,
// by an absolute path, which the run says once and leaves out of each name.
func short(p string) string {
	return filepath.Base(p)
}

// headingLine is the line that says that directory, where p is one of the
// patches in it.
func headingLine(p string) string {
	return "patches in " + filepath.Dir(p) + string(filepath.Separator) + "\n"
}

// withoutHeading is s without the line that says the directory, for a test
// that reads every line as a patch's or the summary.
func withoutHeading(s string) string {
	if !strings.HasPrefix(s, "patches in ") {
		return s
	}
	_, rest, _ := strings.Cut(s, "\n")
	return rest
}

// sharedDir is the directory every patch shares where each was named by an
// absolute path, and nothing where one was not, or where they share only the
// root.
func TestSharedDir(t *testing.T) {
	base := t.TempDir()
	sep := string(filepath.Separator)
	in := func(parts ...string) string { return filepath.Join(append([]string{base}, parts...)...) }
	for _, c := range []struct {
		name  string
		names []string
		want  string
	}{
		{"one file", []string{in("set.hunk")}, base + sep},
		{"files in one directory", []string{in("a.hunk"), in("b.hunk")}, base + sep},
		{"files in two directories under one", []string{in("x", "a.hunk"), in("y", "b.hunk")}, base + sep},
		{"one directory a prefix of another's name", []string{in("ab", "a.hunk"), in("abc", "b.hunk")}, base + sep},
		{"the same file twice", []string{in("a.hunk"), in("a.hunk")}, base + sep},
		{"one named relative", []string{in("a.hunk"), "b.hunk"}, ""},
		{"every one named relative", []string{"breaks/a.hunk", "breaks/b.hunk"}, ""},
		{"none", nil, ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := sharedDir(c.names); got != c.want {
				t.Errorf("sharedDir(%q) = %q, want %q", c.names, got, c.want)
			}
		})
	}
	t.Run("only the root", func(t *testing.T) {
		root := filepath.VolumeName(base) + sep
		if got := sharedDir([]string{root + "a.hunk", root + "b.hunk"}); got != "" {
			t.Errorf("sharedDir = %q, want none", got)
		}
		if got := sharedDir([]string{filepath.Join(root, "x", "a.hunk"), filepath.Join(root, "y", "b.hunk")}); got != "" {
			t.Errorf("sharedDir under two top directories = %q, want none", got)
		}
	})
}

// namesFixture is a tree and a set of two patches in a directory of their own,
// and a log every run's HUNK_PATCH goes to.
func namesFixture(t *testing.T, dir string) (root, set, log string) {
	t.Helper()
	root = cliTree(t, map[string]string{"f.txt": "ok\n"})
	must(t, os.MkdirAll(dir, 0o755))
	set = filepath.Join(dir, "breaks.hunk")
	must(t, os.WriteFile(set, []byte("@@ patch one\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken\n"+
		"@@ patch two\n@@ file f.txt\n@@ old\nok\n@@ new\nbroken too\n"), 0o644))
	return root, set, filepath.Join(t.TempDir(), "log")
}

func TestEachSaysTheSharedDirectoryOnce(t *testing.T) {
	t.Run("#200 as filed: a set by its absolute path", func(t *testing.T) {
		dir := t.TempDir()
		root, set, log := namesFixture(t, dir)
		code, out, errOut := runCLI(t, root, []string{"--try", fmt.Sprintf(`echo "$HUNK_PATCH" >> '%s'; grep -qx ok f.txt`, log), "--each", set}, "")
		want := "patches in " + dir + string(filepath.Separator) + "\n" +
			"tried breaks.hunk:one  the command exited 1 (0.0s)\n" +
			"tried breaks.hunk:two  the command exited 1 (0.0s)\n" + noBuildBlock
		if code != exitOK || reTenths.ReplaceAllString(errOut, "(0.0s)") != want || !strings.HasPrefix(out, "tried 2 patches and put back") {
			t.Errorf("exit %d\nstderr %q\nwant   %q\nstdout %q", code, errOut, want, out)
		}
		// HUNK_PATCH, which a script keys on, keeps the name whole.
		if b, _ := os.ReadFile(log); string(b) != "base\n"+set+":one\n"+set+":two\nbase\n" {
			t.Errorf("HUNK_PATCH was %q", b)
		}
	})

	t.Run("--json keeps every name whole", func(t *testing.T) {
		root, set, _ := namesFixture(t, t.TempDir())
		_, out, _ := runCLI(t, root, []string{"--try", "grep -qx ok f.txt", "--json", "--each", set}, "")
		var r struct {
			Each struct {
				Patches []struct {
					Patch string `json:"patch"`
				} `json:"patches"`
			} `json:"each"`
		}
		must(t, json.Unmarshal([]byte(out), &r))
		if len(r.Each.Patches) != 2 || r.Each.Patches[0].Patch != set+":one" || r.Each.Patches[1].Patch != set+":two" {
			t.Errorf("patches %+v", r.Each.Patches)
		}
	})

	t.Run("patches in two directories under one", func(t *testing.T) {
		dir := t.TempDir()
		root, set, _ := namesFixture(t, filepath.Join(dir, "x"))
		must(t, os.Mkdir(filepath.Join(dir, "y"), 0o755))
		other := writePatch(t, filepath.Join(dir, "y"), "p.hunk", "@@ file f.txt\n@@ old\nok\n@@ new\nnot ok\n")
		_, _, errOut := runCLI(t, root, []string{"--try", "grep -qx ok f.txt", "--each", set, other}, "")
		sep := string(filepath.Separator)
		for _, want := range []string{
			"patches in " + dir + sep + "\n",
			"tried x" + sep + "breaks.hunk:one  ",
			"tried y" + sep + "p.hunk           ",
		} {
			if !strings.Contains(errOut, want) {
				t.Errorf("stderr lacks %q:\n%s", want, errOut)
			}
		}
	})

	t.Run("names typed relative print as typed", func(t *testing.T) {
		dir := t.TempDir()
		root, set, _ := namesFixture(t, filepath.Join(dir, "breaks"))
		t.Chdir(dir)
		rel := filepath.Join("breaks", filepath.Base(set))
		_, _, errOut := runCLI(t, root, []string{"--try", "grep -qx ok f.txt", "--each", rel}, "")
		if strings.Contains(errOut, "patches in") || !strings.Contains(errOut, "tried "+rel+":one  ") {
			t.Errorf("stderr:\n%s", errOut)
		}
	})

	t.Run("one named relative, one absolute: names whole", func(t *testing.T) {
		dir := t.TempDir()
		root, set, _ := namesFixture(t, dir)
		writePatch(t, dir, "p.hunk", "@@ file f.txt\n@@ old\nok\n@@ new\nnot ok\n")
		t.Chdir(dir)
		_, _, errOut := runCLI(t, root, []string{"--try", "grep -qx ok f.txt", "--each", set, "p.hunk"}, "")
		if strings.Contains(errOut, "patches in") || !strings.Contains(errOut, "tried "+set+":one  ") || !strings.Contains(errOut, "tried p.hunk  ") {
			t.Errorf("stderr:\n%s", errOut)
		}
	})

	t.Run("--quiet with nothing to say says nothing, the directory included", func(t *testing.T) {
		root, set, _ := namesFixture(t, t.TempDir())
		code, out, errOut := runCLI(t, root, []string{"--quiet", "--try", "grep -qx ok f.txt", "--each", set}, "")
		if code != exitOK || out != "" || errOut != "" {
			t.Errorf("exit %d, stdout %q, stderr %q", code, out, errOut)
		}
	})

	t.Run("--quiet says the directory before the first line it prints", func(t *testing.T) {
		dir := t.TempDir()
		root, set, _ := namesFixture(t, dir)
		code, _, errOut := runCLI(t, root, []string{"--quiet", "--try", `[ "${HUNK_PATCH##*:}" = two ] || grep -qx ok f.txt`, "--each", set}, "")
		if want := headingLine(set) + "tried breaks.hunk:two  the command exited 0"; code != exitVerifyFailed || !strings.HasPrefix(errOut, want) {
			t.Errorf("exit %d, stderr %q, want it to begin %q", code, errOut, want)
		}
	})

	t.Run("--quiet says it before a stop's story that comes first", func(t *testing.T) {
		// The run with no patch applied changes the tree, so the first patch
		// no longer applies: the story names it before any line has.
		root, set, _ := namesFixture(t, t.TempDir())
		code, _, errOut := runCLI(t, root, []string{"--quiet", "--try", `[ "$HUNK_PATCH" = base ] && { echo changed > f.txt; exit 0; }; grep -qx ok f.txt`, "--each", set}, "")
		if want := headingLine(set) + "hunk: breaks.hunk:one no longer applies"; code != exitNoMatch || !strings.HasPrefix(errOut, want) {
			t.Errorf("exit %d, stderr %q, want it to begin %q", code, errOut, want)
		}
	})

	t.Run("a dry run says it first, on stdout", func(t *testing.T) {
		root, set, _ := namesFixture(t, t.TempDir())
		code, out, _ := runCLI(t, root, []string{"--dry-run", "--try", "true", "--each", set}, "")
		want := headingLine(set) + "breaks.hunk:one  1 hunk, +1 -1\nbreaks.hunk:two  1 hunk, +1 -1\n"
		if code != exitOK || !strings.HasPrefix(out, want) {
			t.Errorf("exit %d, stdout %q, want it to begin %q", code, out, want)
		}
	})

	t.Run("a refusal before the first patch names each whole, and says no directory", func(t *testing.T) {
		root, set, _ := namesFixture(t, t.TempDir())
		must(t, os.WriteFile(filepath.Join(root, "f.txt"), []byte("changed\n"), 0o644))
		code, _, errOut := runCLI(t, root, []string{"--try", "true", "--each", set}, "")
		if code != exitNoMatch || strings.Contains(errOut, "patches in") || !strings.Contains(errOut, "\n"+set+":one:") {
			t.Errorf("exit %d, stderr:\n%s", code, errOut)
		}
	})

	t.Run("the --measure table heads its columns short, and --json's table whole", func(t *testing.T) {
		root, set, _ := namesFixture(t, t.TempDir())
		bench := `echo "BenchF $(wc -c < f.txt) ns/op"`
		_, out, _ := runCLI(t, root, []string{"--measure", "--try", bench, "--each", set}, "")
		if !strings.Contains(out, "  base  breaks.hunk:one  ") || strings.Contains(out, filepath.Dir(set)) {
			t.Errorf("stdout:\n%s", out)
		}
		_, out, _ = runCLI(t, root, []string{"--measure", "--json", "--try", bench, "--each", set}, "")
		var r struct {
			Each struct {
				Table struct {
					Sides []string `json:"sides"`
				} `json:"table"`
			} `json:"each"`
		}
		must(t, json.Unmarshal([]byte(out), &r))
		if s := r.Each.Table.Sides; len(s) != 3 || s[1] != set+":one" {
			t.Errorf("sides %q", s)
		}
	})

	t.Run("a directory's name is shown as a path is, a control character by name", func(t *testing.T) {
		dir := filepath.Join(t.TempDir(), "d\x1bx")
		if err := os.Mkdir(dir, 0o755); err != nil {
			t.Skipf("this filesystem refuses a control character in a name: %v", err)
		}
		root, set, _ := namesFixture(t, dir)
		_, _, errOut := runCLI(t, root, []string{"--try", "grep -qx ok f.txt", "--each", set}, "")
		if want := "patches in " + filepath.Dir(dir) + string(filepath.Separator) + "d<U+001B>x" + string(filepath.Separator) + "\n"; !strings.HasPrefix(errOut, want) {
			t.Errorf("stderr %q, want it to begin %q", errOut, want)
		}
	})
}

// Every name the text prints is the patch's label, or ep.shown(), which is
// built on it, but in the two places that keep it whole on purpose: a
// refusal before the first patch, and --json's one-line stop. A new line that
// printed showControls(ep.name) would bring the directory back into it.
func TestEachTextNamesPatchesByTheirLabel(t *testing.T) {
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, "each.go", nil, 0)
	must(t, err)
	whole := map[string]int{}
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok {
			continue
		}
		ast.Inspect(fn, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok || len(call.Args) != 1 {
				return true
			}
			if id, ok := call.Fun.(*ast.Ident); !ok || id.Name != "showControls" {
				return true
			}
			if sel, ok := call.Args[0].(*ast.SelectorExpr); ok && sel.Sel.Name == "name" {
				whole[fn.Name.Name]++
			}
			return true
		})
	}
	if want := map[string]int{"eachRefused": 2, "eachStopReason": 1}; fmt.Sprint(whole) != fmt.Sprint(want) {
		t.Errorf("showControls(ep.name) in %v, want only %v", whole, want)
	}
}

// FuzzSharedDir holds sharedDir to what it says of any names: none, or a
// directory every name begins with, absolute, ending in a separator, not the
// root, and the longest such.
func FuzzSharedDir(f *testing.F) {
	base := os.TempDir()
	sep := string(filepath.Separator)
	for _, s := range []string{
		base + sep + "a" + sep + "x.hunk\x00" + base + sep + "b" + sep + "y.hunk",
		base + sep + "x.hunk",
		"rel.hunk\x00" + base + sep + "x.hunk",
		sep + "x.hunk\x00" + sep + "y.hunk",
		"",
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, joined string) {
		var names []string
		if joined != "" {
			names = strings.Split(joined, "\x00")
		}
		dir := sharedDir(names)
		if dir == "" {
			return
		}
		if !filepath.IsAbs(dir) || !os.IsPathSeparator(dir[len(dir)-1]) || filepath.Dir(filepath.Clean(dir)) == filepath.Clean(dir) {
			t.Fatalf("sharedDir(%q) = %q", names, dir)
		}
		for _, n := range names {
			if !strings.HasPrefix(n, dir) || !filepath.IsAbs(n) {
				t.Fatalf("sharedDir(%q) = %q, which %q does not begin with", names, dir, n)
			}
		}
		// The longest: no separator further on is where every name has one.
		for i := len(dir); i < len(names[0]); i++ {
			if !os.IsPathSeparator(names[0][i]) {
				continue
			}
			longer := names[0][:i+1]
			all := true
			for _, n := range names {
				all = all && strings.HasPrefix(n, longer)
			}
			if all {
				t.Fatalf("sharedDir(%q) = %q, and every name begins with %q", names, dir, longer)
			}
		}
	})
}
