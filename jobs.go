package main

import (
	"cmp"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sync"
	"time"
)

// --jobs N, from issue #207: under --try --each --isolated, N copies of the
// tree, and each patch tried in whichever is free.
//
// --each tries its patches one after another, and a break set is long where
// the suite is slow: 262 planted bugs under a 35-second test command is two
// and a half hours. In the field the file was dealt into four by hand, four
// copies of the tree made, one run started in each, and the four reports read
// with grep and added up: 42 minutes, of which every step but the runs was
// the same each time.
//
// So the run is one loop that one worker or several share. A worker is a tree
// to try in: the tree itself, the one copy --isolated makes, or under --jobs
// one of N copies, all made at once before anything runs (#213). Each copy
// builds and runs the command with no patch applied before the first patch,
// all at once, as the one copy does: its build is its own, and a command that
// cannot run beside itself, for a port or a file outside the root that every
// copy shares, fails there and refuses the run, where it would otherwise fail
// under a patch and read as a catch. Then each worker takes the next patch in
// the order given, tries it as --each tries one, and takes another.
//
// The report is the one run's. A patch's line is held until every line before
// it has printed, so the lines are in the order of the patch file whatever
// order the runs end in. Where a run would stop, at a file not put back, a
// patch that no longer applies, a command that cannot start or a signal, no
// further patch is started and those under way run to their end: the stop the
// report names is the earliest patch that has one, a signal's before any
// other. After the last patch every copy runs the build and the command with
// no patch applied once more (#110), again at once.
//
// It needs --isolated, since two patches cannot be in one tree at once, and is
// refused with --measure: runs timed beside each other are not the
// measurement. A signal reaches every copy's command: the channel the handler
// fills holds one, so the first is handed to a channel for each worker.

// eachWorker is a tree an --each run tries patches in, and what the runs on it
// as it is came to.
type eachWorker struct {
	tree *Tree
	// sigs is where a signal to hunk reaches this worker, and stop is it and
	// the timeout: fanOut sets both.
	sigs chan os.Signal
	stop Stop
	// bases is the runs on this tree as it is, before the first patch and
	// after the last.
	bases eachBaselines
	// sig is the signal that ended one of them, refused why the ones before
	// the first patch refuse the run, and afterErr one after the last that
	// could not start.
	sig      os.Signal
	refused  *baseRefusal
	afterErr *afterCannotStart
}

// copiesFor makes n copies of the tree, each a worker, and says what each came
// to. They are made at the same time (#213): one after another, the first
// command waited for all n, 29 s of a run on a tree of 60,000 files. At once
// they share copySlots, so the filesystem's limit sets how long they take
// rather than their number. A copy that cannot be made does not end the
// others, which are removed with it; the error is a signal's where one came,
// since hunk dies of that, and else the first copy's. clean closes and
// removes every copy made, and is never nil; on an error it is what is left
// to call.
func copiesFor(cfg eachConfig, tree *Tree, n int, sigs chan os.Signal, stderr io.Writer) (workers []*eachWorker, made []copyMade, clean func(), err error) {
	copies := make([]*Tree, n)
	removes := make([]func() error, n)
	made = make([]copyMade, n)
	errs := make([]error, n)
	stop := func() os.Signal { return pending(sigs) }
	var wg sync.WaitGroup
	for i := range n {
		wg.Go(func() { copies[i], made[i], removes[i], errs[i] = isolate(tree, cfg.links, cfg.only, stop) })
	}
	wg.Wait()
	clean = func() { removeCopies(copies, removes, stderr) }
	if err := copiesError(errs); err != nil {
		return nil, nil, clean, err
	}
	for _, c := range copies {
		workers = append(workers, &eachWorker{tree: c})
	}
	return workers, made, clean, nil
}

// copiesError is how making several copies at once ended, given each one's
// error in the order made: a signal's where one came while any was being
// made, since hunk dies of that; else the first copy's error; and nil when
// every copy was made.
func copiesError(errs []error) error {
	var ci *copyInterrupted
	if i := slices.IndexFunc(errs, func(e error) bool { return errors.As(e, &ci) }); i >= 0 {
		return errs[i]
	}
	return cmp.Or(errs...)
}

// removeCopies closes every copy that was made, then removes them all at the
// same time, and warns of each that could not all be removed, in the order
// they were made. Each is closed first, since Windows will not remove a
// directory an open os.Root holds.
func removeCopies(copies []*Tree, removes []func() error, stderr io.Writer) {
	errs := make([]error, len(copies))
	var wg sync.WaitGroup
	for i, c := range copies {
		if c == nil {
			continue
		}
		_ = c.Close()
		wg.Go(func() { errs[i] = removes[i]() })
	}
	wg.Wait()
	for _, err := range errs {
		warnNotRemoved(err, stderr)
	}
}

// fanOut gives each worker the signals that end its commands, with the
// timeout. One worker reads the channel the handler fills. Several get a
// channel each, and the first signal to hunk is put in every one, since a
// signal read from a channel is read by one reader; a later signal has
// nothing more to end. The function returned ends the handing on.
func fanOut(sigs chan os.Signal, workers []*eachWorker, timeout time.Duration) (end func()) {
	if len(workers) == 1 {
		workers[0].sigs = sigs
		workers[0].stop = Stop{Timeout: timeout, Signals: sigs}
		return func() {}
	}
	for _, w := range workers {
		w.sigs = make(chan os.Signal, 1)
		w.stop = Stop{Timeout: timeout, Signals: w.sigs}
	}
	done := make(chan struct{})
	go func() {
		select {
		case s := <-sigs:
			for _, w := range workers {
				w.sigs <- s
			}
		case <-done:
		}
	}()
	return func() { close(done) }
}

