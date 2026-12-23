package main

import (
	"fmt"
	"strconv"
	"strings"
)

// --runs N, from issue #198: under --try --each the command runs N times on
// the tree as it is before the first patch, N times back to back with each
// patch applied, and N times after the last, and a patch is caught only when
// every one of its runs exits nonzero.
//
// A build system that caches a step's result can fail a break the first time
// and pass it the next, from the cache. In the field, proving that a lint step
// caught its plants meant each plant had to fail the gate twice in a row, and
// every adopter wrote the same wrapper: two runs and an exit that inverts
// their meaning, exit 1 when both failed, which is easy to get backwards. Here
// a patch that some runs catch and others do not is its own count, "caught by
// 1 of 2 runs", and makes the exit 3, as a break that passed does. The tree as
// it is has to pass every run, before the first patch and after the last, or
// no catch is shown to be the patch's.
//
// The build runs once per patch: it is what lets the command's runs mean
// anything, not what is being tried. A run that times out, is interrupted or
// cannot start ends the patch's runs there and the batch goes back, since the
// rest would wait out the same timeout, and the run stops for the other two
// anyway. Each run gets its number in HUNK_ROUND.

// runCommand is the command's runs with one patch on disk: cfg.runs of them
// back to back, the batch put back after the last or after one that ended
// the runs early. Each is in ep.runs in order, and the last is ep.v, which
// holds what putting the batch back did. The error is a run that could not
// start, after which the batch is back too.
func runCommand(cfg eachConfig, ep *eachPatch, txn *Txn, tree *Tree, stop Stop) error {
	for k := 1; ; k++ {
		v, err := tryRunning(txn, tree, cfg.command, cfg.commandLines(), cfg.verifyFormat, stop, cfg.envOf(ep, k)...)
		cfg.numbered(v, k)
		ep.runs, ep.v = append(ep.runs, v), v
		if err != nil {
			return err
		}
		if k >= cfg.runs || v.TimedOut > 0 || v.Signal != nil {
			v.RolledBack, v.NotRestored, v.Gone, v.Left = txn.Rollback(cfg.verifyFormat)
			return nil
		}
	}
}

// envOf is what run k of a command on ep gets in its environment: HUNK_ROUND
// is the run, or under --measure the round.
func (cfg eachConfig) envOf(ep *eachPatch, k int) []string {
	if cfg.runs > 1 {
		return ep.envRun(k)
	}
	return ep.env()
}

// baseRuns runs command, --try's or --try-first's, on the tree as it is up to cfg.runs times, and
// stops at the first run that does not pass, which fails the check it is part
// of: the one before the first patch, or the one after the last. It returns
// every run, the last the one that decides, each read as cfg.read reads one.
func baseRuns(cfg eachConfig, command string, tree *Tree, stop Stop) ([]*Verify, error) {
	var runs []*Verify
	for k := 1; k <= cfg.runs; k++ {
		c, err := runOnTheTree(command, cfg.commandLines(), cfg, tree, stop, baseEnvRun(k)...)
		if err != nil {
			return runs, err
		}
		cfg.read(c)
		cfg.numbered(c, k)
		runs = append(runs, c)
		if !c.OK {
			break
		}
	}
	return runs, nil
}

// numbered marks v as run k of the cfg.runs a check has, where it has more
// than one: what says "on run 2 of 3" in its sentences and above its output.
func (cfg eachConfig) numbered(v *Verify, k int) {
	if cfg.runs > 1 {
		v.Run, v.Runs = k, cfg.runs
	}
}

// onRun is " on run 2 of 3" for a run that is one of several, and "" for the
// only one.
func onRun(v *Verify) string {
	if v.Runs <= 1 {
		return ""
	}
	return fmt.Sprintf(" on run %d of %d", v.Run, v.Runs)
}

// envRun is env with HUNK_ROUND the run's number.
func (ep *eachPatch) envRun(k int) []string {
	return []string{"HUNK_PATCH=" + ep.name, "HUNK_ROUND=" + strconv.Itoa(k)}
}

// baseEnvRun is baseEnv for run k.
func baseEnvRun(k int) []string {
	return (&eachPatch{name: eachBase}).envRun(k)
}

// passed reports whether the run ran to its end by itself and exited 0.
func passed(v *Verify) bool {
	return v.Ran && v.Signal == nil && v.TimedOut == 0 && v.Status == 0
}

// passes is how many of the patch's runs of the command exited 0: under one
// run, 1 for a break the command missed.
func (ep *eachPatch) passes() int {
	n := 0
	for _, r := range ep.runs {
		if passed(r) {
			n++
		}
	}
	return n
}

// unmatched reports whether a run of the patch exited nonzero with no line
// matching --count (#189): stopped by something other than what the pattern
// names.
func (ep *eachPatch) unmatched() bool {
	for _, r := range ep.runs {
		if !passed(r) && r.Matched != nil && *r.Matched == 0 {
			return true
		}
	}
	return false
}

// decider is the run that says how the patch did, for --json's own fields:
// the first that exited 0, which makes it no catch, or else the last.
func (ep *eachPatch) decider() *Verify {
	for _, r := range ep.runs {
		if passed(r) {
			return r
		}
	}
	return ep.v
}

// ranAll is the patch's line for runs that all ran to their end: whose they
// were, every status, "1 and 0" or "1, 1 and 2", and the time they took
// together.
func ranAll(what string, runs []*Verify) string {
	statuses := make([]string, len(runs))
	seconds := 0.0
	for i, r := range runs {
		statuses[i] = strconv.Itoa(r.Status)
		seconds += r.Seconds
	}
	return fmt.Sprintf("the %s exited %s (%.1fs)", what, andList(statuses), seconds)
}

// matchedAll is --count's clause for several runs: "3 and 0 lines matched",
// each run's count in turn. Every run before the last ran to its end, so
// each has one, and the last has one where the clause is written at all.
func matchedAll(runs []*Verify) string {
	var counts []string
	for _, r := range runs {
		if r.Matched != nil {
			counts = append(counts, strconv.Itoa(*r.Matched))
		}
	}
	return andList(counts) + " lines matched"
}

// andList is "a", "a and b", "a, b and c".
func andList(s []string) string {
	if len(s) < 2 {
		return strings.Join(s, "")
	}
	return strings.Join(s[:len(s)-1], ", ") + " and " + s[len(s)-1]
}
