package main

// --each: one --try command over several patches, one at a time (§4.3).
//
// A deliberate-break run applies each of a set of small patches alone against
// the test suite, to see that the suite notices each one. Before this mode it
// was a hand-rolled shell loop reading --try's exit, which conflates on
// purpose: a patch that does not parse exits 1 as the ordinary catch does, a
// command that exits 2 reads as "did not match", 124 as a timeout, and an
// exit-4 report's first line says "the command exited 0", which the most
// careful loop in the field scored as a missed mutant before carrying on
// against a broken tree.
//
// So the contract here is the loop done right, once:
//
//   - every patch is read, parsed and validated before the first try, and one
//     that fails refuses the lot, so no patch is ever scored by an exit that
//     was really hunk's;
//   - each patch is applied alone, the command run, and every file put back,
//     exactly as one --try does, with --timeout per command;
//   - one line per patch goes to stderr as it finishes, so a run the harness
//     kills still shows every patch that completed;
//   - the run stops at once where carrying on would lie: a file not put back,
//     a patch refused after the preflight passed, a command that cannot
//     start, a signal;
//   - the exit is the run's, never a command's: 0 when every patch was tried
//     and put back and every command exited nonzero, 3 when a command exited
//     0 or timed out (as a verify whose verdict went against the caller), and
//     the single-run codes where the run stopped.
//
// --build, from issue #86, is the same false catch one level down: a break
// that does not compile makes the test command exit nonzero, and Zig and Go
// exit 1 for a compile error as for a failing test. So a build command runs
// between each patch and its command, and a patch whose build fails is its
// own line and count, its command not run. It runs once on the tree as it is
// first, so that "did not build" means the patch broke the build.
//
// The command runs once on the tree as it is too, from issue #90, and for the
// same reason: a command that fails with no patch applied fails under every
// patch, and every line would read as a catch at exit 0, the strongest result
// this mode has, from a run that tested nothing. A test filter that matches no
// test, an exit taken from the wrong end of a pipe, a cd from the wrong
// directory: each is a careful caller's mistake, and each was in the field.
//
// Both run once more after the last patch, from issue #110: something besides
// the patches can change during a run, a linter upgraded or a service gone,
// and then every later patch is caught by that rather than by its test. A
// run that fails there leaves every catch in doubt, and the exit is 3, as for
// a break that passed.
//
// Every run's build and command get HUNK_PATCH and HUNK_ROUND in their
// environment, from issue #168: the patch as its line names it, or base for a
// run with no patch applied, and its round, which is 1 outside --measure. A
// command that writes its output to a file named by them keeps what caught
// each break, which a suite's last lines often do not say.
//
// A caught patch's output prints only when --verify-lines is given (#89): a
// passing suite's forty lines under every catch would bury the misses, and
// the caller who wants to know what caught each asks for the lines that say.
//
// --measure, from issue #154, is the same loop with the scoring taken out,
// for comparing patches by what the command prints, a benchmark's numbers:
// every run's status and output is a result and none is a catch. The tree as
// it is is an entry of the run, base, rather than a gate before it, and runs
// first in each round; --rounds N repeats base and the patches N times,
// interleaved, which is what evens out a machine's drift between them, and
// HUNK_ROUND counts them. The exit is 0 when every run ran to its end, and 3
// when one timed out or did not build, since a measurement is missing.
//
// --count RE, from issue #189, says how hard each break was caught: the lines
// of the command's whole output that match, a failing test's "--- FAIL" for
// instance, on its line and in --json. Before it every mutation run sent each
// patch's output to a file named by HUNK_PATCH and ended in a loop of grep -c.
// A command that exited nonzero with no line matched was stopped by something
// other than what the pattern names, and the summary counts those; the exit
// is as without it, since a count is a report and not a verdict.
//
// --runs N, from issue #198, runs the command N times wherever it runs once,
// back to back, and a patch is caught only when every run exits nonzero: a
// build that caches a step's result can fail a break once and pass it from
// the cache (runs.go).

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// eachConfig is everything invoke decided before handing over: the flags, the
// opened tree, and where the report goes.
type eachConfig struct {
	names        []string
	command      string
	build        string // --build, empty for none
	first        string // --try-first (#233), empty for none; never without count
	marker       string
	opt          Options
	timeout      time.Duration
	verifyLines  int
	everyTail    bool // --verify-lines given, not defaulted: every command's tail prints (#89)
	verifyFormat bool
	dryRun       bool
	asJSON       bool
	quiet        bool
	allowStrays  bool // --allow-mistyped-delimiter: warn of strays (#92) rather than refuse (#97)
	isolated     bool // --isolated: every patch is tried in a copy of the tree (#130)
	// links is what --isolated-link names, checked, to link beside the copy (#140).
	links []besideLink
	// listed is what git listed under --isolated-tracked (#214), nil without
	// it, and only what the copies hold: that, .git, and every path the
	// patches name.
	listed, only []string
	// letGo lets the tree's lock go, once an --isolated run has its copy.
	letGo func()
	// inCopy is set once the copy is made: the run from there is in it.
	inCopy bool
	// table is a --measure run's closing table (#163), set once every run
	// has run, for the text and for --json; nil for a run that stopped.
	table *measureTable
	// copied is that copy (#132), for --json; the text said so as it was made.
	copied *copyMade
	// measure is --measure (#154): every run is a result and none a catch,
	// and the tree as it is is an entry of each round rather than a gate.
	measure bool
	rounds  int // --rounds, 1 unless given
	// count is --count (#189), nil without it: every run of the command has
	// the lines of its whole output that match it counted.
	count *regexp.Regexp
	// rootArgs is the --root and --allow-outside-root the patch that takes a
	// patch back out of a file left alone is applied with (#197).
	rootArgs []string
	// heading says the directory the lines leave out of every patch's name
	// (#200), once; nil until the patches are read.
	heading *heading
	// runs is --runs (#198), 1 unless given: how many times the command runs
	// with no patch applied, before and after, and under each patch.
	runs int
	// skipStale is --skip-stale (#229): the patches that would not apply are
	// left out, in stale, rather than refusing the run. all is every patch in
	// the order given, for --json; both are nil where none was left out.
	skipStale  bool
	stale, all []*eachPatch
	// jobs is --jobs (#207), 1 unless given: how many copies of the tree an
	// --isolated run tries patches in at once. copies is every copy made,
	// the first of them copied.
	jobs   int
	copies []copyMade
	// noBuild is a run that caught a patch with nothing to say the patch
	// compiled (t163), set once the patches have run: a warning says that a
	// patch that does not compile reads as caught.
	noBuild bool
}

// eachBase is the name of a run with no patch applied: in HUNK_PATCH under
// every --each run (#168), and under --measure on its line and in --json too
// (#154). A patch file of that name is refused, so the name is never two
// runs'.
const eachBase = "base"

// eachPatch is one patch of the run: the file as the caller spelled it, its
// parsed form, and what happened to it.
type eachPatch struct {
	name string
	// cut is how much of name the text leaves out: the directory every
	// patch shares, which the run says once (#200). 0 where it shows names
	// whole.
	cut int
	p   *Patch
	// loadErr is a read or parse failure, found before anything is validated.
	loadErr error
	// failures is the preflight's refusal, or a mid-run one, either of which
	// stops everything.
	failures []Failure
	// res is the preflight's diffstat, which is the whole result of --dry-run.
	res *Result
	// v is the try's outcome, nil until this patch's turn came, and nil when
	// its build failed, since then the command never ran.
	v *Verify
	// build is the --build command's run for this patch, nil without --build
	// or before the patch's turn. When it failed, its rollback is the one that
	// put the files back.
	build *Verify
	// Under --measure each entry is one run (#154): base says it has no
	// patch, round is its round from 1, and rounds how many the run has. All
	// three are zero outside --measure.
	base          bool
	round, rounds int
	// side is the entry's place in its round under --measure, base's 0, and
	// figures the numbers its command printed: its column of the table and
	// what goes in it (#163).
	side    int
	figures []figure
	// runs is every run of the command, in order, the last of them v: one,
	// or under --runs as many as ran (#198). Empty where none ran.
	runs []*Verify
	// first is every run of --try-first's command (#233), in order. byFirst is
	// a turn that ended there, caught, interrupted or unable to start: runs and
	// v are then the first command's, and --try's never ran.
	first   []*Verify
	byFirst bool
}

