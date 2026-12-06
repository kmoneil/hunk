package main

import (
	"bytes"
	"errors"
	"flag"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"strings"
)

// hunk breaks, from issue #203: a break set written from a pattern.
//
// A deliberate-break run over one kind of site, a value threaded through
// forty calls, each to be replaced in turn to see that a test notices, is one
// command to run (--try CMD --each) and until this was a throwaway script to
// write: for every line that matches, a patch whose old is the line and whose
// new is the line with the match replaced, and lines of context added to the
// old until it is in the file once. The growing is what goes wrong by hand:
// one line the same in two functions, or a line whose text is inside a more
// indented copy of itself, and a patch of the set does not apply, which the
// run says only when it is started, or after ninety minutes of it.
//
// So this prints the set: one "@@ patch" per matching line, every match on
// the line replaced, or with --each-match one per match. Each old is the
// fewest whole lines round its line that the file holds once, found by widen,
// which --inverse-to quotes by (inverse.go). The pattern is Go's regexp, as
// "@@ re" has it, and the replacement is a template in which $1 is the first
// group. There is no lookahead in that syntax and no other engine in the
// standard library: what must follow a match is captured and put back.
//
// It promises a set that --each will take, and holds itself to it rather than
// to its own reasoning: every patch is read back as --each reads one, must be
// the one hunk meant, and must apply to the tree, before anything is printed.
// A line that cannot be written under the marker, or whose patch the apply
// would refuse, refuses the set and names the line.

// breaksUsage is what "hunk breaks --help" prints.
const breaksUsage = `hunk breaks prints a break set: one patch for every line of FILE that
matches a pattern, with the match replaced, for --try CMD --each to try one at
a time.

  hunk breaks --re PATTERN --with TEXT [flags] FILE... > set.hunk
  hunk --try CMD --build BUILD --each set.hunk

On stdout, for each line that --re matches: "@@ patch NAME", "@@ file FILE",
"@@ old" with the line, and "@@ new" with the line as --with leaves it. The old
text is grown by whole lines, above and below, until FILE holds it exactly
once, so every patch of the set applies alone. NAME is FILE's name without
its directories or extension, then the line's number: map-212. Where two
FILEs would give one name, each FILE's whole path is used. On stderr, a count
for each FILE and for the set.

Every patch is checked before any is printed: read back as --each reads it,
and matched against FILE. Nothing is written to the tree.

PATTERN is a Go regular expression (RE2), matched against each line without
its line ending. TEXT replaces each match; in it $1 is the first group, ${name}
a named one, and $$ a dollar sign. RE2 has no lookahead, so "seed, but not
before a colon" is written by capturing what follows and putting it back:

  hunk breaks --re 'hash_seed(\s*[^\s:]|$)' --with '0$1' src/map.zig

A line that --with leaves as it was gets no patch, and the count says how
many there were.

FLAGS

  --re PATTERN          The lines to break: those PATTERN matches. Required.
  --with TEXT           What each match becomes. Required, and not empty: to
                        take a match out, capture what stays and give "$1".
  --each-match          One patch for each match rather than for each line, a
                        line with two matches giving two, named NAME-1 and
                        NAME-2: each has one match replaced and the rest of
                        the line as it is.
  --skip-re PATTERN     Leave out the lines PATTERN matches, comments for
                        instance: '^\s*//'.
  --stop-at PATTERN     Leave out the first line PATTERN matches and every
                        line after it, for tests at the foot of a file:
                        '^test "'. Those lines still count as context.
  --marker STR          Directive prefix. (@@) Give the same one to the hunk
                        that tries the set. For when a line of FILE would
                        read as a directive.
  --root DIR            Resolve each FILE here, as the run will. (cwd)
  --allow-outside-root  Permit a FILE that resolves outside --root.

REFUSALS

A refusal is written twice: on stderr, and on stdout as an "@@ end" line that
carries the reason, which no patch may hold. So a set written to a file by a
call that was refused is refused by --each, not tried as an empty one.

  1  a flag, a pattern that does not compile, a $ in --with that names no
     group of --re, no FILE, or a FILE given twice
  2  a FILE refused as the apply would refuse it, no line of any FILE that
     matches and changes, or a line whose patch cannot be written under the
     marker or would not apply
  5  I/O error
`

