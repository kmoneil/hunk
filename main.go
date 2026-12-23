// Command hunk applies a batch of literal-text edits across several files as a
// single transaction, optionally gated on a verification command. Nothing is
// written until every edit is known to match and every target is known to be
// unchanged since it was read; if the verification fails, the tree goes back.
//
// The specification is SPEC.md, which this repository does not ship. Section
// references in these files (§3, §6.1) point at it.
//
// This file owns flags, wiring, and exit codes (§4).
package main

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"regexp"
	"runtime/debug"
	"strconv"
	"strings"
	"sync"
	"time"
)

// version is the release this binary was built from, set by the release
// workflow with -ldflags. Empty in every other build, where the toolchain's own
// record is better evidence than a constant somebody has to remember to bump.
var version string

// versionString is what --version prints, given the build information the
// toolchain recorded, or nil when there is none. Taking it as an argument
// rather than reading it is what makes the cases below testable; the reading is
// one line at the call site.
//
// The three ways this binary reaches somebody, each measured rather than
// assumed:
//
//   - go install ...@v0.2.0, which the README documents and the field runs.
//     The module version is exact: "v0.2.0".
//   - a local build from a checkout, which reports a pseudo-version built from
//     the last tag, the commit time, the revision and a dirty marker:
//     "v0.1.1-0.20260907131653-3e525bcc7aaa+dirty". Precise, and not the
//     release being cut, which is why an artifact has to be stamped.
//   - go build -buildvcs=false, or a build from a copy that is not under
//     version control, which reports "(devel)" and records no revision either.
//
// An earlier draft dug the revision out of bi.Settings for a "(devel, abc123)"
// form. Running it found that case does not arise on a toolchain this module
// can be built by: where a revision exists the pseudo-version already carries
// it, and where it does not, there is nothing to dig for.
func versionString(bi *debug.BuildInfo) string {
	if version != "" {
		return version
	}
	if bi == nil {
		return "(unknown)"
	}
	if v := bi.Main.Version; v != "" && v != "(devel)" {
		return v
	}
	return "(devel)"
}

// Exit codes are a closed set (§4.1). Every exit path in the program maps to
// exactly one of them, which is why there is no log.Fatal anywhere below. The
// tree state each code implies is part of the contract and is asserted by the
// exit-code walk test, not merely documented:
//
//	code  meaning                                     tree
//	0     applied, and verify passed if given         changed
//	1     usage or parse error                        untouched
//	2     validation failed: a hunk did not match     untouched
//	3     verify failed, rolled back                  untouched
//	4     verify failed and rollback was incomplete   inconsistent (§6.3)
//	5     I/O error                                   see the message
//	6     a file changed on disk between load and commit  untouched
//
// Code 2 is the one an agent should expect to see routinely and act on without
// alarm: fix the patch and resend.
const (
	exitOK             = 0
	exitUsage          = 1
	exitNoMatch        = 2
	exitVerifyFailed   = 3
	exitRollbackFailed = 4
	exitIO             = 5
	exitChanged        = 6
)