// env is what an --each run's build and command get in their environment: the
// entry's name and its round, so one command can name a file for each run's
// output (#154). Outside --measure, since #168, there is one round, and its
// number is 1.
func (ep *eachPatch) env() []string {
	return []string{"HUNK_PATCH=" + ep.name, "HUNK_ROUND=" + strconv.Itoa(max(ep.round, 1))}
}

// baseEnv is env for a run on the tree as it is outside --measure, the one
// before the first patch and the one after the last: base, round 1.
var baseEnv = (&eachPatch{name: eachBase}).env()

// inRound is name with the entry's round after it, under --measure with more
// than one round, for the sentences that name an entry: "a.hunk in round 2".
func (ep *eachPatch) inRound(name string) string {
	if ep.rounds > 1 {
		return fmt.Sprintf("%s in round %d", name, ep.round)
	}
	return name
}

// shown is the entry's name as the text prints it, with its round where it
// has one that says something.
func (ep *eachPatch) shown() string {
	return ep.inRound(ep.label())
}

// measureRuns is a --measure run's entries in the order they run (#154): in
// each round the tree as it is, then every patch, so that base and the
// patches are interleaved and drift falls on each alike. A patch's first
// round carries its preflight's result, whose warnings --json gives once.
func measureRuns(patches []*eachPatch, rounds int) []*eachPatch {
	runs := make([]*eachPatch, 0, rounds*(len(patches)+1))
	for r := 1; r <= rounds; r++ {
		runs = append(runs, &eachPatch{name: eachBase, base: true, round: r, rounds: rounds})
		for i, ep := range patches {
			run := &eachPatch{name: ep.name, cut: ep.cut, p: ep.p, round: r, rounds: rounds, side: i + 1}
			if r == 1 {
				run.res = ep.res
			}
			runs = append(runs, run)
		}
	}
	return runs
}

// outcome is the run that put this patch's files back: the command's, or the
// build's when the command never ran. Nil for a patch the run did not reach.
func (ep *eachPatch) outcome() *Verify {
	if ep.v != nil {
		return ep.v
	}
	return ep.build
}

// runEach is the mode: preflight, then the loop, then one summary. It returns
// the exit code and, through interrupted, the signal main should die of.
//
// A file may hold several patches, a "@@ patch NAME" heading each (#100).
// Each is its own patch of the run, named file:NAME, and a fault in the
// headings refuses the lot as a patch that does not parse does, named by the
// combined file's own line. An argument file:NAME is that one of them (#231),
// and the others are not parsed.
//
// A patch with lines that look like a mistyped delimiter is refused with the
// patches that do not parse (#97), so nothing is tried. Under
// --allow-mistyped-delimiter they are warned of (#92) after all of it,
// whatever the run's end, each under its patch's name, and always as lines to
// come out of the patch, since --each puts every file back.
//
// A run that caught a patch with nothing to say it compiled warns of that
// (t163) before any patch's warning, wherever its summary printed.
func runEach(cfg eachConfig, tree *Tree, stdout, stderr io.Writer, interrupted *os.Signal) int {
	patches, files := readEach(cfg)
	// The directory every patch shares, said once and left out of each
	// name in the lines (#200): the files', since a patch's name may have a
	// separator in it.
	cfg.heading = &heading{dir: sharedDir(files)}
	for _, ep := range patches {
		ep.cut = len(cfg.heading.dir)
	}
	o, e := &tally{w: stdout}, &tally{w: stderr}
	var noBuild bool
	code := eachLoaded(cfg, patches, tree, o, e, interrupted, &noBuild)
	if !cfg.asJSON {
		gap := o.n+e.n > 0
		if noBuild && (code != exitOK || !cfg.quiet) {
			// The run's own warning (t163), before its patches'. It is
			// advice about the run, as the summary is a report of it, so
			// --quiet keeps it out of a clean run as it does the summary:
			// a patch's slip or stray is the patch's fault, and prints
			// under --quiet too.
			if gap {
				fmt.Fprintln(stderr)
			}
			fmt.Fprintf(stderr, "warning: %s\n", noBuildWarning)
			gap = false
		}
		for _, ep := range patches {
			// A patch's slips (#111), from its preflight, and then its
			// strays. Every patch is put back, so the remedy is the patch's.
			if ep.res != nil && writeSlips(stderr, ep.name, ep.res.Slips, false, gap) {
				gap = false
			}
			if ep.p != nil && len(ep.p.Strays) > 0 {
				writeStrays(stderr, ep.name, ep.p.Strays, false, gap)
				gap = false
			}
		}
	}
	return code
}

// eachLoaded is the run once every patch has been read and parsed. noBuild is
// set where the run caught a patch with nothing to say it compiled (t163).
func eachLoaded(cfg eachConfig, patches []*eachPatch, tree *Tree, stdout, stderr io.Writer, interrupted *os.Signal, noBuild *bool) int {
	if bad := countLoadErrs(patches); bad > 0 {
		return eachRefused(cfg, patches, "could not be read", exitUsage, stdout, stderr)
	}

	// The preflight: every patch validated against the tree before the first
	// try, each on a fresh transaction, as its own run would be. A failure
	// here refuses the lot: the typo in patch 19 is found before the first
	// command runs, and a patch that failed the preflight can never be scored
	// by a command's exit.
	code := exitNoMatch
	bad := 0
	for _, ep := range patches {
		res, err := NewTxn(tree, cfg.opt).Preview(ep.p)
		if err == nil {
			ep.res = res
			continue
		}
		bad++
		var ve *ValidationError
		if errors.As(err, &ve) {
			ep.failures = ve.Failures
		} else {
			ep.loadErr = err
			// A path refusal is a validation failure (§6.1); anything else
			// here is I/O, and 5 outranks 2 when both are in the list.
			if ExitCode(err) == exitIO {
				code = exitIO
			}
		}
	}
	if bad > 0 && cfg.skipStale {
		if live, stale, ok := splitStale(patches); ok {
			cfg.all, cfg.stale, patches, bad = patches, stale, live, 0
			if !cfg.asJSON || !cfg.dryRun {
				// A --json run streams its lines to stderr as any does; its
				// dry run prints the object alone.
				writeStale(cfg, eachNameWidth(cfg.all), stderr)
			}
		}
	}
	if bad > 0 {
		// The wording tracks the exit one to one, which is what lets a reader,
		// scripts/corpus among them, read the code off the text: "could not
		// be read" is 1, "would not apply" is 2, "could not be checked" is 5.
		what := "would not apply"
		if code == exitIO {
			what = "could not be checked"
		}
		return eachRefused(cfg, patches, what, code, stdout, stderr)
	}

	if cfg.dryRun {
		return eachDryRun(cfg, patches, stdout)
	}
	return eachRun(cfg, patches, tree, stdout, stderr, interrupted, noBuild)
}

// patchCount is count for a word whose plural is not an s: "1 patch",
// "2 patches".
func patchCount(n int) string {
	if n == 1 {
		return "1 patch"
	}
	return fmt.Sprintf("%d patches", n)
}

func countLoadErrs(patches []*eachPatch) int {
	n := 0
	for _, ep := range patches {
		if ep.loadErr != nil {
			n++
		}
	}
	return n
}

// eachRefused reports a preflight that failed: every failing patch in full,
// under its name, and nothing tried.
func eachRefused(cfg eachConfig, patches []*eachPatch, what string, code int, stdout, stderr io.Writer) int {
	if cfg.asJSON {
		return eachJSON(cfg, patches, eachBaselines{}, code, "", stdout, stderr)
	}
	bad := 0
	for _, ep := range patches {
		if ep.loadErr != nil || len(ep.failures) > 0 {
			bad++
		}
	}
	if len(patches) > bad {
		fmt.Fprintf(stderr, "hunk: %d of %s %s; nothing was tried\n", bad, patchCount(len(patches)), what)
	} else {
		fmt.Fprintf(stderr, "hunk: %s %s; nothing was tried\n", patchCount(bad), what)
	}
	for _, ep := range patches {
		switch {
		case ep.loadErr != nil:
			fmt.Fprintf(stderr, "\n%s: %v\n", showControls(ep.name), ep.loadErr)
		case len(ep.failures) > 0:
			fmt.Fprintf(stderr, "\n%s:", showControls(ep.name))
			writeFailureBlocks(stderr, ep.failures)
		}
	}
	return code
}

