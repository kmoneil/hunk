package main

import (
	"fmt"
	"io"
	"slices"
)

// --skip-stale, from issue #229: under --try --each, a patch that would not
// apply is listed and left out, and the rest are tried.
//
// Without it one such patch refuses the run, which is right for a set just
// written: a typo in patch 19 is found before the first command runs. A set
// that is kept, or that a mutation tester wrote before the tests were added,
// is tried again after the code has moved on, and some of its patches are
// stale by then. On one of 48 they were cut out of the file by hand.
//
// Stale is one thing: the tree does not hold what the patch says it does,
// which is exit 2's own refusal. A patch that cannot be read, a path out of
// the root, a file that cannot be read: each is a fault that no change to the
// code explains, and still refuses the run. So does a set all of whose
// patches are stale, at 2, since nothing would be tried.
//
// A run that left one out exits 3 at best, as one with a patch that did not
// build does: that patch was shown nothing, and a script that reads 0 as "every
// break was caught" cannot read this run so.

// splitStale is the patches that would apply and the ones that are stale,
// each in order. ok is false where the run is refused all the same: a failure
// that is not staleness, or none left to try.
func splitStale(patches []*eachPatch) (live, stale []*eachPatch, ok bool) {
	for _, ep := range patches {
		switch {
		case ep.loadErr != nil:
			return nil, nil, false
		case len(ep.failures) > 0:
			stale = append(stale, ep)
		default:
			live = append(live, ep)
		}
	}
	return live, stale, len(live) > 0
}

// writeStale is each stale patch's line and why it does not apply, before the
// first try, so that none is lost among an hour of lines; then a blank line.
// They are what the exit is about, so --quiet prints them too.
func writeStale(cfg eachConfig, width int, w io.Writer) {
	for _, ep := range cfg.stale {
		cfg.heading.write(w)
		fmt.Fprintf(w, "stale %-*s  would not apply, not tried\n", width, ep.label())
		writeFailureBlocks(w, ep.failures)
		fmt.Fprintln(w)
	}
}

// staleClause is the summary's word on them, after what the commands said and
// "" where there are none.
func (o eachOutcome) staleClause() string {
	if o.stale == 0 {
		return ""
	}
	return fmt.Sprintf(", %d stale and not tried", o.stale)
}

// entries is what --json lists: the run's patches, with the stale ones in
// their places, or before every run under --measure, whose entries are runs.
func (cfg eachConfig) entries(patches []*eachPatch) []*eachPatch {
	switch {
	case len(cfg.stale) == 0:
		return patches
	case cfg.measure && !cfg.dryRun:
		return slices.Concat(cfg.stale, patches)
	}
	return cfg.all
}