// usage is what --help prints. §9 requires it to be "complete enough to use the
// tool from cold", and three of its sentences are things the spec explicitly
// commits it to, each with a test:
//
//   - §6.2's batch-atomicity limit, "because a tool that overstates its
//     guarantees is worse than one that has none".
//   - §6.3's --verify-may-format entry, which states the flag and the reason
//     together rather than only the behaviour.
//   - §11's figure for why --verify is optional.
const usage = `hunk applies literal text edits, in batches, as one transaction.

  hunk [flags]                 patch on stdin
  hunk [flags] -f patch.txt    patch from a file
  hunk --try CMD --each a.hunk b.hunk ...
                               try each patch alone, one at a time
  hunk format                  print the grammar and one worked example
  hunk quote FILE START END    print lines of FILE as a hunk, to replace a
                               block without pasting it; see its --help
  hunk invert [-f PATCH]       print the patch that undoes a patch, to check
                               and apply like any other; see its --help
  hunk breaks --re RE --with TEXT FILE...
                               print a break set for --each, one patch for
                               each line RE matches; see its --help

Nothing is written until every hunk in the batch is known to match exactly as
many times as it claimed, and until every target is known to be unchanged since
it was read. A hunk whose text is not there fails the whole batch and the tree
is untouched.

FLAGS

  --verify CMD          Shell command run after a successful apply. Non-zero
                        rolls everything back, and a patch read from stdin is
                        kept in a new file in the temporary directory, named on
                        the report's last line, to change and resend with -f.
                        Optional: 58% of the measured calls this tool was
                        designed from bundled one, and requiring it would be
                        obnoxious for documentation edits.
                        Refused, exit 1, if its last pipeline ends in a filter
                        whose exit is 0 whatever it reads: tail, head, tee,
                        cat, uniq, wc, cut, tr, nl, column, tac, rev or fold;
                        a sort without -c or -C, a sed with no q or Q in its
                        words, an awk with no exit in its words and no option
                        but -F or -v, or pawl fold; or a grep -v without -q,
                        -c, -l or -L. The exit status would be the filter's,
                        and the verify could not fail. The output is printed
                        only on failure, already cut by --verify-lines.
  --verify-may-format   On verify failure, or after --try, restore original
                        bytes even for files the command rewrote. Set this when
                        the command formats. Without it, a file that changed
                        after hunk wrote it, to anything but its original
                        bytes, is left alone and the exit is 4, because
                        silently reverting another writer's work is the one
                        behaviour that would make this tool dangerous. The
                        report then names a patch in the temporary directory
                        that takes the batch back out of such a file as it is
                        now, keeping the other writer's changes, and is
                        refused, exit 2, where they touched the same text. With
                        it, you are asserting nothing else writes the tree
                        during the verify.
  --verify-lines N      Tail of the --verify or --try output to print. (40)
                        Under --each, given, it prints under every patch's
                        line, a caught one's too, to say what caught it; not
                        given, only under a command that exited 0 or timed
                        out. --json carries the same tail, for every patch
                        under --each, given or not.
  --keep-on-fail        Leave the applied changes in place when verify fails,
                        for inspection. Still exits 3.
  --inverse-to FILE     Also write FILE, the patch that undoes this batch, for
                        hunk -f FILE to apply: every file back as it was, a
                        deleted one made again and a created one gone. Each of
                        its hunks quotes as many whole lines around the change
                        as the file needs to hold it once, so a deletion, or a
                        new text the file holds elsewhere, undoes too, where
                        hunk invert refuses. The report's last line is the
                        command, with any --marker, --eol strict or
                        --allow-mistyped-delimiter it needs. Refused, exit 1,
                        if FILE exists, with --try or --dry-run, or to delete a
                        file of a mode @@ create cannot give back. FILE goes
                        again if the batch does not stay.
  --try CMD             Apply, run CMD as --verify would, then put every file
                        back whatever it says, and exit with its status. For a
                        print statement or a measurement you do not mean to
                        keep. 4 if a file could not be put back.
  --each PATCH...       With --try: run its command over several patches, one
                        at a time, the patches as arguments after the flags.
                        Every patch is parsed and validated before the first
                        try, so none is ever scored by an exit that was really
                        hunk's, and the command runs once with no patch
                        applied, so none is scored by a command that fails
                        anyway: one that fails there refuses the run, exit 1.
                        A command whose last pipeline ends in one of
                        --verify's filters is refused too, since the exit it
                        scores would be the filter's.
                        A file may hold several patches, one "@@ patch NAME"
                        heading each; every patch is tried alone, its line
                        named FILE:NAME. That name as an argument tries that
                        patch and not the others: --each set.hunk:m01. A name
                        the file does not have is refused, exit 1. Only --each
                        reads the heading: a single run given one is refused,
                        exit 1.
                        Patches given by absolute paths in one directory are
                        named without it in the lines, which say it once
                        first: "patches in DIR/". --json and HUNK_PATCH keep
                        each name whole.
                        A line per patch goes to stderr as it finishes; the
                        run stops at once if a file is not put back. The exit
                        is the run's, never a command's: 0 when every command
                        exited nonzero, 3 when one exited 0 or timed out,
                        which in a deliberate-break run means the suite missed
                        a break or hung on it, or a patch did not build under
                        --build, or was left out under --skip-stale. --timeout
                        applies to each command separately.
                        Each run's --build and command get HUNK_PATCH, the
                        patch's name, or base for a run with no patch applied,
                        and HUNK_ROUND, its round, 1 outside --measure, in
                        their environment. A patch file named base is refused.
  --skip-stale          With --try --each: list the patches that would not
                        apply, with why, and try the rest, rather than refuse
                        the run: for a break set tried again after the code
                        moved on. The exit is then 3 at best, never 0, since
                        those patches were shown nothing. A patch that cannot
                        be read, a path out of --root, and a set with none
                        left to try still refuse the run.
  --count RE            With --try --each: count the lines of each command's
                        output that match RE, a Go regexp, and put the number
                        on its line, "2 lines matched", and in --json: how many
                        tests a break failed, with '^ *--- FAIL' for go test.
                        The first 10 lines it matched print under the line,
                        then "(and N more)", and in --json as matched_lines:
                        which tests caught the break. They print too where a
                        run with no patch applied fails, above its output:
                        which test fails without a break.
                        Every line the command printed is read, not only the
                        --verify-lines tail, a CR at a line's end left off. A
                        command that exited nonzero with no line matched was
                        stopped by something else, a panic or a compile error,
                        and the summary counts those. The exit is as without
                        it, and a --build's output is not counted. Refused,
                        exit 1, without --each, or given twice.
  --build CMD           With --try --each: run CMD once on the tree as it is,
                        then after each patch is applied and before the --try
                        command. A break that does not compile exits nonzero
                        like a caught one; a patch whose build exits nonzero
                        or times out is reported as "did not build", its
                        output shown and its --try command not run, and the
                        exit is 3. A build that fails with no patch applied
                        refuses the run, exit 1, and so does one whose last
                        pipeline ends in one of --verify's filters: a patch
                        that does not build would read as caught.
  --try-first CMD       With --try --each --count: run CMD on each patch before
                        the --try command, for a quick part of a slow suite.
                        A patch it exits nonzero for, with at least one line
                        --count matches, is caught, and --try does not run on
                        it. After any other end, an exit 0, a timeout or no
                        line matched, --try decides. The line of one it caught
                        says "the first command", and the summary how many
                        those were. CMD has to be a part of what --try runs:
                        hunk cannot check that, and would count as caught a
                        patch that --try lets through. It has to pass with no
                        patch applied, before the first patch and after the
                        last, as --try's does, and gets --timeout, --runs and
                        HUNK_PATCH as --try's does. Refused, exit 1, without
                        --count, and with --measure.
  --measure             With --try --each: report every run and score none, to
                        compare patches by what the command prints, such as a
                        benchmark's numbers. Each round runs the command on the
                        tree as it is, named base, then under each patch alone,
                        and prints every run's --verify-lines tail under its
                        line. No status is a catch: the run with no patch is an
                        entry, not a gate, and a command piped into a filter is
                        let through. The run ends with a table of the numbers
                        its runs printed: a row for each number of each kind of
                        line, named by the line's leading text and the number's
                        unit, a column for base and each patch, each cell the
                        median across the rounds, and each patch's ratio to
                        base. A number that was the same in every run is left
                        out, and a line under the table counts them. The exit
                        is 0 when every run ran to its end, 3 when one timed
                        out or did not build.
  --rounds N            With --measure: run base and the patches N times,
                        interleaved, so that drift falls on each alike. (1)
  --runs N              With --try --each: run the command N times back to
                        back with no patch applied, then under each patch
                        alone, and again after the last patch, its --build
                        once each time. A patch is caught only when all N of
                        its runs exit nonzero: one that some runs catch and
                        others do not is "caught by 1 of 2 runs", and the
                        exit is 3. With no patch applied every run has to
                        pass. HUNK_ROUND is the run's number. For a build that
                        caches a result, where a break can fail once and pass
                        from the cache. Refused with --measure. (1)
  --isolated            With --try: copy --root to a temporary directory once
                        every patch is known to apply, and apply and run there,
                        so nothing else that reads the tree sees a patch. The
                        tree is never written, and its lock is let go once the
                        copy is made. The copy is all of --root, .git and
                        caches too, with modes and times, cloned where the
                        filesystem can (APFS, btrfs, XFS), and is removed at
                        the end; a line on stderr says how much it was and how
                        long it took. A command that names the tree by its
                        full path still reaches the tree itself, and a relative
                        path out of --root, such as ../lib, finds nothing in
                        the copy unless --isolated-link names it. Refused with
                        --verify, --verify-may-format and --allow-outside-root.
  --isolated-link PATH  With --isolated: link PATH, a path out of --root such
                        as ../lib, beside the copy, so that the command finds
                        it there as it would beside the tree. Once per path, as
                        the command names it from --root. The copy keeps the
                        names of --root and of the directories above it, as
                        many as the deepest PATH climbs. A link reaches the
                        real path, for writing too, so name what the command
                        reads. Refused when PATH is absolute, missing, or is,
                        holds or is in the tree.
  --isolated-tracked    With --isolated: copy only what git lists in --root,
                        what it tracks and what it does not ignore, with .git
                        and every file a patch names, rather than all of it:
                        for a tree whose ignored caches, build output and
                        scratch files make the copy slow, since even a clone
                        is a call per file. A directory git lists whole, a
                        submodule or a nested repository, is copied whole.
                        Refused when --root is not in a git work tree or git
                        is not on PATH.
  --jobs N              With --try --each --isolated: make N copies of the
                        tree, no more than there are patches, and try each
                        patch in whichever is free, so N are tried at a time.
                        One report, its lines in the order of the patches
                        whatever order they end in. The --build and the
                        command run with no patch applied in every copy, all
                        at once, before the first patch and after the last:
                        a command that cannot run beside itself, for a port
                        or a file outside --root that every copy shares,
                        refuses the run there. Refused without --isolated,
                        since two patches cannot be in one tree at once, and
                        with --measure. (1)
  --timeout DURATION    End the --verify or --try command after DURATION, such
                        as 90s or 5m, and everything it started with it: exit
                        3 under --verify, rolled back, and 124 under --try, put
                        back. No default. Set it below any limit your harness
                        puts on this call.
  --dry-run             Validate and print the diffstat. Write nothing.
  --root DIR            Resolve relative paths and run --verify or --try here.
                        (cwd)
  --marker STR          Directive prefix. (@@)
  -f FILE               Read the patch from a file instead of stdin. -f - is
                        stdin, as no -f is; a file named - is -f ./-.
  --json                Emit the result as one JSON object on stdout.
  --quiet               Print nothing on success. Failures are still reported.
  --context N           Max lines of file text echoed in a near-miss report.
                        (20)
  --eol auto|strict     auto converts payload line endings to the file's
                        dominant ending before matching and on write. (auto)
  --allow-outside-root  Permit paths that resolve outside --root. It applies
                        to every path in the batch, and opens each by name
                        rather than through the root, so a symlink on any of
                        them is followed wherever it leads.
  --allow-mistyped-delimiter
                        Apply a patch holding a line that looks like a
                        mistyped heredoc delimiter, such as HUHUNK above the
                        real HUNK, and warn of each after the report. Without
                        it such a patch is refused, exit 1, nothing written,
                        every such line named: in the field the line was a
                        typo every time. For a document about hunk, which may
                        really hold one.
  --version             Print the version and exit.

EXIT CODES

  0  applied, and verify passed if given            tree changed
  1  usage or parse error                           tree untouched
  2  a hunk did not match                           tree untouched
  3  verify failed, rolled back                     tree untouched
  4  verify failed and rollback was incomplete      tree inconsistent
  5  I/O error                                      tree untouched, unless
                                                    the message says otherwise
  6  a file changed on disk between load and commit tree untouched
     or another hunk run holds the tree

Exit 2 is the one to expect routinely and act on without alarm: fix the patch
and resend. The report prints the bytes that are actually in the file, so the
fix is usually a paste rather than a re-read. A patch read from stdin is kept
in a new file in the temporary directory, named on the report's last line, to
change and resend with -f.

Under --try the exit is the command's own status, 124 for a --timeout. Under
--try --each it is the run's, and a command's status never passes through: 0
when every patch was tried and put back and every command exited nonzero, 3
when a command exited 0 or timed out or a patch did not build or was left out
as stale, and the table's own codes where the run refused or stopped. Under
--measure it is 0 when every run ran to its end, whatever it exited, and 3 when
one timed out or did not build, or a patch was left out as stale.

SIGINT, SIGTERM or SIGHUP while the --verify or --try command runs ends the
command and everything it started, puts the batch back, and then ends hunk by
the same signal, which a shell reports as 130, 143 or 129; 4 if a file could not
be put back. SIGKILL cannot be caught and leaves the batch applied.

WHAT THIS DOES NOT PROMISE

Replacing one file is atomic, via rename(2). The batch is not. A write that
fails part-way through, such as a full disk or a name the filesystem refuses,
puts the files before it back and exits 5, but a crash part-way through leaves
them written. Two hunk runs in one tree do not overlap: each holds a lock on
--root and the directories above it from before it reads until it ends, a
--try, --each or --verify for as long as its command runs and an --isolated
one until its copy is made, and a run that finds one held exits 6 with
nothing read or written. The lock is flock(2), which leaves nothing on disk
and ends with the process, SIGKILL included. It keeps hunk from hunk only,
and Windows has none. Any other writer is caught by a re-read just before
writing if it finished in between, not one writing at the same time. Both
gaps are repaired by the version control the tree is already under. Nor does
the lock keep a patch from anything else that reads the tree while a --try
has it on disk, a build or an editor; --isolated does.

Run "hunk format" for the patch grammar.
`

