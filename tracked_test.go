package main

import (
	"encoding/json"
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// --isolated-tracked (#214): the copy holds what git lists in --root, with
// .git and every path a patch names, and not what git ignores.

// gitOwn points every git a test starts, hunk's included, at a configuration
// of the test's own, so that no global excludes file or system config decides
// what git lists, and is that environment for the test's own git commands.
func gitOwn(t *testing.T) []string {
	t.Helper()
	needsGit(t)
	env := gitEnv(t.TempDir())
	for _, kv := range env {
		k, v, _ := strings.Cut(kv, "=")
		t.Setenv(k, v)
	}
	return env
}

// trackedRepo is a git work tree holding tracked, committed, and then
// untracked, written after and left as they are.
func trackedRepo(t *testing.T, env []string, tracked, untracked map[string]string) string {
	t.Helper()
	root := cliTree(t, tracked)
	git(t, env, root, "init", "-q")
	git(t, env, root, "add", "-A")
	git(t, env, root, "commit", "-q", "-m", "t")
	writeTree(t, root, untracked)
	return root
}

// copyHolds is every entry under dir, a directory with a slash after it and a
// link with its destination, leaving out what is inside a .git.
func copyHolds(t *testing.T, dir string) []string {
	t.Helper()
	var got []string
	must(t, filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		must(t, err)
		rel, _ := filepath.Rel(dir, p)
		rel = filepath.ToSlash(rel)
		switch {
		case rel == ".":
			return nil
		case d.Type()&fs.ModeSymlink != 0:
			dest, err := os.Readlink(p)
			must(t, err)
			got = append(got, rel+" -> "+filepath.ToSlash(dest))
		case d.IsDir():
			got = append(got, rel+"/")
			if d.Name() == ".git" {
				return fs.SkipDir
			}
		default:
			got = append(got, rel)
		}
		return nil
	}))
	return got
}