// breaksFlags is the subcommand's flag set, made in one place so a test can
// hold --help's FLAGS section to it.
type breaksFlags struct {
	fs                    *flag.FlagSet
	re, with              *string
	skip, stopAt          *string
	eachMatch             *bool
	marker, root          *string
	allowOutside, help, h *bool
}

func newBreaksFlags() *breaksFlags {
	fs := flag.NewFlagSet("hunk breaks", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // the errors are written by runBreaks, once
	fs.Usage = func() {}
	return &breaksFlags{
		fs:           fs,
		re:           fs.String("re", "", ""),
		with:         fs.String("with", "", ""),
		skip:         fs.String("skip-re", "", ""),
		stopAt:       fs.String("stop-at", "", ""),
		eachMatch:    fs.Bool("each-match", false, ""),
		marker:       fs.String("marker", DefaultMarker, ""),
		root:         fs.String("root", "", ""),
		allowOutside: fs.Bool("allow-outside-root", false, ""),
		help:         fs.Bool("help", false, ""),
		h:            fs.Bool("h", false, ""),
	}
}

// A breakRefusal is hunk breaks declining, with the exit it means.
type breakRefusal struct {
	code int
	msg  string
}

func refuseBreak(code int, format string, a ...any) *breakRefusal {
	return &breakRefusal{code, fmt.Sprintf(format, a...)}
}

// breakSpec is what to break and how: the flags, compiled.
type breakSpec struct {
	re           *regexp.Regexp
	with         []byte
	skip, stopAt *regexp.Regexp // nil where not given
	eachMatch    bool
	marker       string
}

// A breakPatch is one patch of the set: its name, the line of its file it
// breaks, and its one hunk.
type breakPatch struct {
	name string
	line int
	hunk Hunk
}

// runBreaks is the subcommand. It reads each FILE through the tree, as the
// run will, and writes nothing to it.
func runBreaks(args []string, stdout, stderr io.Writer) int {
	// A refusal goes to stderr, and to stdout as a line no patch may hold,
	// as hunk quote's does and for its reason: stdout is a file here, and a
	// refused call would otherwise leave an empty set behind it.
	marker := markerArg(args)
	refuse := func(r *breakRefusal) int {
		msg := showControls(r.msg)
		fmt.Fprintf(stderr, "hunk breaks: %s\n", msg)
		fmt.Fprintf(stdout, "%s end refused by hunk breaks: %s\n", marker, msg)
		return r.code
	}

	fl := newBreaksFlags()
	fs := fl.fs
	// Flags may follow a FILE, as they may follow hunk quote's range.
	var files []string
	for rest := args; ; {
		if err := fs.Parse(rest); err != nil {
			return refuse(refuseBreak(exitUsage, `%v; run "hunk breaks --help"`, err))
		}
		if fs.NArg() == 0 {
			break
		}
		files = append(files, fs.Arg(0))
		rest = fs.Args()[1:]
	}
	if *fl.help || *fl.h {
		fmt.Fprint(stdout, breaksUsage)
		return exitOK
	}
	if err := emptyValue(fs); err != nil {
		return refuse(refuseBreak(exitUsage, "%v", err))
	}
	if *fl.marker == "" {
		return refuse(refuseBreak(exitUsage, "--marker must not be empty"))
	}
	if name, ok := firstControl(*fl.marker); ok {
		return refuse(refuseBreak(exitUsage,
			"--marker contains %s, a control character, and a directive line could not start with it", name))
	}
	marker = *fl.marker

	spec, r := breakSpecOf(fl)
	if r == nil {
		r = checkBreakFiles(files)
	}
	if r != nil {
		return refuse(r)
	}

	dir := *fl.root
	if dir == "" {
		dir = "."
	}
	tree, err := OpenTree(dir, *fl.allowOutside)
	if err != nil {
		return refuse(refuseBreak(exitIO, "%v", err))
	}
	defer func() { _ = tree.Close() }()

	names := breakNames(files)
	var out, report bytes.Buffer
	total := 0
	for i, path := range files {
		// Loaded as an "@@ old" on it would be, so a refusal here is the
		// apply's for the same path, in its words.
		hunk := Hunk{Op: OpReplace, Path: path}
		f, err := NewTxn(tree, Options{}).load(hunk)
		if err != nil {
			return refuse(refuseBreak(ExitCode(err), "%v", err))
		}
		if pr := requireState(f, hunk, tree.Shown(), false); pr != nil {
			return refuse(refuseBreak(exitNoMatch, "%v", pr))
		}
		patches, same := breaksOf(path, names[i], f.orig, spec)
		for _, bp := range patches {
			src := bp.print(spec.marker)
			if err := checkBreak(tree, src, bp, spec.marker); err != nil {
				return refuse(refuseBreak(exitNoMatch,
					"%s line %d cannot be a patch of the set: %v. Leave the line out with --skip-re, or if it reads as a directive, pass --marker with a prefix no line of the file starts with, here and to the hunk that tries the set",
					path, bp.line, err))
			}
			out.Write(src)
		}
		total += len(patches)
		what := patchCount(len(patches))
		if len(patches) == 0 {
			what = "no patch"
		}
		fmt.Fprintf(&report, "%s: %s", showControls(path), what)
		if same > 0 {
			fmt.Fprintf(&report, ", %s left out that --with leaves as it is", count(same, "match"))
		}
		report.WriteByte('\n')
	}
	if total == 0 {
		_, _ = stderr.Write(report.Bytes())
		return refuse(refuseBreak(exitNoMatch, "no line matches --re %s and is changed by --with, so there is no set", *fl.re))
	}
	if _, err := stdout.Write(out.Bytes()); err != nil {
		fmt.Fprintf(stderr, "hunk breaks: the set could not be written: %v\n", err)
		return exitIO
	}
	// The report, on stderr so it is never part of the set.
	_, _ = stderr.Write(report.Bytes())
	if len(files) > 1 {
		fmt.Fprintf(stderr, "%s in the set\n", patchCount(total))
	}
	return exitOK
}

// breakSpecOf compiles the flags, or says which the call got wrong.
func breakSpecOf(fl *breaksFlags) (breakSpec, *breakRefusal) {
	spec := breakSpec{with: []byte(*fl.with), eachMatch: *fl.eachMatch, marker: *fl.marker}
	given := map[string]bool{}
	fl.fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if !given["re"] || !given["with"] {
		return spec, refuseBreak(exitUsage, `breaks needs --re PATTERN and --with TEXT; run "hunk breaks --help"`)
	}
	for _, p := range []struct {
		name string
		src  string
		into **regexp.Regexp
	}{{"re", *fl.re, &spec.re}, {"skip-re", *fl.skip, &spec.skip}, {"stop-at", *fl.stopAt, &spec.stopAt}} {
		if !given[p.name] {
			continue
		}
		re, err := regexp.Compile(p.src)
		if err != nil {
			why := err.Error()
			if strings.Contains(p.src, "(?!") || strings.Contains(p.src, "(?=") || strings.Contains(p.src, "(?<") {
				why += "; Go's regular expressions have no lookahead or lookbehind, so capture what must be beside the match and put it back with $1"
			}
			return spec, refuseBreak(exitUsage, "--%s is not a pattern Go's regexp reads: %s", p.name, why)
		}
		*p.into = re
	}
	if name, _, missing := missingGroup(spec.re, spec.with); missing {
		return spec, refuseBreak(exitUsage,
			"--with has %s, and --re has no group of that name or number, so it would put nothing there; write a $ that is text as $$", name)
	}
	return spec, nil
}

// checkBreakFiles refuses a list of FILEs no set can be written for: none, one
// a directive line cannot name, or one given twice, whose patches would have
// each name twice.
func checkBreakFiles(files []string) *breakRefusal {
	if len(files) == 0 {
		return refuseBreak(exitUsage, `breaks takes at least one FILE; run "hunk breaks --help"`)
	}
	seen := map[string]bool{}
	for _, path := range files {
		switch {
		case path == "":
			return refuseBreak(exitUsage, "a FILE is empty")
		case strings.Trim(path, " \t") != path:
			return refuseBreak(exitUsage,
				"%q begins or ends with a space or a tab, which a directive line drops, so no patch can name it", path)
		case seen[path]:
			return refuseBreak(exitUsage, "%s is given twice, and each of its patches would be in the set twice", path)
		}
		seen[path] = true
	}
	return nil
}

// breakNames is what each file's patches are named by: its name without its
// directories or its extension, or where two files would share that, every
// file's path as given.
func breakNames(files []string) []string {
	names := make([]string, len(files))
	seen := map[string]bool{}
	for i, path := range files {
		slashed := filepath.ToSlash(path)
		base := slashed[strings.LastIndexByte(slashed, '/')+1:]
		names[i] = strings.TrimSuffix(base, filepath.Ext(base))
		if names[i] == "" {
			// A dotfile is all extension: its name is its name.
			names[i] = base
		}
		if seen[names[i]] {
			return files
		}
		seen[names[i]] = true
	}
	return names
}

// breaksOf is the patches for one file, in the order of its lines, and how
// many matches were left out because the replacement is the text it
// replaces. Each line is matched without its ending, a CRLF's CR included.
func breaksOf(path, name string, file []byte, spec breakSpec) (patches []breakPatch, same int) {
	for at, ln := 0, 1; at < len(file); ln++ {
		end := lineEnd(file, at)
		stop := end
		if stop > at && file[stop-1] == '\n' {
			stop--
		}
		if stop > at && file[stop-1] == '\r' {
			stop--
		}
		line := file[at:stop]
		if spec.stopAt != nil && spec.stopAt.Match(line) {
			break
		}
		if spec.skip == nil || !spec.skip.Match(line) {
			for k, repl := range spec.replacements(line) {
				if bytes.Equal(repl, line) {
					same++
					continue
				}
				// The fewest whole lines round this one that the file
				// holds once.
				a, b := widen(file, at, stop, true, true)
				h := Hunk{Op: OpReplace, Path: path, Count: 1, Old: file[a:b]}
				h.New = bytes.Join([][]byte{file[a:at], repl, file[stop:b]}, nil)
				bp := breakPatch{name: fmt.Sprintf("%s-%d", name, ln), line: ln, hunk: h}
				if spec.eachMatch {
					bp.name += fmt.Sprintf("-%d", k+1)
				}
				patches = append(patches, bp)
			}
		}
		at = end
	}
	return patches, same
}

// replacements is the line as each patch for it would leave it: one, every
// match replaced, or under --each-match one for each match, that match alone
// replaced. None where the line does not match.
func (spec breakSpec) replacements(line []byte) [][]byte {
	matches := spec.re.FindAllSubmatchIndex(line, -1)
	if len(matches) == 0 {
		return nil
	}
	if !spec.eachMatch {
		return [][]byte{spec.re.ReplaceAll(line, spec.with)}
	}
	out := make([][]byte, 0, len(matches))
	for _, m := range matches {
		repl := append([]byte{}, line[:m[0]]...)
		repl = spec.re.Expand(repl, spec.with, line, m)
		out = append(out, append(repl, line[m[1]:]...))
	}
	return out
}

// print is the patch as the set holds it: its heading, then its hunk.
func (bp breakPatch) print(marker string) []byte {
	return append([]byte(marker+" patch "+bp.name+"\n"), printPatch([]Hunk{bp.hunk}, false, marker)...)
}

// checkBreak holds a printed patch to what --each will make of it: one patch
// of that name, one hunk that is the hunk meant, no line a mistyped delimiter
// would be, and a match in the tree. A line of the file that reads as a
// directive fails the first three, and the apply's own refusals, an old that
// would split a CRLF for instance, the last.
func checkBreak(tree *Tree, src []byte, bp breakPatch, marker string) error {
	secs, err := splitPatchSet(src, marker)
	if err == nil && (len(secs) != 1 || secs[0].name != bp.name) {
		err = errors.New("a line of it reads as a patch heading")
	}
	if err != nil {
		return err
	}
	p, err := Parse(secs[0].src, marker)
	if err != nil {
		return err
	}
	if len(p.Hunks) != 1 || p.Hunks[0].Op != OpReplace || !bytes.Equal(p.Hunks[0].Old, bp.hunk.Old) || !bytes.Equal(p.Hunks[0].New, bp.hunk.New) {
		return errors.New("a line of it reads as a directive, so the patch read back is not the one written")
	}
	if len(p.Strays) > 0 {
		return &MistypedDelimiters{Strays: p.Strays}
	}
	_, err = NewTxn(tree, Options{}).Preview(p)
	return err
}
