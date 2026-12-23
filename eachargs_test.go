package main

// --each FILE:NAME (#231): one patch of a break set, named as the report
// names it.

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestEachArg is the rule on its own: a file of the whole name first, then the
// longest part before a colon that is a file.
func TestEachArg(t *testing.T) {
	files := []string{"set.hunk", "set.hunk:whole", "a:b.hunk", `C:\p\set.hunk`, "dir/set.hunk"}
	isFile := func(name string) bool { return slices.Contains(files, name) }
	for _, c := range []struct {
		name, arg, file, patch string
		one                    bool
	}{
		{"a file", "set.hunk", "set.hunk", "", false},
		{"a patch of it", "set.hunk:m01", "set.hunk", "m01", true},
		{"a path's", "dir/set.hunk:m01", "dir/set.hunk", "m01", true},
		{"a file whose name is the whole argument", "set.hunk:whole", "set.hunk:whole", "", false},
		{"the longest part that is a file", "set.hunk:whole:m01", "set.hunk:whole", "m01", true},
		{"a patch's name with a colon in it", "set.hunk:src/a.go:12", "set.hunk", "src/a.go:12", true},
		{"a file's name with a colon in it", "a:b.hunk:m01", "a:b.hunk", "m01", true},
		{"a Windows drive's colon", `C:\p\set.hunk`, `C:\p\set.hunk`, "", false},
		{"a Windows path's patch", `C:\p\set.hunk:m01`, `C:\p\set.hunk`, "m01", true},
		{"no name after the colon", "set.hunk:", "set.hunk", "", true},
		{"no such file", "gone.hunk", "gone.hunk", "", false},
		{"no such file, with a name", "gone.hunk:m01", "gone.hunk:m01", "", false},
		{"nothing before the colon", ":m01", ":m01", "", false},
		{"a colon alone", ":", ":", "", false},
	} {
		t.Run(c.name, func(t *testing.T) {
			file, patch, one := eachArg(c.arg, isFile)
			if file != c.file || patch != c.patch || one != c.one {
				t.Errorf("eachArg(%q) = %q, %q, %v, want %q, %q, %v", c.arg, file, patch, one, c.file, c.patch, c.one)
			}
		})
	}
}

// Agent-shaped input: whatever the argument and the files there are, the
// argument comes back whole, as the file or as FILE:NAME, a part taken for the
// file is one, and no longer part that is a file was passed over.
func FuzzEachArg(f *testing.F) {
	f.Add("set.hunk:m01", "set.hunk", "other")
	f.Add("set.hunk:a:b", "set.hunk", "set.hunk:a")
	f.Add("a:", "a", "")
	f.Add("::", ":", "")
	f.Fuzz(func(t *testing.T, arg, one, two string) {
		isFile := func(name string) bool { return name != "" && (name == one || name == two) }
		file, patch, named := eachArg(arg, isFile)
		if !named {
			if file != arg || patch != "" {
				t.Fatalf("eachArg(%q) = %q, %q and names no patch", arg, file, patch)
			}
		} else if file+":"+patch != arg || !isFile(file) || isFile(arg) {
			t.Fatalf("eachArg(%q) = %q, %q of files %q and %q", arg, file, patch, one, two)
		}
		for i := range arg {
			if arg[i] == ':' && isFile(arg[:i]) && !isFile(arg) && (!named || i > len(file)) {
				t.Fatalf("eachArg(%q) = %q, %q, and %q is a file", arg, file, patch, arg[:i])
			}
		}
	})
}

// argsFixture is a tree and a set of three patches, the last of which does
// not parse and has a name with a separator and a colon in it.
func argsFixture(t *testing.T) (root, set, mark string) {
	t.Helper()
	root = cliTree(t, map[string]string{"a.txt": "alpha\n", "b.txt": "beta\n", "c.txt": "gamma\n"})
	set = writePatch(t, t.TempDir(), "set.hunk",
		"@@ patch m01\n@@ file a.txt\n@@ old\nalpha\n@@ new\nALPHA\n"+
			"@@ patch src/b.go:12\n@@ file b.txt\n@@ old\nbeta\n@@ new\nBETA\n"+
			"@@ patch broken\n@@ file b.txt\n@@ old\nbeta\n")
	return root, set, pidFile(t, "ran")
}