// eachDryRun is the preflight alone: one line per patch with its diffstat, as
// --dry-run prints nothing but what would happen.
func eachDryRun(cfg eachConfig, patches []*eachPatch, stdout io.Writer) int {
	code := exitOK
	if len(cfg.stale) > 0 {
		code = exitVerifyFailed
	}
	if cfg.asJSON {
		return eachJSON(cfg, patches, eachBaselines{}, code, "", stdout, io.Discard)
	}
	if cfg.quiet {
		return code
	}
	width := eachNameWidth(patches)
	hunks, added, removed := 0, 0, 0
	cfg.heading.write(stdout)
	for _, ep := range patches {
		fmt.Fprintf(stdout, "%-*s  %s, +%d -%d\n",
			width, ep.label(), count(ep.res.Hunks, "hunk"), ep.res.Added(), ep.res.Removed())
		hunks += ep.res.Hunks
		added += ep.res.Added()
		removed += ep.res.Removed()
	}
	var runs []string
	if cfg.build != "" {
		runs = append(runs, "build")
	}
	if cfg.first != "" {
		runs = append(runs, "first command")
	}
	ran := andList(append(runs, "command"))
	fmt.Fprintf(stdout, "%s would apply, %s, +%d -%d%s (dry run: nothing written, %s not run)\n",
		patchCount(len(patches)), count(hunks, "hunk"), added, removed, eachOutcome{stale: len(cfg.stale)}.staleClause(), ran)
	return code
}

// eachRun is the loop: each patch applied alone, the command run, every file
// put back, a line per patch to stderr as it finishes. Under --jobs (#207)
// several copies of the tree each take the next patch as they come free, and
// what the runs on the tree as it is do, before the first patch and after the
// last, each copy does at the same time (jobs.go).
func eachRun(cfg eachConfig, patches []*eachPatch, tree *Tree, stdout, stderr io.Writer, interrupted *os.Signal, noBuild *bool) int {
	// One channel for the whole run: the handler goes in at the first patch's
	// commit and stays, so a signal between patches is seen too, rather than
	// killing hunk between two consistent states and reading as a crash.
	sigs := make(chan os.Signal, 1)
	defer signal.Stop(sigs)
	if cfg.measure {
		// Every run is an entry of its own from here, the report's and
		// --json's included: the tree as it is first in each round (#154).
		patches = measureRuns(patches, cfg.rounds)
	}
	start := time.Now()

	// early is the signal that ended the run before its first patch, and todo
	// is nil then.
	var early os.Signal
	todo := patches

	// The handler goes in before anything runs: every command runs in its
	// own process group, and would run on after a Ctrl-C that killed hunk.
	notifyInterrupts(sigs)
	workers := []*eachWorker{{tree: tree}}
	if cfg.isolated {
		// Every patch has matched the tree itself, and from here the run is
		// in a copy of it (#130), the runs on the tree as it is included.
		// Nothing but the command writes in the copy, so a file it rewrote
		// is put back regardless, as under --verify-may-format, and the next
		// patch is tried against the copy as it was made. Under --jobs there
		// are as many copies as jobs, and no more than there are patches.
		if cfg.listed != nil {
			var ps []*Patch
			for _, ep := range patches {
				ps = append(ps, ep.p)
			}
			cfg.only = copyListFor(tree, cfg.listed, ps...)
		}
		copies, made, clean, err := copiesFor(cfg, tree, max(1, min(cfg.jobs, len(patches))), sigs, stderr)
		defer clean()
		var ci *copyInterrupted
		switch {
		case errors.As(err, &ci):
			early, todo = ci.sig, nil
		case err != nil:
			return eachBaselineRefused(cfg, patches, eachBaselines{}, nil, err.Error(), ExitCode(err), stdout, stderr)
		default:
			cfg.letGo()
			workers = copies
			cfg.verifyFormat, cfg.inCopy, cfg.copied, cfg.copies = true, true, &made[0], made
			if !cfg.quiet {
				for _, m := range made {
					writeCopied(stderr, m)
				}
			}
		}
	}
	defer fanOut(sigs, workers, cfg.timeout)()

	// Under --measure neither run below is a gate: the tree as it is is the
	// base entry of each round, built first where there is a build, and how
	// it ends is its line (#154).
	var bases eachBaselines
	if early == nil && !cfg.measure {
		inEach(workers, func(w *eachWorker) { w.sig, w.refused = eachBefore(cfg, w) })
		interruptedIn := firstWorker(workers, func(w *eachWorker) bool { return w.sig != nil })
		refusedIn := firstWorker(workers, func(w *eachWorker) bool { return w.refused != nil })
		switch {
		case interruptedIn != nil:
			early, todo, bases = interruptedIn.sig, nil, interruptedIn.bases
		case refusedIn != nil:
			r := refusedIn.refused
			return eachBaselineRefused(cfg, patches, refusedIn.bases, r.failed, cfg.refusedBefore(r, workers), r.code, stdout, stderr)
		default:
			bases = workers[0].bases
		}
	}

	turns := &eachTurns{cfg: cfg, todo: todo, ends: make([]turnEnd, len(todo)), width: eachNameWidth(patches), w: stderr, notify: sigs}
	inEach(workers, turns.work)
	o := turns.outcome()
	if early != nil {
		o.stopAt, o.sig = 0, early
	}
	o.inCopy, o.measure, o.stale = cfg.inCopy, cfg.measure, len(cfg.stale)
	if cfg.inCopy {
		o.copies = len(workers)
	}
	if o.stopAt < 0 && o.caught() > 0 && !cfg.measure {
		// The tree as it is once more, the last patch back (#110). The runs
		// before the first patch say the command could pass then; these say
		// it still can, so that a catch is the patch's and not that of
		// something that changed meanwhile. Only a catch needs it: a break
		// that passed, hung or did not build is already the news. Under
		// --measure nothing is a catch, and base ran in every round.
		inEach(workers, func(w *eachWorker) { w.sig, w.afterErr = eachAfter(cfg, w.tree, w.stop, &w.bases) })
		after := afterOf(workers)
		o.sig, o.afterErr = after.sig, after.afterErr
		bases.firstAfter, bases.firstAfterRuns = after.bases.firstAfter, after.bases.firstAfterRuns
		bases.buildAfter, bases.commandAfter, bases.commandAfterRuns = after.bases.buildAfter, after.bases.commandAfter, after.bases.commandAfterRuns
	}
	if cfg.measure && o.stopAt < 0 {
		cfg.table = measureTableOf(patches, len(patches)/cfg.rounds)
	}
	o.bases = bases
	o.seconds = time.Since(start).Seconds()
	code := eachExit(patches, o)
	cfg.noBuild = cfg.buildUnchecked(o)
	*noBuild = cfg.noBuild
	if o.sig != nil && code != exitRollbackFailed && interrupted != nil {
		*interrupted = o.sig
	}
	if cfg.asJSON {
		return eachJSON(cfg, patches, bases, code, eachStopReason(patches, o), stdout, stderr)
	}
	writeEachEnd(cfg, patches, o, code, stdout, stderr)
	return code
}

// baseRefusal is a run on the tree as it is, before the first patch, that
// refuses the whole run: the run that failed, nil for one that could not
// start, why, and the exit.
type baseRefusal struct {
	failed *Verify
	why    string
	code   int
}

// eachBefore is the runs on w's tree as it is before the first patch, into
// w.bases: the build's, where there is one, since one that fails here fails
// under every patch, and "did not build" would be true of each line and false
// about each patch; then --try-first's, the quick one (#233), and the
// command's, each the less precise refusal
// when the tree does not build, since one that fails here, every patch would
// read as caught. It returns the signal that ended either, or why the run is
// refused.
func eachBefore(cfg eachConfig, w *eachWorker) (os.Signal, *baseRefusal) {
	if cfg.build != "" {
		b, err := runOnTheTree(cfg.build, cfg.verifyLines, cfg, w.tree, w.stop, baseEnv...)
		if err != nil {
			return nil, &baseRefusal{why: fmt.Sprintf("could not run the --build command: %v; nothing was tried", err), code: exitIO}
		}
		w.bases.build = b
		switch {
		case b.Signal != nil:
			return b.Signal, nil
		case !b.OK:
			return nil, &baseRefusal{failed: b, why: baselineFailure("the build", b, "not built"), code: exitUsage}
		}
	}
	if cfg.first != "" {
		fs, sig, refused := checkedBefore(cfg, cfg.first, "--try-first", "the first command", "not caught by it", w)
		if len(fs) > 0 {
			w.bases.first, w.bases.firstRuns = fs[len(fs)-1], fs
		}
		if sig != nil || refused != nil {
			return sig, refused
		}
	}
	cs, sig, refused := checkedBefore(cfg, cfg.command, "--try", "the command", "timed out", w)
	if len(cs) > 0 {
		w.bases.command, w.bases.commandRuns = cs[len(cs)-1], cs
	}
	return sig, refused
}

