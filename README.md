# hunk

<p align="center">
  <a href="https://github.com/kmoneil/hunk/actions/workflows/ci.yml"><img alt="CI" src="https://github.com/kmoneil/hunk/actions/workflows/ci.yml/badge.svg"></a>
  <a href="LICENSE"><img alt="Licence" src="https://img.shields.io/badge/licence-Apache--2.0-blue"></a>
  <a href="go.mod"><img alt="Go" src="https://img.shields.io/badge/go-1.26%2B-00ADD8"></a>
  <a href="go.mod"><img alt="Dependencies" src="https://img.shields.io/badge/dependencies-0-brightgreen"></a>
</p>

A transactional multi-file text editor, built for coding agents rather than for
people.

One invocation carries many literal-text edits across many files, plus a command
that says whether they were right. Nothing is written until every edit is known
to match exactly as many times as it claimed to. If the command then fails,
every file goes back to the bytes and mode it had.

```sh
hunk --verify 'go build ./... && go test ./...' <<'HUNK'
@@ file internal/cli/root.go
@@ old
	bind.mustHaveBoundEveryGlobal()
@@ new
	bind.mustHaveBoundEveryGlobal()
	bind.mustHaveBoundEveryScope()
@@ file internal/cli/scope.go
@@ old x2
	GlobalProject
@@ new
	GlobalProject, GlobalScope
HUNK
```

```
M internal/cli/root.go  +1 -0
M internal/cli/scope.go +2 -2
2 files, 2 hunks, +3 -2, verify ok (1.9s)
```

The counts are lines of the file, as `git diff --numstat` counts them. The
line `root.go`'s `@@ old` repeats in `@@ new` is unchanged, so that file is one
line added, and `scope.go`'s two lines were each rewritten.

## Why this exists

Agents edit files by writing a shell heredoc that reads a file, replaces some
text, and writes it back. Across 30 of my own project histories I counted
**5,834 such edits**, making 11,964 replacements. Of those calls:

| | |
| --- | --- |
| used `.replace(old, new, 1)` | **41%** |
| had no uniqueness check at all | **43%** |
| bundled a build or test command after the edit | **58%** |

The first row is the expensive one. `replace(old, new, 1)` does not mean "there
is one match". It means "change whichever match comes first", and when the text
occurs twice it silently edits the wrong one and reports success. Two in five
measured edits were exposed to that.

The last row says the intent was already there: most edits were followed by a
check. What was missing was a way to make the check decide the outcome, so
agents hand-rolled backups and restore lines, and 5% of the time they wrote a
`.bak` file and a `cp` to undo it.

The missing primitive is not string replacement. It is the transaction.

## Refusing is the feature

Most editors try to be helpful when the text does not match. This one stops.

An edit whose target does not occur exactly the expected number of times fails
the **whole batch**, before anything is written. There is no "one or more" and
no "closest match". If you do not know how many times the text occurs, that is
precisely the case this tool exists to refuse.

A refusal costs nothing only if the report is good enough to fix the patch
without opening the file again, so the report prints the bytes that are actually
there:

```
hunk: 1 hunk did not match; nothing was written

hunk 1  server.go  (patch line 2)
  expected 1 occurrence, found 0

  the text is there with different leading whitespace, at line 42:
     42 | →if err != nil {
     43 | →→return fmt.Errorf("listen: %w", err)
     44 | →}
  your old indents with spaces and the file with tabs, 4 spaces to a tab
```

The `→` are real tabs, made visible because the difference *is* whitespace and
two identical-looking lines would help nobody. The fix is a paste, not a
re-read.

It names the cause where it can: a tab against spaces, a trailing space, CRLF
against LF, or a curly quote and a no-break space copied out of rendered
Markdown. Where it cannot name a cause it still prints the closest span in the
file and the first line that differs, with the column. Where not one line of
`old` is in the file, it names the file's line a few edits from one of them, if
there is one, and the column where they first differ: `///` written for `//!`
is one character, and the report says which. When the text occurs too many
times it prints every line number and suggests the count to write.

