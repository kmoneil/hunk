package main

import "fmt"

// --try-first CMD, from issue #233: under --try --each, a quick command run on
// each patch before --try's, which then runs only for the patches the quick
// one did not catch.
//
// A break set is often tried against a whole suite one small part of which
// catches most of the breaks. In the field that part took 5 s a patch and the
// suite 50 to 90, for 1,803 patches. By hand it was two runs of hunk with some
// 40 lines of shell between them to tell which patches the second still had to
// try, and those are easy to get wrong the way that reads as a clean result.
//
// The first command can end a patch's turn in one way alone: every one of its
// runs exits nonzero by itself with at least one line matching --count, which
// it is refused without. A compile error and a crash of the tool exit nonzero
// too, and print no such line. Any other end (exit 0, a timeout, no line
// matched) goes on to --try, whose result is the patch's. So a first command
// that is part of what --try runs can save time and cannot change a result.
// That it is part of it is the caller's to know, and --help says so.
//
// It runs on the tree as it is as --try's does, before the first patch and
// after the last, and refuses the run or puts its catches in doubt the same
// way. Not under --measure, which wants every run and scores none.

// runFirst is the first command's runs with one patch on disk, each in
// ep.first and read as it ends, since what --count matched decides. done is
// whether the patch's turn ends here, the batch put back: the patch is caught,
// or a signal came, or the command could not start, which is the error. Where
// it is not done the batch is still on disk, for --try.
func runFirst(cfg eachConfig, ep *eachPatch, txn *Txn, tree *Tree, stop Stop) (done bool, err error) {
	for k := 1; ; k++ {
		v, err := runOnTheTree(cfg.first, cfg.commandLines(), cfg, tree, stop, cfg.envOf(ep, k)...)
		if err != nil {
			v = &Verify{Command: cfg.first, Applied: txn.Applied()}
			err = cannotStart("the --try-first command", "put back", err, v, txn, cfg.verifyFormat)
			cfg.numbered(v, k)
			ep.first = append(ep.first, v)
			ep.endAtFirst()
			return true, err
		}
		v.Applied = txn.Applied()
		cfg.read(v)
		cfg.numbered(v, k)
		ep.first = append(ep.first, v)
		switch {
		case v.Signal == nil && (v.OK || v.TimedOut > 0 || *v.Matched == 0):
			return false, nil
		case v.Signal != nil || k >= cfg.runs:
			v.RolledBack, v.NotRestored, v.Gone, v.Left = txn.Rollback(cfg.verifyFormat)
			ep.endAtFirst()
			return true, nil
		}
	}
}

// endAtFirst makes the first command's runs the patch's, the last of them the
// one that ended its turn: what the patch's line, its score and its aftermath
// read, as they read the runs of --try's where those end it.
func (ep *eachPatch) endAtFirst() {
	ep.runs, ep.v, ep.byFirst = ep.first, ep.first[len(ep.first)-1], true
}

// firstClause is the summary's word on the patches the first command caught,
// after the count they are among. A run with a first command always has it, 0
// included: one that catches nothing is time spent on every patch.
func firstClause(first int) string {
	if first < 0 {
		return ""
	}
	return fmt.Sprintf(", %d of them under the first command", first)
}

// firstJSON is the first command's runs of one patch for --json, as the
// patch's own fields have --try's: the last, which decided, whether it ended
// the patch's turn as a catch, and under --runs every one.
func (cfg eachConfig) firstJSON(ep *eachPatch) *jsonEachRun {
	if len(ep.first) == 0 {
		return nil
	}
	v := ep.first[len(ep.first)-1]
	j := eachCommandJSON(v)
	j.Caught = ep.byFirst && v.Ran && v.Signal == nil
	j.Runs = cfg.runsJSON(ep.first)
	return j
}