// checkedBefore is a command's runs on w's tree as it is before the first
// patch: every run, and the signal that ended them or why the run is refused.
// flag and who name the command, and slow is what every patch would read as
// where it times out.
func checkedBefore(cfg eachConfig, command, flag, who, slow string, w *eachWorker) ([]*Verify, os.Signal, *baseRefusal) {
	cs, err := baseRuns(cfg, command, w.tree, w.stop)
	if err != nil {
		return nil, nil, &baseRefusal{why: fmt.Sprintf("could not run the %s command: %v; nothing was tried", flag, err), code: exitIO}
	}
	switch c := cs[len(cs)-1]; {
	case c.Signal != nil:
		return cs, c.Signal, nil
	case c.TimedOut > 0:
		return cs, nil, &baseRefusal{failed: c, why: baselineFailure(who, c, slow), code: exitUsage}
	case !c.OK:
		return cs, nil, &baseRefusal{failed: c, why: baselineFailure(who, c, "caught"), code: exitUsage}
	}
	return cs, nil, nil
}

// tryEntry is one entry's turn in w's tree: the patch applied, then tryOne,
// or under --measure tryBase for the tree as it is, and what the runs printed
// read. line is whether the entry has a line to print: a patch that no longer
// applies has none, and its refusal is err. Any other err is a build or a
// command that could not start.
func tryEntry(cfg eachConfig, ep *eachPatch, w *eachWorker, notify chan<- os.Signal) (line bool, err error) {
	if ep.base {
		err = tryBase(cfg, ep, w.tree, w.sigs, w.stop)
	} else {
		txn := NewTxn(w.tree, cfg.opt)
		txn.beforeCommit = func() { notifyInterrupts(notify) }
		// A file left alone gets the patch that takes this one back out
		// of it (#197), unless it is in the copy, which is removed.
		txn.inverseMarker, txn.inverseArgs, txn.undoLeftAlone = cfg.marker, cfg.rootArgs, !cfg.inCopy
		if _, runErr := txn.Run(ep.p); runErr != nil {
			// The preflight matched every patch, so a refusal here means
			// the tree changed under the run: by the command, or by
			// another writer. Carrying on would score every later patch
			// against a tree nobody validated.
			var ve *ValidationError
			if errors.As(runErr, &ve) {
				ep.failures = ve.Failures
			}
			return false, runErr
		}
		err = tryOne(cfg, ep, txn, w.tree, w.sigs, w.stop)
	}
	for _, v := range []*Verify{ep.v, ep.build} {
		if v != nil {
			v.Isolated = cfg.inCopy
		}
	}
	if ep.byFirst {
		// runFirst read its own, to tell a catch.
		return true, err
	}
	// Each run is read once, the last as ep.v.
	for _, r := range ep.runs[:max(len(ep.runs)-1, 0)] {
		cfg.read(r)
	}
	ep.figures = cfg.read(ep.v)
	return true, err
}

// score counts a patch that was tried and put back into o. A run that timed
// out ended the patch's runs, so it is the last. Of the rest, a patch is
// caught only when no run passed (#198).
func (o *eachOutcome) score(ep *eachPatch) {
	o.tried++
	if ep.byFirst {
		o.first++
	}
	switch passes := ep.passes(); {
	case ep.v == nil:
		o.notBuilt++
	case ep.v.TimedOut > 0:
		o.timeouts++
	case passes == len(ep.runs):
		o.zeros++
	case passes > 0:
		o.partial++
	case ep.unmatched():
		o.unmatched++
	}
}

// tryOne is one patch's turn once its batch is on disk: the build where there
// is one, then --try-first's command where there is one, then the command,
// unless the build failed, the first command caught the patch or a signal came
// first. Whatever ran last put the files back, and ep.outcome() is that run.
// The error is a build or a command that could not start.
func tryOne(cfg eachConfig, ep *eachPatch, txn *Txn, tree *Tree, sigs chan os.Signal, stop Stop) error {
	// interrupted is a signal that came with nothing running: the batch goes
	// back and the command never starts. The sentence is the per-patch
	// line's; the signal is the exit.
	interrupted := func() bool {
		s := pending(sigs)
		if s != nil {
			ep.v, _ = interruptedBeforeTheCommand(txn, "", cfg.command, s, cfg.verifyFormat)
		}
		return s != nil
	}
	if interrupted() {
		// It came while the batch was being written: commit finished, and
		// nothing runs, as one --try has it.
		return nil
	}
	if cfg.build != "" {
		b, err := runBuild(cfg, txn, tree, stop, ep.env()...)
		ep.build = b
		if err != nil || !b.OK {
			return err
		}
		if interrupted() {
			// The build had exited 0.
			return nil
		}
	}
	if cfg.first != "" {
		if done, err := runFirst(cfg, ep, txn, tree, stop); done {
			return err
		}
		if interrupted() {
			return nil
		}
	}
	return runCommand(cfg, ep, txn, tree, stop)
}

// commandLines is how many lines of a run's command output to keep: every
// one under --measure, whose table reads them all (#163), and under --count,
// which counts them all (#189), before read cuts them to the tail; the
// --verify-lines tail otherwise.
func (cfg eachConfig) commandLines() int {
	if cfg.measure || cfg.count != nil {
		return 0
	}
	return cfg.verifyLines
}

// read takes what a run of the command printed, every line of it, before
// cutting it to the --verify-lines tail that its line shows and --json
// carries: under --measure its numbers, which it returns (#163), and under
// --count how many of its lines match, into v.Matched (#189). A run whose
// command never ran is only cut, and so is one a signal ended, since the run
// stops there. A timed-out run's numbers are not read, being of a run that
// did not finish, but its lines are counted: what it printed before the
// timeout is what says whether a test failed before it hung.
func (cfg eachConfig) read(v *Verify) []figure {
	if v == nil {
		return nil
	}
	var figures []figure
	if v.Ran && v.Signal == nil {
		if cfg.measure && v.TimedOut == 0 {
			figures = readFigures(v.Tail)
		}
		if cfg.count != nil {
			n, lines := matchingLines(cfg.count, v.Tail)
			v.Matched, v.MatchedLines = &n, lines
		}
	}
	v.Tail = tailOf(v.Tail, cfg.verifyLines)
	return figures
}

// matchingLines is how many of lines re matches, each without the carriage
// return a CRLF ending leaves on it, since the output is split at newlines
// alone and a pattern ending in $ would otherwise match no line a Windows
// tool printed. Lines, not matches: a line that matches twice is one. And the
// first countLinesLimit of those lines, in order and without that carriage
// return, which say what caught a break: the test written for it, or another
// (#217).
func matchingLines(re *regexp.Regexp, lines []string) (int, []string) {
	n := 0
	var first []string
	for _, l := range lines {
		if l = strings.TrimSuffix(l, "\r"); re.MatchString(l) {
			if n < countLinesLimit {
				first = append(first, l)
			}
			n++
		}
	}
	return n, first
}

// countLinesLimit is how many of the lines --count matched a run keeps and its
// patch's line shows (#217); the rest are counted, as a near miss lists the
// first ten places and counts the rest. A break that fails hundreds of tests
// is told by its count.
const countLinesLimit = 10

// writeMatchedLines is each line --count matched, under the patch's line, and
// how many more there were than it keeps (#217): the run's, or under --runs
// every run's that matched any, each under its number as its output is.
func writeMatchedLines(w io.Writer, runs []*Verify) {
	for _, r := range runs {
		if r.Matched == nil || *r.Matched == 0 {
			continue
		}
		if len(runs) > 1 {
			fmt.Fprintf(w, "  (run %d of %d)\n", r.Run, r.Runs)
		}
		for _, l := range r.MatchedLines {
			fmt.Fprintf(w, "  %s\n", shown([]byte(l), false))
		}
		if more := *r.Matched - len(r.MatchedLines); more > 0 {
			fmt.Fprintf(w, "  (and %d more)\n", more)
		}
	}
}