func main() {
	var interrupted os.Signal
	code := invoke(os.Args[1:], os.Stdin, os.Stdout, os.Stderr, &interrupted)
	// A signal that ended the --verify or --try command is re-raised once the
	// batch is back and the report is out, so that a parent sees what it
	// would have seen before hunk caught it: a death by that signal, which a
	// shell reports as 130 or 143. Where it cannot be, on Windows, the exit
	// is that number.
	if interrupted != nil {
		raise(interrupted)
	}
	os.Exit(code)
}

// invoke is main with its edges injected, so the exit-code walk can drive it
// in-process and assert the tree state each code implies. It never re-raises a
// signal, which would end a test that called it: it returns the status a shell
// would have seen, and sets *interrupted, where interrupted is not nil, to the
// signal main should die of once it returns.
func invoke(args []string, stdin io.Reader, stdout, stderr io.Writer, interrupted *os.Signal) int {
	if len(args) > 0 && args[0] == "format" {
		if len(args) > 1 {
			fmt.Fprintf(stderr, "hunk: format takes no arguments\n")
			return exitUsage
		}
		fmt.Fprint(stdout, formatDoc)
		return exitOK
	}
	// quote reads the tree and writes a patch; it has its own flags and reads
	// no patch, so it is told apart before anything here is parsed. Its stdin
	// is --new -'s.
	if len(args) > 0 && args[0] == "quote" {
		return runQuote(args[1:], stdin, stdout, stderr)
	}
	// invert reads a patch and writes one, and touches no tree.
	if len(args) > 0 && args[0] == "invert" {
		return runInvert(args[1:], stdin, stdout, stderr)
	}
	// breaks reads files and writes a break set, and touches no tree.
	if len(args) > 0 && args[0] == "breaks" {
		return runBreaks(args[1:], stdout, stderr)
	}

	fs := flag.NewFlagSet("hunk", flag.ContinueOnError)
	fs.SetOutput(io.Discard) // the errors are written below, once, to stderr
	fs.Usage = func() {}

	var (
		verify       = fs.String("verify", "", "")
		try          = fs.String("try", "", "")
		each         = fs.Bool("each", false, "")
		build        = fs.String("build", "", "")
		tryFirst     = fs.String("try-first", "", "")
		measure      = fs.Bool("measure", false, "")
		rounds       = fs.Int("rounds", 1, "")
		runs         = fs.Int("runs", 1, "")
		isolated     = fs.Bool("isolated", false, "")
		tracked      = fs.Bool("isolated-tracked", false, "")
		jobs         = fs.Int("jobs", 1, "")
		skipStale    = fs.Bool("skip-stale", false, "")
		inverseTo    = fs.String("inverse-to", "", "")
		verifyFormat = fs.Bool("verify-may-format", false, "")
		verifyLines  = fs.Int("verify-lines", 40, "")
		keepOnFail   = fs.Bool("keep-on-fail", false, "")
		dryRun       = fs.Bool("dry-run", false, "")
		root         = fs.String("root", "", "")
		marker       = fs.String("marker", DefaultMarker, "")
		patchFile    = onceFlag{again: "one -f is one patch. To try several patches one at a time, use --try CMD --each"}
		links        pathsFlag
		count        patternFlag
		asJSON       = fs.Bool("json", false, "")
		quiet        = fs.Bool("quiet", false, "")
		context      = fs.Int("context", DefaultContext, "")
		eol          = fs.String("eol", "auto", "")
		allowOutside = fs.Bool("allow-outside-root", false, "")
		allowStrays  = fs.Bool("allow-mistyped-delimiter", false, "") // allowMistypedFlag
		timeoutFlag  = fs.String("timeout", "", "")
		help         = fs.Bool("help", false, "")
		h            = fs.Bool("h", false, "")
		showVersion  = fs.Bool("version", false, "")
	)
	fs.Var(&patchFile, "f", "")
	fs.Var(&links, "isolated-link", "")
	fs.Var(&count, "count", "")

	// fail reports an error found before the transaction runs. §4: a caller
	// that passed --json "asked for it on every path", so it gets the object
	// on stdout rather than a line on stderr. Until 2026-09-22 none of these
	// paths printed one. The text is what they printed before, byte for byte.
	wantsJSON := jsonRequested(args)
	fail := func(code int, err error, hint string) int {
		// A refusal of mistyped delimiters (#97) carries its lines into
		// --json's warnings, and is a hunk: line each in the text.
		var md *MistypedDelimiters
		refused := errors.As(err, &md)
		if wantsJSON {
			rep := &Report{Exit: code, Err: err}
			if refused {
				rep.Strays = md.Strays
			}
			if werr := rep.JSON(stdout); werr != nil {
				fmt.Fprintf(stderr, "hunk: %v\nhunk: the --json report could not be written: %v\n", err, werr)
			}
			return code
		}
		if refused {
			for _, line := range strings.Split(md.Error(), "\n") {
				fmt.Fprintf(stderr, "hunk: %s\n", line)
			}
			return code
		}
		fmt.Fprintf(stderr, "hunk: %v\n", err)
		if hint != "" {
			fmt.Fprintln(stderr, hint)
		}
		return code
	}

	if err := fs.Parse(args); err != nil {
		return fail(exitUsage, err, `Run "hunk --help" for the flags.`)
	}
	wantsJSON = *asJSON
	if *help || *h {
		fmt.Fprint(stdout, usage)
		return exitOK
	}
	// Before anything reads stdin, like --help: a caller asking which binary
	// this is has not given it a patch.
	if *showVersion {
		bi, _ := debug.ReadBuildInfo()
		fmt.Fprintf(stdout, "hunk %s\n", versionString(bi))
		return exitOK
	}
	// A command flag given an empty command is refused, not read as unset.
	// Until 2026-10-19 it was read that way, each at exit 0: --try '' applied
	// the batch and kept it, where --try promises to put it back; --build ''
	// tried every patch unbuilt; --verify '' kept the batch unchecked. "$CMD"
	// with CMD unset is how one gets written.
	if name := emptyCommand(fs); name != "" {
		why := commandFlags[name]
		if name == "try" && *each {
			why = "there is no command to try each patch with"
		}
		return fail(exitUsage, fmt.Errorf("--%s was given an empty command, so %s; "+
			"if it came from a variable, that variable is empty", name, why), "")
	}
	// A path or a duration given empty, for the same reason.
	if err := emptyValue(fs); err != nil {
		return fail(exitUsage, err, "")
	}
	switch {
	case *each:
		// --each's patches are the positional arguments, so its refusals
		// stand where "unexpected argument" otherwise would (§4.3).
		//
		// The flag package stops reading flags at the first file, so a
		// flag after one would be read as a patch named like one, and a
		// run of forty would be one patch short with nothing said. That is
		// refused before anything reads the flags, since every check here
		// reads a parse cut short at the first file: until #136 a --try
		// after the files was refused as missing.
		for _, name := range fs.Args() {
			// "$P" with P unset, as for valueFlags. It was refused when
			// read, as ": open : no such file", naming nothing.
			if name == "" {
				return fail(exitUsage, errors.New("--each was given an empty path; if it came from a variable, that variable is empty"), "")
			}
			if strings.HasPrefix(name, "-") {
				return fail(exitUsage, fmt.Errorf("argument %q begins with \"-\": flags come before --each's patch files", name), "")
			}
		}
		switch {
		case *try == "" && *verify != "":
			return fail(exitUsage, errors.New("--each needs --try, not --verify: a verify keeps the batch that passes, and --each puts every patch back"), "")
		case *try == "":
			return fail(exitUsage, errors.New("--each tries each patch alone and does nothing without --try CMD"), "")
		case patchFile.path != "":
			return fail(exitUsage, errors.New("--each takes its patches as arguments, not from -f"), "")
		case fs.NArg() == 0:
			return fail(exitUsage, errors.New("--each needs at least one patch file"), "")
		}
		seen := make(map[string]bool, fs.NArg())
		for _, name := range fs.Args() {
			if seen[name] {
				return fail(exitUsage, fmt.Errorf("%s is listed twice", name), "")
			}
			seen[name] = true
			// The run with no patch applied is named base in HUNK_PATCH under
			// every --each run (#168), and under --measure on its lines and in
			// --json too (#154), so a patch of that name would be two runs
			// under one.
			if name == eachBase {
				return fail(exitUsage, fmt.Errorf("a patch file named %[1]s would read as the run with no patch applied, which is named %[1]s; name it ./%[1]s", eachBase), "")
			}
		}
	case fs.NArg() > 0:
		// "format" is a subcommand and has to come first, which is what §4's
		// synopsis says. Saying that beats "unexpected argument".
		if fs.Arg(0) == "format" {
			return fail(exitUsage, errors.New(`format is a subcommand and takes no flags; run "hunk format"`), "")
		}
		if fs.Arg(0) == "quote" {
			return fail(exitUsage, errors.New(`quote is a subcommand and comes first, its flags after it; run "hunk quote --help"`), "")
		}
		if fs.Arg(0) == "invert" {
			return fail(exitUsage, errors.New(`invert is a subcommand and comes first, its flags after it; run "hunk invert --help"`), "")
		}
		if fs.Arg(0) == "breaks" {
			return fail(exitUsage, errors.New(`breaks is a subcommand and comes first, its flags after it; run "hunk breaks --help"`), "")
		}
		return fail(exitUsage, fmt.Errorf("unexpected argument %q; the patch comes from stdin or -f", fs.Arg(0)), "")
	}
	// --build runs between a patch and its command, a step only --each has:
	// a single --try or --verify builds first in its own command.
	if *build != "" && !*each {
		return fail(exitUsage, errors.New("--build runs before each patch's command under --try --each, and does nothing without --each; "+
			`one command can build first itself, as in "BUILD && TEST"`), "")
	}
	// --measure is a way of running --each (#154), and --rounds a way of
	// running --measure. --runs is a way of running --each that scores, which
	// --measure does not (#198).
	roundsGiven, runsGiven := false, false
	fs.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "rounds":
			roundsGiven = true
		case "runs":
			runsGiven = true
		}
	})
	switch {
	case *measure && !*each:
		return fail(exitUsage, errors.New("--measure reports every run of --try CMD --each, and does nothing without --each"), "")
	case roundsGiven && !*measure:
		return fail(exitUsage, errors.New("--rounds repeats a --measure run, and does nothing without --measure; "+
			"--runs N runs each patch's command N times under --try CMD --each"), "")
	case *rounds < 1:
		return fail(exitUsage, fmt.Errorf("--rounds must be at least 1, not %d", *rounds), "")
	case runsGiven && !*each:
		return fail(exitUsage, errors.New("--runs runs each patch's command several times under --try CMD --each, and does nothing without --each"), "")
	case runsGiven && *measure:
		return fail(exitUsage, errors.New("--runs and --measure cannot both be set; --rounds repeats a --measure run"), "")
	case *runs < 1:
		return fail(exitUsage, fmt.Errorf("--runs must be at least 1, not %d", *runs), "")
	}
	// --skip-stale leaves patches out of a run of several (#229): one patch
	// that would not apply is all there is of any other run.
	if *skipStale && !*each {
		return fail(exitUsage, errors.New("--skip-stale leaves the patches that would not apply out of a --try CMD --each run, and does nothing without --each"), "")
	}
	// --count counts the lines of each run's output that match it (#189), and
	// only --each has runs whose counts tell one patch from another.
	var counter *regexp.Regexp
	if count.set {
		if !*each {
			return fail(exitUsage, errors.New("--count counts the matching lines of each patch's output under --try CMD --each, and does nothing without --each"), "")
		}
		re, err := regexp.Compile(count.pattern)
		if err != nil {
			return fail(exitUsage, fmt.Errorf("--count %q is not a pattern Go's regexp reads: %v", count.pattern, err), "")
		}
		counter = re
	}
	// --try-first decides a patch by a nonzero exit and a line --count matches
	// (#233), so it needs a pattern; and --measure wants every run of --try.
	if *tryFirst != "" {
		switch {
		case !*each:
			return fail(exitUsage, errors.New("--try-first runs a quick command on each patch before --try's under --try CMD --each, and does nothing without --each"), "")
		case *measure:
			return fail(exitUsage, errors.New("--try-first and --measure cannot both be set; --measure scores no run, and --try-first leaves --try out for the patches it catches"), "")
		case counter == nil:
			return fail(exitUsage, errors.New("--try-first needs --count RE: a patch counts as caught by the first command only where a line it printed matches, "+
				"since a compile error or a crash exits nonzero too"), "")
		}
	}

	// --verify-may-format only ever acts during a rollback, and --keep-on-fail
	// means no rollback happens. Together it is not contradictory, it is inert,
	// and a flag that silently does nothing is what this tool refuses
	// everywhere else.
	if *keepOnFail && *verifyFormat {
		return fail(exitUsage, errors.New("--keep-on-fail and --verify-may-format cannot both be set; "+
			"--verify-may-format only acts while rolling back, and --keep-on-fail means not rolling back"), "")
	}
	if *verifyLines < 1 {
		return fail(exitUsage, fmt.Errorf("--verify-lines must be at least 1, not %d", *verifyLines), "")
	}
	// --try always puts the tree back, and --verify keeps it when the check
	// passes, so the pair asks for two outcomes of one run (§4.1).
	if *try != "" && *verify != "" {
		return fail(exitUsage, errors.New("--try and --verify cannot both be set; "+
			"--try always puts the tree back, so there is nothing for --verify to keep"), "")
	}
	if *keepOnFail && *verify == "" {
		return fail(exitUsage, errors.New("--keep-on-fail does nothing without --verify"), "")
	}
	// --isolated moves --try into a copy of the tree (#130). A --verify keeps
	// its batch in the tree itself, a path outside the root is not in the
	// copy, and nothing but the command writes in the copy, so there is no
	// other writer for --verify-may-format to vouch for.
	if *isolated {
		switch {
		case *verify != "":
			return fail(exitUsage, errors.New("--isolated runs --try in a copy of the tree, and a --verify keeps the batch that passes, in the tree itself"), "")
		case *try == "":
			return fail(exitUsage, errors.New("--isolated runs --try in a copy of the tree and does nothing without --try CMD"), "")
		case *allowOutside:
			return fail(exitUsage, errors.New("--isolated and --allow-outside-root cannot both be set; "+
				"a path outside the root is not in the copy, and would be edited where it is"), "")
		case *verifyFormat:
			return fail(exitUsage, errors.New("--isolated and --verify-may-format cannot both be set; "+
				"nothing but the command writes in the copy, so whatever it wrote there is undone without asking"), "")
		}
	}
	if len(links) > 0 && !*isolated {
		return fail(exitUsage, errors.New("--isolated-link links a path beside the copy --isolated makes, and does nothing without --isolated"), "")
	}
	if *tracked && !*isolated {
		return fail(exitUsage, errors.New("--isolated-tracked leaves out of the copy --isolated makes what git ignores, and does nothing without --isolated"), "")
	}
	// --jobs is a way of running --each in several copies of the tree at
	// once (#207), so it needs the copies, and runs timed beside each other
	// are no measurement.
	jobsGiven := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "jobs" {
			jobsGiven = true
		}
	})
	switch {
	case jobsGiven && !*each:
		return fail(exitUsage, errors.New("--jobs tries several patches at a time under --try CMD --isolated --each, and does nothing without --each"), "")
	case *jobs < 1:
		return fail(exitUsage, fmt.Errorf("--jobs must be at least 1, not %d", *jobs), "")
	case jobsGiven && *measure:
		return fail(exitUsage, errors.New("--jobs and --measure cannot both be set; runs timed beside each other are not the measurement"), "")
	case *jobs > 1 && !*isolated:
		return fail(exitUsage, fmt.Errorf("--jobs %d tries %d patches at a time, and two patches cannot be in one tree at once; "+
			"add --isolated, which gives each its own copy of the tree", *jobs, *jobs), "")
	}
	// --inverse-to writes the patch that undoes a batch that stays (#155).
	// --try and --each put every file back, and --dry-run writes nothing.
	// A file already there may be the inverse of an earlier batch nobody
	// applied: in the field, a second planted bug went in on top of a first
	// whose undo had failed, and overwriting the first's inverse would lose
	// the only record of it.
	if *inverseTo != "" {
		switch {
		case *try != "":
			return fail(exitUsage, errors.New("--inverse-to writes the patch that undoes a batch that stays, and --try puts every file back"), "")
		case *dryRun:
			return fail(exitUsage, errors.New("--inverse-to writes the patch that undoes a batch, and --dry-run writes nothing"), "")
		}
		if _, err := os.Lstat(*inverseTo); err == nil {
			return fail(exitUsage, fmt.Errorf("--inverse-to %s: it already exists, and may be the inverse of an earlier batch; apply it or remove it, or name another file", *inverseTo), "")
		}
	}
	// --verify-may-format governs putting files back, which --try does too.
	if *verifyFormat && *verify == "" && *try == "" {
		return fail(exitUsage, errors.New("--verify-may-format does nothing without --verify or --try"), "")
	}
	// A --verify whose last pipeline ends in tail exits 0 whatever the command
	// in front of it did, so it keeps a failing batch and says "verify ok":
	// issue #80, and §4's flag that would do nothing in its most convincing
	// form. It is refused here, before the patch is read, and under --dry-run
	// too, so that a dry run that passes is not followed by a refusal. The fix
	// is in the error rather than in a hint, because --json carries only the
	// error. A single --try is not read: its tree goes back whatever the
	// command says, and a filter on its output is how it is used.
	if filter, ok := maskingFilter(*verify); ok {
		return fail(exitUsage, fmt.Errorf("--verify cannot see the command piped into %[1]s fail: "+
			"a pipeline's exit status is its last command's, and that is %[3]s; "+
			"drop the pipe, since hunk prints the output only when the verify fails, "+
			"cut to its last lines by --verify-lines (%[2]d), or set -o pipefail in the command",
			filter, *verifyLines, filterStatus(filter)), "")
	}
	// Under --each the run is scored by exits, the command's and the build's,
	// so the reason a single --try is not read does not hold (#101). A command
	// piped into a filter scores every patch as missed; a build piped into one
	// passes a patch that does not build on to the command, which fails on it,
	// and the patch is scored as caught. Under --measure the command's exit
	// scores nothing, as a single --try's does not, and is let through; the
	// build's still decides whether the command runs on what it built (#154).
	if *each {
		if filter, ok := maskingFilter(*try); ok && !*measure {
			return fail(exitUsage, fmt.Errorf("--try cannot see the command piped into %[1]s fail under --each: "+
				"a pipeline's exit status is its last command's, and that is %[2]s, so every patch would read as missed; "+
				"drop the pipe, since --verify-lines N prints the last N lines of each patch's output under its line, "+
				"or set -o pipefail in the command", filter, filterStatus(filter)), "")
		}
		if filter, ok := maskingFilter(*tryFirst); ok {
			return fail(exitUsage, fmt.Errorf("--try-first cannot see the command piped into %[1]s fail: "+
				"a pipeline's exit status is its last command's, and that is %[2]s, so it would catch no patch; "+
				"drop the pipe, since --count reads every line the command prints, "+
				"or set -o pipefail in the command", filter, filterStatus(filter)), "")
		}
		if filter, ok := maskingFilter(*build); ok {
			return fail(exitUsage, fmt.Errorf("--build cannot see the build piped into %[1]s fail: "+
				"a pipeline's exit status is its last command's, and that is %[3]s, so a patch that does not build would be tried and read as caught; "+
				"drop the pipe, since hunk prints a failing build's last lines, --verify-lines (%[2]d) of them, "+
				"or set -o pipefail in the command", filter, *verifyLines, filterStatus(filter)), "")
		}
	}
	timeout, err := parseTimeout(*timeoutFlag, *verify != "" || *try != "")
	if err != nil {
		return fail(exitUsage, err, "")
	}

	opt := Options{Context: *context}
	switch *eol {
	case "auto":
		opt.EOL = EOLAuto
	case "strict":
		opt.EOL = EOLStrict
	default:
		return fail(exitUsage, fmt.Errorf("--eol must be auto or strict, not %q", *eol), "")
	}
	if *marker == "" {
		return fail(exitUsage, errors.New("--marker must not be empty"), "")
	}
	if *context < 1 {
		return fail(exitUsage, fmt.Errorf("--context must be at least 1, not %d", *context), "")
	}

	// --each reads its patches itself, one file each, once the tree is open.
	var p *Patch
	var src []byte // the patch as read, kept if --verify rolls back one from stdin
	if !*each {
		var readErr error
		src, readErr = readPatch(patchFile.path, stdin)
		if readErr != nil {
			return fail(exitUsage, readErr, "")
		}
		var parseErr error
		p, parseErr = Parse(src, *marker)
		if parseErr != nil {
			return fail(exitUsage, parseErr, heredocHint(parseErr, patchFromStdin(patchFile.path)))
		}
		// A line that looks like a mistyped heredoc delimiter is refused
		// before anything is read (#97), every one named, unless the caller
		// says the patch means it. The warning #92 gave came after the write.
		if len(p.Strays) > 0 && !*allowStrays {
			return fail(exitUsage, &MistypedDelimiters{Strays: p.Strays}, "")
		}
	}

	dir := *root
	if dir == "" {
		dir = "."
	}
	tree, err := OpenTree(dir, *allowOutside)
	if err != nil {
		return fail(exitIO, err, "")
	}
	// The root descriptor goes away with the process either way, and a close
	// error here has nothing left to report it to.
	defer func() { _ = tree.Close() }()
	// What --isolated-link names is checked against the tree before anything
	// is read from it (#140), under --dry-run too, so that a dry run that
	// passes is not followed by a refusal.
	beside, err := planLinks(tree, links)
	if err != nil {
		return fail(exitUsage, err, "")
	}
	// So is a tree --isolated-tracked cannot have git list (#214). listed is
	// nil without the flag, which is the whole root.
	var listed []string
	if *tracked {
		if listed, err = gitListed(tree); err != nil {
			return fail(exitUsage, err, "")
		}
	}

	// The run holds its tree from before it reads until it ends (#128): two
	// --try runs at once over one file each took the other's batch for the
	// original, and the second put the first's patch back at exit 0. One that
	// finds the tree held reads nothing and is exit 6. A dry run only reads,
	// so dry runs share it, and are refused only by a run that writes. So
	// does an --isolated run, which reads the tree to copy it and lets it go
	// once the copy is made (#130).
	unlock, err := lockTree(tree, !*dryRun && !*isolated)
	if err != nil {
		return fail(ExitCode(err), err, "")
	}
	unlock = sync.OnceFunc(unlock)
	defer unlock()

	// A --verify or --try command runs through sh. With no sh to find, the
	// command cannot start, and the batch would be written only to be rolled
	// back, rewriting every file for nothing. So sh is looked for first, and a
	// missing one is refused before anything is written. The rollback in
	// runVerify is for whatever this cannot see.
	if name, cmd := commandFlag(*verify, *try); cmd != "" && !*dryRun {
		if _, lookErr := exec.LookPath("sh"); lookErr != nil {
			return fail(exitIO, fmt.Errorf("%s runs its command with sh, which was not found (%v); nothing was written", name, lookErr), "")
		}
	}

	if *each {
		// --verify-lines given, rather than defaulted, asks --each for every
		// command's tail, the caught ones' too (#89).
		linesGiven := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "verify-lines" {
				linesGiven = true
			}
		})
		return runEach(eachConfig{
			names: fs.Args(), command: *try, first: *tryFirst, build: *build, marker: *marker, opt: opt, allowStrays: *allowStrays,
			timeout: timeout, verifyLines: *verifyLines, everyTail: linesGiven, verifyFormat: *verifyFormat,
			dryRun: *dryRun, asJSON: *asJSON, quiet: *quiet, isolated: *isolated, links: beside, listed: listed, letGo: unlock,
			measure: *measure, rounds: *rounds, count: counter, rootArgs: rootArgs(*root, *allowOutside), runs: *runs,
			jobs: *jobs, skipStale: *skipStale,
		}, tree, stdout, stderr, interrupted)
	}

	// A signal while the batch is on disk ends the command and puts the batch
	// back, rather than killing hunk where it stands with the batch applied,
	// which is what it did until 2026-10-06, --try's included. The handler goes
	// in once nothing can stop the commit but a signal, and comes out when the
	// batch is kept or back: before then, a signal kills a load that writes
	// nothing, as it always has, and after, it kills a hunk that has finished.
	// Under --isolated it goes in before the copy, which writes.
	var sigs chan os.Signal
	if _, cmd := commandFlag(*verify, *try); cmd != "" && !*dryRun {
		sigs = make(chan os.Signal, 1)
		defer signal.Stop(sigs)
	}
	stop := Stop{Timeout: timeout, Signals: sigs}
	var res *Result
	work := tree       // the tree the batch goes into: the copy, under --isolated
	var made *copyMade // the copy, once --isolated has made it
	if *isolated && !*dryRun {
		// The preflight is on the tree itself, so that a patch that would
		// not apply is refused as it would be without --isolated, and
		// nothing is copied for it. Then the copy, which the rest is in.
		if res, err = NewTxn(tree, opt).Preview(p); err == nil {
			notifyInterrupts(sigs)
			var only []string
			if listed != nil {
				only = copyListFor(tree, listed, p)
			}
			copied, m, remove, copyErr := isolate(tree, beside, only, func() os.Signal { return pending(sigs) })
			var ci *copyInterrupted
			if errors.As(copyErr, &ci) {
				if interrupted != nil {
					*interrupted = ci.sig
				}
				return fail(signalExit(ci.sig), copyErr, "")
			}
			if copyErr != nil {
				return fail(ExitCode(copyErr), copyErr, "")
			}
			defer removeOrWarn(remove, stderr)
			defer func() { _ = copied.Close() }()
			unlock()
			work, made = copied, &m
			if !*quiet {
				writeCopied(stderr, m)
			}
		}
	}
	txn := NewTxn(work, opt)
	if sigs != nil {
		txn.beforeCommit = func() { notifyInterrupts(sigs) }
	}
	// --inverse-to's patch, and the one that takes the batch back out of a
	// file rollback leaves alone (#197), which is only in the tree itself:
	// a copy is removed, and a dry run rolls nothing back.
	txn.inverseTo, txn.inverseMarker, txn.inverseArgs = *inverseTo, *marker, rootArgs(*root, *allowOutside)
	if _, cmd := commandFlag(*verify, *try); cmd != "" && !*dryRun && !*isolated {
		txn.undoLeftAlone = true
	}
	switch {
	case err != nil:
		// The preflight on the tree itself refused it.
	case *dryRun:
		res, err = txn.Preview(p)
	default:
		res, err = txn.Run(p)
	}

	var v *Verify
	switch {
	case err == nil && *try != "" && *dryRun:
		v = &Verify{Command: *try, Try: true}
	case err == nil && *verify != "" && *dryRun:
		// §4: --dry-run writes nothing and runs no verify. The report says so
		// rather than leaving the caller to assume it passed.
		v = &Verify{Command: *verify}
	case err == nil && pending(sigs) != nil && *isolated:
		// The same in a copy, where there is nothing to put back.
		v = &Verify{Command: *try, Try: true, Signal: pending(sigs), Applied: txn.Applied()}
		err = fmt.Errorf("interrupted by %s before the --try command ran; the batch was in a copy of the tree, and the tree is untouched",
			signalName(v.Signal))
	case err == nil && pending(sigs) != nil:
		// The signal came while the batch was being written. Commit finished,
		// and the command never starts.
		v, err = interruptedBeforeTheCommand(txn, *verify, *try, pending(sigs), *verifyFormat)
	case err == nil && *try != "" && *isolated:
		v, err = runTryInACopy(txn, work, *try, *verifyLines, stop)
	case err == nil && *try != "":
		v, err = runTry(txn, tree, *try, *verifyLines, *verifyFormat, stop)
	case err == nil && *verify != "":
		v, err = runVerify(txn, tree, *verify, *verifyLines, *keepOnFail, *verifyFormat, stop)
	}
	if sigs != nil {
		signal.Stop(sigs)
	}
	if v != nil && *isolated && !*dryRun {
		v.Isolated = true
	}
	if v != nil && v.Signal != nil && interrupted != nil && len(v.NotRestored) == 0 {
		*interrupted = v.Signal
	}
	// The inverse stays with the batch (#155): a verify that rolled it back,
	// a signal, a command that could not start, all take the inverse too,
	// and --keep-on-fail keeps both.
	stays := v == nil && err == nil || v != nil && (v.Kept || v.OK && err == nil)
	if !stays {
		if dropErr := txn.dropInverse(); dropErr != nil {
			fmt.Fprintf(stderr, "hunk: the batch did not stay, and its inverse could not be removed: %v\n", dropErr)
		}
	}
	// A patch from stdin that --verify applied and rolled back is kept in a
	// file (#195), since the fix is usually one more hunk and the heredoc is
	// gone: a verify that failed or could not start, a rollback that could
	// not finish, a signal. Not -f's file, which is the caller's already; not
	// --keep-on-fail's batch, which stays; not --try's, which is meant to go.
	//
	// So is one refused at exit 2, a hunk that did not match or a path
	// refused (#212), under --dry-run and --try too: the fix is one line of
	// it, or something outside it after which it applies as it is, and the
	// rest of the batch would otherwise be typed again. Not exit 1's, whose
	// bytes may not be the patch that was meant.
	rolledBack := v != nil && !stays && *verify != "" && !*dryRun
	var kept string
	var keptErr error
	if (rolledBack || ExitCode(err) == exitNoMatch) && patchFromStdin(patchFile.path) {
		kept, keptErr = keepPatch(src)
	}

	rep := NewReport(res, err, v, *dryRun, len(p.Hunks))
	rep.Kept, rep.KeptErr = kept, keptErr
	rep.Inverse = txn.kept()
	rep.Strays = p.Strays
	rep.Copy = made
	if *asJSON {
		// --json wins over --quiet: a caller that asked for machine output
		// asked for it on every path. It is alone on stdout, so a patch that
		// could not be kept is said on stderr.
		if keptErr != nil {
			fmt.Fprintf(stderr, "hunk: %s\n", notKept(keptErr))
		}
		if err := rep.JSON(stdout); err != nil {
			// Exit 5 leaves the tree as it was unless the message says
			// otherwise, and here the batch may be on disk.
			if rep.changedTheTree() {
				fmt.Fprintf(stderr, "hunk: the batch is applied, but the --json report could not be written: %v\n", err)
			} else {
				fmt.Fprintf(stderr, "hunk: the --json report could not be written: %v\n", err)
			}
			return exitIO
		}
		return rep.Exit
	}
	rep.Text(stdout, stderr, *quiet)
	return rep.Exit
}

