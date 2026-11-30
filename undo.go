package main

import (
	"errors"
	"fmt"
)

// undo.go is the patch that takes a batch back out of a file rollback left
// alone (issue #197).
//
// Rollback leaves a file alone when something rewrote it after hunk did
// (§6.3), and the exit is 4. hunk keeps no copy of the file's original bytes,
// and version control cannot help when the file also held work not yet
// committed. In the field a break-check run left a break in a file where a
// comment had been edited 160 lines away, and the break had to be found and
// undone by hand. But hunk knows exactly what it applied, and --inverse-to
// (#155) already builds, from that, a patch that undoes it by quoting the
// text it wrote: one that applies to the file as it is now where the other
// writer left that text alone, and is refused, exit 2 with nothing written,
// where it did not.
//
// So under --verify, --try and --each, outside --isolated's copy, Validate
// records every edit as under --inverse-to, and Rollback writes, for each
// modified file it leaves alone because its bytes changed, the patch that
// takes that file's edits back out, to a new file in the temporary
// directory. The report names it with the command that applies it.
//
// Only where every hunk of it quotes text. A file the batch created is
// undone by taking its text out and deleting it, which deletes whatever
// another writer added to it too (t120); one it deleted, by a create that
// the file now there refuses. A modify can need either: a file emptied is
// undone by a delete and a create, and so is one deleted and made again. None
// is written for those, and the report is as it was.

// errUndoReplay is an undo that, replayed in memory, did not put the file
// back as it was: a bug in hunk, and said so, in place of the patch.
var errUndoReplay = errors.New("because it did not put the file back as it was, which is a bug in hunk")

// writeUndo writes the patch that takes the batch's edits back out of f, a
// modified file rollback leaves alone, and returns what applies it. Nil and
// no error where there is nothing to take out, where the batch did not ask
// for one, and where it would need anything but replacements (above). Its
// error reads on from "could not be written".
func (x *Txn) writeUndo(f *file) (*Inverse, error) {
	if !x.undoLeftAlone || !changedByBatch(f) {
		return nil, nil
	}
	hunks := x.fileUndo(f)
	for _, h := range hunks {
		if h.Op != OpReplace {
			return nil, nil
		}
	}
	src, args, err := x.patchOf(hunks, f)
	switch {
	case errors.Is(err, errNoReplay):
		return nil, errUndoReplay
	case err != nil:
		return nil, fmt.Errorf("because %w", err)
	}
	name, err := keepIn("hunk-undo-*.hunk", src)
	if err != nil {
		return nil, err
	}
	return &Inverse{
		Path: name, Args: append(args, "-f", name),
		Extra: len(args) > len(x.inverseArgs), written: true,
	}, nil
}