// tryBase is a --measure run's turn with no patch applied (#154): the build
// where there is one, then the command, on the tree as it is, as tryOne runs
// them on a patch. A build that does not exit 0 leaves the command unrun, and
// a signal between the two leaves it unrun too. Nothing was written, so
// nothing is put back. The error is a build or a command that could not
// start, which stops the run at 5 as it does under a patch.
func tryBase(cfg eachConfig, ep *eachPatch, tree *Tree, sigs chan os.Signal, stop Stop) error {
	if cfg.build != "" {
		b, err := runOnTheTree(cfg.build, cfg.verifyLines, cfg, tree, stop, ep.env()...)
		if err != nil {
			ep.build = &Verify{Command: cfg.build}
			return fmt.Errorf("could not run the --build command: %w; no patch was applied", err)
		}
		ep.build = b
		if !b.OK {
			return nil
		}
		if s := pending(sigs); s != nil {
			ep.v = &Verify{Command: cfg.command, Signal: s}
			return nil
		}
	}
	v, err := runOnTheTree(cfg.command, cfg.commandLines(), cfg, tree, stop, ep.env()...)
	if err != nil {
		ep.v = &Verify{Command: cfg.command}
		return fmt.Errorf("could not run the --try command: %w; no patch was applied", err)
	}
	ep.v, ep.runs = v, []*Verify{v}
	return nil
}

// runOnTheTree runs command once, from the root, under the run's timeout and
// signals: --build, either baseline, or a --measure run's base, with env
// added to the environment and lines of its output kept. A timeout is 124 in
// Status, as --try's is.
func runOnTheTree(command string, lines int, cfg eachConfig, tree *Tree, stop Stop, env ...string) (*Verify, error) {
	b, err := RunVerify(command, tree.Root(), lines, stop, env...)
	if err != nil {
		return nil, err
	}
	if b.TimedOut > 0 {
		b.Status = exitTimedOut
	}
	return b, nil
}

// runBuild is --build with one patch on disk. A build that exits 0 leaves the
// batch for the command; any other end puts it back, since the command will
// not run. One that cannot start puts it back too, and is exit 5 through the
// error, as a command that cannot start is.
func runBuild(cfg eachConfig, txn *Txn, tree *Tree, stop Stop, env ...string) (*Verify, error) {
	b, err := runOnTheTree(cfg.build, cfg.verifyLines, cfg, tree, stop, env...)
	if err != nil {
		b = &Verify{Command: cfg.build, Applied: txn.Applied()}
		return b, cannotStart("the --build command", "put back", err, b, txn, cfg.verifyFormat)
	}
	b.Applied = txn.Applied()
	if !b.OK {
		b.RolledBack, b.NotRestored, b.Gone, b.Left = txn.Rollback(cfg.verifyFormat)
	}
	return b, nil
}

// eachAfter runs the build, where there is one, then --try-first's command,
// where there is one, and then the command on the
// tree as it is once the last patch is back (#110), into bases. The build
// goes first for the reason it does before the first patch, and one more: the
// last patch's build may have left what the command runs, and the command
// would then be testing that break. A signal already waiting ends the first
// run as it starts, so there is no separate check for one. It returns the
// signal that ended either run, and the run that could not start.
func eachAfter(cfg eachConfig, tree *Tree, stop Stop, bases *eachBaselines) (os.Signal, *afterCannotStart) {
	if cfg.build != "" {
		b, err := runOnTheTree(cfg.build, cfg.verifyLines, cfg, tree, stop, baseEnv...)
		if err != nil {
			return nil, &afterCannotStart{who: "the --build command", err: err}
		}
		bases.buildAfter = b
		if !b.OK {
			return b.Signal, nil
		}
	}
	if cfg.first != "" {
		fs, err := baseRuns(cfg, cfg.first, tree, stop)
		if err != nil {
			return nil, &afterCannotStart{who: "the --try-first command", err: err}
		}
		f := fs[len(fs)-1]
		bases.firstAfter, bases.firstAfterRuns = f, fs
		if !f.OK {
			return f.Signal, nil
		}
	}
	cs, err := baseRuns(cfg, cfg.command, tree, stop)
	if err != nil {
		return nil, &afterCannotStart{who: "the --try command", err: err}
	}
	c := cs[len(cs)-1]
	bases.commandAfter, bases.commandAfterRuns = c, cs
	return c.Signal, nil
}

// afterCannotStart is a run on the tree as it is after the last patch that
// could not start: exit 5, as the same failure before the first patch is.
type afterCannotStart struct {
	who string // "the --build command", "the --try-first command" or "the --try command"
	err error
}

func (e *afterCannotStart) Error() string {
	return fmt.Sprintf("could not run %s with no patch applied after the last patch: %v", e.who, e.err)
}

// eachBaselines is the runs on the tree as it is: --build's where there is
// one, then --try-first's where there is one (#233), then the command's,
// before the first patch, and the same after
// the last (#110). Each is nil where it did not run. Under --runs (#198) a
// command's are its last run, the one that decides, and every run is in
// the field named for its runs.
type eachBaselines struct {
	build, first, command            *Verify
	buildAfter, firstAfter           *Verify
	commandAfter                     *Verify
	firstRuns, commandRuns           []*Verify
	firstAfterRuns, commandAfterRuns []*Verify
}

// failedAfter is the run after the last patch that ended by itself or by the
// timeout without passing, and who ran it: the build's, which goes first, the
// first command's, or
// the command's. Nil when all passed or none ran; one a signal ended is
// the signal's to report.
func (b eachBaselines) failedAfter() (*Verify, string) {
	switch {
	case b.buildAfter != nil && !b.buildAfter.OK && b.buildAfter.Signal == nil:
		return b.buildAfter, "the build"
	case b.firstAfter != nil && !b.firstAfter.OK && b.firstAfter.Signal == nil:
		return b.firstAfter, "the first command"
	case b.commandAfter != nil && !b.commandAfter.OK && b.commandAfter.Signal == nil:
		return b.commandAfter, "the command"
	}
	return nil, ""
}

// endedHow is how a run on the tree as it is ended without passing, in the
// words the sentences about it use: "exited 5", "timed out after 1s", and
// under --runs which run it was, "exited 5 on run 2 of 3" (#198).
func endedHow(b *Verify) string {
	if b.TimedOut > 0 {
		return "timed out after " + shortDuration(b.TimedOut) + onRun(b)
	}
	return fmt.Sprintf("exited %d", b.Status) + onRun(b)
}

// baselineFailure is why a run on the tree as it is refused the run: who ran,
// how it ended, and what every patch would have read as.
func baselineFailure(who string, b *Verify, reads string) string {
	return who + " " + endedHow(b) + " with no patch applied, so every patch would read as " + reads + "; nothing was tried"
}

// inACopy is why, the refusal of a run whose build or command failed on the
// tree as it is, with what an --isolated run adds (#140): it ran in a copy,
// whose ".." is not the tree's, so a command that reads a sibling of the tree
// by a relative path fails there under every patch and with none. That was
// the issue: the copy line named the copy, and nothing said why it mattered.
func (cfg eachConfig) inACopy(why string) string {
	if !cfg.inCopy {
		return why
	}
	return why + "; it ran in a copy of the tree, where a relative path out of --root, such as ../lib, finds nothing unless --isolated-link names it"
}

// afterFailure is why the run on the tree as it is after the last patch leaves
// every catch in doubt: who ran, how it ended, and what that means. It opens
// with "after the last patch" so that no reader, scripts/corpus included,
// takes it for the refusal before the first patch, which is exit 1.
func afterFailure(who string, b *Verify) string {
	s := "after the last patch, " + who + " " + endedHow(b) +
		" with no patch applied, and it passed before the first: something besides the patches makes it fail, "
	if who == "the build" {
		return s + "so the command could not run again to confirm the catches"
	}
	return s + "so any catch may be that"
}

// eachBaselineRefused reports a run refused before its first patch by a run
// on the tree as it is: the reason, and the failed run's output where it ran,
// which is what the caller fixes the command or the tree from.
func eachBaselineRefused(cfg eachConfig, patches []*eachPatch, bases eachBaselines, failed *Verify, why string, code int, stdout, stderr io.Writer) int {
	if cfg.asJSON {
		return eachJSON(cfg, patches, bases, code, why, stdout, stderr)
	}
	fmt.Fprintf(stderr, "hunk: %s\n", why)
	if failed != nil {
		writeFailedWithNoPatch(stderr, failed)
	}
	return code
}

// writeFailedWithNoPatch is what a run on the tree as it is that did not pass
// shows under the sentence that says so: the lines --count matched, as a
// patch's line has them (#217), and then its output. The tail alone could be a
// trace, with the failing test's name cut off above it, and an --isolated
// run's copy gone with the rest (#232). A --build is not counted and has none.
func writeFailedWithNoPatch(w io.Writer, failed *Verify) {
	writeMatchedLines(w, []*Verify{failed})
	writeCommandOutput(w, failed)
}