// rootArgs is the --root and --allow-outside-root that a patch of the
// batch's paths is applied with, so that they lead where the batch's did.
func rootArgs(root string, allowOutside bool) []string {
	var args []string
	if root != "" {
		args = append(args, "--root", root)
	}
	if allowOutside {
		args = append(args, "--allow-outside-root")
	}
	return args
}

// runVerify is phases 6 and 7: run the command, and put the tree back if it
// failed (§6.1, §6.3).
func runVerify(txn *Txn, tree *Tree, command string, lines int, keep, mayFormat bool, stop Stop) (*Verify, error) {
	v, err := RunVerify(command, tree.Root(), lines, stop)
	if err != nil {
		// Nothing was verified, and --verify keeps a batch only when its
		// check passes, so the batch goes, decided 2026-09-22. Until then it
		// stayed, unverified, at exit 5. --keep-on-fail keeps it, as it keeps
		// a batch whose check failed.
		v = &Verify{Command: command, Applied: txn.Applied()}
		if keep {
			v.Kept = true
			return v, fmt.Errorf("could not run the verify command: %w; the changes are left in place (--keep-on-fail)", err)
		}
		return v, cannotStart("the verify command", "rolled back", err, v, txn, mayFormat)
	}
	if v.OK {
		return v, nil
	}
	v.Applied = txn.Applied()
	if keep {
		// §4: --keep-on-fail leaves the changes and still exits 3. The code
		// reports what the verify said, not what was done about it.
		v.Kept = true
		return v, nil
	}
	v.RolledBack, v.NotRestored, v.Gone, v.Left = txn.Rollback(mayFormat)
	return v, nil
}