// TestEachTriesTheNamedPatches is #231 end to end: only the patches named are
// parsed and tried, in the order given, each under the name it was given by.
func TestEachTriesTheNamedPatches(t *testing.T) {
	// logs is a command that keeps each run's HUNK_PATCH and catches every
	// break.
	logs := func(mark string) string {
		return `echo "$HUNK_PATCH" >> '` + mark + `'; ` + catchesAll
	}
	ran := func(t *testing.T, mark string) string {
		b, err := os.ReadFile(mark)
		must(t, err)
		return string(b)
	}

	t.Run("one, though another of the set does not parse", func(t *testing.T) {
		root, set, mark := argsFixture(t)
		before := snapshot(t, root)
		code, out, errOut := runCLI(t, root, []string{"--try", logs(mark), "--each", set + ":m01"}, "")
		if code != exitOK || !strings.Contains(out, "tried 1 patch and put back every file") {
			t.Fatalf("exit %d: %s%s", code, out, errOut)
		}
		if got, want := ran(t, mark), "base\n"+set+":m01\nbase\n"; got != want {
			t.Errorf("ran for %q, want %q", got, want)
		}
		if want := headingLine(set) + "tried set.hunk:m01  the command exited "; !strings.HasPrefix(errOut, want) {
			t.Errorf("stderr\n%s\nwant it to begin\n%s", errOut, want)
		}
		assertUnchanged(t, root, before)
	})

	t.Run("two, in the order given, one with a path for a name", func(t *testing.T) {
		root, set, mark := argsFixture(t)
		code, out, errOut := runCLI(t, root, []string{"--try", logs(mark), "--each", set + ":src/b.go:12", set + ":m01"}, "")
		if code != exitOK {
			t.Fatalf("exit %d: %s%s", code, out, errOut)
		}
		if got, want := ran(t, mark), "base\n"+set+":src/b.go:12\n"+set+":m01\nbase\n"; got != want {
			t.Errorf("ran for %q, want %q", got, want)
		}
		// The directory left out of the lines is the file's, not one read out
		// of the patch's name.
		if want := headingLine(set) + "tried set.hunk:src/b.go:12  "; !strings.HasPrefix(errOut, want) {
			t.Errorf("stderr\n%s\nwant it to begin\n%s", errOut, want)
		}
	})

	t.Run("one alone with a path for a name, whole in its line", func(t *testing.T) {
		root, set, mark := argsFixture(t)
		_, _, errOut := runCLI(t, root, []string{"--try", logs(mark), "--each", set + ":src/b.go:12"}, "")
		if want := headingLine(set) + "tried set.hunk:src/b.go:12  "; !strings.HasPrefix(errOut, want) {
			t.Errorf("stderr\n%s\nwant it to begin\n%s", errOut, want)
		}
	})

	t.Run("beside a whole file, under --dry-run and --json", func(t *testing.T) {
		root, set, _ := argsFixture(t)
		plain := writePatch(t, t.TempDir(), "plain.hunk", "@@ file b.txt\n@@ old\nbeta\n@@ new\nB\n")
		code, out, errOut := runCLI(t, root, []string{"--json", "--dry-run", "--try", "true", "--each", plain, set + ":m01"}, "")
		var r struct {
			Each struct {
				Patches []jsonEachPatch `json:"patches"`
			} `json:"each"`
		}
		must(t, json.Unmarshal([]byte(out), &r))
		if code != exitOK || len(r.Each.Patches) != 2 || r.Each.Patches[0].Patch != plain || r.Each.Patches[1].Patch != set+":m01" {
			t.Errorf("exit %d: %s%s", code, out, errOut)
		}
	})
}