// eachOutcome is how the loop ended, for the exit and the summary.
type eachOutcome struct {
	tried, zeros, timeouts int
	notBuilt               int   // patches whose --build failed, their command not run
	unmatched              int   // caught patches none of whose lines matched --count (#189)
	partial                int   // patches some runs caught and others did not, under --runs (#198)
	first                  int   // patches --try-first's command caught (#233)
	stopAt                 int   // index of the patch the run stopped at, -1 for none
	stopErr                error // a mid-run refusal or I/O failure
	sig                    os.Signal
	seconds                float64
	bases                  eachBaselines     // the runs on the tree as it is, before and after
	afterErr               *afterCannotStart // a run after the last patch that could not start
	inCopy                 bool              // the run was in a copy of the tree, under --isolated (#130)
	copies                 int               // how many copies it was in, under --jobs more than one (#207)
	measure                bool              // --measure: no run is a catch (#154)
	stale                  int               // patches --skip-stale left out (#229)
}

// caught is how many patches the command caught: tried, and neither passed,
// timed out nor failed to build, and under --runs caught by every run. Under
// --measure, how many runs exited nonzero, which is not a catch there.
func (o eachOutcome) caught() int {
	return o.tried - o.zeros - o.timeouts - o.notBuilt - o.partial
}

// eachExit is §4.3's exit: the run's own, never a command's.
func eachExit(patches []*eachPatch, o eachOutcome) int {
	switch {
	case o.stopAt >= 0 && patches[o.stopAt].outcome() != nil && len(patches[o.stopAt].outcome().NotRestored) > 0:
		if o.inCopy {
			// The copy could not be put back, so no later patch could be
			// tried alone in it; but it is removed, and the tree was never
			// written, which is what 4 would deny.
			return exitIO
		}
		return exitRollbackFailed
	case o.sig != nil:
		return signalExit(o.sig)
	case o.stopErr != nil:
		return ExitCode(o.stopErr)
	case o.afterErr != nil:
		// As the same failure before the first patch is: I/O.
		return exitIO
	case o.timeouts > 0 || o.notBuilt > 0 || o.partial > 0 || o.stale > 0 || (o.zeros > 0 && !o.measure):
		// As a verify that went against the caller exits: the tree is back in
		// place, and the verdict is the news (§4.3). A patch that did not
		// build was shown nothing, so it is not a catch either, and nor is
		// one that some of its runs passed (#198), or that was stale and left
		// out (#229). Under --measure a
		// command's status is no verdict, but a run that timed out or did not
		// build is a measurement missing (#154).
		return exitVerifyFailed
	}
	if failed, _ := o.bases.failedAfter(); failed != nil {
		// The tree as it is fails after the last patch (#110), so no catch is
		// shown to be the patch's. Not 1, which says nothing was tried, and
		// not 0, which says every catch stands: the lines are the news, as
		// they are at 3.
		return exitVerifyFailed
	}
	return exitOK
}

// writeEachEnd is the end of the run: the stop's own story, then the summary,
// which is the report.
func writeEachEnd(cfg eachConfig, patches []*eachPatch, o eachOutcome, code int, stdout, stderr io.Writer) {
	// The stop's story first: the refusal in full, or what a failed commit
	// could not put back, each of which the loop could not print.
	if o.stopAt >= 0 {
		ep := patches[o.stopAt]
		// The story names the patch, as the summary does, maybe before any
		// line has.
		cfg.heading.write(stderr)
		switch {
		case len(ep.failures) > 0:
			fmt.Fprintf(stderr, "hunk: %s no longer applies; the preflight matched every patch, so the tree has changed since the run began: by the command, or by another writer\n", ep.shown())
			writeFailureBlocks(stderr, ep.failures)
		case o.stopErr != nil:
			// A per-patch line said what the try did; this is why the run
			// stopped. A failed --try's own not-restored block was the line's.
			fmt.Fprintf(stderr, "hunk: at %s: %v\n", ep.shown(), o.stopErr)
			var ce *CommitError
			if errors.As(o.stopErr, &ce) {
				writeNotRestored(stderr, ce.NotRestored)
			}
		}
		// Under --measure the runs not reached are counted in the summary
		// rather than named here: N rounds of the same names, and --json
		// has each.
		if notTried := eachNotTried(patches); len(notTried) > 0 && !o.measure {
			fmt.Fprintf(stderr, "not tried: %s\n", strings.Join(notTried, ", "))
		}
	}
	// The run on the tree as it is after the last patch, where it did not
	// pass: why, and its output, which is what says what changed (#110).
	if failed, who := o.bases.failedAfter(); failed != nil {
		fmt.Fprintf(stderr, "hunk: %s\n", afterFailure(who, failed))
		writeFailedWithNoPatch(stderr, failed)
	}
	if o.afterErr != nil {
		fmt.Fprintf(stderr, "hunk: %v\n", o.afterErr)
	}

	// The summary: stdout when the run is clean, as any success is, stderr
	// otherwise.
	w := stderr
	if code == exitOK {
		if cfg.quiet {
			return
		}
		w = stdout
	}
	where := "and put back every file"
	switch {
	case o.copies > 1:
		where = fmt.Sprintf("in %d copies of the tree", o.copies)
	case o.inCopy:
		where = "in a copy of the tree"
	}
	switch {
	case o.stopAt >= 0 && o.measure:
		fmt.Fprintf(w, "tried %d of %s; %s", o.tried, count(len(patches), "run"), eachStopClause(patches, o))
		if n := len(eachNotTried(patches)); n > 0 {
			fmt.Fprintf(w, "; %s not tried", count(n, "run"))
		}
		fmt.Fprintln(w, o.staleClause())
	case o.stopAt >= 0:
		fmt.Fprintf(w, "tried %d of %s; %s", o.tried, patchCount(len(patches)), eachStopClause(patches, o))
		if n := len(eachNotTried(patches)); n > 0 {
			fmt.Fprintf(w, "; %s not tried", patchCount(n))
		}
		fmt.Fprintln(w, o.staleClause())
	case o.measure:
		// Every entry ran in every round: the patches are what is left of a
		// round once base is taken out.
		what := "base and " + patchCount(len(patches)/cfg.rounds-1)
		if cfg.rounds > 1 {
			what += fmt.Sprintf(" in %d rounds", cfg.rounds)
		}
		if cfg.table != nil && len(cfg.table.rows) > 0 {
			cfg.heading.write(w)
			cfg.table.write(w)
		}
		fmt.Fprintf(w, "tried %s %s; %s%s (%.1fs)\n", what, where, measureVerdict(o), o.staleClause(), o.seconds)
	default:
		first := -1
		if cfg.first != "" {
			first = o.first
		}
		fmt.Fprintf(w, "tried %s %s; %s%s%s (%.1fs)\n",
			patchCount(o.tried), where, eachVerdict(o.tried, o.zeros, o.timeouts, o.notBuilt, o.unmatched, o.partial, cfg.runs, first), o.staleClause(), eachAfterClause(o), o.seconds)
	}
}

// measureVerdict is a --measure summary's middle (#154): how the runs ended,
// none of it a catch, with what made the exit 3 named.
func measureVerdict(o eachOutcome) string {
	nonzero := o.caught()
	if nonzero == 0 && o.timeouts == 0 && o.notBuilt == 0 {
		return "every command exited 0"
	}
	parts := make([]string, 0, 4)
	if o.zeros > 0 {
		parts = append(parts, fmt.Sprintf("%d exited 0", o.zeros))
	}
	if nonzero > 0 {
		parts = append(parts, fmt.Sprintf("%d exited nonzero", nonzero))
	}
	if o.timeouts > 0 {
		parts = append(parts, fmt.Sprintf("%d timed out", o.timeouts))
	}
	if o.notBuilt > 0 {
		parts = append(parts, fmt.Sprintf("%d did not build", o.notBuilt))
	}
	return strings.Join(parts, ", ")
}