// runTry is --try (§4.1): run the command, then put the batch back whatever it
// said. A command that cannot start still gets the batch put back, and is exit
// 5 through the error, reported like any other.
func runTry(txn *Txn, tree *Tree, command string, lines int, mayFormat bool, stop Stop, env ...string) (*Verify, error) {
	v, err := tryRunning(txn, tree, command, lines, mayFormat, stop, env...)
	if err == nil {
		v.RolledBack, v.NotRestored, v.Gone, v.Left = txn.Rollback(mayFormat)
	}
	return v, err
}

// tryRunning is --try's command run once, the batch left on disk after it:
// runTry's run, and each of --each's --runs (#198). One that cannot start
// puts the batch back, and is exit 5 through the error.
func tryRunning(txn *Txn, tree *Tree, command string, lines int, mayFormat bool, stop Stop, env ...string) (*Verify, error) {
	v, err := RunVerify(command, tree.Root(), lines, stop, env...)
	if err != nil {
		v = &Verify{Command: command, Try: true, Applied: txn.Applied()}
		return v, cannotStart("the --try command", "put back", err, v, txn, mayFormat)
	}
	v.Try = true
	if v.TimedOut > 0 {
		v.Status = exitTimedOut
	}
	v.Applied = txn.Applied()
	return v, nil
}

