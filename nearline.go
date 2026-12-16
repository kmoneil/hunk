package main

// The line nearest old, when no line of old is in the file (#219).
//
// "No anchor found" said "the text is not there", which is true and sends the
// reader back to the file to find what differed, a round trip in a batch of
// ten hunks. Most often one character did: "///" written for "//!", a renamed
// identifier, a letter dropped. So where a line of the file is within a few
// edits of a line of old, the report names it, where it differs, and both
// lines. It writes nothing and changes no exit: it says where to look.

import (
	"bytes"
	"unicode"
	"unicode/utf8"
)

// nearMin is how many characters other than spaces a line of old needs to be
// looked for. A short line is near too many lines to say anything: "}" is one
// edit from every "{", and "c" from every line of one character.
const nearMin = 4

// nearPer is how many characters of a line of old allow one edit: a line is
// near when it is within one edit for every nearPer characters of old's line,
// and one at least.
const nearPer = 8

// nearBudget caps the search's work, in pairs of lines looked at, cells of the
// edit distance worked out and bytes of the file's lines read as characters.
// Past it the search gives up and the report says what it said before: a
// diagnostic that takes longer than the edit is a worse failure than none
// (§7.2), and one that names a line not the nearest would be false.
const nearBudget = 1 << 22

// A nearLine is a line of the file near a line of old: both 0-based, and how
// many edits apart they are, whitespace at their ends aside.
type nearLine struct {
	old, file, edits int
}

// nearestLine is the line of the file nearest a line of old, and false where
// none is near enough or the search ran past budget. Nearest is fewest edits,
// then the earliest line of old, then the earliest line of the file, so that
// the answer does not depend on how the search is ordered. Whitespace at the
// ends of each line is left out, since the anchor search has already ignored
// it: two lines that differed only there would have anchored.
//
// A line of the file equal to one of old's is not near it: it differs
// nowhere, so the report could not say where, and where Diagnose looks, the
// anchor search would have found it. So the fewest edits a line can be is one,
// and one ends the search: nothing after it can be nearer.
func nearestLine(oldLines, fileLines [][]byte, budget int) (nearLine, bool) {
	best := nearLine{edits: -1}
	// Each line of the file is counted in characters once, when a line of old
	// is first looked for, and read as characters when a line of old is near
	// its length: a map, since the budget bounds how many are, and a file of
	// millions of lines is read for a few.
	var lengths []int
	chars := make(map[int][]rune)
	var rows [2][]int
	seen := make(map[string]bool)
	for i, l := range oldLines {
		t := bytes.TrimSpace(l)
		if seen[string(t)] || nonSpace(t) < nearMin {
			continue
		}
		seen[string(t)] = true
		if lengths == nil {
			lengths = make([]int, len(fileLines))
			budget -= len(fileLines)
			for j, l := range fileLines {
				lengths[j] = utf8.RuneCount(bytes.TrimSpace(l))
			}
		}
		a := []rune(string(t))
		limit := max(1, len(a)/nearPer)
		if best.edits >= 0 {
			// Only fewer edits beat it: a later line of old loses a tie.
			limit = min(limit, best.edits-1)
		}
		for j := range fileLines {
			if limit < 1 {
				break
			}
			if budget--; budget < 0 {
				return nearLine{}, false
			}
			if d := len(a) - lengths[j]; d > limit || -d > limit {
				continue
			}
			b, read := chars[j]
			if !read {
				budget -= len(fileLines[j])
				b = []rune(string(bytes.TrimSpace(fileLines[j])))
				chars[j] = b
			}
			edits, cells := withinEdits(a, b, limit, &rows)
			if budget -= cells; budget < 0 {
				return nearLine{}, false
			}
			if edits > 0 && edits <= limit {
				best = nearLine{old: i, file: j, edits: edits}
				limit = edits - 1
			}
		}
	}
	return best, best.edits >= 0
}

// nonSpace is how many characters of t are not spaces.
func nonSpace(t []byte) int {
	n := 0
	for _, r := range string(t) {
		if !unicode.IsSpace(r) {
			n++
		}
	}
	return n
}

// withinEdits is the edit distance between a and b, insertions, deletions and
// substitutions of a character, where it is at most limit, and limit+1 where
// it is more; and how many cells of the table it worked out. Only the cells
// within limit of the diagonal can hold limit or less, so only they are
// worked out, and a row whose every cell is past limit ends it (Ukkonen's
// cutoff): two lines far apart cost a few rows, not the whole table. rows is
// the two rows' storage, kept between calls.
func withinEdits(a, b []rune, limit int, rows *[2][]int) (edits, cells int) {
	n, m := len(a), len(b)
	if n-m > limit || m-n > limit {
		return limit + 1, 0
	}
	far := limit + 1
	for k := range rows {
		if cap(rows[k]) < m+1 {
			rows[k] = make([]int, m+1)
		}
		rows[k] = rows[k][:m+1]
	}
	prev, cur := rows[0], rows[1]
	for j := range prev {
		prev[j] = min(j, far)
	}
	for i := 1; i <= n; i++ {
		lo, hi := max(1, i-limit), min(m, i+limit)
		if lo == 1 {
			cur[0] = min(i, far)
		} else {
			cur[lo-1] = far
		}
		least := cur[lo-1]
		for j := lo; j <= hi; j++ {
			v := prev[j-1]
			if a[i-1] != b[j-1] {
				v++
			}
			v = min(v, prev[j]+1, cur[j-1]+1, far)
			cur[j] = v
			least = min(least, v)
		}
		cells += hi - lo + 1
		// The next row reads this one a cell past its band.
		if hi < m {
			cur[hi+1] = far
		}
		if least > limit {
			return far, cells
		}
		prev, cur = cur, prev
	}
	return min(prev[m], far), cells
}

// nearColumn is the column in old's line, counted in bytes from 1 as a closest
// span's is, where it first differs from the file's line once whitespace at
// both ends is left out: the leading whitespace is old's own, so the column is
// a place in the line as the reader typed it. The lines are compared a
// character at a time, as Go reads them, so a character the two begin alike,
// such as é and è, is pointed at whole, and a byte that is no character's is
// one character of its own.
func nearColumn(old, file []byte) int {
	lead := len(old) - len(bytes.TrimLeftFunc(old, unicode.IsSpace))
	a, b := bytes.TrimSpace(old), bytes.TrimSpace(file)
	p := 0
	for p < len(a) {
		_, n := utf8.DecodeRune(a[p:])
		if p+n > len(b) || !bytes.Equal(a[p:p+n], b[p:p+n]) {
			break
		}
		p += n
	}
	return lead + p + 1
}

// setNear records the file's line nearest a line of old on a no-anchor
// diagnosis, borrowing a closest span's fields: Line is the file's line,
// DiffLine old's, Yours and Theirs the two lines, and Column where they first
// differ. It leaves them zero where no line is near.
func (d *Diagnosis) setNear(oldLines, fileLines [][]byte) {
	near, ok := nearestLine(oldLines, fileLines, nearBudget)
	if !ok {
		return
	}
	d.OldLines = len(oldLines)
	d.Line, d.DiffLine = near.file+1, near.old+1
	d.Yours, d.Theirs = oldLines[near.old], fileLines[near.file]
	d.Column = nearColumn(d.Yours, d.Theirs)
}