// The copy is what git lists: tracked files, a tracked link, untracked ones
// git does not ignore, a nested repository whole, and .git; not what git
// ignores, and not an empty directory. A directory made for what is in it
// has the tree's mode and time.
func TestATrackedCopyHoldsWhatGitLists(t *testing.T) {
	env := gitOwn(t)
	root := cliTree(t, map[string]string{
		".gitignore": "junk/\n*.log\n", "a.txt": "a\n", "sub/deep/b.txt": "b\n", "sub/b2.txt": "b2\n",
	})
	if err := os.Symlink("a.txt", filepath.Join(root, "link")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	git(t, env, root, "init", "-q")
	git(t, env, root, "add", "-A")
	git(t, env, root, "commit", "-q", "-m", "t")
	writeTree(t, root, map[string]string{
		"u.txt": "u\n", "newdir/n.txt": "n\n",
		"junk/x/y.txt": "y\n", "junk/z.txt": "z\n", "x.log": "x\n", "sub/c.log": "c\n",
		"nested/n.txt": "nested\n",
	})
	git(t, env, filepath.Join(root, "nested"), "init", "-q")
	must(t, os.Mkdir(filepath.Join(root, "empty"), 0o755))
	when := time.Date(2001, 2, 3, 4, 5, 6, 0, time.UTC)
	deep := filepath.Join(root, "sub", "deep")
	must(t, os.Chmod(deep, 0o750))
	must(t, os.Chtimes(deep, time.Time{}, when))

	tmp := scratchTemp(t)
	tree := openTree(t, root)
	listed, err := gitListed(tree)
	must(t, err)
	c, made, remove, err := isolate(tree, nil, copyListFor(tree, listed), noStop)
	must(t, err)
	want := []string{
		".git/", ".gitignore", "a.txt", "link -> a.txt", "nested/", "nested/.git/", "nested/n.txt",
		"newdir/", "newdir/n.txt", "sub/", "sub/b2.txt", "sub/deep/", "sub/deep/b.txt", "u.txt",
	}
	if got := copyHolds(t, c.Root()); !slices.Equal(got, want) {
		t.Errorf("the copy holds\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if _, err := os.Stat(filepath.Join(c.Root(), ".git", "HEAD")); err != nil {
		t.Errorf(".git is not whole in the copy: %v", err)
	}
	if !made.Tracked || made.Files == 0 {
		t.Errorf("made %+v, want a tracked copy of some files", made)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(c.Root(), "sub", "deep"))
		must(t, err)
		if fi.Mode().Perm() != 0o750 || !fi.ModTime().Equal(when) {
			t.Errorf("sub/deep in the copy is %v at %v, want 0750 at %v", fi.Mode().Perm(), fi.ModTime().UTC(), when)
		}
	}
	must(t, closeAndRemove(c, remove))
	assertNoCopyLeft(t, tmp)
}

// What git lists is the work tree under --root: a --root below the top lists
// only what is under it, with no .git, since the copy is of --root.
func TestATrackedCopyOfASubdirectory(t *testing.T) {
	env := gitOwn(t)
	top := trackedRepo(t, env, map[string]string{"a.txt": "a\n", "sub/b.txt": "b\n", "sub/in/c.txt": "c\n"}, nil)
	tree := openTree(t, filepath.Join(top, "sub"))
	listed, err := gitListed(tree)
	must(t, err)
	if want := []string{"b.txt", "in/c.txt"}; !slices.Equal(listed, want) {
		t.Errorf("git listed %q, want %q", listed, want)
	}
}

// The variables a hook inherits from the git that ran it name that git's
// repository and index; the listing is of --root's all the same.
func TestATrackedCopyIsOfTheRootWhateverGitWasTold(t *testing.T) {
	env := gitOwn(t)
	root := trackedRepo(t, env, map[string]string{"mine.txt": "m\n"}, nil)
	other := trackedRepo(t, env, map[string]string{"theirs.txt": "t\n"}, nil)
	t.Setenv("GIT_DIR", filepath.Join(other, ".git"))
	t.Setenv("GIT_WORK_TREE", other)
	t.Setenv("GIT_INDEX_FILE", filepath.Join(other, ".git", "index"))
	listed, err := gitListed(openTree(t, root))
	must(t, err)
	if want := []string{"mine.txt"}; !slices.Equal(listed, want) {
		t.Errorf("git listed %q, want %q", listed, want)
	}
}

// A file a patch names is in the copy whatever git says of it: an ignored
// one, and one reached through a tracked link into an ignored directory,
// the link with it. What is ignored and not named is not.
func TestATrackedCopyHoldsWhatAPatchNames(t *testing.T) {
	env := gitOwn(t)
	root := cliTree(t, map[string]string{".gitignore": "junk/\n", "a.txt": "a\n"})
	if err := os.Symlink(filepath.Join("junk", "real.txt"), filepath.Join(root, "L")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	git(t, env, root, "init", "-q")
	git(t, env, root, "add", "-A")
	git(t, env, root, "commit", "-q", "-m", "t")
	writeTree(t, root, map[string]string{"junk/gen.txt": "old\n", "junk/real.txt": "real\n", "junk/other.txt": "o\n"})
	tmp := scratchTemp(t)
	before := snapshot(t, root)
	patch := "@@ file junk/gen.txt\n@@ old\nold\n@@ new\nnew\n@@ file L\n@@ old\nreal\n@@ new\nNEW\n"
	command := `grep -qx new junk/gen.txt && grep -qx NEW junk/real.txt && [ -L L ] && [ ! -e junk/other.txt ]`
	code, out, errOut := runCLI(t, root, []string{"--try", command, "--isolated", "--isolated-tracked"}, patch)
	if code != exitOK {
		t.Fatalf("exit %d, want 0: the command did not find what it should in the copy\n%s%s", code, out, errOut)
	}
	if !strings.HasPrefix(errOut, "copied the tree, leaving out what git ignores, in ") {
		t.Errorf("stderr %q, want the copy line of a tracked copy first", errOut)
	}
	assertUnchanged(t, root, before)
	assertNoCopyLeft(t, tmp)
}

// Under --each and --jobs every copy is a tracked one and holds what every
// patch names.
func TestATrackedCopyForEveryJob(t *testing.T) {
	env := gitOwn(t)
	root := trackedRepo(t, env, map[string]string{".gitignore": "junk/\n", "a.txt": "a\n"},
		map[string]string{"junk/gen.txt": "ok\n", "junk/other.txt": "o\n"})
	tmp := scratchTemp(t)
	set := filepath.Join(t.TempDir(), "set.hunk")
	must(t, os.WriteFile(set, []byte("@@ patch p\n@@ file junk/gen.txt\n@@ old\nok\n@@ new\nbroken p\n"+
		"@@ patch q\n@@ file junk/gen.txt\n@@ old\nok\n@@ new\nbroken q\n"), 0o644))
	command := `grep -qx ok junk/gen.txt && [ ! -e junk/other.txt ]`
	code, out, errOut := runCLI(t, root, []string{"--try", command, "--isolated", "--isolated-tracked", "--jobs", "2", "--each", set}, "")
	if code != exitOK {
		t.Fatalf("exit %d, want 0, both patches caught\n%s%s", code, out, errOut)
	}
	if n := strings.Count(errOut, "copied the tree, leaving out what git ignores, in "); n != 2 {
		t.Errorf("%d tracked copy lines, want 2:\n%s", n, errOut)
	}
	assertNoCopyLeft(t, tmp)
}

// --json says a copy is a tracked one, and says nothing of it otherwise.
func TestATrackedCopyInJSON(t *testing.T) {
	env := gitOwn(t)
	root := trackedRepo(t, env, map[string]string{"a.txt": "a\n"}, nil)
	scratchTemp(t)
	for _, c := range []struct {
		flags   []string
		tracked any
	}{
		{[]string{"--isolated-tracked"}, true},
		{nil, nil},
	} {
		args := append([]string{"--try", "true", "--isolated", "--json"}, c.flags...)
		code, out, errOut := runCLI(t, root, args, "@@ file a.txt\n@@ old\na\n@@ new\nb\n")
		var rep map[string]any
		if err := json.Unmarshal([]byte(out), &rep); err != nil || code != exitOK {
			t.Fatalf("exit %d, %v\n%s%s", code, err, out, errOut)
		}
		copied, _ := rep["copy"].(map[string]any)
		if copied == nil || copied["tracked"] != c.tracked {
			t.Errorf("%v: copy %v, want tracked %v", c.flags, rep["copy"], c.tracked)
		}
	}
}

// Refused at exit 1, before anything is read or copied: without --isolated,
// where git cannot list --root, and where there is no git; a dry run too, so
// that one that passes is not followed by a refusal.
func TestIsolatedTrackedIsRefused(t *testing.T) {
	env := gitOwn(t)
	repo := trackedRepo(t, env, map[string]string{"a.txt": "a\n"}, nil)
	plain := cliTree(t, map[string]string{"a.txt": "a\n"})
	noGit := t.TempDir()
	const patch = "@@ file a.txt\n@@ old\na\n@@ new\nb\n"
	for _, c := range []struct {
		name  string
		root  string
		args  []string
		path  string // PATH for the run, "" for the test's own
		wants []string
	}{
		{
			name: "without --isolated", root: repo, args: []string{"--try", "true", "--isolated-tracked"},
			wants: []string{"hunk: --isolated-tracked leaves out of the copy --isolated makes what git ignores, and does nothing without --isolated\n"},
		},
		{
			name: "outside a work tree", root: plain, args: []string{"--try", "true", "--isolated", "--isolated-tracked"},
			wants: []string{"hunk: --isolated-tracked copies the files git lists, and git could not list " + plain + ": ", "not a git repository", "; nothing was run\n"},
		},
		{
			name: "outside a work tree, a dry run", root: plain, args: []string{"--try", "true", "--isolated", "--isolated-tracked", "--dry-run"},
			wants: []string{"git could not list " + plain + ": ", "not a git repository"},
		},
		{
			name: "no git", root: repo, path: noGit, args: []string{"--try", "true", "--isolated", "--isolated-tracked"},
			wants: []string{"hunk: --isolated-tracked copies the files git lists, and git could not be run: ", "; nothing was run\n"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			if c.path != "" {
				t.Setenv("PATH", c.path)
			}
			tmp := scratchTemp(t)
			before := snapshot(t, c.root)
			code, out, errOut := runCLI(t, c.root, c.args, patch)
			if code != exitUsage || out != "" {
				t.Errorf("exit %d, stdout %q; want 1 and nothing", code, out)
			}
			for _, w := range c.wants {
				if !strings.Contains(errOut, w) {
					t.Errorf("stderr %q\nwant it to hold %q", errOut, w)
				}
			}
			assertUnchanged(t, c.root, before)
			assertNoCopyLeft(t, tmp)
		})
	}
}

// One file named under two spellings a filesystem that folds case reads as
// one, both copied at the same moment, is one file in the copy and no
// refusal: the second finds the first's.
func TestOneFileListedUnderTwoSpellings(t *testing.T) {
	root := cliTree(t, map[string]string{"a.txt": "a\n"})
	if _, err := os.Lstat(filepath.Join(root, "A.TXT")); err != nil {
		t.Skip("this filesystem tells A.TXT from a.txt")
	}
	tmp := scratchTemp(t)
	m := cloneMeeting(t, func(to string) string { return to })
	c, made, remove, err := isolate(openTree(t, root), nil, []string{"a.txt", "A.TXT", "a.txt"}, noStop)
	must(t, err)
	if !m.didMeet() {
		t.Error("the two spellings were not copied at the same moment, so this shows nothing")
	}
	if made.Files != 1 {
		t.Errorf("made %+v, want the one file counted once", made)
	}
	must(t, closeAndRemove(c, remove))
	assertNoCopyLeft(t, tmp)
}

// What is listed is copied with what is on the way to it, and a name that is
// not there, or runs through a file or a link, is left out past it.
func TestWhatOfAListedNameIsCopied(t *testing.T) {
	root := cliTree(t, map[string]string{"f.txt": "f\n", "d/g.txt": "g\n", "d/e/h.txt": "h\n"})
	if err := os.Symlink("d", filepath.Join(root, "ln")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	for _, c := range []struct {
		only []string
		want []string
	}{
		{[]string{"d/e/h.txt"}, []string{"d/", "d/e/", "d/e/h.txt"}},
		{[]string{"d"}, []string{"d/", "d/e/", "d/e/h.txt", "d/g.txt"}},
		{[]string{"d/e/h.txt", "d"}, []string{"d/", "d/e/", "d/e/h.txt", "d/g.txt"}},
		{[]string{"gone.txt", "d/gone/x.txt"}, []string{"d/"}},
		{[]string{"f.txt/x"}, []string{"f.txt"}},
		{[]string{"ln/g.txt"}, []string{"ln -> d"}},
		{[]string{}, nil},
	} {
		t.Run(strings.Join(c.only, ","), func(t *testing.T) {
			tmp := scratchTemp(t)
			cp, _, remove, err := isolate(openTree(t, root), nil, c.only, noStop)
			must(t, err)
			if got := copyHolds(t, cp.Root()); !slices.Equal(got, c.want) {
				t.Errorf("the copy holds %q, want %q", got, c.want)
			}
			must(t, closeAndRemove(cp, remove))
			assertNoCopyLeft(t, tmp)
		})
	}
}

// What copyListFor adds to git's list: .git, and each path a hunk names
// where it led, and as written where a link was on the way; each once.
func TestTheCopyListOfAPatch(t *testing.T) {
	root := cliTree(t, map[string]string{"a.txt": "a\n", "d/b.txt": "b\n"})
	if err := os.Symlink("d", filepath.Join(root, "ln")); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	p, err := Parse([]byte("@@ file a.txt\n@@ old\na\n@@ new\nA\n"+
		"@@ file ln/b.txt\n@@ old\nb\n@@ new\nB\n"+
		"@@ file "+filepath.Join(root, "a.txt")+"\n@@ old\nA\n@@ new\nAA\n"+
		"@@ file ../outside.txt\n@@ old\nx\n@@ new\ny\n"), DefaultMarker)
	must(t, err)
	got := copyListFor(openTree(t, root), []string{"a.txt", "x.txt"}, nil, p)
	if want := []string{"a.txt", "x.txt", ".git", "ln/b.txt", "d/b.txt"}; !slices.Equal(got, want) {
		t.Errorf("copyListFor = %q, want %q", got, want)
	}
}

// git ls-files -z's output as names: a directory's slash gone, and nothing
// empty or that would leave the root.
func TestGitsListIsRead(t *testing.T) {
	for _, c := range []struct {
		out  string
		want []string
	}{
		{"", []string{}},
		{"a.txt\x00", []string{"a.txt"}},
		{"a.txt\x00sub/b.txt\x00nested/\x00", []string{"a.txt", "sub/b.txt", "nested"}},
		{"odd\nname\x00we ird\x00", []string{"odd\nname", "we ird"}},
		{"\x00\x00a\x00", []string{"a"}},
		{"../x\x00/abs\x00./a/../b\x00.\x00", []string{"b"}},
	} {
		if got := splitListed([]byte(c.out)); !slices.Equal(got, c.want) {
			t.Errorf("splitListed(%q) = %q, want %q", c.out, got, c.want)
		}
	}
}

// Git's output is whatever the index holds. Every name read from it is one
// the root can hold.
func FuzzGitsListIsRead(f *testing.F) {
	for _, s := range []string{"", "a\x00", "a/\x00b/c\x00", "../x\x00", "/a\x00", "a//b\x00", ".\x00..\x00"} {
		f.Add([]byte(s))
	}
	f.Fuzz(func(t *testing.T, out []byte) {
		for _, name := range splitListed(out) {
			if name == "" || name == "." || strings.HasSuffix(name, "/") || strings.ContainsRune(name, 0) ||
				!filepath.IsLocal(filepath.FromSlash(name)) {
				t.Errorf("splitListed(%q) gave %q", out, name)
			}
		}
	})
}

// hunk runs git in one place, to list a tree under --isolated-tracked, and
// runs nothing else but sh: the claim tracked.go makes, which the compiler
// does not check.
func TestGitIsRunOnlyToListATree(t *testing.T) {
	fset := token.NewFileSet()
	pkgs, err := parser.ParseDir(fset, ".", func(fi fs.FileInfo) bool { return !strings.HasSuffix(fi.Name(), "_test.go") }, 0)
	must(t, err)
	var runs []string
	for _, pkg := range pkgs {
		for name, file := range pkg.Files {
			var fn string
			ast.Inspect(file, func(n ast.Node) bool {
				if d, ok := n.(*ast.FuncDecl); ok {
					fn = d.Name.Name
				}
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				sel, ok := call.Fun.(*ast.SelectorExpr)
				if !ok || !strings.HasPrefix(sel.Sel.Name, "Command") {
					return true
				}
				if x, ok := sel.X.(*ast.Ident); !ok || x.Name != "exec" {
					return true
				}
				what := "?"
				if lit, ok := call.Args[0].(*ast.BasicLit); ok {
					what, _ = strconv.Unquote(lit.Value)
				}
				runs = append(runs, filepath.Base(name)+" "+fn+" "+what)
				return true
			})
		}
	}
	slices.Sort(runs)
	if want := []string{"apply.go RunVerify sh", "tracked.go gitListed git"}; !slices.Equal(runs, want) {
		t.Errorf("hunk runs %q, want %q", runs, want)
	}
}

// copyListed hands walk each entry on the way to a name, the directories
// first, and stops where walk says to: at a SkipDir, which is no error, as
// the walk of the root skips the copy itself; at an error, which it returns;
// and at a name that is not there, which walk is told of.
func TestCopyListedStopsWhereTheWalkSays(t *testing.T) {
	root := cliTree(t, map[string]string{"a/b/c.txt": "c\n"})
	tree := openTree(t, root)
	broke := errors.New("broke")
	for _, c := range []struct {
		name  string
		at    string // where walk answers with answer
		err   error
		asked []string
		want  error
	}{
		{"every entry", "", nil, []string{"a", "a/b", "a/b/c.txt"}, nil},
		{"a SkipDir", "a/b", fs.SkipDir, []string{"a", "a/b"}, nil},
		{"an error", "a", broke, []string{"a"}, broke},
		{"an error at the name", "a/b/c.txt", broke, []string{"a", "a/b", "a/b/c.txt"}, broke},
	} {
		t.Run(c.name, func(t *testing.T) {
			var asked []string
			err := copyListed(tree, "a/b/c.txt", func(name string, d fs.DirEntry, err error) error {
				asked = append(asked, name)
				if name == c.at {
					return c.err
				}
				return nil
			})
			if !errors.Is(err, c.want) || err != nil && c.want == nil || !slices.Equal(asked, c.asked) {
				t.Errorf("err %v, asked about %q; want %v and %q", err, asked, c.want, c.asked)
			}
		})
	}
	var gone error
	err := copyListed(tree, "a/nope/x.txt", func(name string, d fs.DirEntry, err error) error {
		if name == "a/nope" {
			gone = err
		}
		return nil
	})
	if err != nil || !errors.Is(gone, fs.ErrNotExist) {
		t.Errorf("a name not there: err %v, walk told %v; want nil, and walk told it is not there", err, gone)
	}
}

// A signal while a tracked copy is being made ends it as it ends any copy.
func TestASignalWhileATrackedCopyIsMade(t *testing.T) {
	root := cliTree(t, map[string]string{"a.txt": "a\n", "b.txt": "b\n"})
	tmp := scratchTemp(t)
	_, _, _, err := isolate(openTree(t, root), nil, []string{"a.txt", "b.txt"}, func() os.Signal { return syscall.SIGINT })
	var ci *copyInterrupted
	if !errors.As(err, &ci) || ci.sig != syscall.SIGINT {
		t.Errorf("err = %v, want SIGINT's interruption", err)
	}
	assertNoCopyLeft(t, tmp)
}