// runTryInACopy is --try --isolated: the command runs in the copy, and nothing
// is put back, since the copy goes whatever the command said. A command that
// cannot start is exit 5 through the error, as runTry's is.
func runTryInACopy(txn *Txn, tree *Tree, command string, lines int, stop Stop) (*Verify, error) {
	v, err := RunVerify(command, tree.Root(), lines, stop)
	if err != nil {
		v = &Verify{Command: command, Try: true, Applied: txn.Applied()}
		return v, fmt.Errorf("could not run the --try command: %w; it was to run in a copy of the tree, and the tree is untouched", err)
	}
	v.Try = true
	if v.TimedOut > 0 {
		v.Status = exitTimedOut
	}
	v.Applied = txn.Applied()
	return v, nil
}

// cannotStart puts the batch back after a command that could not start, and
// says whether it managed to: it names how many files it could not put back
// rather than claiming it did, and the report lists them.
func cannotStart(what, done string, err error, v *Verify, txn *Txn, mayFormat bool) error {
	return fmt.Errorf("could not run %s: %w; %s", what, err, putBack(txn, v, mayFormat, done))
}

// putBack rolls the batch back after a command that never ran to an end of its
// own, and says how it went, for the message: "the batch was" done, or how
// many files could not be put back, rather than claiming it was.
func putBack(txn *Txn, v *Verify, mayFormat bool, done string) string {
	v.RolledBack, v.NotRestored, v.Gone, v.Left = txn.Rollback(mayFormat)
	if len(v.NotRestored) > 0 {
		return fmt.Sprintf("%s could not be put back", count(len(v.NotRestored), "file"))
	}
	return "the batch was " + done
}