A patch sent on stdin, as a heredoc, is nowhere but in the command that sent
it, so a refused one is kept, and the report's last line names the file:
`the patch is kept in /tmp/hunk-patch-2210473.hunk, to change and resend with
-f`. Change the hunk the report names in that file, or put right whatever in
the tree the batch was written ahead of, and send it with `-f`: one hunk of
eighteen that missed costs a line, not the eighteen typed again. The kept file
is described under [Verify, and rollback](#verify-and-rollback).

## The format

Not a diff. There are no line numbers, no context lines, and no `-`/`+`
markers. You paste the exact text you want replaced.

```
@@ file path/to/file.go
@@ old
the exact text to find
@@ new
what to replace it with
```

Every byte between two directive lines is payload. **There is no escaping
anywhere**: no JSON strings, no backslash-n, no shell quoting of the text. That
is the property that makes a heredoc work, and it is why an agent can emit a
patch without a serialisation step that can itself be wrong.

Eight directives:

| directive | does |
| --- | --- |
| `@@ file PATH` | sets the target for the hunks that follow |
| `@@ old` / `@@ new` | replace text. `@@ old x3` means exactly three occurrences, and replaces all three |
| `@@ re` / `@@ new` | replace each match of a regular expression, `$1` in `@@ new` for its first group. `@@ re x3` means exactly three matches; see below |
| `@@ create PATH` | create a file, with the payload as its contents, at mode 0644 less the umask |
| `@@ delete PATH` | delete a file |
| `@@ append PATH` | append the payload |
| `@@ prepend PATH` | prepend the payload |
| `@@ patch NAME` | heads one patch of a break set, which only `--try CMD --each` reads; see that section |

`@@ delete` removes the whole file. To remove a block of lines, replace it with
an empty `@@ new`, which with rule 1 below takes the block's last newline with
it.

Every other directive writes through a symlink to the file it leads to, and
leaves the link in place. `@@ delete` refuses a path that is itself a symlink,
because deleting through it would remove a file the patch never named and leave
the link behind; the refusal names the file it leads to. Name that file to
delete it, or remove the link with `rm`. A symlink in a directory above the
file is fine: `@@ delete` removes the file the path names.

The report names each path as you wrote it and, when it led to a file under
another name, that name as well:

```
M link.txt +1 -1  (it resolves to real.txt)
```

That is the name version control knows, and the link's is not: after an edit
through `link.txt`, `git diff link.txt` shows nothing and `git checkout
link.txt` restores nothing. A spelling the directory stores another way is
named the same way, such as `sub/README.MD` for `Sub/README.md` on a filesystem
that folds case. A file rollback could not put back carries the same clause,
since `hunk` keeps no copy of its original bytes, and `--json` gives the name
as `"resolved"`. Under `--allow-outside-root` a file outside the root is named
by its absolute path, so a write that left the root says where it went.

Every path is resolved against `--root`, the current directory unless one is
given. An absolute path is under the root when it names the root's directory by
any spelling, so on macOS `/tmp/x/f.txt` and `/private/tmp/x/f.txt` are the same
file. A symlink that stays inside the root is followed wherever it stands on
the path, whether it holds an absolute path or a relative one. A path that
leads outside, through `..` or a symlink, is refused with exit 2, and the
refusal names the symlink when there is one, and the root as you gave it.
An absolute path outside the root is refused the same way, and the refusal
names a `--root` that would take it: the nearest directory above the path that
exists, as you spelled it. Relative paths and `--verify` move with `--root`,
so a path outside the root is best given a batch of its own.
A `..` written after a symlink in a patch's path is refused too, when
following the link and cancelling it as text name two different files: the
refusal prints both readings, so name the file itself.
`--allow-outside-root` lifts that for every path in the batch, not only the one
that needed it, and those paths are then opened by name rather than through the
handle `hunk` otherwise holds on the root: a symlink on any of them is followed
wherever it leads at the moment it is used. Give a batch that has to reach
outside the flag on its own, apart from the rest of the edit.

hunk never edits `.git`, which is git's own and not part of the working tree.
A path that is `.git` or inside it is refused with exit 2, whether `.git` is a
directory or the `gitdir:` file of a worktree or submodule, whichever symlink
leads there, and in any spelling git itself treats as `.git` on some
filesystem: another case, trailing dots or spaces, the Windows short name
`GIT~1`. With `--root` inside a `.git`, every path is refused. `.gitignore`,
`.github/` and the rest of the tree are edited as usual. The rule is about the
name, so a repository kept elsewhere, a bare `repo.git` or one named by
`GIT_DIR`, is not recognised.

hunk edits files. A path that names a directory, a named pipe, a socket or a
device is refused with exit 2, for every directive, before anything is read
from it: a named pipe is never waited on, never read, and never replaced by a
regular file.

An `@@ old` whose count cannot see every copy of its text is refused with exit
2, never applied to the copies it did see. Copies that overlap share lines, as
two copies of a two-line `old` do in a run of three identical lines, so no edit
can take one without the other. And under `--eol auto`, which translates the
payload to the file's dominant line ending before counting, an `old` that spans
a line break is also looked for in a file's other ending. Either way the report
lists every copy's line, for `@@ old x2` as for a bare `@@ old`, and the fix is a
line of context that makes `old` fit one place.

Under `--eol auto` a replacement may not split a CRLF either. In a file with both
endings, a line break in a payload can land on half of one: an `old` that
begins on the newline of a CRLF, when `new` does not begin with one, would leave
its carriage return on its own, and one that ends on the carriage return, when
`new` does not end with one, would part it from its newline. Either is refused
with exit 2, the line of each such CRLF named. `--eol strict` edits the bytes as
they are.

Nor may it join one. A CRLF is a line ending, so a carriage return that comes to
stand just before a newline stops being text, and the file gains a line ending
the patch did not write. That happens when `new` puts one before a line break in
a file whose line ending is LF, when `new` ends with one where a newline follows
`old`, when `new` begins with a newline just after one in the file, and when a
deletion closes one up to a newline. Each is refused with exit 2, the line
named. A replacement that keeps a CRLF the file had still applies, and
`--eol strict` edits the bytes as they are.

Nor may `old` misread one. In a file whose line ending is LF, a carriage return
just before a line break in `old` converts to the bytes of a CRLF, and a CRLF is
a line ending, not a carriage return of text, so what such an `old` matches is
not what it says. It is refused with exit 2 when it matches, the line of each
copy named, and `--eol strict` matches its bytes as they are.

Nor may a hunk take one in that an earlier hunk kept. An `old` and `new` that
both end on a CRLF's carriage return keep that line ending, as the payloads of
CRLF lines pasted into an LF heredoc do. When a later hunk of the batch replaces
the line ending, carriage return and newline both, and the batch leaves the file
with LF line endings where it had CRLF, an inverse would write the line break
back as a newline alone, and the carriage return the earlier hunk's inverse
looks for would be gone. That hunk is refused with exit 2, the line of each such
line ending named, and the hunks that kept them. Write the two hunks as one, or
pass `--eol strict` to edit the bytes as they are.

Three rules worth knowing before the first patch:

1. **A payload never gains a trailing newline.** To match text that ends in a
   newline, leave a blank line before the next directive. `@@ append` and
   `@@ prepend` add whole lines, so they need no blank line: a payload with no
   trailing newline gets one when it is written, and `@@ append` first ends the
   file's last line if it has none. `@@ create` writes its payload exactly, so
   leave the blank line if the new file should end in a newline. The report
   says `(no final newline)` when it does not. A replacement's two ends have
   to agree: a blank line under `@@ new` and none under `@@ old`, which a
   blank line left between hunks for readability gives, leaves an empty line
   after the replacement, and the other way round joins the next line onto it
   or takes away the file's final newline. Where that next line is empty
   there is no text to join: its line break ends the replacement, and the
   empty line is what goes, which the warning says. A `@@ new` that begins
   with its `@@ old` and that empty line, a heading with an entry added under
   the blank line below it, adds whole lines there and changes no other, and
   is not warned of. An empty `@@ new` under an
   `@@ old` of whole lines with no blank line under it takes the lines' text
   and leaves the last one's line break, an empty line where they were. And
   text taken out from between two empty lines lets them touch, two in a row
   where there was one on each side. The starts have to agree too. A blank
   line at the top of a payload is the line break before its first line:
   where the line above is empty, that is the empty line, but where the line
   above has text, it is that line's break, and a `@@ new` with no blank line
   at its top joins its first line onto that text. A blank line at the top of
   `@@ new` and none at the top of `@@ old`, where a line starts, leaves an
   empty line before the replacement. The batch applies as written, and the
   report ends with a `warning:` on stderr, under `--quiet` too, naming the
   hunk, the line it left and the fix. To add an empty line on purpose, end
   both with the blank line and give `@@ new` a second.
2. **Hunks apply in order, against the file as earlier hunks left it.** So a
   later hunk can match text an earlier one created. A hunk that fails stops the
   later hunks against *that file*, which are reported as skipped rather than
   failed, so you fix one real mismatch instead of chasing its echoes. A
   refusal's line numbers then count against the file as the hunks before it
   left it, not as it is on disk, and every report with a line number in it
   says so; `--json` carries the count of those hunks as `shifted_by_hunks`.
3. **A line is a directive only if** it starts with `@@` at column 0, the next
   character is a space or tab, and the first word is one of the directive
   names. Everything else is payload, so a Markdown file full of `@@` passes
   through untouched, and so does a unified diff pasted into a payload. The
   exception is a line that would be a directive but for that space:
   `@@file b.go`, or a no-break space in its place, is refused with exit 1
   wherever it is, since as payload the directive it was meant to be would not
   happen, and the hunks after it would apply to the file before it. If your
   payload really does contain a line like `@@ old` or `@@file`, `--marker`
   picks a different prefix for the whole patch. `@@` glued to another word,
   `@@include x`, is refused too where a payload writes it, unless its `@@ old`
   holds the line or it is a placeholder, `@@NAME@@`.

A patch may end its lines with CRLF, as PowerShell does when it pipes text: one
carriage return at the end of a directive line is the line's ending, not part
of a path or a directive. Under the default `--eol auto`, a patch whose every
line ends in CRLF has its payload read the same way, so it matches an LF file
and creates a CRLF one; `--eol strict` keeps every payload byte as written. A
control character anywhere else in a directive line is refused and named
rather than printed: in a path, such as an escape sequence or a carriage return
inside the name, with exit 2, and stuck to a directive word, such as `@@ end`
followed by a form feed, as a syntax error with exit 1.

The heredoc around a patch has one rule of its own, and it is the shell's, not
`hunk`'s: **a payload line that is exactly the delimiter ends the heredoc.**
With `<<'HUNK'`, a line reading `HUNK` in the text you paste stops the patch
there. `hunk` gets the lines above it, which may still be a patch that applies,
and the shell runs every line below it as a command. Check the payload for the
delimiter before sending, and if it is there, choose another word for both
ends. When the payload is text you have not read line by line, write the patch
to a file and run `hunk -f FILE` instead: a file does not go through the shell,
so no line in it can end anything. `-f -` is stdin, as no `-f` is, so
`hunk -f - <<'HUNK'` reads the heredoc, for `hunk` and `hunk invert` alike; a
file named `-` is `-f ./-`.

The opposite mistake is a closer the shell does not take for the delimiter.
`HUHUNK` typed above the real `HUNK` is a payload line, and would land in the
file. With no real closer, as with `HUNKK`, an indented `  HUNK` or `HUNK`
followed by a space, the heredoc runs to the end of the command, and the rest
of the command would land in the file too, never having run. No shell warns.
So `hunk` refuses such a patch, exit 1, before anything is read, and names
every such line:

```
hunk: patch line 6 is "HUHUNK", which looks like a mistyped heredoc delimiter; it would be payload for notes.txt, so nothing was written. If it was meant to end the heredoc, take it out of the patch; if it is text, pass --allow-mistyped-delimiter
```

A line is taken for one when, with the spaces and tabs around it removed, it
is one word of letters, digits and underscores that holds `HUNK` or is one
typo away from it, `HUHUNK_NOT` as much as `HUNKK`, in `@@ new`, `@@ create`,
`@@ append` or `@@ prepend`. The line `HUNK`
itself is left alone, and so are a line of `@@ old` and a line that `@@ new`
keeps from its `@@ old`. In use the slip is common, about one heredoc in sixty,
and always the closer stuttered on the line above itself, so resending the
patch without the line is the usual fix. A document about `hunk` may really
hold such a line: `--allow-mistyped-delimiter` applies the patch with it, and
the report then ends with a warning on stderr, under `--quiet` too, that names
the line and the file, counts any lines after it and says they never ran as
commands. `--json` carries each line in `warnings` either way: its `kind`,
`mistyped_delimiter`, the patch line, the path, the line, how many payload lines
follow it, and the sentence. The warnings of rule 1 are there too, as
`empty_line`, `joined_line`, `taken_empty_line` and `no_final_newline`, with
the hunk, and a
hunk that changed nothing as `no_change`, with its `@@ old`'s first line.

A replacement whose `@@ new` is its `@@ old` matches and changes nothing. It
applies at exit 0 and its file is not rewritten, but a hunk that changes
nothing is seldom the one meant, and in a batch its file's row is the other
hunks', so the report ends with a `warning:` on stderr, under `--quiet` too,
naming the hunk and its file. Under `--eol auto` the same is true of an
`@@ old` and `@@ new` that differ only in line endings, since either is
written in the file's ending, and that warning says so: to change a line's
ending, pass `--eol strict`. An empty `@@ append` or `@@ prepend` to a file
that already ends in a newline also changes nothing, and is not warned of: on
a file without one it adds the final newline, which is a reason to send it.

`hunk format` prints the full grammar and a worked example that applies.

## Replacing by pattern: `@@ re`

When one change has to land on texts that differ, an `@@ old` for each is fine
for three and not for forty, and `sed -i` exits 0 whether it matched nothing or
twice the places meant. `@@ re` is `@@ old` with a regular expression for its
old text, held to the same count:

```
@@ file src/a.go
@@ re x3
\boldName\((\w+)\)
@@ new
newName($1, ctx)
```

The pattern is Go's `regexp` syntax, RE2, which runs in time linear in the
file, so no pattern can hang. Its matches are found leftmost first and never
overlap, and there must be exactly as many as the count, one when none is
given, or the batch is refused and nothing is written. A refusal lists each
match under its line, with carets under what it took, so the pattern or the
count can be fixed from the report:

```
hunk 1  src/a.go  (patch line 2)
  expected 2 matches, found 3

      4 | 	x := oldName(a)
        | 	     ^^^^^^^^^^
      5 | 	y := oldName(bb)
        | 	     ^^^^^^^^^^^
      6 | 	return oldName(c1)
        | 	       ^^^^^^^^^^^

  change the pattern, or say "@@ re x3"
```

Each match is replaced by `@@ new` with `$1` or `${1}` for a group by number,
`$0` for the whole match, `$name` or `${name}` for a named group, and `$$` for a
`$`. A reference to a group the pattern does not have is refused, exit 1,
because it would put nothing in its place: `$HOME` in a shell script is
written `$$HOME`, and `$1x`, which reads as a group named `1x`, is `${1}x`.

The pattern is a payload under every rule above. It gains no trailing newline,
so a blank line before `@@ new` puts a line break at its end, and under `--eol
auto` a line break typed in the pattern or in `@@ new` stands for the file's
line ending; `\n` written as an escape is the pattern's own and means a newline
alone. `.` matches a carriage return, so in a CRLF file a pattern that runs to
the end of a line is written `[^\r\n]*` rather than `.*`: a match that would
part a CRLF's two bytes is refused, as an `@@ old` that would is. It is one
transaction with every other hunk, `--verify` rolls it back, and
`--inverse-to` writes its undo as literal hunks; `hunk invert` refuses it,
since what each match was is in the file, not the patch.

## Replacing a whole block: `hunk quote`

`@@ old` wants the text it replaces, and for a block of a hundred lines that
means pasting a hundred lines, which is slow and is where mistakes get in. When
you know the block by its line numbers, `hunk quote FILE START END` prints it
as a hunk instead: `@@ file FILE`, `@@ old`, and lines START through END,
counted from 1. Either may be `$`, the last line, so a range to the end of the
file needs no count: `wc -l` is one short when the last line has no newline.
Spaces round a number are dropped, as macOS `wc -l` pads its count.

```sh
{
  hunk quote src/parse.go 40 95 --new new/parse.go
  hunk quote src/parse.go 210 262
  cat <<'HUNK'
@@ new
func walk(t *Tree) error {
	return walkFrom(t.Root)
}
@@ file src/main.go
@@ old
	parse(src)
@@ new
	parse(src, defaults)
HUNK
} | hunk --dry-run
```

```
quoted src/parse.go 40-95, 56 lines: "func parse(src []byte) (*Tree, error) {" to "}"
quoted src/parse.go 210-262, 53 lines: "func walk(t *Tree) error {" to "}"
M src/parse.go +5 -105
M src/main.go  +1 -1
2 files, 3 hunks, +6 -106 (dry run: nothing written)
```

`--new FILE` adds `@@ new` and FILE's content, so the range is replaced by it.
It is the way to take a payload from a file: a patch has no directive for one,
and a line such as `@@include lib.zig` in a payload is refused. `--new -` reads
the replacement from stdin, as `-f -` reads a patch, and a file named `-` is
`--new ./-`.
Without it the hunk stops after the old text, and you write `@@ new` and the
replacement yourself, as the second one above does. Either way what comes out
is a patch like any other: concatenate it with other hunks, pipe it in, and it
is one batch and one transaction.

Nothing about applying changes, and `hunk quote` writes nothing to the tree. The
quoted text still has to be in the file exactly once when the batch is applied,
so a range too short to be unique is refused there, and so is a file that
changed in between.

**What it cannot check is the numbers.** The text it quotes is whatever is at
those lines now, so it always matches. A line number that has gone stale since
you read the file, or is off by one, quotes a different block, and that block
is then replaced at exit 0. So each range's first and last line are printed on
stderr, the `quoted` lines above, and the way to use them is to run the batch
with `--dry-run` first, read them, and run it again without. Every range is
read before anything is applied, so all the numbers are the file's as it is
now, not as an earlier hunk in the batch will leave it.

What it decides for you, so that the result is whole lines whichever file ends
in a newline:

- **A range is whole lines and so is the replacement.** `old` is the lines
  without the last one's line ending and `new` is the `--new` file without its
  last one, so a file or a replacement with no final newline comes out the same
  as one with it, and a CRLF file stays CRLF under the default `--eol auto`.
- **An empty `--new` file deletes the lines**, endings included, leaving no
  blank line behind. `--new /dev/null` is one. An empty stdin under `--new -`
  is refused instead: a command that failed and printed nothing into the pipe
  would otherwise delete the range.
- **A line that would read as a directive is refused**, in the range or in the
  `--new` file, naming the file and the line. A replacement that quotes
  `@@ delete b.txt` must not delete `b.txt`. Give `--marker` another prefix, to
  every `hunk quote` and to the `hunk` that applies the batch, and write the
  batch's other hunks under it too.
- **`FILE` is found as the apply will find it**: relative to `--root`, and
  refused for the same reasons in the same words.

**A refusal is written into the patch as well as to stderr.** The `hunk` at the
end of a brace group cannot see a command inside it fail, so a quote that
refused and printed nothing would leave the rest of the batch to apply without
it. Instead it prints an `@@ end` line that carries the reason. `@@ end` takes
no argument, so the batch stops at exit 1 with nothing written, and says why:

```
hunk: patch line 66: "@@ end" takes no argument; found: refused by hunk quote: src/parse.go has 180 lines, so there is no line 210
```

`hunk quote` exits 1 for a call that is wrong whatever the tree holds (a flag,
a number, START after END, a `--new` file that cannot be read, a `--new -`
whose stdin is a terminal or empty), 2 for what the tree decides (a FILE the
apply would refuse, a line past the end, a `$` in an empty FILE or a START of
`$` after END, a directive line, a range that is one empty line), and 5 for an
I/O error. `hunk quote --help` has the whole of it.

## Undoing a patch: `hunk invert`

A patch applied on top of other uncommitted work in the same files has to come
back out before either can be committed alone, and `git add -p` is interactive.
`hunk invert` prints the patch that undoes a patch, which applies like any
other:

```sh
hunk invert -f p.hunk | hunk --dry-run   # read it
hunk invert -f p.hunk | hunk             # take the patch out
git commit -am 'the work under it'
hunk -f p.hunk                           # and put it back
```

Each replacement has its old and new swapped and keeps its count, and the
hunks come last first, since each undoes the file as the hunks before it left
it. The apply checks the inverse as it checks any patch: each new text has to
be in its file exactly as many times as the hunk wrote it, so an inverse whose
text the file no longer holds, or holds somewhere else too, is refused with
exit 2 and nothing is written. Apply it with the `--eol` and `--marker` the
patch was applied with. It reads no tree, and takes its patch from `-f` or
stdin.

A `@@ create` becomes a replacement that takes the created text out of the
file, then a `@@ delete`, so a file whose created text has changed since is
refused rather than deleted. What it cannot check is that the file holds
nothing else: no hunk can say "only if the file is exactly this", so text added
to a created file since is deleted with it. Read the `--dry-run`. A directory
the create made is left in place, empty. And under `--eol auto` the inverse's
text is written in the line ending its file has most of when the inverse is
applied, as any patch's is, so a patch that changed which ending that is, as
joining the only two lines of a CRLF file does, gets its text back in the other
one.

Some hunks have no inverse the patch can say, and a patch with any of them is
refused with exit 1, every such hunk named:

- `@@ delete`: the patch does not hold the bytes to put back.
- `@@ append`: it may also have ended the file's last line, and the line ending
  it added is the file's.
- `@@ prepend`: the line ending it may have added is the file's, under the
  `--eol` it was applied with.
- `@@ re`: what each match was is in the file it was applied to, not in the
  patch; `--inverse-to` writes its undo.
- a replacement with an empty `@@ new`, which took text out: nothing is left in
  the file to find its place by.
- a replacement whose `@@ old` has a line that is `@@` glued to a word that is
  no directive, such as `@@include x`, which its `@@ new` does not: the inverse
  would write it back, and a patch refuses that. Under another `--marker` it
  is text.

As with `hunk quote`, a refusal is written to stdout as well, as an `@@ end`
line, so the `hunk` it is piped into stops at exit 1 rather than applying
nothing at exit 0. `hunk invert --help` has the whole of it.

### An undo written by the apply: `--inverse-to`

`hunk invert` has only the patch, so it refuses what the patch alone cannot
undo, and an inverse whose new text the file holds more often than the patch
wrote it is refused when it is applied: by then the edit is in, and other work
may be on top of it. Planting bugs to see the tests catch them, an agent met
both, and the second time did not notice, and the next plant went in on top of
the first. The apply knows every file's bytes before and after, so it can write
an undo that always applies:

```sh
hunk -f plant.hunk --inverse-to undo.hunk
# ... run the tests ...
hunk -f undo.hunk
```

The report's last line is the command that applies it, `to undo: hunk -f
undo.hunk`. Each of its hunks quotes as many whole lines around its change as
the file needs to hold that text once, so a deletion, a new text the file
holds elsewhere, a `@@ delete`, an `@@ append` and a `@@ prepend` all undo; a
replacement that `hunk invert` could undo is written as it would write it.
Changes whose quotes would overlap, as many on one line do, are undone by one
hunk, so a line is quoted once however many changes it holds.
Before anything is written the inverse is read back and applied in memory to
the files as the batch leaves them, and has to put every one back exactly,
bytes and whether it is there at all. Where the file holds lines that read as
directives, the inverse is written under another `--marker`; where it puts back
a line that looks like a mistyped heredoc delimiter, it needs
`--allow-mistyped-delimiter`; where a file mixes line endings, `--eol strict`.
The command says which, and under `--quiet` that line is still printed. With
`--root` or `--allow-outside-root`, the command has them too.

`FILE` is written before the batch, and removed again if the batch does not
stay: a `--verify` that fails and rolls back, a signal, a write that fails. It
stays under `--keep-on-fail`, where the batch does. A `FILE` that exists is
refused, exit 1, since it may be the undo of an earlier batch nobody applied;
so are `--try` and `--each`, which put every file back, and `--dry-run`, which
writes nothing. A batch that deletes a file of a mode `@@ create` cannot give
back, an executable script, is refused at exit 1 too. A batch that changes
nothing has nothing to undo, and no file is written. As with `hunk invert`, a
directory a create made is left, empty, and the undo is refused, exit 2, if
the text it quotes has changed since.

## Verify, and rollback

`--verify CMD` runs after a successful apply, from `--root`, through `sh -c`.
If it exits non-zero, every file goes back and so does the exit code. You do not
need a backup and you do not need a cleanup step. To keep the changes instead,
and read what broke before fixing forward, pass `--keep-on-fail`; the exit is
still 3. If the command cannot start at all, with no `sh` on the `PATH` for
instance, nothing is written and the exit is 5: an edit that was never checked
is not kept.

A patch sent on stdin, as a heredoc, is nowhere but in the command that sent
it, and the fix for a failed verify is usually one more hunk: the caller of a
function whose signature the batch changed. So when `--verify` puts back a
batch whose patch came on stdin (no `-f`, or `-f -`), `hunk` keeps the patch,
its bytes as they came, in a new file in the temporary directory (`$TMPDIR`;
`TMP` on Windows), and the report's last line names it:

```
hunk: applied 2 hunks, verify failed, rolled back 1 file

$ go build ./...
./report.go:41:14: not enough arguments in call to area
(last 1 of 1 lines)

the patch is kept in /tmp/hunk-patch-2210473.hunk, to change and resend with -f
```

Resent as it is, it fails as it did. Change it, or send it with the missing
hunk after it: patches one after another are one batch, so
`cat /tmp/hunk-patch-2210473.hunk more.hunk | hunk --verify 'go build ./...'`
applies both or neither. `--json` carries the path as `kept_patch`. The same
goes for a verify that could not start, a rollback that could not finish
(exit 4), a signal while the batch was on disk, and a patch refused at exit 2,
under `--dry-run` and `--try` too. Nothing is kept for a patch given with
`-f FILE`, which is a file already, under `--keep-on-fail`, whose batch stays,
or after a `--try` whose batch applied, which is for an edit you do not mean to
keep.
The file is readable by its owner only, and is not removed: the system clears
its temporary directory. A patch that could not be kept is said in that line's
place, and the exit is the rollback's.

`CMD` is any shell command, run with your permissions, and so is `--try`'s:
that is what the two flags are for. So a harness rule that allows `hunk` allows
every command those flags carry. An agent that may run `hunk` without asking may
run anything through `--verify`, and a rule should be written knowing that.

This is the flag worth reaching for whenever a batch touches more than one file
of a compiled language. Every hunk can match, every file can be plausible on its
own, and the batch can still not build, because what broke is *between* the
files.

`--verify` decides on the command's exit status, and a shell pipeline's status
is its last command's. So `go test ./... 2>&1 | tail -5` exits 0 with every test
failing, and a verify written that way cannot fail. `hunk` refuses one at exit
1, before it reads the patch: a `--verify` command whose last pipeline ends in
a filter whose exit is 0 whatever it reads: `tail`, `head`, `tee`, `cat`,
`uniq`, `wc`, `cut`, `tr`, `nl`, `column`, `tac`, `rev` or `fold`; a `sort`
without `-c` or `-C`, a `sed` with no `q` or `Q` in its words, an `awk` with no
`exit` in its words and no option but `-F` or `-v`, or `pawl fold`. The four
are read for their words because each can be a test: `sort -c` exits 1 on
input out of order, a `sed` script can quit with a status, an `awk` program
can exit with one, and `pawl`'s other commands are tests. Anything `hunk` is not
sure of runs as written. Drop the pipe. The command's output is printed
only when the verify fails, and then only its last 40 lines, which
`--verify-lines N` changes. A pipeline that ends in `grep` is left alone,
because `grep`'s status depends on what it read, except a `grep -v`: it exits
0 whenever one line it reads does not match, which for a build's output is
always, so it is refused the same way, unless `-q`, `-c`, `-l` or `-L` has it
print no lines and makes it a test. And a single `--try` is left alone, since
its tree goes back whatever its command says. Under `--try --each` the exit
is the result, so its command, `--try-first`'s and `--build`'s are refused the same way. The
check reads plain pipelines and nothing cleverer: a command with a subshell, a
command substitution or a here-document runs as written, and so does one that
says `set -o pipefail`, which is how to keep a pipe and still have the verify
fail.

A `--verify`, `--try`, `--try-first` or `--build` given an empty command, as `"$CMD"` is when
`CMD` is unset, is refused at exit 1 rather than read as left out. Read as left
out, `--try ''` would apply the batch and keep it. So is every flag given an
empty path or duration, in `hunk`, `hunk invert` and `hunk quote` alike, and an
empty patch file name under `--each`: read as left out, `--root "$DIR"` with
`DIR` unset would edit the directory you are in, and `-f "$PATCH"` would apply
whatever is on stdin. A path of spaces is a name, and is looked for.

One subtlety, because it is the one behaviour that could make the tool
dangerous. If your verify command rewrites files (`gofmt -w`, `prettier
--write`, `make fmt`), pass `--verify-may-format`. Without it, a file that
changed after `hunk` wrote it is left alone rather than reverted, and the exit
is 4. `hunk` cannot tell a formatter from another process writing the same tree,
and silently discarding somebody else's work is worse than stopping. A file's
original bytes are nobody's work, though: a file the command wrote back exactly
as it was, or a deleted one it recreated that way, is put back like any other,
mode and all, under either flag. A file `hunk` created that is already gone is
another exception: gone is what rolling a create back leaves, so it counts as
rolled back and the exit stays 3, with one line naming the file as removed by
something else.

What `hunk` wrote into a file it left alone can still be taken back out. For a
file the batch modified and something has since rewritten, the report names a
patch it wrote to the temporary directory, and the command that applies it:

```
  To take the patch back out of it as it is now: hunk -f /tmp/hunk-undo-N.hunk
```

Each of its hunks quotes the text `hunk` wrote, so applied, it takes out the
batch's edits and keeps whatever the other writer did elsewhere in the file;
where the other writer changed that text, it is refused at exit 2 with nothing
written, and the report says what is there instead. It carries the batch's
`--root`, and any `--marker` or `--eol strict` it needs. `--json` gives it on
the file's entry as `"undo"`: its path, and the arguments to `hunk` that apply
it. None is written for a file the batch created or deleted, or emptied, since
undoing those takes a delete or a create, which would take the other writer's
text with it; nor under `--isolated`, where the tree is never written.

Rollback acts only on what `hunk` left there, and asks without following
symbolic links. A link standing where `hunk` created, deleted or rewrote a file
is not `hunk`'s, under either flag: rollback leaves it, names the file, and the
exit is 4, since restoring would replace the link with a regular file. A
directory `hunk` made for a new file is removed only while it is still that
directory and empty. One the verify wrote into, or replaced with something
else, is left where it is and named in one line, and the exit stays 3, because
the batch's own changes are undone. And before it touches a file, rollback
checks every directory on the way to it against the one `hunk` wrote through:
if the verify replaced one, with a link or another directory, the file is left
and named, exit 4, rather than restored, created or removed wherever the name
now leads. That holds under `--verify-may-format` and `--try` alike.

`--try CMD` is for an edit you do not mean to keep: a print statement, a
measurement, a deliberate hang to see what the logs say (with `--timeout`). It
applies the batch, runs `CMD` the way `--verify` would, puts every file back
whatever `CMD` says, and exits with `CMD`'s own status. The report starts
`tried` whatever `CMD` said, on stdout when it passed and stderr otherwise, so
a caller can tell `CMD`'s 2 from `hunk`'s own; in `--json`, `try.ran` says it.
If a file could not be put back, because `CMD` rewrote it, the exit is 4, and
`--verify-may-format` puts it back anyway.

### Several patches, one at a time: `--try CMD --each`

A deliberate-break run applies each of a set of small patches alone against
the test suite, to see that the suite notices each one. A shell loop round
`--try` misreads what its exit conflates on purpose: a patch with a typo exits
1 like an ordinary catch, so it scores as "caught" forever; a command that
exits 2 reads as "did not match" and one that exits 124 as a timeout; and when
a file cannot be put back, the report's first line says `the command exited
0`, which a loop reading that line scores as a missed break before carrying on
against a broken tree.

`--each` is that loop done right, once:

```sh
hunk --try 'zig build test' --timeout 170s --each breaks/*.hunk
```

The patches are the arguments after the flags, so the files come last: an
argument after the first patch that begins with `-` is refused, exit 1,
nothing tried, and named, since it is not read as a flag. `--each` itself may
go anywhere among the flags.

Every patch is read, parsed and validated before the first try, and one that
fails refuses the lot, nothing tried, so the typo in patch 19 is found before
the first command runs. Then the command runs once on the tree as it is, with
no patch applied, and has to pass: a command that fails there fails under
every patch, and each would read as caught. A test filter that matches nothing
(pytest exits 5), an exit taken from the wrong end of a pipe, a `cd` from the
wrong directory: each is refused there, exit 1, nothing tried, with the
command's output shown. Then each patch alone, in the order given: apply, run
the command, put every file back, exactly as one `--try` does, with
`--timeout` applying to each command separately. One line per patch goes to
stderr as it finishes, so a run your harness kills still shows every patch
that completed:

```
tried breaks/01-shadow-reach.hunk   the command exited 1 (41.2s)
tried breaks/06-texture.hunk        the command exited 0 (38.0s)
tried breaks/19-loose.hunk          the command timed out after 170s
tried 3 patches and put back every file; 1 exited nonzero, 1 exited 0, 1 timed out (249.2s)
```

When the last patch is back and at least one was caught, the command runs on
the tree as it is once more, after `--build` where there is one. Something
besides the patches can change during a run, a tool upgraded or a service
gone, and then every later patch reads as caught by that rather than by its
test. A run that fails there is exit 3, told above the summary with its
output, and the summary ends `but the command now fails with no patch
applied`.

The set can be one file, a heading per break: `@@ patch NAME` begins a patch,
and the lines from there to the next heading are its text. Each is tried
alone and reported as `FILE:NAME`; files with and without headings mix
freely. Every fault in the headings refuses the lot before the first try,
named by the combined file's line: a heading with no name, two patches with
one name, content above the first heading, a heading with nothing under it.
Only `--each` reads the heading, and a plain apply of a file holding one is
refused, exit 1, so a break set is never applied whole by accident.

To try some of a set and not all of it, name them as the lines do:

```sh
hunk --try 'go test ./...' --each breaks.hunk:m07-off-by-one breaks.hunk:m12-nil-map
```

Only those are read as patches, matched and tried, so a fault in another of
the set's patches does not stop the run, though one in its headings does. A
name the set does not have is refused, exit 1, nothing tried, with the names it
has; so is a patch given both by its name and with the whole of its file. A
file whose own name has a colon in it is still that file.

A set kept outside the tree, in a directory `mktemp -d` made, is named by an
absolute path, and the part of each line that tells one patch from another
would come after it. So where every patch was given by an absolute path and
they share a directory below the root, the lines leave it out and say it once,
before the first line that names a patch:

```
patches in /var/folders/rb/x1/T/tmp.7wpB70kdLt/
tried breaks.hunk:one-break      the command exited 1 (0.0s)
tried breaks.hunk:another-break  the command exited 1 (0.0s)
```

The dry run's lines, the `--measure` table's columns and the summary's
`stopped at` and `not tried` name patches the same way. A warning and a
refusal before the first patch stand alone, so they give the whole path, and
so do `--json` and `HUNK_PATCH`. Names given relative are printed as given.

A patch that edits a break set quotes lines like `@@ patch` and `@@ old`, so
give it another `--marker`. Without one those lines are directives, and every
refusal they cause names `--marker`: an `@@ old` they leave empty or without
its `@@ new`, an `@@ new` with nothing to close, text after `@@ end`. The one
exception is an `@@ old` that `@@ new` follows at once, refused as an empty
old with the ways to insert text instead, which is what that shape usually
means. A refusal of a patch in a set counts every line in the combined file,
the `@@ old` a message names included.

The command's output is printed only under a patch whose command exited 0 or
timed out, since those are the ones to investigate. To see what caught the
others, give `--verify-lines N`: then the last N lines of every patch's output
print under its line, the caught ones too, and a suite whose last lines name
the failing test says what caught each break. That is the way to shorten it:
a command, a `--try-first` or a `--build` whose last pipeline ends in one of `--verify`'s
filters, or in a `grep -v`, is refused under `--each`, exit 1, nothing tried,
since the exit scored would be the filter's. `--json` carries the same tail
for every patch, given or not: its last `--verify-lines` lines, 40 by default,
not its whole output.

To count what caught each break, give `--count RE`, a Go regular expression.
Each patch's line says how many lines of its command's output match it, read
from the whole output and not the `--verify-lines` tail, so a pattern for a
failing test says how many tests the break failed, and the lines themselves
follow it, so it says which:

```sh
hunk --try 'go test ./...' --build 'go vet ./...' --count '^ *--- FAIL' --each breaks.hunk
```

```
tried breaks.hunk:m01-off-by-one  the command exited 1 (4.2s), 3 lines matched
  --- FAIL: TestSplit (0.00s)
      --- FAIL: TestSplit/empty (0.00s)
      --- FAIL: TestSplit/one (0.00s)
tried breaks.hunk:m02-nil-map     the command exited 2 (0.9s), 0 lines matched
tried 2 patches and put back every file; every command exited nonzero, 1 with no line matched (5.1s)
```

The first 10 lines it matched are shown, then `(and 12 more)`; under `--runs`,
each run's under its number. A run with no patch applied that fails, before the
first patch or after the last, shows them too, above its output, so the test
that failed is named even where `--verify-lines` cuts it off:

```
hunk: the command exited 1 with no patch applied, so every patch would read as caught; nothing was tried
  --- FAIL: TestSplit (0.00s)
```

A break whose command exited nonzero with no line matched was stopped by
something other than what the pattern names, a panic or a harness that gave
up, and the summary counts those; the exit is as it would be without
`--count`. A line is matched without the carriage return a Windows tool ends
it with, so a `$` in the pattern works. A run that timed out is counted, from
what it printed before the timeout; a `--build`'s output never is, and nor is
a run a signal ended. Under `--measure` every run is counted, `base` included.
In `--json`, `each.count` is the pattern, and every run of the command has
`matched`, the runs on the tree as it is (`try_baseline`,
`try_baseline_after`) too, and `matched_lines`, the first 10 of those lines,
where there were any. An empty pattern, one Go's regexp does not read,
`--count` given twice, and `--count` without `--each` are refused, exit 1,
nothing run.

Where the command can pass a break the second time it sees it, as a build that
caches a step's result can, a single failing run does not show the break was
caught. Give `--runs N`, and the command runs N times back to back wherever it
ran once: with no patch applied before the first patch and after the last,
where every run has to pass, and under each patch, which counts as caught only
when all N runs exit nonzero. `--build` still runs once each time, and
`HUNK_ROUND` is the run's number, so one command can keep every run's output:

```sh
hunk --try 'zig build test' --build 'zig build' --runs 2 --each plants.hunk
```

```
tried plants.hunk:unused-var  the command exited 1 and 1 (8.2s)
tried plants.hunk:cached      the command exited 1 and 0 (5.9s); caught by 1 of 2 runs
tried 2 patches and put back every file; 1 exited nonzero in each of 2 runs, 1 exited nonzero in only some runs (14.1s)
```

A patch some runs caught and others did not makes the exit 3, as a break that
passed does. A run that timed out, was interrupted or could not start ends that
patch's runs, and its line says which run it was; a check with no patch
applied stops at the first run that fails, and its refusal says which.
`--verify-lines` prints every run's tail, each under `(run 1 of 2)`, and under
a patch that any run passed it prints them without being asked. `--count`
counts each run, `3 and 0 lines matched`. In `--json`, `each.runs` is N, and
each patch and each run on the tree as it is has `runs`, every run in order;
a patch's own `status` and `output` are those of its first run that exited 0,
or else its last. `--runs` without `--each`, with `--measure`, or below 1 is
refused, exit 1, nothing run.

To keep every patch's whole output, let the command name a file for it. Each
run's build and command get `HUNK_PATCH` in their environment, the patch as its
line names it, or `base` for a run with no patch applied, and `HUNK_ROUND`, the
run's round, which is 1 outside `--measure`: `--try 'go test ./... >
"/tmp/out/$(basename "$HUNK_PATCH").log" 2>&1'`. Keep the files outside the
tree, which `--isolated` removes. A patch file named `base` is refused; give it
as `./base`.

The run stops at once where carrying on would lie: a file not put back (exit
4, the block names it), a patch refused after the preflight passed (the tree
changed under the run, by the command or by another writer), a command that
cannot start, a signal. Patches the stop left untried are listed as not tried.

The exit is the run's, never a command's: 0 when every patch was tried and
put back and every command exited nonzero; 3, as a verify whose verdict went
against you, when a command exited 0 or timed out, a patch was left out as
stale (`--skip-stale`, below), or the command failed with
no patch applied after the last patch; 1, 2, 5 or 6 when the run refused or
stopped; 4 when a file was not put back. In `--json` the run is an
`each` object, one entry per patch, so a script reads `each.patches` rather
than the lines.

A set that is kept goes stale: the code moves on, and some of its patches no
longer apply. That refuses the run, exit 2, as a typo in a new set should. Give
`--skip-stale` to try the rest: each patch that would not apply is listed
first, with why, and the summary counts them.

```
stale breaks.hunk:m07-off-by-one  would not apply, not tried

hunk 1  src/split.go  (patch line 61)
  expected 1 occurrence, found 0

  no anchor found: not one line of your old appears in the file,
  even ignoring whitespace. The text is not there.

tried breaks.hunk:m01-nil-map     the command exited 1 (4.2s)
tried 1 patch and put back every file; every command exited nonzero, 1 stale and not tried (4.4s)
```

The exit is then 3 at best and never 0, since a patch left out was shown
nothing. In `--json` its entry in `each.patches` has `"stale": true`, and why is
in `failures` under its name. A patch that cannot be read, a path out of the
root and a set with nothing left to try refuse the run all the same.
`--dry-run --skip-stale` checks a kept set and runs nothing.

**A break that does not compile reads as caught.** Zig and Go exit 1 for a
compile error as for a failing test, and deleting one line easily leaves an
unused parameter or variable behind, which both refuse. So the test command
exits nonzero and the patch counts with the caught ones, though it never
reached a test. `--build CMD` tells the two apart:

```sh
hunk --try 'go test ./...' --build 'go vet ./...' --timeout 170s --each breaks/*.hunk
```

The build runs once on the tree as it is, before the command does, and a
failure there refuses the run, exit 1, nothing tried: every patch would read
as not built, true of each line and false about each patch. Then it runs after
each patch is applied and before the command. A patch whose build exits
nonzero or times out is put back without its command running, and its line
says so, with the build's output under it, which is the compile error to fix
the patch from:

```
tried breaks/01-shadow-reach.hunk  the command exited 1 (41.2s)
tried breaks/04-depth-unused.hunk  did not build: the build exited 1 (1.6s)

$ go vet ./...
# example.com/faults
# [example.com/faults]
vet: ./reach.go:88:2: declared and not used: depth
(last 3 of 3 lines)
tried 2 patches and put back every file; 1 exited nonzero, 1 did not build (44.4s)
```

A patch that did not build is counted apart in the summary and makes the exit
3, since a break that never reached a test was not shown caught. The build
has to compile what the tests compile: `go vet ./...` or `go test -run '^$'
./...`, `zig test --test-no-exec FILE`, `cargo test --no-run`. `go build
./...` and `cargo build` leave the test files out.

Without `--build`, a run that caught a patch ends with a warning on stderr,
after a blank line under the summary:

```
warning: without --build, a patch that does not compile is counted as caught, since the command exits nonzero for it as for a failing test; --build CMD tells the two apart, and --count RE counts the lines a failing test prints
```

It comes in any language, since a syntax error stops a Python suite before
its first test as a compile error stops a Go one, and it does not change the
exit. A patch's own warnings come after it. It is left out under `--count`,
whose summary already counts a catch that matched no line, under `--measure`,
where nothing is a catch, and from a clean run under `--quiet`, as the summary
is. `--json` carries it first in `warnings`, with `kind` `no_build`, the
sentence as `message`, `patch_line` 0, and `path` and `text` empty, since it is
about the run and not a line of a patch.

`--dry-run --each` is the preflight alone, one diffstat line per patch. And
`-f` given twice is refused rather than read as the last one, which it
silently was before `--each` existed.

### A quick command first: `--try-first`

A break set is often tried against a whole test suite, one small part of which
catches most of the breaks. Name that part, and the suite runs only for the
patches it did not catch:

```sh
hunk --try 'make test' --try-first 'make test-lib' --count '^--- FAIL' --each breaks.hunk
```

```
tried breaks.hunk:m01-nil-map     the first command exited 1 (5.1s), 2 lines matched
  --- FAIL: TestSplitEmpty (0.00s)
  --- FAIL: TestSplitNil (0.00s)
tried breaks.hunk:m02-off-by-one  the command exited 1 (71.4s), 1 line matched
  --- FAIL: TestServerPages (0.31s)
tried 2 patches and put back every file; 2 exited nonzero, 1 of them under the first command (231.7s)
```

The first command catches a patch in one way: it exits nonzero by itself, and
at least one line it printed matches `--count`. A compile error and a crash exit
nonzero too, and print no such line. After any other end, an exit 0, a timeout
or no line matched, the `--try` command runs, and its result is the patch's.
Under `--runs N` the first command runs N times and catches a patch only when
every run does.

Name a part of what `--try` runs, and nothing else. `hunk` cannot check that,
and a first command that tests something the suite does not would count as
caught a patch the suite lets through.

The first command has to pass with no patch applied, before the first patch and
after the last, as the `--try` command has to, and in the same words: a failure
before is refused, exit 1, nothing tried. `--build` runs before either, and
`--timeout` applies to each separately. In `--json`, `each.try_first` is the
command, `try_first_baseline` and `try_first_baseline_after` are its runs with
no patch applied, and a patch has its run in `try_first`, with `"caught": true`
and the patch's own `ran` false where it caught the patch. `--try-first` without
`--count`, and with `--measure`, is refused, exit 1.

### Writing a break set from a pattern: `hunk breaks`

Where the breaks are all of one kind, a value passed at forty call sites and
each to be replaced in turn to see that a test notices, the set does not have
to be written by hand or by a script. `hunk breaks` prints it: one patch for
every line of a file that a pattern matches, with the match replaced.

```sh
hunk breaks --re '(?:self\.|opts\.)?hash_seed(\s*[^\s:]|$)' --with '0$1' --stop-at '^test "' src/map.zig > plants.hunk
hunk --try 'zig build test' --build 'zig build' --each plants.hunk
```

```
@@ patch map-212
@@ file src/map.zig
@@ old
    var it = self.items.iterator(self.hash_seed);

@@ new
    var it = self.items.iterator(0);

```

Each patch's old text is its line, grown by whole lines above and below until
the file holds it exactly once, so every patch applies alone. That growing is
the part a script gets wrong: a line that is the same in two functions, or a
line whose text is inside a more indented copy of itself. A patch is named by
its file, without directories or extension, and its line, `map-212`; where
two files given together would share a name, each file's whole path is used.
On stderr, a count for each file, and for the set where there are several.

The pattern is a Go regular expression (RE2), as `@@ re` has it, matched
against each line without its line ending. The replacement is a template:
`$1` is the first group, `${name}` a named one, `$$` a dollar sign. RE2 has no
lookahead, so "not before a colon" is written as above, by capturing what
follows the match and putting it back. A match the replacement leaves as it
was gets no patch, and the count says how many there were.

- `--each-match` writes one patch for each match rather than each line, named
  `map-212-1`, `map-212-2`: a line with two call sites is then proven twice.
- `--skip-re RE` leaves out the lines RE matches, comments for instance.
- `--stop-at RE` leaves out the first line RE matches and every line after
  it, for tests at the foot of a file. Both kinds of line still serve as
  context.
- `--marker`, `--root` and `--allow-outside-root` are the apply's.

Before anything is printed, every patch is read back as `--each` reads one and
matched against the file, so the set is one `--each` takes. A line that cannot
be a patch, because it would read as a directive under the marker or because
the apply would refuse it, refuses the whole set, exit 2, naming the line.
Nothing is written to the tree. A refusal is printed on stderr and, as
`hunk quote`'s is, on stdout as an `@@ end` line, so a set redirected to a
file by a call that was refused is refused by `--each` and not tried as an
empty one. What it cannot know is whether a break compiles: that is what
`--build` is for.

### Comparing patches: `--measure`

`--each` scores each run by the command's exit, for breaks. To compare patches
by what the command prints instead, such as a benchmark's numbers for each
version of one function, add `--measure`:

```sh
hunk --try 'go test -run "^$" -bench Parse .' --measure --rounds 3 --each v1.hunk v2.hunk
```

Every patch is validated before the first run, as under `--each`, and the run
holds the tree until it ends. Then each round runs the command on the tree as
it is, named `base`, and then under each patch alone, putting every file back
after each. `--rounds N` (default 1) does that N times, interleaved, so that
drift on the machine falls on base and every patch alike. A `--build` runs
before every run's command, base's included, since what a patch's build left
behind is not base's. Every run gets its line, with the last `--verify-lines`
lines of its output under it, and with more than one round, its round:

```
tried base     round 1  the command exited 0 (3.1s)
tried v1.hunk  round 1  the command exited 0 (3.4s)
...
                         base    v1.hunk         v2.hunk
BenchmarkParse-10        412345  412345   1.00x  398120   0.97x
BenchmarkParse-10 ns/op  2904    2607.5   0.90x  3011     1.04x
ok example.com/parse s   3.012   3.012    1.00x  3.105    1.03x
tried base and 2 patches in 3 rounds and put back every file; every command exited 0 (29.6s)
```

The table before the last line is the numbers the runs printed: a row for each
number of each kind of line, a column for base and each patch, each cell the
median across the rounds, the mean of the middle two for an even count, and
after each patch's cell its ratio to base. A line's kind is the line with its
numbers taken out and its spacing made even, so every printing of it, in
every round and as often as one run prints it (`-count 5`), is a sample of its
rows. A number is a field of digits, with a sign, a point and an exponent
where it has them, and a unit of letters, `%` and `/` alone stuck to it
(`3.4s`, `35ns`); a bracket or quote around it, a `key=` before it and a comma
or colon after it are let through, but a number in a word (`arm64`,
`BenchmarkParse-10`) or with more after it (`1.2.3`, `2026-11-10`, `0x1f`) is
text, and a unit that changes between runs (`980ns`, then `1.02µs`) makes two
kinds of line. A row is named as benchstat names one: the text before its
line's first number, then the number's own word, its unit, its key or the
field after it; rows that would share a name take the number's place in its
line, `(2)`. Every line a run printed is read, not only the tail shown, and a
run that timed out is left out. A row that not every side printed comes after
the rest, with `-` in the cells it has no sample for, and a ratio is `-` where
base's median is 0. A run that stopped prints no table, and neither does
`--quiet` on success.

A number that was one value in every run, on every side, is left out of the
table, and a line under it counts them: `12 numbers were the same in every run
and are left out`. A bench line holds its input's size and its memory beside
the one or two numbers that move, and a row of `N  N  1.00x` for each says
nothing a count does not. The same is by value, so `5` and `5.0` are one, and
across every sample: a number that moved in one round of one side stays, and
so does one that a side did not print, since its `-` is the news. A row keeps
the name it would have had among them all, `(4)` for the fourth number of its
line. Where every number was the same there is no table, only `all 16 numbers
the runs printed were the same in every run`.

No status is a catch. The run with no patch applied is an entry rather than a
gate, nothing runs again after the last patch, and a command piped into `tail`
or `grep` is let through, as a single `--try`'s is, since no exit is scored; a
`--build` piped into one is still refused, since its exit decides whether the
command runs on what it built. The exit is 0 when every run ran to its end,
whatever it exited, and 3 when one timed out or did not build, since a
measurement is missing; a stop is as under `--each`. Under `--quiet` only a run
that timed out, did not build or stopped the run prints its line.

`HUNK_ROUND` counts the rounds from 1, so with `HUNK_PATCH` one command can keep
each run's whole output: `bench > "/tmp/bench/$(basename
"$HUNK_PATCH").$HUNK_ROUND"`. In `--json`,
`each.measure` is true, `each.rounds` is N, and once the runs begin
`each.patches` has an entry per run, in the order they ran, each with its
`round`, and `base: true` on the runs with no patch. Once every run has run,
`each.table` is the table: its `sides`, base first, and its `rows`, each with
its `label`, its `line` with the numbers taken out, the `number`'s place in
that line, and per side a `medians`, a `ratios` and a `samples` entry, `null`
where the side has none and for base's ratio. Every row is there, and one the
text leaves out as the same in every run has `same: true`.

### Trying in a copy: `--isolated`

`--try` and `--each` put each patch into the tree itself and take it out
again, so anything else that reads the tree meanwhile reads the patch as if it
were real: a build in another terminal, an editor's language server, a test
watcher, a sync to another machine. A long mutation run beside a long build is
the case that found it: the build compiled one of the mutants and failed, and
a build that had shipped would have shipped it. The lock below keeps other
`hunk` runs out, and nothing else.

`--isolated` runs the whole of it in a copy:

```sh
hunk --try 'zig build test' --build 'zig build' --isolated --each breaks/*.hunk
```

Every patch is matched against the tree itself first, so one that would not
apply is refused as it would be without the flag, and nothing is copied for it.
Then `--root` is copied once into the temporary directory, and every patch is
applied, built, run and put back there, with the copy as the command's working
directory. The tree is read once and never written, and its lock is let go as
soon as the copy is made, so it can be edited while the run goes on. The copy
is removed at the end, after a Ctrl-C too; only SIGKILL leaves it behind. A
single `--try --isolated` works the same way, and its report says where the
batch was rather than what was put back:

```
tried 1 hunk in a copy of the tree; the command exited 1 (2.0s)
```

The copy is all of `--root`, `.git` and build caches included, so that the
command sees the tree it would have seen, with every file's mode and
modification time, since a build that compares times would otherwise take an
object copied after its source for an up-to-date one. A link to an absolute
name under the root points at the same name in the copy; named pipes, sockets
and devices are left out, and so is anything removed while it is being copied,
as a build's cache can be. A command that names the tree by its full path
reaches the tree itself, not the copy, and one that reaches out of `--root` by
a relative path finds nothing (below). `--isolated` is refused with
`--verify`, which keeps its batch in the tree; with `--allow-outside-root`,
since a file outside the root is not in the copy; and with
`--verify-may-format`, since nothing but the command writes in the copy, so a
file it rewrote is put back regardless.

Each file is cloned where the filesystem can clone it. On macOS hunk clones it
with `fclonefileat` on APFS, and on Linux the kernel does the same through
`copy_file_range` on btrfs and XFS: the copy shares the tree's blocks until one
side writes, so a 60 GB build cache is copied in seconds into next to no space,
and a write in the copy goes to blocks of its own, never to the tree. Anywhere
else every byte is copied, and a large `node_modules`, `target/` or
`.zig-cache` makes the copy slow and as big as the tree: on HFS+, exFAT, ext4
or a network share, in a `/tmp` that is tmpfs, where the copy is held in
memory, and whenever the temporary directory is on another volume from the
tree, since a clone cannot cross volumes. In that last case, point `TMPDIR` at
a directory on the tree's own volume.

Even a clone is one call per file, so a tree of many small files is slower to
copy than one of a few large ones, whatever it holds. hunk copies several
files at a time, which on APFS takes a tree of 60,000 small files from about
7.5 seconds to about 3.5.

Once the copy is made, and before anything runs in it, a line on stderr says
what it came to, so a run that is slow to start says why:

```
copied the tree in 9.1s: 34,345 files, 61.2 GB, all cloned, in /tmp/hunk-isolated-2917155247
```

On macOS it counts the files cloned, and `none cloned` there is a full copy.
Elsewhere it leaves the count out, since a clone the kernel makes through
`copy_file_range` is not one hunk can see. `--quiet` leaves the line out, and
`--json` carries the same as `copy`: its `path`, `files`, `bytes` and
`seconds`, and on macOS `cloned`.

#### Leaving out what git ignores: `--isolated-tracked`

In a tree that is mostly files git ignores (a reference corpus, build output,
scratch directories, caches), nearly all of the copy's time goes to files the
command never reads: one of 66,511 files, of which git listed 268, took 14
seconds a copy. `--isolated-tracked` copies only what
`git ls-files --cached --others --exclude-standard` lists in `--root`, that
is, the files git tracks and the untracked ones it does not ignore. With them
come `.git`, so a build that asks git for a version still can, and every file
a patch names, wherever git puts it, since the patch was matched against the
tree and has to find its file in the copy. A directory git lists whole, such
as a submodule or a repository nested in the tree, is copied whole. Empty
directories are not copied, since git does not list them, and neither is
anything else the build needs that git ignores, so leave the flag off for a
tree whose build reads a generated file or `node_modules`.

```
copied the tree, leaving out what git ignores, in 0.0s: 268 files, 13.9 MB, all cloned, in /tmp/hunk-isolated-1840313802
```

`--json`'s `copy` has `"tracked": true`. The flag needs `--isolated`, and a
`--root` that is not in a git work tree, or a machine with no `git` on its
`PATH`, is refused at exit 1 before anything is read. It is the only time
hunk runs git, and it runs it without the variables (`GIT_DIR`,
`GIT_INDEX_FILE`, and the others git counts as local) that a git hook passes
on, so the listing is of `--root` even when hunk runs from inside a hook.

#### What is outside the copy: `--isolated-link`

The copy's `..` is the temporary directory, not the tree's parent. So a
command that reads a sibling of the tree by a relative path finds nothing
there: a path dependency in `build.zig.zon`, a `replace` in `go.mod`, a test
that reads `../fixtures`. It fails on the tree as it is, before any patch, and
the run is refused at exit 1, the refusal saying the run was in a copy:

```
copied the tree in 0.0s: 214 files, 3.1 MB, all cloned, in /tmp/hunk-isolated-1840313802
hunk: the command exited 1 with no patch applied, so every patch would read as caught; nothing was tried; it ran in a copy of the tree, where a relative path out of --root, such as ../lib, finds nothing unless --isolated-link names it
```

An absolute path outside the root is not affected: it names the same place
from the copy as from the tree.

`--isolated-link PATH` names a path the command reads outside `--root`, as the
command names it from `--root`, once per path:

```sh
hunk --isolated --isolated-link ../typo.zig-0.1.0 --try 'zig build test' --each breaks/*.hunk
```

The copy then keeps the names of `--root` and of the directories above it, as
many as the deepest `PATH` climbs, and each `PATH` is a link beside it at the
place the command climbs to. For a root `app`, the copy is
`/tmp/hunk-isolated-NNN/app`, the command runs there, and
`/tmp/hunk-isolated-NNN/typo.zig-0.1.0` is a link to the real one, so
`../typo.zig-0.1.0` from the copy is what it is from the tree. The links are
removed with the copy, and what they point at is not.

A link reaches the real path, for writing as well as reading: a build that
writes into a linked sibling writes into the real one, where a build of a
patch can be seen by anything else that reads it. So name what the command
reads, and nothing it writes. A `PATH` is refused, exit 1, before anything is
read, when it is absolute, when nothing is there, when it is the tree, holds
it (`..`) or is in it, since a link to the tree would have the command read the
tree, which holds no patch, and when it is named twice or is inside another
`PATH`. A link that cannot be made, as on Windows without the privilege to
make one, is exit 5, with nothing run.

#### Several patches at a time: `--jobs`

`--each` tries its patches one after another, and a long break set under a
slow suite takes hours: 262 planted bugs under a 35-second test command is
two and a half. `--jobs N`, with `--isolated`, makes N copies of the tree and
tries each patch in whichever copy is free, so N are tried at a time:

```sh
hunk --try 'zig build test' --build 'zig build' --isolated --jobs 4 --each plants.hunk
```

```
copied the tree in 0.4s: 214 files, 3.1 MB, all cloned, in /tmp/hunk-isolated-1910187379
copied the tree in 0.4s: 214 files, 3.1 MB, all cloned, in /tmp/hunk-isolated-1744986945
copied the tree in 0.4s: 214 files, 3.1 MB, all cloned, in /tmp/hunk-isolated-884714043
copied the tree in 0.4s: 214 files, 3.1 MB, all cloned, in /tmp/hunk-isolated-1942880511
tried plants.hunk:off-by-one   the command exited 1 (35.2s)
tried plants.hunk:wrong-sign   the command exited 1 (34.8s)
tried plants.hunk:dropped-nil  the command exited 1 (36.1s)
tried plants.hunk:swapped      the command exited 1 (35.5s)
tried 4 patches in 4 copies of the tree; every command exited nonzero (108.9s)
```

It is one run and one report. The lines are in the order of the patches,
whatever order they end in: a patch's line prints once every line before it
has, so the first slow patch holds the lines of the quicker ones after it. The
summary's time is the run's, not the sum of the patches'. The exit, the
counts, `--build`, `--runs`, `--count`, `--timeout` and `HUNK_PATCH` are what
they are for one copy. There are never more copies than patches. They are made
at the same time, before anything runs, so each line's time is that copy's own
and overlaps the others'; and they are removed at the same time at the end.

Each copy builds for itself. The `--build` and the command run with no patch
applied in every copy, all at the same time, before the first patch and again
after the last, so each copy starts from its own build and none is scored by a
copy that could not pass. That is also where a command that cannot run beside
itself is found, one that binds a fixed port or writes a file outside `--root`
that every copy shares. Under a patch that would read as a catch. Here it
fails in one copy while it passes in another, and the run is refused:

```
hunk: the command exited 1 with no patch applied, so every patch would read as caught; nothing was tried; it passed in another of the 4 copies --jobs ran it in at once, so it may not be able to run beside itself: look for a port, or a file outside --root, that every copy shares
```

Where the run stops, at a file not put back in a copy, a patch that no longer
applies, a command that cannot start or a signal, no further patch is started
and the ones under way run to their end, each with its line. The stop the
summary names is the earliest patch that has one. A signal ends the command in
every copy.

`--jobs` is refused, exit 1, without `--each`, with `--measure`, since runs
timed beside each other are not the measurement, below 1, and above 1 without
`--isolated`, since two patches cannot be in one tree at once. In `--json`,
`each.jobs` is the number of copies and `copies` has each, as `copy` has the
first; a run in one copy has neither.

### When the command does not end

`--timeout DURATION` (`90s`, `5m`) ends the `--verify` or `--try` command after
that long, and everything it started with it: its whole process group gets
SIGTERM, and SIGKILL five seconds later if anything is left. A verify that
timed out exits 3 and is rolled back; a `--try` that timed out exits 124, as
`timeout(1)` does, and is put back. There is no default, because `hunk` cannot
know the limit its caller works under. **An agent should set one below its own
tool's limit for the call**, and always with `--try` on anything meant to hang.
A harness may not stop a hung verify for you: Claude Code, for one, moves a
command that outlives its timeout into the background rather than killing it,
and `hunk` waits there with the batch applied.

A SIGINT, SIGTERM or SIGHUP to `hunk` while the command runs, a Ctrl-C at a
terminal included, does the same: the command and everything it started are
ended, the batch is put back, the report is printed, and `hunk` then ends by
that same signal, so a shell sees 130, 143 or 129. If a file could not be put
back the exit is 4 instead. SIGKILL cannot be caught, and leaves the batch
applied and the command running.

A command that exits normally but leaves something running that still holds
its output, a server a test suite started for instance, no longer holds
`hunk`: it stops reading five seconds after the command exits, says so in the
report, and leaves that process running, since the command may have meant to
start it.

On Windows there is no process group to end: a timeout or a Ctrl-C ends `sh`,
and the five-second cut on its output covers what `sh` started.

## Exit codes

| code | means | tree |
| --- | --- | --- |
| 0 | applied, and verify passed if given | changed |
| 1 | usage or parse error | untouched |
| 2 | a hunk did not match | untouched |
| 3 | verify failed, rolled back | the same bytes and mode |
| 4 | verify failed and rollback was incomplete | **inconsistent** |
| 5 | I/O error | untouched, unless the message says otherwise |
| 6 | a file changed on disk between load and commit, or another `hunk` run holds the tree | untouched |

Under `--try` the exit is the command's own status instead, 124 if
`--timeout` ended it, and 4 if a file could not be put back. A `hunk` ended by a
signal during the command dies of that signal once the batch is back (130, 143,
129). Under `--try --each` it is the run's, never a command's: 0 when every
patch was tried and put back and every command exited nonzero, 3 when a
command exited 0 or timed out or, under `--build`, a patch did not build or,
under `--skip-stale`, one was left out, 4
when a file was not put back, the table's codes when the run refused or
stopped, 1 among them when the build or the command failed before the first
patch. Under `--isolated` the tree is never written, so no code means it is
inconsistent: a single `--try` puts nothing back and exits with the command's
status, and an `--each` that could not put the copy back between patches stops
at 5 rather than 4.

**Exit 2 is not an error condition to route around.** It is the tool working,
and it is the one to expect routinely: fix the patch and resend. A patch that
came on stdin is in the file the report's last line names, to change and send
with `-f`. Exit 4 is the only one that leaves the tree in a state you have to
look at.

`--json` emits the same information as one object, near-miss span included, so a
program never has to parse the text.

## What it does not promise

Replacing one file is atomic, via `rename(2)`. **The batch is not.** A write
that fails part-way through, such as a full disk or a name the filesystem
refuses, puts back the files written before it and exits 5, naming the file
that failed. A crash part-way through cannot be undone that way, since undoing
needs the process alive, so the files before it stay written.

**Two `hunk` runs in one tree do not overlap.** Each holds a lock on its
`--root`, and on every directory above it that you own, from before it reads a
file until it ends: a `--try`, `--each` or `--verify` holds it for as long as
its command runs, and an `--isolated` run until its copy is made, sharing it
as a dry run does. A run that finds the tree held exits 6 having read and
written nothing, and names the directory another run holds. Wait for that run
to end, or stop it, and send the same patch again. Without the lock, a `--try`
started while another run's batch was on disk took that batch for the file's
original bytes, and put it back at exit 0; and a run on another file of the
tree ran its command against the other run's change.

A run that writes takes its root for itself. A `--dry-run` shares it with
other dry runs, so only a run that writes refuses one. Runs rooted in sibling
directories do not meet. One case is let through: a dry run rooted above a run
that writes shares the directory they meet at, and reads the tree as that run
has it.

The lock is `flock(2)` on the directories, so it leaves nothing on disk, and
the kernel lets it go when `hunk` ends, SIGKILL included, even while a command
it started runs on. It keeps `hunk` from `hunk` and nothing else. It does not
cover a file outside `--root` under `--allow-outside-root`, or a filesystem
without `flock(2)`, where the run goes ahead unguarded. Windows has no lock:
there, two runs at once in one tree are as they were before it.

A writer that is not `hunk` is caught if it wrote between validation and
writing, since every target is re-hashed in between: the exit is 6 with
nothing written. One writing at the same time is not.

Both gaps, the crash and the other writer, are repaired by the version control
your tree is already under, which is why neither is worth the complexity of
closing.

Every write is a new file renamed over the old one, so a file `hunk` rewrites,
including one a rollback puts back, keeps its bytes and its mode, setuid,
setgid and sticky included, but is a new file. It keeps the file's group where
you are in that group. Where you are not, the group it ends up in gets only the
permissions everyone else had, so nobody in that group gains anything by the
change, and setgid is dropped, since it would name the wrong group. It keeps
the owner only when run as root: editing a file someone else owns makes it
yours, and drops setuid, which would otherwise run it as you. ACLs and extended
attributes are not kept. A file whose access depends on any of those is better
edited another way.

A file `hunk` writes is dated in a later second than the file it replaces,
than the file as `hunk` first read it, and than any version `hunk` wrote at
that name earlier in the same run. When the clock has not reached such a second
yet, the file is dated the start of the first one, ahead of the clock. Python,
among others, takes a file whose time to the second and size have not changed
for unchanged, and runs what it compiled from it before: without this, a
same-size break that `--try` or `--each` put back, or a `--verify` rolled back,
within the second it was written ran as the break from a tree that no longer
held it. Writes to one file faster than one a second date it further ahead, by
up to a second for each, so ten breaks of one file tried within a second can
leave it twenty seconds ahead of the clock, which `make` warns of.

## Install

Each way below installs the `hunk` binary and its agent skill, which teaches an
agent when to reach for the tool and, more importantly, what to do when it
refuses. The skill is installed twice, one copy per convention:
`~/.agents/skills/hunk` is the unified folder most agents discover skills in
(Codex, Cursor, Copilot, Gemini CLI and more), and `~/.claude/skills/hunk` is
the one folder Claude Code reads: as of 2.1.282 it does not discover skills in
`.agents/`, and its support for the unified folder is an explicit import
command. Identical copies, so every tool finds the same skill.

### macOS and Linux, with Homebrew

```sh
brew install kmoneil/tap/hunk
```

The full name matters: Homebrew's own `hunk` is an unrelated tool, a diff
viewer, and `brew install hunk` installs that one instead.

The formula installs the skill from the same release as the binary. Homebrew
does not write into your home directory, so link the skill in once, one link
per convention, and every `brew upgrade` moves both along with the binary:

```sh
mkdir -p ~/.claude/skills ~/.agents/skills
rm -rf ~/.claude/skills/hunk ~/.agents/skills/hunk
ln -s "$(brew --prefix)/opt/hunk/share/hunk/skill" ~/.claude/skills/hunk
ln -s "$(brew --prefix)/opt/hunk/share/hunk/skill" ~/.agents/skills/hunk
readlink ~/.claude/skills/hunk
```

The `rm` clears what an earlier install left there, a folder from `make install`
in a clone: `ln -s` onto a folder puts the link inside it and says nothing, and
the agent goes on reading the old copy. `rm` of a link removes the link, not
what it points to. `readlink` prints the skill's path under your Homebrew
prefix; if it prints nothing, the link is not there. From then on `make install`
in a clone refuses to copy over these links, since they are Homebrew's.

### Windows

#### With Scoop

```powershell
scoop bucket add kmoneil https://github.com/kmoneil/scoop-bucket
scoop install kmoneil/hunk
```

That installs the skill into `~\.claude\skills\hunk` and
`~\.agents\skills\hunk` as well, and `scoop update hunk` keeps all of it at
the same version.

#### Without Scoop

In PowerShell. This downloads the binary for your machine and the skill from
the latest release, checks both against the release's `SHA256SUMS` and installs
nothing unless both match, then puts `hunk.exe` on your `PATH`. It stops at the
first thing that fails, a download included, with nothing installed:

```powershell
& {
    # Stop at the first thing that fails, so a file that did not download
    # installs nothing. Inside & { } so the setting ends with the block.
    $ErrorActionPreference = 'Stop'
    # Windows PowerShell 5.1 does not always offer TLS 1.2, which GitHub requires.
    [Net.ServicePointManager]::SecurityProtocol = [Net.ServicePointManager]::SecurityProtocol -bor [Net.SecurityProtocolType]::Tls12
    $ProgressPreference = 'SilentlyContinue'
    $arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
    $from = 'https://github.com/kmoneil/hunk/releases/latest/download'
    $get = Join-Path $env:TEMP 'hunk-install'
    New-Item -ItemType Directory -Force -Path $get | Out-Null
    foreach ($file in "hunk-windows-$arch.exe", 'hunk-skill.tar.gz', 'SHA256SUMS') {
        Invoke-WebRequest "$from/$file" -OutFile (Join-Path $get $file) -UseBasicParsing
    }

    $want = @{}
    Get-Content (Join-Path $get 'SHA256SUMS') | ForEach-Object {
        $digest, $name = $_ -split '\s+', 2
        $want[$name] = $digest
    }
    foreach ($file in "hunk-windows-$arch.exe", 'hunk-skill.tar.gz') {
        if ((Get-FileHash (Join-Path $get $file)).Hash -ne $want[$file]) {
            throw "$file does not match SHA256SUMS; nothing was installed"
        }
    }

    $dir = Join-Path $env:LOCALAPPDATA 'Programs\hunk'
    $skills = Join-Path $env:USERPROFILE '.claude\skills'
    $agents = Join-Path $env:USERPROFILE '.agents\skills'
    New-Item -ItemType Directory -Force -Path $dir, $skills, $agents | Out-Null
    Copy-Item (Join-Path $get "hunk-windows-$arch.exe") (Join-Path $dir 'hunk.exe') -Force
    & "$env:SystemRoot\System32\tar.exe" -xzf (Join-Path $get 'hunk-skill.tar.gz') -C $skills
    & "$env:SystemRoot\System32\tar.exe" -xzf (Join-Path $get 'hunk-skill.tar.gz') -C $agents
    $path = [Environment]::GetEnvironmentVariable('Path', 'User')
    if (($path -split ';') -notcontains $dir) {
        [Environment]::SetEnvironmentVariable('Path', "$path;$dir", 'User')
    }
}
```

Open a new terminal, and `hunk --version` says which release you have. Running
the same steps again upgrades both.

`--verify` and `--try` run their command with `sh`, which Windows does not
have: without one, those two flags refuse and write nothing, and every other
edit works. `scoop install git` puts one on your `PATH`, and
[Git for Windows](https://git-scm.com/downloads/win) brings one with Git Bash.
Claude Code runs its shell commands in Git Bash when Git for
Windows is installed and in PowerShell when it is not, so install it before
handing hunk to an agent; the skill's examples are written for that shell.

### Anywhere, with Go

```sh
go install github.com/kmoneil/hunk@latest
```

That installs the binary only. The skill is `hunk-skill.tar.gz` in every
[release](https://github.com/kmoneil/hunk/releases/latest), one `hunk/`
directory to extract into `~/.claude/skills`, `~/.agents/skills`, or both.
Or, from a clone on macOS or Linux, `make install` does both:

```sh
git clone https://github.com/kmoneil/hunk && cd hunk && make install
```

A clone carries the skill's source at `.agents/skills/hunk`, the unified
project folder, so an agent that reads it finds the skill in the tree without
any install.

`hunk --version` says which one you have: the release when you installed one,
and a pseudo-version naming the commit when you built from a clone.

A static binary. No configuration file, no state directory, no network, and no
dependency outside the Go standard library. The last two are gated rather than
promised: one by a test that walks the transitive import graph, the other by a
check that `go.mod` declares no requirements at all. `make check` fails if
either stops being true.

From v0.3.8 on, every file in a release also carries build provenance: a
signed statement, held in this repository's attestation store, that it was
built by the release workflow here, from that tag, on a runner GitHub hosts.
The Homebrew tap and the Scoop bucket verify it before they move to a release,
and with [GitHub's CLI](https://cli.github.com/) so can you:

```sh
gh attestation verify hunk-darwin-arm64 --repo kmoneil/hunk
```

## Development

```sh
make tools    # the pinned gofumpt, golangci-lint and govulncheck
make check    # gofumpt, vet, golangci-lint, the dependency and network gates, tests
make build    # bin/hunk
make hooks    # enable the commit-msg and pre-commit hooks, once per clone
```

The failure messages are the product here, not a byproduct of it, so they are
held byte-for-byte by golden files in `testdata/`. Rewording a diagnostic is a
deliberate change to a contract, not a test that needs regenerating.

## Status

All seven directives work, with fifteen flags.

Linux, macOS and Windows are tested. CI runs the suite on Linux and Windows, and
a merge is blocked unless it passes on both, along with the dependency, network,
vulnerability and binary-size gates. On macOS the suite runs before each commit,
on a Mac, and not in CI while GitHub is short of macOS runners.

Windows carries one caveat, said out loud because a green check should not
claim more than it checked. The file-mode assertions and the tests that force a
failure by removing permission are skipped there: Windows has no POSIX
permission bits, and `chmod` does not make a directory unreadable, so those
tests would be asserting the platform rather than the tool. Everything else
runs, which is the transaction, the matching, the diagnosis, the near-miss
report and the rollback bookkeeping.

It has one user and a version number that says so.

## License

Apache 2.0. See [LICENSE](LICENSE).
