package main

// --isolated-tracked, from issue #214. --isolated copies all of --root, and
// in a tree that is mostly files git ignores (a reference corpus, build
// output, scratch directories, caches) nearly all of the copy's time goes to
// files the command never reads: 66,511 files and 14 s a copy in the field,
// where git listed 268, and the build cache among them was never hit in the
// copy, since it keys on full paths. #132 asked for this half and for clones;
// the clones (t129) took care of the space, and a clone is still a call per
// file.
//
// So with --isolated-tracked the copy holds what `git ls-files --cached
// --others --exclude-standard` lists in --root: the files git tracks, and
// those it does not that it does not ignore. With them come .git, so that a
// build that asks git for a version still can, and every path a patch names,
// as written and where it led, whatever git says of it: the patch matched the
// tree itself, and has to find its file in the copy. A directory git lists
// whole, a submodule or a repository nested in the tree, is copied whole.
// Directories git does not list, the empty ones among them, are not made
// except as they hold what is copied.
//
// This is the only place hunk runs git, and only under the flag. A --root
// that is not in a work tree, or a git that cannot be found, is refused at
// exit 1 before anything is read.

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"
)

// gitLocal are the variables that tell git which repository and index to
// use, as `git rev-parse --local-env-vars` lists them. A hook that runs hunk
// inherits them from the git that ran the hook, pointed at its repository:
// left in, they would have git list another tree than --root.
var gitLocal = []string{
	"GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_CONFIG", "GIT_CONFIG_PARAMETERS", "GIT_CONFIG_COUNT",
	"GIT_OBJECT_DIRECTORY", "GIT_DIR", "GIT_WORK_TREE", "GIT_IMPLICIT_WORK_TREE", "GIT_GRAFT_FILE",
	"GIT_INDEX_FILE", "GIT_NO_REPLACE_OBJECTS", "GIT_REPLACE_REF_BASE", "GIT_PREFIX", "GIT_SHALLOW_FILE",
	"GIT_COMMON_DIR",
}

// trackedRefusal is a tree --isolated-tracked cannot list: exit 1, before
// anything is read.
type trackedRefusal struct{ msg string }

func (e *trackedRefusal) Error() string { return e.msg }

// gitListed is what git lists in t's root, as names relative to it: tracked
// files, and untracked ones git does not ignore. A directory it lists whole
// is one name.
func gitListed(t *Tree) ([]string, error) {
	cmd := exec.Command("git", "-C", t.root, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	cmd.Env = slices.DeleteFunc(os.Environ(), func(kv string) bool {
		name, _, _ := strings.Cut(kv, "=")
		return slices.Contains(gitLocal, name)
	})
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	var exit *exec.ExitError
	switch {
	case errors.As(err, &exit):
		said, _, _ := strings.Cut(strings.TrimSpace(stderr.String()), "\n")
		return nil, &trackedRefusal{fmt.Sprintf("--isolated-tracked copies the files git lists, and git could not list %s: %s; nothing was run",
			t.Shown(), cmp.Or(said, exit.String()))}
	case err != nil:
		return nil, &trackedRefusal{fmt.Sprintf("--isolated-tracked copies the files git lists, and git could not be run: %v; nothing was run", err)}
	}
	return splitListed(out), nil
}

// splitListed is git ls-files -z's output as names relative to the root, in
// the order given. A directory comes with a slash after it, which goes. Git
// lists nothing that leaves the directory it was run in, and a name that
// would is left out all the same, as is an empty one: the copy is read
// through the tree's os.Root either way, which no name can leave.
func splitListed(out []byte) []string {
	names := []string{}
	for _, raw := range bytes.Split(out, []byte{0}) {
		name := path.Clean(string(raw))
		if len(raw) == 0 || name == "." || !filepath.IsLocal(filepath.FromSlash(name)) {
			continue
		}
		names = append(names, name)
	}
	return names
}

// copyListFor is what an --isolated-tracked copy of t holds: what git listed,
// .git, and every path a hunk of patches names, where it led, and as written
// too where a link on the way led there, so that the link is in the copy for
// the patch to go through. Each once, in that order, with slashes. A path
// that only respelled, as a filesystem that folds case reads A.TXT for
// a.txt, is its own name once: the copy would make the one file twice.
func copyListFor(t *Tree, listed []string, patches ...*Patch) []string {
	names := append(slices.Clone(listed), ".git")
	for _, p := range patches {
		if p == nil {
			continue
		}
		for _, h := range p.Hunks {
			// A path that does not resolve was refused by the preflight,
			// which has run by now: there is nothing of it to copy.
			tg, err := t.Resolve(h.Path)
			if err != nil {
				continue
			}
			if tg.link {
				names = append(names, filepath.ToSlash(tg.written))
			}
			names = append(names, filepath.ToSlash(tg.name))
		}
	}
	seen := map[string]bool{}
	return slices.DeleteFunc(names, func(n string) bool {
		if seen[n] {
			return true
		}
		seen[n] = true
		return false
	})
}