// writeEachLine is one patch's line, to stderr the moment it finished, plus
// the output where it is the thing to read: a command that exited 0 or timed
// out is the one to investigate, a build that failed is the compile error the
// patch's author fixes, and under --quiet those lines are all that print.
// With --verify-lines given, every command's tail prints, since a caught
// patch's is what says what caught it (#89); --quiet still decides which
// lines print at all. Under --measure every command's tail prints, since the
// output is the measurement, and a command that exited 0 is no news (#154).
func writeEachLine(cfg eachConfig, w io.Writer, width int, ep *eachPatch) {
	v, what := ep.v, "command"
	if v == nil {
		v, what = ep.build, "build"
	}
	// who is what as the line names it: --try-first's runs are the patch's
	// where they ended its turn (#233).
	who := what
	if ep.byFirst {
		who = "first command"
	}
	// notBuilt is a build that ended by itself or by --timeout, not by a
	// signal and not for want of a shell.
	notBuilt := what == "build" && v.Ran && v.Signal == nil
	actionable := v.Signal != nil || v.TimedOut > 0 || (ep.passes() > 0 && !cfg.measure) || notBuilt ||
		len(v.NotRestored) > 0 || len(v.Gone) > 0 || len(v.Left) > 0 || !v.Ran
	if cfg.quiet && !actionable {
		return
	}
	cfg.heading.write(w)
	fmt.Fprintf(w, "tried %-*s  ", width, ep.label())
	if ep.rounds > 1 {
		fmt.Fprintf(w, "round %-*d  ", len(strconv.Itoa(ep.rounds)), ep.round)
	}
	// Under --runs, which run ended the patch's runs early, and every run's
	// status where they all ran (#198).
	switch {
	case v.Signal != nil && !v.Ran:
		fmt.Fprintf(w, "interrupted by %s before the command ran%s", signalName(v.Signal), onRun(v))
	case v.Signal != nil:
		fmt.Fprintf(w, "interrupted by %s, the %s was ended%s (%.1fs)", signalName(v.Signal), who, onRun(v), v.Seconds)
	case !v.Ran:
		fmt.Fprintf(w, "the %s could not start%s", who, onRun(v))
	case notBuilt && v.TimedOut > 0:
		fmt.Fprintf(w, "did not build: the build timed out after %s", shortDuration(v.TimedOut))
	case notBuilt:
		fmt.Fprintf(w, "did not build: the build exited %d (%.1fs)", v.Status, v.Seconds)
	case v.TimedOut > 0:
		fmt.Fprintf(w, "the command timed out after %s%s", shortDuration(v.TimedOut), onRun(v))
	case len(ep.runs) > 1:
		fmt.Fprint(w, ranAll(who, ep.runs))
	default:
		fmt.Fprintf(w, "the %s exited %d (%.1fs)", who, v.Status, v.Seconds)
	}
	// Under --count, how many of its lines matched (#189): a build's output
	// is never counted, and a run a signal ended has no count.
	switch {
	case what != "command" || v.Matched == nil:
	case len(ep.runs) > 1:
		fmt.Fprintf(w, ", %s", matchedAll(ep.runs))
	default:
		fmt.Fprintf(w, ", %s matched", count(*v.Matched, "line"))
	}
	if p := ep.passes(); p > 0 && p < len(ep.runs) && v.TimedOut == 0 && v.Signal == nil {
		fmt.Fprintf(w, "; caught by %d of %d runs", len(ep.runs)-p, len(ep.runs))
	}
	if len(v.NotRestored) > 0 {
		fmt.Fprintf(w, "; %s left alone", count(len(v.NotRestored), "file"))
		if v.Isolated {
			fmt.Fprint(w, " in the copy")
		}
	}
	fmt.Fprintln(w)
	if what == "command" {
		runs := ep.runs
		if len(runs) <= 1 {
			runs = []*Verify{v}
		}
		writeMatchedLines(w, runs)
	}
	switch {
	case what == "command" && len(ep.runs) > 1:
		// Every run's output, each under its number, where any of them is
		// the thing to read (#198).
		if v.TimedOut > 0 || ep.passes() > 0 || cfg.everyTail {
			for _, r := range ep.runs {
				if r.Ran {
					writeCommandOutput(w, r)
				}
			}
		}
	case notBuilt || (v.Ran && (v.TimedOut > 0 || v.Status == 0 || ((cfg.everyTail || cfg.measure) && what == "command"))):
		writeCommandOutput(w, v)
	}
	writeAftermath(w, v)
}

// eachStopClause is the summary's reason for stopping, after the full story
// has been told above it.
func eachStopClause(patches []*eachPatch, o eachOutcome) string {
	ep := patches[o.stopAt]
	return stopClause(ep, o, ep.shown())
}

// stopClause is the reason for stopping at ep, named name: as the lines name
// it in the text, and in full in --json (#200).
func stopClause(ep *eachPatch, o eachOutcome, name string) string {
	where := ""
	if o.inCopy {
		where = " in the copy"
	}
	switch sig := o.sig; {
	case ep.outcome() != nil && len(ep.outcome().NotRestored) > 0:
		if n := len(ep.outcome().NotRestored); n > 1 {
			return fmt.Sprintf("stopped at %s: %d files were not restored%s", name, n, where)
		}
		return fmt.Sprintf("stopped at %s: 1 file was not restored%s", name, where)
	case sig != nil && ep.outcome() == nil:
		return "interrupted by " + signalName(sig)
	case sig != nil:
		return fmt.Sprintf("interrupted by %s during %s", signalName(sig), name)
	default:
		return "stopped at " + name
	}
}

// eachStopReason is the one-line form of the stop for --json, where the text
// above would have told the story; for a run that did not stop, of the run on
// the tree as it is after the last patch where that did not pass (#110).
func eachStopReason(patches []*eachPatch, o eachOutcome) string {
	if o.stopAt < 0 {
		return eachAfterReason(o)
	}
	ep := patches[o.stopAt]
	switch {
	case len(ep.failures) > 0:
		return fmt.Sprintf("%s no longer applies; the preflight matched every patch, so the tree has changed since the run began", ep.inRound(ep.name))
	case o.stopErr != nil:
		return fmt.Sprintf("at %s: %v", ep.inRound(ep.name), o.stopErr)
	}
	return stopClause(ep, o, ep.inRound(showControls(ep.name)))
}

// eachAfterClause is the summary's word on the run on the tree as it is after
// the last patch, where it did not pass (#110): "" where it passed or did not
// run. Each begins ", but", which is what scripts/corpus reads 3 or 5 off.
func eachAfterClause(o eachOutcome) string {
	failed, who := o.bases.failedAfter()
	switch {
	case o.sig != nil:
		return ", but the check with no patch applied was interrupted by " + signalName(o.sig)
	case o.afterErr != nil:
		return ", but " + o.afterErr.who + " could not start with no patch applied"
	case failed != nil:
		return ", but " + who + " now fails with no patch applied"
	}
	return ""
}

// noBuildWarning is what a run that caught a patch without --build says
// (t163). A break that does not compile makes the command exit nonzero as a
// failing test does, so it reads as caught: in the field one did among 27
// real catches, told apart only by its time. Time is no test of it, though:
// a build cache makes a compile error as quick as a failing test.
const noBuildWarning = "without --build, a patch that does not compile is counted as caught, since the command exits nonzero for it as for a failing test; --build CMD tells the two apart, and --count RE counts the lines a failing test prints"

// buildUnchecked is whether the run warns that a catch may be a compile
// error (t163): it caught a patch, with no --build to say it compiled and no
// --count, whose summary already counts a catch with no line matched (#189).
// Not under --measure, where nothing is a catch. Any language, not only a
// compiled one's: a syntax error stops a Python suite before its first test.
func (cfg eachConfig) buildUnchecked(o eachOutcome) bool {
	return cfg.build == "" && cfg.count == nil && !cfg.measure && o.caught() > 0
}

// eachAfterReason is the same for --json's error, as a sentence the text
// prints above the summary.
func eachAfterReason(o eachOutcome) string {
	failed, who := o.bases.failedAfter()
	switch {
	case o.sig != nil:
		return "the check with no patch applied after the last patch was interrupted by " + signalName(o.sig)
	case o.afterErr != nil:
		return o.afterErr.Error()
	case failed != nil:
		return afterFailure(who, failed)
	}
	return ""
}

