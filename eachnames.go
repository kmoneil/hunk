package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// eachnames.go is how --each names a patch in its text (issue #200).
//
// A break set kept out of the tree, in a directory mktemp made, is named by
// its absolute path, and every line of the run carried it: 70-odd characters
// the same on every line before the part that tells one patch from another.
// In the field four mutation runs in one session were piped through sed to be
// read. So where every patch was named by an absolute path and they share a
// directory below the root, the text leaves that directory out of each name
// and says it once, on a line of its own before the first line that names a
// patch:
//
//	patches in /var/folders/.../tmp.7wpB/
//	tried breaks.hunk:one-break  the command exited 1 (0.0s)
//
// The per-patch lines, the dry run's, the --measure table's heads and the
// clauses that refer back to them, "stopped at" and "not tried", use the
// short name. A refusal or a warning stands alone, so it keeps the name in
// full, and so do --json and HUNK_PATCH, which a script keys on. A name typed
// relative is left as it was typed: it is as short as its caller made it.

// sharedDir is the directory every one of names is in, as the caller wrote
// it, its last separator included, where each is an absolute path and they
// share a directory below the root; "" otherwise.
func sharedDir(names []string) string {
	dir := ""
	for i, n := range names {
		if !filepath.IsAbs(n) {
			return ""
		}
		// An absolute path has a separator, so this is its directory.
		d := n[:strings.LastIndexFunc(n, isSep)+1]
		if i == 0 {
			dir = d
			continue
		}
		dir = dir[:commonDirLen(dir, d)]
	}
	if dir == "" || filepath.Dir(filepath.Clean(dir)) == filepath.Clean(dir) {
		// None, or the root, which shortens nothing worth a line.
		return ""
	}
	return dir
}

// isSep reports whether r is a path separator here.
func isSep(r rune) bool {
	return r < 0x80 && os.IsPathSeparator(uint8(r))
}

// commonDirLen is how long the longest prefix of a and b is that both share
// and that ends just after a separator.
func commonDirLen(a, b string) int {
	end := 0
	for i := 0; i < len(a) && i < len(b) && a[i] == b[i]; i++ {
		if os.IsPathSeparator(a[i]) {
			end = i + 1
		}
	}
	return end
}

// label is the patch's name as the text shows it: without the directory it
// shares with every other patch, which the run says once, and with a control
// character by name.
func (ep *eachPatch) label() string {
	return showControls(ep.name[ep.cut:])
}

// heading is the line that says the directory the patches' names leave out,
// written once, before the first line that names a patch with it left out.
// Nil, or empty, where the names are shown whole.
type heading struct {
	dir  string
	done bool
}

// write writes the line to w if it is still to be written.
func (h *heading) write(w io.Writer) {
	if h == nil || h.dir == "" || h.done {
		return
	}
	h.done = true
	fmt.Fprintf(w, "patches in %s\n", showControls(h.dir))
}