// TestEachNamedPatchRefusals: a name that is no patch's, and a patch given
// twice, refuse the run at 1 with nothing run, saying what names there are.
func TestEachNamedPatchRefusals(t *testing.T) {
	var many strings.Builder
	for i := range pickLimit + 2 {
		fmt.Fprintf(&many, "@@ patch n%02d\n@@ file a.txt\n@@ old\nalpha\n@@ new\nX\n", i)
	}
	for _, c := range []struct {
		name string
		set  string // the set's text, or "" for argsFixture's
		args []string
		says []string
	}{
		{
			"a name the set does not have", "",
			[]string{"$SET:m02"},
			[]string{"hunk: 1 patch could not be read; nothing was tried\n", "\n$SET:m02: the set has no patch named \"m02\"; it has m01, src/b.go:12 and broken\n"},
		},
		{
			"a set of twelve lists ten", many.String(),
			[]string{"$SET:n99"},
			[]string{`no patch named "n99"; it has n00, n01, n02, n03, n04, n05, n06, n07, n08, n09 and 2 more` + "\n"},
		},
		{
			"a file with no heading", "@@ file a.txt\n@@ old\nalpha\n@@ new\nX\n",
			[]string{"$SET:m01"},
			[]string{"\n$SET:m01: the file has no \"@@ patch NAME\" heading, so its one patch has no name; give the file alone\n"},
		},
		{
			"a fault in the set's headings", "@@ patch m01\n@@ delete a.txt\n@@ patch\n@@ delete b.txt\n",
			[]string{"$SET:m01"},
			[]string{"\n$SET:m01: ", `"@@ patch" needs a name`},
		},
		{"the named patch does not parse", "", []string{"$SET:broken"}, []string{"\n$SET:broken: "}},
		{
			"a patch and the whole of its file", many.String(),
			[]string{"$SET:n03", "$SET"},
			[]string{"hunk: 1 of 13 patches could not be read; nothing was tried\n", "\n$SET:n03: this patch is named twice, by its name and with the whole of its file; leave one out\n"},
		},
		{"the same patch twice", "", []string{"$SET:m01", "$SET:m01"}, []string{"$SET:m01 is listed twice"}},
		{"no such file", "", []string{"$SET.gone:m01"}, []string{"\n$SET.gone:m01: open $SET.gone:m01: "}},
		{"a directory for the file", "", []string{"$DIR:m01"}, []string{"\n$DIR:m01: open $DIR:m01: "}},
	} {
		t.Run(c.name, func(t *testing.T) {
			root, set, mark := argsFixture(t)
			if c.set != "" {
				must(t, os.WriteFile(set, []byte(c.set), 0o644))
			}
			before := snapshot(t, root)
			in := strings.NewReplacer("$SET", set, "$DIR", filepath.Dir(set))
			args := []string{"--try", counted(mark, catchesAll), "--each"}
			for _, a := range c.args {
				args = append(args, in.Replace(a))
			}
			code, out, errOut := runCLI(t, root, args, "")
			if code != exitUsage || out != "" {
				t.Fatalf("exit %d, stdout %q: %s", code, out, errOut)
			}
			for _, s := range c.says {
				if s = in.Replace(s); !strings.Contains(errOut, s) {
					t.Errorf("stderr does not say\n%s\nit says\n%s", s, errOut)
				}
			}
			if n := markerLines(t, mark); n != 0 {
				t.Errorf("the command ran %d times", n)
			}
			assertUnchanged(t, root, before)
		})
	}

	t.Run("golden", func(t *testing.T) {
		root, set, _ := argsFixture(t)
		_, _, errOut := runCLI(t, root, []string{"--try", "true", "--each", set + ":m02"}, "")
		golden(t, "cli-each-no-patch-of-that-name", strings.ReplaceAll(errOut, filepath.Dir(set)+string(filepath.Separator), ""))
	})
}