// eachVerdict is the summary's middle: what the commands said, and how many
// patches never reached theirs because the build failed. Under --count, the
// caught patches none of whose lines matched follow the count they are among
// (#189): a break stopped by something other than what the pattern names.
// Under --runs, every count is of every run, and the patches some runs
// passed are their own (#198). first is how many the --try-first command
// caught (#233), -1 without one; with one there are two commands, and "every
// command exited nonzero" would be false of the patches it let through.
func eachVerdict(tried, zeros, timeouts, notBuilt, unmatched, partial, runs, first int) string {
	without := ""
	if unmatched > 0 {
		without = fmt.Sprintf(", %d with no line matched", unmatched)
	}
	each := ""
	if runs > 1 {
		each = fmt.Sprintf(" in each of %d runs", runs)
	}
	if zeros == 0 && timeouts == 0 && notBuilt == 0 && partial == 0 && first < 0 {
		return "every command exited nonzero" + each + without
	}
	parts := make([]string, 0, 5)
	if n := tried - zeros - timeouts - notBuilt - partial; n > 0 {
		parts = append(parts, fmt.Sprintf("%d exited nonzero%s%s%s", n, each, firstClause(first), without))
	}
	if partial > 0 {
		parts = append(parts, fmt.Sprintf("%d exited nonzero in only some runs", partial))
	}
	if zeros > 0 {
		parts = append(parts, fmt.Sprintf("%d exited 0%s", zeros, each))
	}
	if timeouts > 0 {
		parts = append(parts, fmt.Sprintf("%d timed out", timeouts))
	}
	if notBuilt > 0 {
		parts = append(parts, fmt.Sprintf("%d did not build", notBuilt))
	}
	return strings.Join(parts, ", ")
}

// eachNotTried is every patch the stop left untried, in order, as the lines
// name it.
func eachNotTried(patches []*eachPatch) []string {
	var names []string
	for _, ep := range patches {
		if ep.outcome() == nil && len(ep.failures) == 0 && ep.loadErr == nil {
			names = append(names, ep.label())
		}
	}
	return names
}

// eachNameWidth pads the per-patch lines to the longest name, in runes, as
// the success report pads its paths (§5.1).
func eachNameWidth(patches []*eachPatch) int {
	width := 0
	for _, ep := range patches {
		width = max(width, utf8.RuneCountInString(ep.label()))
	}
	return width
}

// eachJSON is the whole run as one object, alone on stdout: the command and
// one entry per patch, with the preflight's failures carrying each patch's
// name, and the runs on the tree as it is where they ran. The streamed
// per-patch lines were stderr's.
func eachJSON(cfg eachConfig, patches []*eachPatch, bases eachBaselines, code int, stopReason string, stdout, stderr io.Writer) int {
	out := jsonReport{OK: code == exitOK, Exit: code, DryRun: cfg.dryRun, Isolated: cfg.inCopy, Copy: jsonCopyOf(cfg.copied)}
	je := &jsonEach{Command: cfg.command, TryFirst: cfg.first, Build: cfg.build}
	if cfg.count != nil {
		je.Count = cfg.count.String()
	}
	if cfg.measure {
		je.Measure, je.Rounds = true, cfg.rounds
	}
	if cfg.runs > 1 {
		je.Runs = cfg.runs
	}
	if len(cfg.copies) > 1 {
		// As many as the run was in: --jobs, or the patches where they
		// were fewer.
		je.Jobs = len(cfg.copies)
		for i := range cfg.copies {
			out.Copies = append(out.Copies, jsonCopyOf(&cfg.copies[i]))
		}
	}
	if cfg.table != nil {
		je.Table = cfg.table.json()
	}
	if bases.build != nil {
		je.Baseline = eachBuildJSON(bases.build)
	}
	if bases.first != nil {
		je.FirstBaseline = eachCommandJSON(bases.first)
		je.FirstBaseline.Runs = cfg.runsJSON(bases.firstRuns)
	}
	if bases.firstAfter != nil {
		je.FirstBaselineAfter = eachCommandJSON(bases.firstAfter)
		je.FirstBaselineAfter.Runs = cfg.runsJSON(bases.firstAfterRuns)
	}
	if bases.command != nil {
		je.TryBaseline = eachCommandJSON(bases.command)
		je.TryBaseline.Runs = cfg.runsJSON(bases.commandRuns)
	}
	if bases.buildAfter != nil {
		je.BaselineAfter = eachBuildJSON(bases.buildAfter)
	}
	if bases.commandAfter != nil {
		je.TryBaselineAfter = eachCommandJSON(bases.commandAfter)
		je.TryBaselineAfter.Runs = cfg.runsJSON(bases.commandAfterRuns)
	}
	if stopReason != "" {
		out.Error = stopReason
	}
	if cfg.noBuild {
		// The run's warning first, as the text has it (t163).
		out.Warnings = append(out.Warnings, jsonWarning{Kind: "no_build", Message: noBuildWarning})
	}
	for _, ep := range cfg.entries(patches) {
		jp := jsonEachPatch{Patch: ep.name, Base: ep.base, Round: ep.round, Stale: slices.Contains(cfg.stale, ep)}
		switch {
		case ep.loadErr != nil:
			jp.Error = ep.loadErr.Error()
		case len(ep.failures) > 0:
			for _, f := range ep.failures {
				jf := jsonFailureOf(f)
				jf.Patch = ep.name
				out.Failures = append(out.Failures, jf)
			}
		case cfg.dryRun && ep.res != nil:
			added, removed := ep.res.Added(), ep.res.Removed()
			jp.Hunks, jp.Added, jp.Removed = ep.res.Hunks, &added, &removed
		case ep.outcome() != nil:
			if ep.build != nil {
				jp.Build = eachBuildJSON(ep.build)
			}
			jp.TryFirst = cfg.firstJSON(ep)
			// What putting the files back did is the last run's, the
			// build's when the command never ran.
			back := ep.outcome()
			jp.RolledBack, jp.Gone = back.RolledBack, back.Gone
			jp.Left = jsonLefts(back.Left)
			jp.NotRestored = jsonRestores(back.NotRestored)
			if ep.v != nil && !ep.byFirst {
				// The run that decides, under --runs the first that passed
				// (#198), and every run in runs.
				v := ep.decider()
				status := v.Status
				jp.Ran, jp.Status, jp.Seconds = v.Ran, &status, v.Seconds
				jp.jsonEnded = endedJSON(v)
				// Every run's output, the caught ones' included: there is
				// nothing to bury in an object, and one --try's carries it
				// (#89).
				if v.Ran {
					jp.Output, jp.Matched, jp.MatchedLines = v.Tail, v.Matched, v.MatchedLines
				}
				jp.Runs = cfg.runsJSON(ep.runs)
			}
		}
		je.Patches = append(je.Patches, jp)
		if ep.round > 1 {
			// A --measure patch's warnings are its first round's (#154).
			continue
		}
		if ep.res != nil {
			out.Warnings = append(out.Warnings, slipWarnings(ep.name, ep.res.Slips, false)...)
		}
		var md *MistypedDelimiters
		switch {
		case ep.p != nil:
			out.Warnings = append(out.Warnings, jsonWarnings(ep.name, ep.p.Strays, false, false)...)
		case errors.As(ep.loadErr, &md):
			out.Warnings = append(out.Warnings, jsonWarnings(ep.name, md.Strays, false, true)...)
		}
	}
	out.Each = je
	if err := encodeReport(stdout, out); err != nil {
		if code == exitRollbackFailed {
			fmt.Fprintf(stderr, "hunk: a file was not restored, and the --json report could not be written: %v\n", err)
		} else {
			fmt.Fprintf(stderr, "hunk: the --json report could not be written: %v\n", err)
		}
		return exitIO
	}
	return code
}

// eachBuildJSON is one --build run for --json: its output where it did not
// exit 0 by itself, which is where the text shows it.
func eachBuildJSON(b *Verify) *jsonEachRun {
	jb := &jsonEachRun{Ran: b.Ran, OK: b.OK, Status: b.Status, Seconds: b.Seconds, jsonEnded: endedJSON(b)}
	if b.Ran && !b.OK && b.Signal == nil {
		jb.Output = b.Tail
	}
	return jb
}

// runsJSON is every run of a check under --runs (#198), as eachCommandJSON
// gives one; nil without --runs, where the one run is the check's own fields.
func (cfg eachConfig) runsJSON(runs []*Verify) []jsonEachRun {
	if cfg.runs <= 1 {
		return nil
	}
	out := make([]jsonEachRun, 0, len(runs))
	for _, r := range runs {
		out = append(out, *eachCommandJSON(r))
	}
	return out
}

// eachCommandJSON is the command's run on the tree as it is for --json: its
// output whatever the end, as every run of the command carries it.
func eachCommandJSON(c *Verify) *jsonEachRun {
	return &jsonEachRun{
		Ran: c.Ran, OK: c.OK, Status: c.Status, Seconds: c.Seconds,
		Matched: c.Matched, MatchedLines: c.MatchedLines, Output: c.Tail, jsonEnded: endedJSON(c),
	}
}