// interruptedBeforeTheCommand puts the batch back after a signal that arrived
// while it was being written, before its command could start.
func interruptedBeforeTheCommand(txn *Txn, verify, try string, sig os.Signal, mayFormat bool) (*Verify, error) {
	name, command := commandFlag(verify, try)
	v := &Verify{Command: command, Try: try != "", Signal: sig, Applied: txn.Applied()}
	return v, fmt.Errorf("interrupted by %s before the %s command ran; %s",
		signalName(sig), name, putBack(txn, v, mayFormat, "put back"))
}

// pending is the signal waiting on sigs, if one is. It is put back, so asking
// twice gives the same answer.
func pending(sigs chan os.Signal) os.Signal {
	select {
	case sig := <-sigs:
		sigs <- sig
		return sig
	default:
		return nil
	}
}

// notifyInterrupts is signal.Notify for the interrupts, as a variable so a
// test can deliver one at the moment the handler goes in, which is the only
// way to land a signal between the handler and the first write every time.
var notifyInterrupts = func(c chan<- os.Signal) { signal.Notify(c, interrupts...) }

// exitTimedOut is --try's exit when --timeout ended its command: 124, as
// timeout(1) exits, so a caller can tell it from anything the command said.
const exitTimedOut = 124

// parseTimeout reads --timeout. Empty means none, which is the default:
// hunk cannot know the limit its caller works under, and a default that
// failed a slow, honest verify would be worse than none. hasCommand is whether
// --verify or --try was given, without which --timeout would do nothing.
func parseTimeout(s string, hasCommand bool) (time.Duration, error) {
	if s == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(s)
	if err != nil {
		return 0, fmt.Errorf("--timeout must be a duration with a unit, such as 90s or 5m, not %q", s)
	}
	if d <= 0 {
		return 0, fmt.Errorf("--timeout must be more than zero, not %q", s)
	}
	if !hasCommand {
		return 0, errors.New("--timeout does nothing without --verify or --try")
	}
	return d, nil
}

