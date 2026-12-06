package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// #204: one change of a file committed apart, with a pre-commit hook that
// passes only on the whole working tree. hunk does not write under .git, so
// the skill gives the plumbing, and this runs it as the skill has it: every
// git command below is asserted to be in the skill, word for word.
func TestTheSkillsIndexOnlyRecipe(t *testing.T) {
	b, err := os.ReadFile(filepath.Join(".agents", "skills", "hunk", "SKILL.md"))
	must(t, err)
	skill := string(b)
	_, section, ok := strings.Cut(skill, "\n## Taking a patch back out: `hunk invert`\n")
	if !ok {
		t.Fatal("the skill has no section on taking a patch back out")
	}
	section, _, _ = strings.Cut(section, "\n## ")
	for _, want := range []string{
		"**When a pre-commit hook checks the working tree**",
		"git show :budget.txt > \"$d/budget.txt\"\n",
		"hunk --root \"$d\" -f first.hunk\n",
		"mode=$(git ls-files -s budget.txt | cut -d' ' -f1)\n",
		"git update-index --cacheinfo \"$mode,$(git hash-object -w --no-filters \"$d/budget.txt\"),budget.txt\"\n",
		"git diff --cached budget.txt\n",
		"git diff budget.txt\n",
		"and not `HEAD:budget.txt`",
		"Commit without `-a`",
	} {
		if !strings.Contains(section, want) {
			t.Errorf("the skill's section on taking a patch back out does not have %q", want)
		}
	}

	const first = "@@ file budget.txt\n@@ old\ncore 11000\n@@ new\ncore 11500\n"
	for _, c := range []struct {
		name            string
		staged          string // what the index holds before, where not HEAD's
		tree            string
		index, unstaged string // the index's file after, and git diff's changed lines
	}{
		{
			"two changes in the tree, one for the commit", "",
			"core 11500\nextra 3000\n",
			"core 11500\nextra -\n", "-extra -\n+extra 3000\n",
		},
		{
			"something already staged in the file stays staged", "core 11000\nextra -\nstaged\n",
			"core 11500\nextra 3000\nstaged\n",
			"core 11500\nextra -\nstaged\n", "-extra -\n+extra 3000\n",
		},
		{
			"a change the tree never had shows in git diff", "",
			"core 11000\nextra 3000\n",
			"core 11500\nextra -\n", "-core 11500\n-extra -\n+core 11000\n+extra 3000\n",
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			base := t.TempDir()
			env := gitEnv(base)
			repo := filepath.Join(base, "repo")
			marks := filepath.Join(base, "marks")
			must(t, os.MkdirAll(marks, 0o755))
			writeTree(t, repo, map[string]string{"budget.txt": "core 11000\nextra -\n"})
			git(t, env, repo, "init", "-q", "-b", "main")
			git(t, env, repo, "config", "core.autocrlf", "false")
			git(t, env, repo, "add", "-A")
			git(t, env, repo, "commit", "-q", "-m", "base")
			if c.staged != "" {
				must(t, os.WriteFile(filepath.Join(repo, "budget.txt"), []byte(c.staged), 0o755))
				git(t, env, repo, "add", "budget.txt")
			}
			must(t, os.WriteFile(filepath.Join(repo, "budget.txt"), []byte(c.tree), 0o755))
			before := git(t, env, repo, "ls-files", "-s", "budget.txt")

			// The recipe.
			d := t.TempDir()
			must(t, os.WriteFile(filepath.Join(d, "budget.txt"), []byte(git(t, env, repo, "show", ":budget.txt")), 0o644))
			if code, o, e := runCLI(t, d, nil, first); code != exitOK {
				t.Fatalf("hunk on the copy: exit %d\n%s%s", code, o, e)
			}
			mode, _, _ := strings.Cut(before, " ")
			blob := strings.TrimSpace(git(t, env, repo, "hash-object", "-w", "--no-filters", filepath.Join(d, "budget.txt")))
			git(t, env, repo, "update-index", "--cacheinfo", mode+","+blob+",budget.txt")

			if got := git(t, env, repo, "show", ":budget.txt"); got != c.index {
				t.Errorf("the index holds %q, want %q", got, c.index)
			}
			if after := git(t, env, repo, "ls-files", "-s", "budget.txt"); !strings.HasPrefix(after, mode+" ") {
				t.Errorf("the index's entry was %q and is %q: the mode changed", before, after)
			}
			tree, err := os.ReadFile(filepath.Join(repo, "budget.txt"))
			must(t, err)
			if string(tree) != c.tree {
				t.Errorf("the working tree's file is %q, and was %q", tree, c.tree)
			}
			var changed strings.Builder
			for _, line := range strings.SplitAfter(git(t, env, repo, "diff", "budget.txt"), "\n") {
				if (strings.HasPrefix(line, "-") || strings.HasPrefix(line, "+")) && !strings.HasPrefix(line, "---") && !strings.HasPrefix(line, "+++") {
					changed.WriteString(line)
				}
			}
			if changed.String() != c.unstaged {
				t.Errorf("git diff has %q, want %q", changed.String(), c.unstaged)
			}

			// A hook that reads the working tree sees all of it, and the
			// commit holds the index's file.
			must(t, os.WriteFile(filepath.Join(repo, ".git", "hooks", "pre-commit"),
				[]byte("#!/bin/sh\ncp budget.txt '"+filepath.ToSlash(filepath.Join(marks, "seen"))+"'\n"), 0o755))
			git(t, env, repo, "commit", "-q", "-m", "the first change alone")
			if seen, err := os.ReadFile(filepath.Join(marks, "seen")); err != nil || string(seen) != c.tree {
				t.Errorf("the hook saw %q (%v), want the working tree's %q", seen, err, c.tree)
			}
			if got := git(t, env, repo, "show", "HEAD:budget.txt"); got != c.index {
				t.Errorf("the commit holds %q, want %q", got, c.index)
			}
		})
	}
}