// inEach does one thing in every worker and returns when all have: one worker
// where it stands, several at once.
func inEach(workers []*eachWorker, do func(*eachWorker)) {
	if len(workers) == 1 {
		do(workers[0])
		return
	}
	var wg sync.WaitGroup
	for _, w := range workers {
		wg.Go(func() { do(w) })
	}
	wg.Wait()
}

// firstWorker is the first worker is holds of, nil for none.
func firstWorker(workers []*eachWorker, is func(*eachWorker) bool) *eachWorker {
	for _, w := range workers {
		if is(w) {
			return w
		}
	}
	return nil
}

// afterOf is the worker whose runs after the last patch are the run's: the
// first a signal ended, or else the first whose run could not start, or else
// the first whose run did not pass, and the first worker where every one
// passed.
func afterOf(workers []*eachWorker) *eachWorker {
	for _, is := range []func(*eachWorker) bool{
		func(w *eachWorker) bool { return w.sig != nil },
		func(w *eachWorker) bool { return w.afterErr != nil },
		func(w *eachWorker) bool { failed, _ := w.bases.failedAfter(); return failed != nil },
	} {
		if w := firstWorker(workers, is); w != nil {
			return w
		}
	}
	return workers[0]
}

// refusedBefore is why a run on the tree as it is, before the first patch,
// refuses the run. One that ran and failed in a copy says so, as inACopy has
// it, unless it passed in another copy at the same time: then the copy is not
// what failed it, and the likely cause is the other runs beside it.
func (cfg eachConfig) refusedBefore(r *baseRefusal, workers []*eachWorker) string {
	if r.failed == nil {
		return r.why
	}
	if firstWorker(workers, func(w *eachWorker) bool { return w.refused == nil && w.sig == nil }) != nil {
		return r.why + fmt.Sprintf("; it passed in another of the %d copies --jobs ran it in at once, so it may not be able to run beside itself: "+
			"look for a port, or a file outside --root, that every copy shares", len(workers))
	}
	return cfg.inACopy(r.why)
}

// eachTurns is the patches of a run handed out to its workers, each one's turn
// as it ends, and the lines printed in order.
type eachTurns struct {
	mu   sync.Mutex
	cfg  eachConfig
	todo []*eachPatch
	// next is the entry the next free worker takes, and so how many have been
	// taken: those taken are todo[:next].
	next int
	ends []turnEnd
	// printed is how many entries' lines are out: an entry's is held until
	// every one before it has ended.
	printed int
	// stopped is set by the first turn that stops the run, after which no
	// entry is taken. between is a signal found waiting between two turns,
	// and at the entry it kept from being taken.
	stopped bool
	between os.Signal
	at      int
	width   int
	w       io.Writer
	// notify is the channel the handler fills, for the handler to go in on
	// at each commit.
	notify chan<- os.Signal
}

// turnEnd is how one entry's turn ended: whether it has, whether it has a
// line, and the error that stops the run there.
type turnEnd struct {
	done, line bool
	err        error
}

// work is one worker's part of the run: an entry, its turn, and the next,
// until none is left to take.
func (t *eachTurns) work(w *eachWorker) {
	for {
		i := t.take(w)
		if i < 0 {
			return
		}
		line, err := tryEntry(t.cfg, t.todo[i], w, t.notify)
		t.ended(i, line, err)
	}
}

// take is the next entry for w, or -1 when there is none, the run has
// stopped, or a signal is waiting: between turns the tree is whole and
// nothing of this worker's is running.
func (t *eachTurns) take(w *eachWorker) int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopped || t.next >= len(t.todo) {
		return -1
	}
	if s := pending(w.sigs); s != nil {
		t.stopped, t.between, t.at = true, s, t.next
		return -1
	}
	t.next++
	return t.next - 1
}

// stops reports whether an entry's turn stops the run, and the signal where
// that is why: a patch that no longer applies or a command that could not
// start, a signal, a file not put back.
func (e turnEnd) stops(ep *eachPatch) (bool, os.Signal) {
	if e.err != nil {
		// The batch is back (or the line says what is not), and a shell that
		// lost sh mid-run will not find it for the next patch either.
		return true, nil
	}
	v := ep.outcome()
	return v.Signal != nil || len(v.NotRestored) > 0, v.Signal
}

// ended records entry i's turn and prints every line that is now next in
// order, the moment it can be: a run the harness kills still shows every
// patch that completed before the first still running.
func (t *eachTurns) ended(i int, line bool, err error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.ends[i] = turnEnd{done: true, line: line, err: err}
	if stop, _ := t.ends[i].stops(t.todo[i]); stop {
		t.stopped = true
	}
	for ; t.printed < len(t.ends) && t.ends[t.printed].done; t.printed++ {
		if t.ends[t.printed].line {
			writeEachLine(t.cfg, t.w, t.width, t.todo[t.printed])
		}
	}
}

// outcome is how the turns ended, once every worker has returned: the counts
// of the patches tried and put back, and the stop, if there is one. Where
// several turns stopped, as a signal stops every one under way, the stop is
// the earliest entry a signal ended, or the entry a waiting signal kept from
// being taken, and with no signal the earliest that stopped.
func (t *eachTurns) outcome() eachOutcome {
	o := eachOutcome{stopAt: -1}
	signalled := false
	for i, ep := range t.todo[:t.next] {
		stop, sig := t.ends[i].stops(ep)
		switch {
		case !stop:
			o.score(ep)
		case sig != nil && !signalled:
			o.stopAt, o.stopErr, o.sig, signalled = i, nil, sig, true
		case o.stopAt < 0:
			o.stopAt, o.stopErr = i, t.ends[i].err
		}
	}
	if t.between != nil && !signalled {
		o.stopAt, o.stopErr, o.sig = t.at, nil, t.between
	}
	return o
}