// commandFlags is every flag that takes a shell command, each with what it
// would do given an empty one. TestEveryCommandFlagHasEveryGuard reads the
// flags that --help spells with CMD and requires each to be here, and to have
// a row in its table for every guard on a command, refused or let through
// with a reason: a guard written at one flag is how #101 came about, and a
// flag added after it had never been asked.
var commandFlags = map[string]string{
	"verify":    "the batch would be kept with nothing run to check it",
	"try":       "the batch would be applied and kept, where --try puts every file back",
	"build":     "every patch would be tried unbuilt",
	"try-first": "there is no quick command to try each patch with first",
}

// emptyCommand names the command flag that was given, but given an empty or
// blank command, if one was. A flag left out is not given.
func emptyCommand(fs *flag.FlagSet) (name string) {
	fs.Visit(func(f *flag.Flag) {
		if _, ok := commandFlags[f.Name]; ok && name == "" && strings.TrimSpace(f.Value.String()) == "" {
			name = f.Name
		}
	})
	return name
}

// valueFlags are the flags that take a path, a duration or a pattern, and
// what each takes. Given empty, each read as left out until 2026-11-05, at
// exit 0: --root "$DIR" with DIR unset edited the working directory, -f
// "$PATCH" read the patch from stdin, --timeout "$T" set no limit, and
// quote's --root read the working directory. The command flags have
// emptyCommand, and --isolated-link refuses its own under --isolated. An
// empty --count (#189) would match every line, as an empty @@ re matches at
// every position.
var valueFlags = map[string]string{
	"count":      "pattern",
	"f":          "path",
	"root":       "path",
	"new":        "path",
	"re":         "pattern",
	"skip-re":    "pattern",
	"stop-at":    "pattern",
	"with":       "text",
	"timeout":    "duration",
	"inverse-to": "path",
}

// emptyValue refuses the first of valueFlags given an empty value, in
// whichever command's flag set fs is. Empty, not blank: a path of spaces is a
// name a file can have, where a command of spaces runs nothing. A flag left
// out is not given.
func emptyValue(fs *flag.FlagSet) error {
	var err error
	fs.Visit(func(f *flag.Flag) {
		what, ok := valueFlags[f.Name]
		if !ok || err != nil {
			return
		}
		kept, keeps := f.Value.(interface{ givenEmpty() bool })
		if f.Value.String() == "" || keeps && kept.givenEmpty() {
			err = fmt.Errorf("%s was given an empty %s; if it came from a variable, that variable is empty", spelled(f.Name), what)
		}
	})
	return err
}

// spelled is a flag's name as --help spells it: -f, --root.
func spelled(name string) string {
	if len(name) == 1 {
		return "-" + name
	}
	return "--" + name
}

// commandFlag names the flag whose command the batch will run, if either.
func commandFlag(verify, try string) (name, cmd string) {
	if try != "" {
		return "--try", try
	}
	return "--verify", verify
}

// jsonRequested reports whether --json is among the arguments, read without
// the flag package: an unknown flag stops the flag package before it reaches
// a --json that comes after it, and that caller asked for JSON too.
func jsonRequested(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		name, val, hasVal := strings.Cut(strings.TrimLeft(a, "-"), "=")
		if !strings.HasPrefix(a, "-") || name != "json" {
			continue
		}
		if !hasVal {
			return true
		}
		b, err := strconv.ParseBool(val)
		return err == nil && b
	}
	return false
}

// heredocHint is the hint for a patch from stdin whose first line is not a
// directive. The usual way to get one is two heredocs on one command line with
// their bodies written in the other order, as in "hunk <<'HUNK' && python3 -
// <<'PY'" with the Python first: the shell feeds each command the body whose
// delimiter comes first, so hunk reads the Python (#63). From -f nothing is
// chained, and a later line is not where a mix-up shows.
func heredocHint(err error, fromStdin bool) string {
	var nd notADirective
	if !fromStdin || !errors.As(err, &nd) || nd.Line != 1 {
		return ""
	}
	return "the patch came from stdin: if two heredocs share its command line, the shell feeds them " +
		"in the order their delimiters appear, so check that the one hunk reads is the patch"
}

// onceFlag is -f: a string flag that refuses to be set twice. As a plain
// flag.String it took the last value silently, so "hunk -f a.hunk -f b.hunk"
// read only b.hunk and exited 0, the silent kind of wrong result this tool
// refuses everywhere else (§4.3). again is what the refusal says after
// "already reading FILE; ", which is the apply's or invert's.
//
// An empty value is noted rather than taken, and refused by emptyValue once
// the flags are read, wherever it stood: `-f "" -f b.hunk` read b.hunk in
// invert until 2026-11-05, and named the file it was already reading as
// nothing in the apply.
type onceFlag struct {
	again string
	set   bool
	empty bool
	path  string
}

func (o *onceFlag) String() string { return o.path }

func (o *onceFlag) Set(v string) error {
	if v == "" {
		o.empty = true
		return nil
	}
	if o.set {
		return fmt.Errorf("already reading %s; %s", o.path, o.again)
	}
	o.set, o.path = true, v
	return nil
}

// givenEmpty reports whether the flag was given "" anywhere among the
// arguments, which String, showing the value kept, cannot say.
func (o *onceFlag) givenEmpty() bool { return o.empty }

// patternFlag is --count (#189): one pattern, refused a second time rather
// than replaced by it, as -f is, and an empty one noted for emptyValue. Two
// patterns are one, joined by |, which counts a line either matches.
type patternFlag struct {
	set     bool
	empty   bool
	pattern string
}

func (p *patternFlag) String() string { return p.pattern }

func (p *patternFlag) Set(v string) error {
	if v == "" {
		p.empty = true
		return nil
	}
	switch {
	case p.set && v == p.pattern:
		return fmt.Errorf("already counting lines that match %q; give --count once", v)
	case p.set:
		return fmt.Errorf("already counting lines that match %q; --count takes one pattern, so to count the lines either matches give %q", p.pattern, p.pattern+"|"+v)
	}
	p.set, p.pattern = true, v
	return nil
}

// givenEmpty reports whether --count was given "" anywhere among the
// arguments, which String, showing the pattern kept, cannot say.
func (p *patternFlag) givenEmpty() bool { return p.empty }

// pathsFlag is a flag given once per path, as --isolated-link is (#140).
type pathsFlag []string

func (p *pathsFlag) String() string { return strings.Join(*p, " ") }

func (p *pathsFlag) Set(v string) error {
	*p = append(*p, v)
	return nil
}

// stdinPatch is the -f that names stdin, as "patch -i -" and "jq -f -" do
// (#142). Until 2026-11-05 it was a file name, so "hunk -f - <<'HUNK'" was
// refused as "open -: no such file or directory". A file named "-" is -f ./-.
const stdinPatch = "-"

// patchFromStdin reports whether the patch comes from stdin: -f left out, or
// -f -. Everything that asks where the patch came from asks this.
func patchFromStdin(file string) bool {
	return file == "" || file == stdinPatch
}

// readPatch reads the patch from -f or from stdin.
//
// -f is relative to the working directory, not to --root: it is the caller's
// file, while --root describes the tree being edited.
func readPatch(file string, stdin io.Reader) ([]byte, error) {
	if !patchFromStdin(file) {
		b, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		return b, nil
	}
	// A terminal on stdin with no -f, or -f -, means somebody typed "hunk"
	// and is now waiting for a program that is waiting for them. Say so
	// instead.
	if stdinIsADevice(stdin) {
		return nil, fmt.Errorf("no patch: give one on stdin or with -f. " +
			"Run \"hunk format\" for the grammar")
	}
	b, err := io.ReadAll(stdin)
	if err != nil {
		return nil, err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return nil, fmt.Errorf("the patch is empty. Run \"hunk format\" for the grammar")
	}
	return b, nil
}

// stdinIsADevice reports whether stdin is a character device: a terminal,
// where reading would wait for somebody who is waiting for hunk, or /dev/null,
// which reaches the same branch and holds nothing either way.
func stdinIsADevice(stdin io.Reader) bool {
	f, ok := stdin.(*os.File)
	if !ok {
		return false
	}
	fi, err := f.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
