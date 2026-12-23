package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// The warnings that follow a report, one per line, without their prefix.
func slipWarningsIn(stderr string) []string {
	var out []string
	for line := range strings.SplitSeq(stderr, "\n") {
		if w, ok := strings.CutPrefix(line, "warning: "); ok {
			out = append(out, w)
		}
	}
	return out
}

// TestASlipIsWarnedOf (#111): a replacement whose ends disagree about a
// newline is warned of after the report, exit unchanged, by what it left:
// an empty line, a joined line, a file with no final newline; and its starts
// (#192), the line above joined on or an empty line before. Every row is
// applied, so each remedy is the file's. The rows with no warning are the
// shapes that mean what they say, and the ones whose effect the batch's end
// undoes.
func TestASlipIsWarnedOf(t *testing.T) {
	for _, c := range []struct {
		name  string
		files map[string]string
		patch string
		warn  []string
		want  map[string]string // the files afterwards
	}{
		{
			"#111: a blank line under each new text",
			map[string]string{"a.txt": "a\nb\nc\n"},
			"@@ file a.txt\n@@ old\na\n@@ new\nA\n\n@@ old\nb\n@@ new\nB\n\n",
			[]string{
				`hunk 1 (patch line 2) leaves an empty line after "A" in a.txt: its new text ends in a newline and its old text does not; if that was not meant, remove the empty line from a.txt`,
				`hunk 2 (patch line 7) leaves an empty line after "B" in a.txt: its new text ends in a newline and its old text does not; if that was not meant, remove the empty line from a.txt`,
			},
			map[string]string{"a.txt": "A\n\nB\n\nc\n"},
		},
		{
			"a CRLF file, whose newline is two bytes",
			map[string]string{"a.txt": "a\r\nb\r\n"},
			"@@ file a.txt\n@@ old\na\n@@ new\nA\n\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line after "A" in a.txt: its new text ends in a newline and its old text does not; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "A\r\n\r\nb\r\n"},
		},
		{
			"the new text on two lines quotes its last",
			map[string]string{"a.txt": "a\nb\n"},
			"@@ file a.txt\n@@ old\na\n@@ new\nA\nA2\n\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line after "A2" in a.txt: its new text ends in a newline and its old text does not; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "A\nA2\n\nb\n"},
		},
		{
			"a match inside a line quotes the whole line",
			map[string]string{"a.txt": "x = 1\n"},
			"@@ file a.txt\n@@ old\n1\n@@ new\n2\n\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line after "x = 2" in a.txt: its new text ends in a newline and its old text does not; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "x = 2\n\n"},
		},
		{
			"a new text that is one newline leaves it after a blank line",
			map[string]string{"a.txt": "a\nb\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n\n\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line after a blank line in a.txt: its new text ends in a newline and its old text does not; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "a\n\n\n"},
		},
		{
			"the joined line",
			map[string]string{"a.txt": "a\nb\nc\n"},
			"@@ file a.txt\n@@ old\na\n\n@@ new\nA\n",
			[]string{`hunk 1 (patch line 2) joins the next line onto its replacement in a.txt, making "Ab": its old text ends in a newline and its new text does not; if that was not meant, put the line break back in a.txt`},
			map[string]string{"a.txt": "Ab\nc\n"},
		},
		{
			"joined, from inside a line",
			map[string]string{"a.txt": "x = 1\ny\n"},
			"@@ file a.txt\n@@ old\n1\n\n@@ new\n2\n",
			[]string{`hunk 1 (patch line 2) joins the next line onto its replacement in a.txt, making "x = 2y": its old text ends in a newline and its new text does not; if that was not meant, put the line break back in a.txt`},
			map[string]string{"a.txt": "x = 2y\n"},
		},
		{
			"joined, in a CRLF file, quoted without the CR",
			map[string]string{"a.txt": "a\r\nb\r\n"},
			"@@ file a.txt\n@@ old\na\n\n@@ new\nA\n",
			[]string{`hunk 1 (patch line 2) joins the next line onto its replacement in a.txt, making "Ab": its old text ends in a newline and its new text does not; if that was not meant, put the line break back in a.txt`},
			map[string]string{"a.txt": "Ab\r\n"},
		},
		{
			"joined, after a new text on two lines",
			map[string]string{"a.txt": "a\nb\n"},
			"@@ file a.txt\n@@ old\na\n\n@@ new\nA\nZ\n",
			[]string{`hunk 1 (patch line 2) joins the next line onto its replacement in a.txt, making "Zb": its old text ends in a newline and its new text does not; if that was not meant, put the line break back in a.txt`},
			map[string]string{"a.txt": "A\nZb\n"},
		},
		{
			"the final newline taken away",
			map[string]string{"a.txt": "a\nb\n"},
			"@@ file a.txt\n@@ old\nb\n\n@@ new\nB\n",
			[]string{`hunk 1 (patch line 2) leaves a.txt with no final newline: its old text ends in a newline at the end of the file and its new text does not; if that was not meant, end a.txt in a newline again`},
			map[string]string{"a.txt": "a\nB"},
		},
		{
			"@@ old x3, each",
			map[string]string{"a.txt": "x = 1\ny = 1\nz = 1\n"},
			"@@ file a.txt\n@@ old x3\n1\n@@ new\n2\n\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line after each of its 3 replacements in a.txt, the first after "x = 2": its new text ends in a newline and its old text does not; if that was not meant, remove the empty lines from a.txt`},
			map[string]string{"a.txt": "x = 2\n\ny = 2\n\nz = 2\n\n"},
		},
		{
			"@@ old x2, one at the end of a file that had no final newline",
			map[string]string{"a.txt": "a = 1\nb = 1"},
			"@@ file a.txt\n@@ old x2\n1\n@@ new\n2\n\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line after 1 of its 2 replacements in a.txt, the first after "a = 2": its new text ends in a newline and its old text does not; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "a = 2\n\nb = 2\n"},
		},
		{
			"@@ old x3, two joined and the last at the end of the file",
			map[string]string{"a.txt": "a\nb\na\nc\na\n"},
			"@@ file a.txt\n@@ old x3\na\n\n@@ new\nA\n",
			[]string{
				`hunk 1 (patch line 2) joins the next line onto 2 of its 3 replacements in a.txt, the first making "Ab": its old text ends in a newline and its new text does not; if that was not meant, put the line breaks back in a.txt`,
				`hunk 1 (patch line 2) leaves a.txt with no final newline: its old text ends in a newline at the end of the file and its new text does not; if that was not meant, end a.txt in a newline again`,
			},
			map[string]string{"a.txt": "Ab\nAc\nA"},
		},
		{
			// The quote is read off the bytes the hunk left: the first
			// replacement is on the same line, before it.
			"@@ old x2, two on one line",
			map[string]string{"a.txt": "1 1\n"},
			"@@ file a.txt\n@@ old x2\n1\n@@ new\n2\n\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line after 1 of its 2 replacements in a.txt, the first after " 2": its new text ends in a newline and its old text does not; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "2\n 2\n\n"},
		},
		{
			// The third is the one, and the two before it moved it 6 bytes,
			// past the start of its line.
			"@@ old x3, the quote found past the replacements before it",
			map[string]string{"a.txt": "a1 b1 c1\n"},
			"@@ file a.txt\n@@ old x3\n1\n@@ new\n222\n\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line after 1 of its 3 replacements in a.txt, the first after " c222": its new text ends in a newline and its old text does not; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "a222\n b222\n c222\n\n"},
		},
		{
			"two files, in hunk order",
			map[string]string{"a.txt": "a\nb\n", "b.txt": "a\nb\n"},
			"@@ file b.txt\n@@ old\na\n@@ new\nA\n\n@@ file a.txt\n@@ old\na\n\n@@ new\nA\n",
			[]string{
				`hunk 1 (patch line 2) leaves an empty line after "A" in b.txt: its new text ends in a newline and its old text does not; if that was not meant, remove the empty line from b.txt`,
				`hunk 2 (patch line 8) joins the next line onto its replacement in a.txt, making "Ab": its old text ends in a newline and its new text does not; if that was not meant, put the line break back in a.txt`,
			},
			map[string]string{"a.txt": "Ab\n", "b.txt": "A\n\nb\n"},
		},

		// #185: the line after the match is empty, so no text is joined on:
		// its line break ends the replacement's last line, and it is gone.
		{
			"#185: the empty line after the match, taken",
			map[string]string{"a.txt": "a\n\nb\n"},
			"@@ file a.txt\n@@ old\na\n\n@@ new\nA\n",
			[]string{`hunk 1 (patch line 2) takes the empty line after "A" out of a.txt: its old text ends in a newline and its new text does not, and the line after it was empty; if that was not meant, put the empty line back in a.txt`},
			map[string]string{"a.txt": "A\nb\n"},
		},
		{
			"taken, in a CRLF file, quoted without the CR",
			map[string]string{"a.txt": "a\r\n\r\nb\r\n"},
			"@@ file a.txt\n@@ old\na\n\n@@ new\nA\n",
			[]string{`hunk 1 (patch line 2) takes the empty line after "A" out of a.txt: its old text ends in a newline and its new text does not, and the line after it was empty; if that was not meant, put the empty line back in a.txt`},
			map[string]string{"a.txt": "A\r\nb\r\n"},
		},
		{
			"taken, after a new text on two lines, quotes its last",
			map[string]string{"a.txt": "a\n\nb\n"},
			"@@ file a.txt\n@@ old\na\n\n@@ new\nA\nZ\n",
			[]string{`hunk 1 (patch line 2) takes the empty line after "Z" out of a.txt: its old text ends in a newline and its new text does not, and the line after it was empty; if that was not meant, put the empty line back in a.txt`},
			map[string]string{"a.txt": "A\nZ\nb\n"},
		},
		{
			"taken, from inside a line, quotes the whole line",
			map[string]string{"a.txt": "x = 1\n\ny\n"},
			"@@ file a.txt\n@@ old\n1\n\n@@ new\n2\n",
			[]string{`hunk 1 (patch line 2) takes the empty line after "x = 2" out of a.txt: its old text ends in a newline and its new text does not, and the line after it was empty; if that was not meant, put the empty line back in a.txt`},
			map[string]string{"a.txt": "x = 2\ny\n"},
		},
		{
			"taken, the first of two empty lines",
			map[string]string{"a.txt": "a\n\n\nb\n"},
			"@@ file a.txt\n@@ old\na\n\n@@ new\nA\n",
			[]string{`hunk 1 (patch line 2) takes the empty line after "A" out of a.txt: its old text ends in a newline and its new text does not, and the line after it was empty; if that was not meant, put the empty line back in a.txt`},
			map[string]string{"a.txt": "A\n\nb\n"},
		},
		{
			// It begins with its old text, and a line of text is where the
			// empty line was: beginning with the old text is not enough.
			"taken, by a new text that begins with its old text and then a line of text",
			map[string]string{"a.txt": "a\n\nc\n"},
			"@@ file a.txt\n@@ old\na\n\n@@ new\na\nb\n",
			[]string{`hunk 1 (patch line 2) takes the empty line after "b" out of a.txt: its old text ends in a newline and its new text does not, and the line after it was empty; if that was not meant, put the empty line back in a.txt`},
			map[string]string{"a.txt": "a\nb\nc\n"},
		},
		{
			// An empty line stands where the file's did, and it is the new
			// text's own, after a line that changed. Decided 2026-11-21: only
			// a new text that begins with its old text is let through, and
			// this one is told what its ends did.
			"taken, by a new text with a changed line, a blank line and a line more",
			map[string]string{"a.txt": "a\n\nc\n"},
			"@@ file a.txt\n@@ old\na\n\n@@ new\nA\n\nb\n",
			[]string{`hunk 1 (patch line 2) takes the empty line after "b" out of a.txt: its old text ends in a newline and its new text does not, and the line after it was empty; if that was not meant, put the empty line back in a.txt`},
			map[string]string{"a.txt": "A\n\nb\nc\n"},
		},
		{
			// The file's empty line ends in LF and the new text's in the
			// file's CRLF, so the new text does not begin with the old text
			// and that line: the row says +2 -1, a line changed, not +1 -0.
			"taken, where the empty line is in the file's other line ending",
			map[string]string{"a.txt": "h\r\n\nb\r\nc\r\n"},
			"@@ file a.txt\n@@ old\nh\n\n@@ new\nh\n\na\n",
			[]string{`hunk 1 (patch line 2) takes the empty line after "a" out of a.txt: its old text ends in a newline and its new text does not, and the line after it was empty; if that was not meant, put the empty line back in a.txt`},
			map[string]string{"a.txt": "h\r\n\r\na\nb\r\nc\r\n"},
		},
		{
			"@@ old x3: one taken, one joined and the last at the end of the file",
			map[string]string{"a.txt": "a\n\na\nb\na\n"},
			"@@ file a.txt\n@@ old x3\na\n\n@@ new\nA\n",
			[]string{
				`hunk 1 (patch line 2) takes the empty line after 1 of its 3 replacements out of a.txt, the first after "A": its old text ends in a newline and its new text does not, and the line after it was empty; if that was not meant, put the empty line back in a.txt`,
				`hunk 1 (patch line 2) joins the next line onto 1 of its 3 replacements in a.txt, the first making "Ab": its old text ends in a newline and its new text does not; if that was not meant, put the line break back in a.txt`,
				`hunk 1 (patch line 2) leaves a.txt with no final newline: its old text ends in a newline at the end of the file and its new text does not; if that was not meant, end a.txt in a newline again`,
			},
			map[string]string{"a.txt": "A\nAb\nA"},
		},
		{
			"@@ old x2, each taken",
			map[string]string{"a.txt": "a\n\na\n\n"},
			"@@ file a.txt\n@@ old x2\na\n\n@@ new\nA\n",
			[]string{`hunk 1 (patch line 2) takes the empty line after each of its 2 replacements out of a.txt, the first after "A": its old text ends in a newline and its new text does not, and the line after it was empty; if that was not meant, put the empty lines back in a.txt`},
			map[string]string{"a.txt": "A\nA\n"},
		},
		{
			// The line break after the first match is the start of the second,
			// so what follows the first is the second's replacement and not an
			// empty line of the file: a join, as it was before #185. Each also
			// begins with a line break and its new text does not (#192), and
			// the second's starts after the first's replacement, not the empty
			// line its old began with: it is read off the bytes the hunk left.
			// Four line breaks went, one counted at each end of each copy.
			"@@ old x2, the second match starting on the line break after the first, joins",
			map[string]string{"a.txt": "x\na\n\na\nq\n"},
			"@@ file a.txt\n@@ old x2\n\na\n\n@@ new\nZ\n",
			[]string{
				`hunk 1 (patch line 2) joins each of its 2 replacements onto the line above in a.txt, the first making "xZZq": its old text begins with a newline and its new text does not; if that was not meant, put the line breaks back in a.txt`,
				`hunk 1 (patch line 2) joins the next line onto each of its 2 replacements in a.txt, the first making "xZZq": its old text ends in a newline and its new text does not; if that was not meant, put the line breaks back in a.txt`,
			},
			map[string]string{"a.txt": "xZZq\n"},
		},
		{
			// The first adds lines under its empty line and is not counted.
			"@@ old x2, one adding under an empty line and one joined",
			map[string]string{"a.txt": "h\n\nx\nh\ny\n"},
			"@@ file a.txt\n@@ old x2\nh\n\n@@ new\nh\n\na\n",
			[]string{`hunk 1 (patch line 2) joins the next line onto 1 of its 2 replacements in a.txt, the first making "ay": its old text ends in a newline and its new text does not; if that was not meant, put the line break back in a.txt`},
			map[string]string{"a.txt": "h\n\na\nx\nh\n\nay\n"},
		},
		{
			"a next line of spaces has text, and is joined",
			map[string]string{"a.txt": "a\n  \nb\n"},
			"@@ file a.txt\n@@ old\na\n\n@@ new\nA\n",
			[]string{`hunk 1 (patch line 2) joins the next line onto its replacement in a.txt, making "A  ": its old text ends in a newline and its new text does not; if that was not meant, put the line break back in a.txt`},
			map[string]string{"a.txt": "A  \nb\n"},
		},

		// #192: the starts disagree. A blank line at the top of old is the
		// line break before its text, and where the line above has text, a new
		// that does not begin with one is joined onto that line.
		{
			"#192: a list item added before a paragraph with no empty line above it",
			map[string]string{"f.md": "- a\n- b\nEnd.\n"},
			"@@ file f.md\n@@ old\n\nEnd.\n@@ new\n- c\n\nEnd.\n",
			[]string{`hunk 1 (patch line 2) joins its replacement onto the line above in f.md, making "- b- c": its old text begins with a newline and its new text does not; if that was not meant, put the line break back in f.md`},
			map[string]string{"f.md": "- a\n- b- c\n\nEnd.\n"},
		},
		{
			"joined above, in a CRLF file, quoted without the CR",
			map[string]string{"f.md": "- b\r\nEnd.\r\n"},
			"@@ file f.md\n@@ old\n\nEnd.\n@@ new\n- c\n\nEnd.\n",
			[]string{`hunk 1 (patch line 2) joins its replacement onto the line above in f.md, making "- b- c": its old text begins with a newline and its new text does not; if that was not meant, put the line break back in f.md`},
			map[string]string{"f.md": "- b- c\r\n\r\nEnd.\r\n"},
		},
		{
			"joined above, a new text on two lines quotes its first",
			map[string]string{"a.txt": "a\nb\n"},
			"@@ file a.txt\n@@ old\n\nb\n@@ new\nB\nB2\n",
			[]string{`hunk 1 (patch line 2) joins its replacement onto the line above in a.txt, making "aB": its old text begins with a newline and its new text does not; if that was not meant, put the line break back in a.txt`},
			map[string]string{"a.txt": "aB\nB2\n"},
		},
		{
			"joined at both ends, a warning for each",
			map[string]string{"a.txt": "a\nb\nc\n"},
			"@@ file a.txt\n@@ old\n\nb\n\n@@ new\nB\n",
			[]string{
				`hunk 1 (patch line 2) joins its replacement onto the line above in a.txt, making "aBc": its old text begins with a newline and its new text does not; if that was not meant, put the line break back in a.txt`,
				`hunk 1 (patch line 2) joins the next line onto its replacement in a.txt, making "aBc": its old text ends in a newline and its new text does not; if that was not meant, put the line break back in a.txt`,
			},
			map[string]string{"a.txt": "aBc\n"},
		},
		{
			"@@ old x2, each joined above",
			map[string]string{"a.txt": "a\nb\na\nb\n"},
			"@@ file a.txt\n@@ old x2\n\nb\n@@ new\nB\n",
			[]string{`hunk 1 (patch line 2) joins each of its 2 replacements onto the line above in a.txt, the first making "aB": its old text begins with a newline and its new text does not; if that was not meant, put the line breaks back in a.txt`},
			map[string]string{"a.txt": "aB\naB\n"},
		},
		{
			// The first copy's line break is the file's first line, empty,
			// which old's blank line names, and the second's is a's.
			"@@ old x2, one at the start of the file and one joined above",
			map[string]string{"a.txt": "\nb\na\nb\n"},
			"@@ file a.txt\n@@ old x2\n\nb\n@@ new\nB\n",
			[]string{`hunk 1 (patch line 2) joins 1 of its 2 replacements onto the line above in a.txt, the first making "aB": its old text begins with a newline and its new text does not; if that was not meant, put the line break back in a.txt`},
			map[string]string{"a.txt": "B\naB\n"},
		},
		{
			"#192's mirror: a blank line above the new text",
			map[string]string{"a.txt": "a\nb\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n\nB\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line before "B" in a.txt: its new text begins with a newline and its old text does not; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "a\n\nB\n"},
		},
		{
			"an empty line before, at the start of the file",
			map[string]string{"a.txt": "b\nc\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n\nB\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line before "B" in a.txt: its new text begins with a newline and its old text does not; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "\nB\nc\n"},
		},
		{
			"an empty line before, in a CRLF file, quoted without the CR",
			map[string]string{"a.txt": "a\r\nb\r\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n\nB\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line before "B" in a.txt: its new text begins with a newline and its old text does not; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "a\r\n\r\nB\r\n"},
		},
		{
			// The mirror of "a new text that is one newline leaves it after a
			// blank line": the line after the empty line is quoted, and it is
			// one too.
			"an empty line before, from a new text that begins with two blank lines",
			map[string]string{"a.txt": "a\nb\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n\n\nB\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line before a blank line in a.txt: its new text begins with a newline and its old text does not; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "a\n\n\nB\n"},
		},
		{
			"an empty line before and after, a warning for each",
			map[string]string{"a.txt": "a\nb\nc\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n\nB\n\n",
			[]string{
				`hunk 1 (patch line 2) leaves an empty line before "B" in a.txt: its new text begins with a newline and its old text does not; if that was not meant, remove the empty line from a.txt`,
				`hunk 1 (patch line 2) leaves an empty line after "B" in a.txt: its new text ends in a newline and its old text does not; if that was not meant, remove the empty line from a.txt`,
			},
			map[string]string{"a.txt": "a\n\nB\n\nc\n"},
		},
		{
			// The first is inside a line, which its new text breaks.
			"@@ old x3, an empty line before 2 of them",
			map[string]string{"a.txt": "x = 1\n1\n1\n"},
			"@@ file a.txt\n@@ old x3\n1\n@@ new\n\n2\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line before 2 of its 3 replacements in a.txt, the first before "2": its new text begins with a newline and its old text does not; if that was not meant, remove the empty lines from a.txt`},
			map[string]string{"a.txt": "x = \n2\n\n2\n\n2\n"},
		},

		// #150: an empty new whose old is whole lines but for the last break.
		{
			"#150: an empty new under a whole line, without its break",
			map[string]string{"a.txt": "a\nb\nc\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line where "b" was in a.txt: its new text is empty and its old text stops before the line break; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "a\n\nc\n"},
		},
		{
			"two whole lines, the last without its break, quote the last",
			map[string]string{"a.txt": "a\nb\nc\nd\n"},
			"@@ file a.txt\n@@ old\nb\nc\n@@ new\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line where "c" was in a.txt: its new text is empty and its old text stops before the line break; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "a\n\nd\n"},
		},
		{
			"the file's first line",
			map[string]string{"a.txt": "b\nc\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line where "b" was in a.txt: its new text is empty and its old text stops before the line break; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "\nc\n"},
		},
		{
			"the file's only line",
			map[string]string{"a.txt": "b\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line where "b" was in a.txt: its new text is empty and its old text stops before the line break; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "\n"},
		},
		{
			"emptied in a CRLF file, quoted without the CR",
			map[string]string{"a.txt": "a\r\nb\r\nc\r\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line where "b" was in a.txt: its new text is empty and its old text stops before the line break; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "a\r\n\r\nc\r\n"},
		},
		{
			"an old that starts with a blank line quotes the line after it",
			map[string]string{"a.txt": "a\n\nb\nc\n"},
			"@@ file a.txt\n@@ old\n\nb\n@@ new\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line where "b" was in a.txt: its new text is empty and its old text stops before the line break; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "a\n\nc\n"},
		},
		{
			"emptied, @@ old x2, each",
			map[string]string{"a.txt": "x\ny\nx\n"},
			"@@ file a.txt\n@@ old x2\nx\n@@ new\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line where each of its 2 replacements was in a.txt, the first where "x" was: its new text is empty and its old text stops before the line break; if that was not meant, remove the empty lines from a.txt`},
			map[string]string{"a.txt": "\ny\n\n"},
		},
		{
			// Both leave the one empty line, which counts once.
			"emptied, @@ old x2 side by side on one line",
			map[string]string{"a.txt": "xx\ny\n"},
			"@@ file a.txt\n@@ old x2\nx\n@@ new\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line where 1 of its 2 replacements was in a.txt, the first where "xx" was: its new text is empty and its old text stops before the line break; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "\ny\n"},
		},
		{
			"emptied, @@ old x2, a whole line and then text inside one",
			map[string]string{"a.txt": "x\nax\n"},
			"@@ file a.txt\n@@ old x2\nx\n@@ new\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line where 1 of its 2 replacements was in a.txt, the first where "x" was: its new text is empty and its old text stops before the line break; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "\na\n"},
		},
		{
			// The quote is the second's line, found past the first, which
			// took a byte out of the line before it.
			"emptied, @@ old x2, text inside a line and then a whole line",
			map[string]string{"a.txt": "ax\nx\n"},
			"@@ file a.txt\n@@ old x2\nx\n@@ new\n",
			[]string{`hunk 1 (patch line 2) leaves an empty line where 1 of its 2 replacements was in a.txt, the first where "x" was: its new text is empty and its old text stops before the line break; if that was not meant, remove the empty line from a.txt`},
			map[string]string{"a.txt": "a\n\n"},
		},

		// No warning.
		{
			"at the end of a file with no final newline, which gains one",
			map[string]string{"a.txt": "a\nb"},
			"@@ file a.txt\n@@ old\nb\n@@ new\nB\n\n",
			nil,
			map[string]string{"a.txt": "a\nB\n"},
		},
		{
			"inside a line, which the new text breaks",
			map[string]string{"a.txt": "a b\n"},
			"@@ file a.txt\n@@ old\na\n@@ new\nA\n\n",
			nil,
			map[string]string{"a.txt": "A\n b\n"},
		},
		{
			"an empty line added on purpose: both ends have a newline",
			map[string]string{"a.txt": "a\nb\n"},
			"@@ file a.txt\n@@ old\na\n\n@@ new\nA\n\n\n",
			nil,
			map[string]string{"a.txt": "A\n\nb\n"},
		},
		{
			"neither end has one",
			map[string]string{"a.txt": "a\nb\n"},
			"@@ file a.txt\n@@ old\na\n@@ new\nA\n",
			nil,
			map[string]string{"a.txt": "A\nb\n"},
		},
		{
			"lines deleted, with an empty new text",
			map[string]string{"a.txt": "a\nb\n"},
			"@@ file a.txt\n@@ old\na\n\n@@ new\n",
			nil,
			map[string]string{"a.txt": "b\n"},
		},
		{
			// The newline after the first match is the start of the second,
			// which takes it: found by FuzzASlipSaysWhatTheEditDid.
			"@@ old x2, the second match taking the newline after the first",
			map[string]string{"a.txt": "\na\na"},
			"@@ file a.txt\n@@ old x2\n\na\n@@ new\n0\n\n",
			nil,
			map[string]string{"a.txt": "0\n0\n"},
		},
		{
			"a later append gives the final newline back",
			map[string]string{"a.txt": "a\nb\n"},
			"@@ file a.txt\n@@ old\nb\n\n@@ new\nB\n@@ append a.txt\nc\n",
			nil,
			map[string]string{"a.txt": "a\nB\nc\n"},
		},
		{
			"a later replace gives it back",
			map[string]string{"a.txt": "a\nb\n"},
			"@@ file a.txt\n@@ old\nb\n\n@@ new\nB\n@@ old\nB\n@@ new\nB\n\n",
			nil,
			map[string]string{"a.txt": "a\nB\n"},
		},
		{
			"a create the replace takes it from, whose row says it",
			nil,
			"@@ create n.txt\nhi\n\n@@ old\nhi\n\n@@ new\nbye\n",
			nil,
			map[string]string{"n.txt": "bye"},
		},
		{
			"a file the batch then deletes",
			map[string]string{"a.txt": "a\nb\n", "b.txt": "b\n"},
			"@@ file a.txt\n@@ old\na\n@@ new\nA\n\n@@ old\nb\n\n@@ new\nB\n@@ delete a.txt\n",
			nil,
			map[string]string{"b.txt": "b\n"},
		},
		{
			// A deletion, which the emptied line's rule must not take for
			// one: the empty line after it was there before.
			"lines deleted above an empty line, which stays as it was",
			map[string]string{"a.txt": "a\n\nb\n"},
			"@@ file a.txt\n@@ old\na\n\n@@ new\n",
			nil,
			map[string]string{"a.txt": "\nb\n"},
		},
		{
			"text taken out inside a line",
			map[string]string{"a.txt": "abc\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n",
			nil,
			map[string]string{"a.txt": "ac\n"},
		},
		{
			"text taken out at a line's end",
			map[string]string{"a.txt": "ab\nc\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n",
			nil,
			map[string]string{"a.txt": "a\nc\n"},
		},
		{
			"text taken out at a line's start",
			map[string]string{"a.txt": "bc\nd\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n",
			nil,
			map[string]string{"a.txt": "c\nd\n"},
		},
		{
			"an indented line's text, its indent kept, is text inside a line",
			map[string]string{"a.txt": "  b\nc\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n",
			nil,
			map[string]string{"a.txt": "  \nc\n"},
		},
		{
			"the last line, with no final newline after it",
			map[string]string{"a.txt": "a\nb"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n",
			nil,
			map[string]string{"a.txt": "a\n"},
		},
		{
			"an old that starts with a newline takes the break before it",
			map[string]string{"a.txt": "a\nb\nc\n"},
			"@@ file a.txt\n@@ old\n\nb\n@@ new\n",
			nil,
			map[string]string{"a.txt": "a\nc\n"},
		},
		{
			"emptied in a file the batch then deletes",
			map[string]string{"a.txt": "a\nb\n", "b.txt": "b\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n@@ delete a.txt\n",
			nil,
			map[string]string{"b.txt": "b\n"},
		},
		{
			// The issue's patch: the new text begins with the old text and the
			// empty line after it, so it adds a line under the empty line and
			// changes no other.
			"#185: a line added under the empty line the old text is above",
			map[string]string{"notes.md": "# Log\n\n## Unreleased\n\n- second\n- third\n"},
			"@@ file notes.md\n@@ old\n## Unreleased\n\n@@ new\n## Unreleased\n\n- first\n",
			nil,
			map[string]string{"notes.md": "# Log\n\n## Unreleased\n\n- first\n- second\n- third\n"},
		},
		{
			"added under the empty line, in a CRLF file",
			map[string]string{"a.txt": "h\r\n\r\nb\r\n"},
			"@@ file a.txt\n@@ old\nh\n\n@@ new\nh\n\na\n",
			nil,
			map[string]string{"a.txt": "h\r\n\r\na\r\nb\r\n"},
		},
		{
			"added under the empty line, with an empty line more of its own",
			map[string]string{"a.txt": "h\n\nb\n"},
			"@@ file a.txt\n@@ old\nh\n\n@@ new\nh\n\n\na\n",
			nil,
			map[string]string{"a.txt": "h\n\n\na\nb\n"},
		},
		{
			"added under the empty line, from inside a line",
			map[string]string{"a.txt": "x = 1\n\ny\n"},
			"@@ file a.txt\n@@ old\n1\n\n@@ new\n1\n\nz\n",
			nil,
			map[string]string{"a.txt": "x = 1\n\nz\ny\n"},
		},
		{
			"@@ old x2, each adding under its empty line",
			map[string]string{"a.txt": "h\n\nx\nh\n\ny\n"},
			"@@ file a.txt\n@@ old x2\nh\n\n@@ new\nh\n\na\n",
			nil,
			map[string]string{"a.txt": "h\n\na\nx\nh\n\na\ny\n"},
		},
		{
			// #192's patch, where the empty line it names is there: old's
			// blank line is that empty line, and the new text puts the item
			// above it.
			"#192: the list item, where the empty line above the paragraph is there",
			map[string]string{"f.md": "- a\n- b\n\nEnd.\n"},
			"@@ file f.md\n@@ old\n\nEnd.\n@@ new\n- c\n\nEnd.\n",
			nil,
			map[string]string{"f.md": "- a\n- b\n- c\n\nEnd.\n"},
		},
		{
			// Decided 2026-11-22: the empty line taken is old's own first
			// line, which the patch shows going, unlike #185's.
			"an old that begins with the empty line above its text, which the new replaces",
			map[string]string{"a.txt": "a\n\nb\n"},
			"@@ file a.txt\n@@ old\n\nb\n@@ new\nB\n",
			nil,
			map[string]string{"a.txt": "a\nB\n"},
		},
		{
			"an old that begins with the file's first line, empty",
			map[string]string{"a.txt": "\nb\nc\n"},
			"@@ file a.txt\n@@ old\n\nb\n@@ new\nB\n",
			nil,
			map[string]string{"a.txt": "B\nc\n"},
		},
		{
			"an old that begins with an empty line, in a CRLF file",
			map[string]string{"a.txt": "a\r\n\r\nb\r\n"},
			"@@ file a.txt\n@@ old\n\nb\n@@ new\nB\n",
			nil,
			map[string]string{"a.txt": "a\r\nB\r\n"},
		},
		{
			"a new text that begins with a line break inside a line, which it breaks",
			map[string]string{"a.txt": "a b\n"},
			"@@ file a.txt\n@@ old\nb\n@@ new\n\nB\n",
			nil,
			map[string]string{"a.txt": "a \nB\n"},
		},
		{
			"both begin with a line break",
			map[string]string{"a.txt": "a\nb\n"},
			"@@ file a.txt\n@@ old\n\nb\n@@ new\n\nB\n",
			nil,
			map[string]string{"a.txt": "a\nB\n"},
		},
		{
			"joined above in a file the batch then deletes",
			map[string]string{"a.txt": "a\nb\n", "b.txt": "b\n"},
			"@@ file a.txt\n@@ old\n\nb\n@@ new\nB\n@@ delete a.txt\n",
			nil,
			map[string]string{"b.txt": "b\n"},
		},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := cliTree(t, c.files)
			code, out, errOut := runCLI(t, root, nil, c.patch)
			if code != exitOK {
				t.Fatalf("exit %d: %s%s", code, out, errOut)
			}
			got := slipWarningsIn(errOut)
			if strings.Join(got, "\n") != strings.Join(c.warn, "\n") {
				t.Errorf("warnings\n got %q\nwant %q", got, c.warn)
			}
			if strings.Contains(out, "warning") {
				t.Errorf("a warning went to stdout: %s", out)
			}
			for name, want := range c.want {
				if b := readFile(t, root, name); b != want {
					t.Errorf("%s = %q, want %q", name, b, want)
				}
			}
			if c.warn == nil && errOut != "" {
				t.Errorf("stderr %q", errOut)
			}
		})
	}
}

// The patch the outcome tests apply: #111's shape, one hunk.
const slipPatch = "@@ file a.txt\n@@ old\na\n@@ new\nA\n\n"

const (
	slipApplied    = `warning: hunk 1 (patch line 2) leaves an empty line after "A" in a.txt: its new text ends in a newline and its old text does not; if that was not meant, remove the empty line from a.txt` + "\n"
	slipNotApplied = `warning: hunk 1 (patch line 2) leaves an empty line after "A" in a.txt: its new text ends in a newline and its old text does not; if that was not meant, take out the blank line under its new text` + "\n"
)

// TestASlipsRemedyFollowsTheOutcome: the warning is the same whatever the
// command made of the batch, its remedy the file's when the batch is on
// disk and the patch's when it is not, and it follows the report, which is
// otherwise the same, after a blank line. A batch refused at exit 2 matched
// nothing and is not warned of.
func TestASlipsRemedyFollowsTheOutcome(t *testing.T) {
	files := map[string]string{"a.txt": "a\nb\n"}
	for _, c := range []struct {
		name string
		args []string
		exit int
		warn string // "" for none
	}{
		{"applied", nil, exitOK, slipApplied},
		{"a dry run", []string{"--dry-run"}, exitOK, slipNotApplied},
		{"a verify that passes", []string{"--verify", "true"}, exitOK, slipApplied},
		{"a verify that fails", []string{"--verify", "echo nope; false"}, exitVerifyFailed, slipNotApplied},
		{"--keep-on-fail", []string{"--verify", "false", "--keep-on-fail"}, exitVerifyFailed, slipApplied},
		{"--try that passes", []string{"--try", "true"}, exitOK, slipNotApplied},
		{"--try that fails", []string{"--try", "echo caught; exit 7"}, 7, slipNotApplied},
	} {
		t.Run(c.name, func(t *testing.T) {
			// The same empty line, added on purpose with ends that agree.
			_, cleanOut, cleanErr := runCLI(t, cliTree(t, files), c.args, "@@ file a.txt\n@@ old\na\n\n@@ new\nA\n\n\n")
			root := cliTree(t, files)
			code, out, errOut := runCLI(t, root, c.args, slipPatch)
			if code != c.exit {
				t.Fatalf("exit %d, want %d\n%s%s", code, c.exit, out, errOut)
			}
			tenths := func(s string) string { return reTenths.ReplaceAllString(s, "(0.0s)") }
			if tenths(out) != tenths(cleanOut) {
				t.Errorf("stdout is not the clean patch's\n--- got ---\n%s--- clean ---\n%s", out, cleanOut)
			}
			report, warning, found := strings.Cut(errOut, "warning: ")
			if !found {
				t.Fatalf("no warning on stderr:\n%s", errOut)
			}
			gap := "\n"
			if cleanOut+cleanErr == "" {
				gap = ""
			}
			if tenths(report) != tenths(cleanErr)+gap {
				t.Errorf("stderr before the warning is not the clean patch's report and a blank line\n--- got ---\n%q\n--- clean ---\n%q", report, cleanErr)
			}
			if "warning: "+warning != c.warn {
				t.Errorf("warning\n got %q\nwant %q", "warning: "+warning, c.warn)
			}
			if c.args != nil && c.args[0] == "--try" && !strings.HasPrefix(out+errOut, "tried") {
				t.Errorf("a --try report has to start tried (§4.1):\n%s%s", out, errOut)
			}
			onDisk := readFile(t, root, "a.txt") == "A\n\nb\n"
			if onDisk != (c.warn == slipApplied) {
				t.Errorf("the empty line is on disk: %v, the warning says %v", onDisk, !onDisk)
			}
		})
	}

	t.Run("a batch refused at exit 2 is not warned of", func(t *testing.T) {
		code, _, errOut := runCLI(t, cliTree(t, files), nil, slipPatch+"@@ old\nnot there\n@@ new\nx\n")
		if code != exitNoMatch || strings.Contains(errOut, "warning") {
			t.Errorf("exit %d\nstderr %q", code, errOut)
		}
	})

	t.Run("under --quiet it is all that prints, with no blank line before it", func(t *testing.T) {
		code, out, errOut := runCLI(t, cliTree(t, files), []string{"--quiet"}, slipPatch)
		if code != exitOK || out != "" || errOut != slipApplied {
			t.Errorf("exit %d\nstdout %q\nstderr %q", code, out, errOut)
		}
	})

	t.Run("before a stray, both after the report", func(t *testing.T) {
		code, _, errOut := runCLI(t, cliTree(t, files), []string{allowMistypedFlag}, "@@ file a.txt\n@@ old\na\n@@ new\nA\nHUHUNK\n\n")
		if code != exitOK {
			t.Fatalf("exit %d: %s", code, errOut)
		}
		w := slipWarningsIn(errOut)
		if len(w) != 2 || !strings.HasPrefix(w[0], `hunk 1 (patch line 2) leaves an empty line after "HUHUNK" in a.txt`) ||
			!strings.HasPrefix(w[1], `patch line 6 is "HUHUNK"`) {
			t.Errorf("warnings %q", w)
		}
		// The report is on stdout, so the blank line opens stderr.
		if !strings.HasPrefix(errOut, "\nwarning: hunk 1") || strings.Contains(errOut, "\n\nwarning: patch line") {
			t.Errorf("one blank line, before the first warning:\n%s", errOut)
		}
	})

	t.Run("under --marker", func(t *testing.T) {
		code, _, errOut := runCLI(t, cliTree(t, files), []string{"--marker", "%%"}, strings.ReplaceAll(slipPatch, "@@ ", "%% "))
		if code != exitOK || !strings.HasSuffix(errOut, slipApplied) {
			t.Errorf("exit %d\nstderr %q", code, errOut)
		}
	})
}

// slipJSON is the part of --json a slip test reads.
type slipJSON struct {
	OK       bool `json:"ok"`
	Exit     int  `json:"exit"`
	Warnings []struct {
		Kind       string  `json:"kind"`
		Patch      *string `json:"patch"`
		Hunk       int     `json:"hunk"`
		PatchLine  int     `json:"patch_line"`
		Path       string  `json:"path"`
		Text       string  `json:"text"`
		LinesAfter *int    `json:"lines_after"`
		Message    string  `json:"message"`
	} `json:"warnings"`
}

// TestASlipInJSON: --json carries each slip among the warnings, before the
// strays, with its kind, its hunk and patch line, its file, the line it
// left and the text report's sentence, and no lines_after, which is a
// stray's.
func TestASlipInJSON(t *testing.T) {
	files := map[string]string{"a.txt": "a\nb\nc\nd\n"}
	patch := "@@ file a.txt\n@@ old\na\n@@ new\nA\n\n@@ old\nb\n\n@@ new\nB\n@@ old\nd\n\n@@ new\nD\nHUHUNK\n"
	for _, c := range []struct {
		name   string
		args   []string
		onDisk bool
	}{
		{"applied", nil, true},
		{"a dry run", []string{"--dry-run"}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := cliTree(t, files)
			code, out, errOut := runCLI(t, root, append([]string{"--json", allowMistypedFlag}, c.args...), patch)
			if code != exitOK || errOut != "" {
				t.Fatalf("exit %d, stderr %q", code, errOut)
			}
			var r slipJSON
			must(t, json.Unmarshal([]byte(out), &r))
			if !r.OK || len(r.Warnings) != 4 {
				t.Fatalf("ok %v, %d warnings: %s", r.OK, len(r.Warnings), out)
			}
			for i, want := range []struct {
				kind       string
				hunk, line int
				text       string
			}{
				{"empty_line", 1, 2, "A"},
				{"joined_line", 2, 7, "Bc"},
				{"no_final_newline", 3, 12, "HUHUNK"},
				{"mistyped_delimiter", 0, 17, "HUHUNK"},
			} {
				w := r.Warnings[i]
				if w.Kind != want.kind || w.Hunk != want.hunk || w.PatchLine != want.line || w.Path != "a.txt" || w.Text != want.text || w.Patch != nil {
					t.Errorf("warning %d = %+v, want %+v", i+1, w, want)
				}
				if (w.LinesAfter != nil) != (want.kind == "mistyped_delimiter") {
					t.Errorf("warning %d's lines_after = %v", i+1, w.LinesAfter)
				}
			}
			// The messages are the text report's, as the outcome has them.
			_, _, text := runCLI(t, cliTree(t, files), append([]string{allowMistypedFlag}, c.args...), patch)
			if got := slipWarningsIn(text); len(got) != 4 {
				t.Fatalf("text warnings %q", got)
			} else {
				for i, w := range r.Warnings {
					if w.Message != got[i] {
						t.Errorf("warning %d's message\n got %q\nwant %q", i+1, w.Message, got[i])
					}
				}
			}
			fix := "take out the blank line under its new text"
			if c.onDisk {
				fix = "remove the empty line from a.txt"
			}
			if !strings.HasSuffix(r.Warnings[0].Message, fix) {
				t.Errorf("message %q, want it to end %q", r.Warnings[0].Message, fix)
			}
		})
	}

	t.Run("no warnings, no key", func(t *testing.T) {
		_, out, _ := runCLI(t, cliTree(t, files), []string{"--json"}, "@@ file a.txt\n@@ old\na\n@@ new\nA\n")
		if strings.Contains(out, "warnings") {
			t.Errorf("%s", out)
		}
	})
}

// TestASlipUnderEach: --each preflights every patch, and a patch's slips are
// warned of under its name after the run, before its strays, with the
// patch's remedy, since every patch is put back. A break set's hunks are
// numbered within their patch and named by the line of the file that holds
// them.
func TestASlipUnderEach(t *testing.T) {
	files := map[string]string{"a.txt": "a\nb\n"}
	// Passes on the tree as it is, and every patch breaks it.
	const try = "grep -qx a a.txt && grep -qx b a.txt"
	dir := t.TempDir()
	p1 := filepath.Join(dir, "p1.hunk")
	must(t, os.WriteFile(p1, []byte(slipPatch), 0o644))
	set := filepath.Join(dir, "set.hunk")
	must(t, os.WriteFile(set, []byte("@@ patch one\n@@ file a.txt\n@@ old\nb\n@@ new\nB\n@@ patch two\n@@ file a.txt\n@@ old\na\n\n@@ new\nA\n"), 0o644))

	code, out, errOut := runCLI(t, cliTree(t, files), []string{"--try", try, "--each", p1, set}, "")
	if code != exitOK {
		t.Fatalf("exit %d: %s%s", code, out, errOut)
	}
	want := []string{
		p1 + ` hunk 1 (line 2) leaves an empty line after "A" in a.txt: its new text ends in a newline and its old text does not; if that was not meant, take out the blank line under its new text`,
		set + `:two hunk 1 (line 9) joins the next line onto its replacement in a.txt, making "Ab": its old text ends in a newline and its new text does not; if that was not meant, leave a blank line under its new text, as under its old text`,
	}
	// The run's warning that nothing was built comes first (t163).
	if got := slipWarningsIn(errOut); strings.Join(got, "\n") != strings.Join(append([]string{noBuildWarning}, want...), "\n") {
		t.Errorf("warnings\n got %q\nwant %q", got, want)
	}
	if !strings.Contains(errOut, "(0.0s)\n\nwarning: ") && !strings.Contains(errOut, "s)\n\nwarning: ") {
		t.Errorf("no blank line between the summary and the warnings:\n%s", errOut)
	}

	t.Run("json", func(t *testing.T) {
		code, out, _ := runCLI(t, cliTree(t, files), []string{"--json", "--try", try, "--each", p1, set}, "")
		if code != exitOK {
			t.Fatalf("exit %d: %s", code, out)
		}
		var r slipJSON
		must(t, json.Unmarshal([]byte(out), &r))
		var raw struct {
			Warnings []map[string]any `json:"warnings"`
		}
		must(t, json.Unmarshal([]byte(out), &raw))
		// The run's warning that nothing was built first (t163).
		if len(r.Warnings) != 3 || len(raw.Warnings) != 3 || raw.Warnings[0]["kind"] != "no_build" {
			t.Fatalf("warnings: %s", out)
		}
		for i, w := range r.Warnings[1:] {
			name := []string{p1, set + ":two"}[i]
			if raw.Warnings[i+1]["patch"] != name || w.Message != want[i] || w.Hunk != 1 {
				t.Errorf("warning %d = %v", i+2, raw.Warnings[i+1])
			}
		}
	})

	t.Run("a refused run still names the patch that matched", func(t *testing.T) {
		bad := filepath.Join(dir, "bad.hunk")
		must(t, os.WriteFile(bad, []byte("@@ file a.txt\n@@ old\nnot there\n@@ new\nx\n"), 0o644))
		code, _, errOut := runCLI(t, cliTree(t, files), []string{"--try", try, "--each", p1, bad}, "")
		if code != exitNoMatch || !strings.HasSuffix(errOut, "\nwarning: "+want[0]+"\n") {
			t.Errorf("exit %d\nstderr %s", code, errOut)
		}
	})
}

// FuzzASlipSaysWhatTheEditDid: whatever the file and the payloads, the
// warnings are a value, never a panic, and each one's claim is true of the
// bytes the replacement left: an empty line after the line it quotes, a
// line it quotes, or a last line it quotes with no newline after it; for an
// emptied line (#150), an empty line, and the line it quotes one the file
// had, with text. None is warned of where the ends agree, an empty new's only
// warning is the emptied line, and none counts more replacements than the
// hunk made. And where the old ends in a newline and the new does not (#185),
// which of the three each copy is is read off the file as it was, and each
// kind counts its own: an empty line taken where the line after the copy is
// empty and no other copy's, a joined line where it has text or is another
// copy's, no final newline where there is none; and where nothing is warned
// of, the edit added lines and took none. The starts are judged apart
// (#192): none is warned of where they agree, a joined line above quotes a
// line the edit left and an empty line before quotes the one after an empty
// line, and each counts the copies whose replacement, in what the edit left,
// does not start a line (the joined) or does, after a new text's own line
// break (the empty line).
func FuzzASlipSaysWhatTheEditDid(f *testing.F) {
	for _, c := range [][3]string{
		{"a\nb\nc\n", "a", "A\n"},
		{"a\nb\nc\n", "a\n", "A"},
		{"a\nb\n", "b\n", "B"},
		{"a\nb", "b", "B\n"},
		{"a\r\nb\r\n", "a", "A\r\n"},
		{"a\r\nb\r\n", "a\r\n", "A"},
		{"a\r\nb\r\n", "a", "A\n"},
		{"x = 1\ny = 1\n", "1", "2\n"},
		{"1 1\n", "1", "2\n"},
		{"a1 b1 c1\n", "1", "222\n"},
		{"\na\na", "\na", "0\n"},
		{"a b\n", "a", "A\n"},
		{"a\nb\n", "b", "\n"},
		{"a\nb\na\n", "a\n", "A"},
		{"a\na\n", "a\n", "A\r"},
		{"a\nb\nc\n", "b", ""},
		{"a\nb\nc\nd\n", "b\nc", ""},
		{"a\n\nb\nc\n", "\nb", ""},
		{"xx\ny\n", "x", ""},
		{"ax\nx\n", "x", ""},
		{"a\r\nb\r\n", "b", ""},
		{"abc\n", "b", ""},
		{"a\n\r\nb\n", "\r", ""},
		{"a\n\nb\n", "a\n", ""},
		// #169: text between two empty lines, taken out.
		{"fn a\n\nfn b\n\nfn c\n", "fn b\n", ""},
		{"a\n\nb\n\nc\n", "b\n", "\n"},
		{"a\n\nb\n\nc\n", "b", ""},
		{"a\n\nb\n\nc\n", "\nb", ""},
		{"a\n\n\nb\n\n\nc\n", "b\n", ""},
		{"a\r\n\r\nb\r\n\r\nc\r\n", "b\r\n", ""},
		{"a\n\nX\nX\n\nc\n", "X\n", ""},
		// The fuzzer's: old stops two carriage returns into a line of three,
		// before a CRLF, and the warning quoted old's part of the line rather
		// than the line.
		{"\n\n\r\r\r\n\n", "\n\r\r", "\n"},
		// #185: the line after the match is empty.
		{"a\n\nb\n", "a\n", "A"},
		{"# Log\n\n## Unreleased\n\n- second\n", "## Unreleased\n", "## Unreleased\n\n- first"},
		{"a\r\n\r\nb\r\n", "a\r\n", "A"},
		{"h\r\n\r\nb\r\n", "h\r\n", "h\r\n\r\na"},
		{"a\n\nc\n", "a\n", "a\nb"},
		{"a\n\nc\n", "a\n", "A\n\nb"},
		{"h\n\r\nb\n", "h\n", "h\n\na"},
		{"x\na\n\na\nq\n", "\na\n", "Z"},
		{"a\n\na\nb\na\n", "a\n", "A"},
		{"a\n  \nb\n", "a\n", "A"},
		// #192: the starts disagree.
		{"- a\n- b\nEnd.\n", "\nEnd.", "- c\n\nEnd."},
		{"- a\n- b\n\nEnd.\n", "\nEnd.", "- c\n\nEnd."},
		{"a\nb\n", "b", "\nB"},
		{"b\nc\n", "b", "\nB"},
		{"a b\n", "b", "\nB"},
		{"a\nb\n", "b", "\n\nB"},
		{"a\nb\nc\n", "b", "\nB\n"},
		{"a\nb\nc\n", "\nb\n", "B"},
		{"\nb\na\nb\n", "\nb", "B"},
		{"a\r\nb\r\n", "\r\nb", "B"},
		{"a\r\nb\r\n", "b", "\r\nB"},
		{"a\rb\n", "\nb", "B"},
		{"x = 1\n1\n1\n", "1", "\n2"},
		{"x\na\n\na\nq\n", "\na\n", "Z"},
		// An empty new whose old begins with the line break after a line of
		// text deletes a line, and its start is not judged.
		{"a\nb\nc\n", "\nb", ""},
	} {
		f.Add([]byte(c[0]), []byte(c[1]), []byte(c[2]))
	}
	f.Fuzz(func(t *testing.T, start, old, repl []byte) {
		n := bytes.Count(start, old)
		if len(old) == 0 || n == 0 {
			return
		}
		tree, _ := fixture(t, map[string]string{"a.txt": string(start)})
		p := &Patch{Hunks: []Hunk{{Op: OpReplace, Path: "a.txt", Line: 1, Count: n, Old: old, New: repl}}}
		r, err := NewTxn(tree, Options{EOL: EOLStrict}).Preview(p)
		if err != nil {
			return // copies that overlap, which are refused (§3.4)
		}
		got := bytes.Replace(start, old, repl, n)
		var lines []string
		for l := range strings.SplitSeq(string(got), "\n") {
			lines = append(lines, strings.TrimSuffix(l, "\r"))
		}
		// The last is what follows the final newline, which is a line only
		// when it is not empty.
		real := len(lines) - 1
		if lines[real] != "" {
			real++
		}
		// A hunk that changed nothing is FuzzANoChangeIsWhatTheHunkDid's.
		var slips []Slip
		for _, s := range r.Slips {
			if s.Kind != SlipNoChange && s.Kind != SlipLineEndings {
				slips = append(slips, s)
			}
		}
		emptied := len(repl) == 0 && !bytes.HasSuffix(old, lf)
		agree := !emptied && (bytes.HasSuffix(old, lf) == bytes.HasSuffix(repl, lf) || len(repl) == 0)
		// Empty, or nothing but line breaks: the new text #169's slip needs.
		breaks := len(bytes.ReplaceAll(bytes.ReplaceAll(repl, crlf, nil), lf, nil)) == 0
		// The starts (#192), which a line break begins, LF or CRLF.
		startsBreak := func(b []byte) bool { return bytes.HasPrefix(b, lf) || bytes.HasPrefix(b, crlf) }
		startsAgree := startsBreak(old) == startsBreak(repl) || len(repl) == 0
		atStart := func(k SlipKind) bool { return k == SlipJoinedAbove || k == SlipEmptyLineBefore }
		for _, s := range slips {
			if atStart(s.Kind) {
				if startsAgree {
					t.Fatalf("starts that agree were warned of: %+v\nstart %q old %q new %q", slips, start, old, repl)
				}
				continue
			}
			if agree && s.Kind != SlipJoinedEmptyLines {
				t.Fatalf("ends that agree were warned of: %+v\nstart %q old %q new %q", slips, start, old, repl)
			}
		}
		var before []string
		for l := range strings.SplitSeq(string(start), "\n") {
			before = append(before, strings.TrimSuffix(l, "\r"))
		}
		had := func(text string) bool {
			for _, l := range before {
				if l == text {
					return true
				}
			}
			return false
		}
		kinds := map[SlipKind]bool{}
		for _, s := range slips {
			if s.Hunk != 1 || s.Line != 1 || s.Path != "a.txt" || s.Of != n || s.Count < 1 || s.Count > n || kinds[s.Kind] {
				t.Fatalf("slip %+v\nstart %q old %q new %q", s, start, old, repl)
			}
			kinds[s.Kind] = true
			if s.Kind == SlipEmptiedLine && !emptied ||
				emptied && s.Kind != SlipEmptiedLine && s.Kind != SlipJoinedEmptyLines {
				t.Fatalf("slip %v from an empty new %v\nstart %q old %q new %q", s.Kind, emptied, start, old, repl)
			}
			text, found := string(s.Text), false
			switch s.Kind {
			case SlipJoinedEmptyLines:
				// The text was a line of the file, and what the edit left
				// has as many empty lines in a row as the warning says.
				for i := 0; i+s.Run <= real; i++ {
					all := true
					for _, l := range lines[i : i+s.Run] {
						all = all && l == ""
					}
					found = found || all
				}
				found = found && had(text) && text != "" && breaks && s.Run > s.Kept && s.Kept >= 1
			case SlipEmptiedLine:
				for i := range real {
					found = found || lines[i] == ""
				}
				found = found && had(text) && text != ""
			case SlipEmptyLine:
				for i := 0; i+1 < real; i++ {
					found = found || (lines[i] == text && lines[i+1] == "")
				}
			case SlipJoinedLine, SlipTakenEmptyLine, SlipJoinedAbove:
				for i := range real {
					found = found || lines[i] == text
				}
			case SlipEmptyLineBefore:
				// The quoted line may be the text after the final newline.
				for i := 0; i < real && i+1 < len(lines); i++ {
					found = found || (lines[i] == "" && lines[i+1] == text)
				}
			case SlipNoFinalNewline:
				found = !bytes.HasSuffix(got, lf) && lines[len(lines)-1] == text
			}
			if !found {
				t.Errorf("slip %v quoting %q is not in what the edit left, %q\nstart %q old %q new %q", s.Kind, text, got, start, old, repl)
			}
		}
		// The starts (#192), counted off what the edit left: the k-th copy's
		// replacement starts where its old did, moved by the k before it, and
		// a line starts there at the file's start or after a line break.
		if !startsAgree {
			want := map[SlipKind]int{}
			for k, at := 0, 0; k < n; k++ {
				p := at + bytes.Index(start[at:], old)
				at = p + len(old)
				q := p + k*(len(repl)-len(old))
				lineStarts := q == 0 || got[q-1] == '\n'
				switch {
				case startsBreak(old) && !lineStarts:
					want[SlipJoinedAbove]++
				case startsBreak(repl) && lineStarts && !breaks:
					want[SlipEmptyLineBefore]++
				}
			}
			counted := map[SlipKind]int{}
			for _, s := range slips {
				counted[s.Kind] = s.Count
			}
			for _, kind := range []SlipKind{SlipJoinedAbove, SlipEmptyLineBefore} {
				if counted[kind] != want[kind] {
					t.Errorf("slip kind %d counts %d copies, want %d\nstart %q old %q new %q", kind, counted[kind], want[kind], start, old, repl)
				}
			}
		}
		// An old that ends in a newline and a new, not empty, that does not
		// (#185): what follows each copy in the file as it was says which
		// warning it is counted in. The line after it is empty, and the
		// file's own, when a line break follows it that no other copy starts
		// in; then the empty line is taken, unless the new text begins with
		// the old text and that line break, which is counted in none.
		if bytes.HasSuffix(old, lf) && len(repl) > 0 && !bytes.HasSuffix(repl, lf) {
			want, adds := map[SlipKind]int{}, 0
			for k, at := 0, 0; k < n; k++ {
				at += bytes.Index(start[at:], old) + len(old)
				rest := start[at:]
				var brk []byte
				switch {
				case bytes.HasPrefix(rest, lf):
					brk = lf
				case bytes.HasPrefix(rest, crlf):
					brk = crlf
				}
				if k+1 < n && bytes.Index(rest, old) < len(brk) {
					brk = nil
				}
				switch {
				case brk != nil && bytes.HasPrefix(repl, append(append([]byte(nil), old...), brk...)):
					adds++
				case brk != nil:
					want[SlipTakenEmptyLine]++
				case len(rest) > 0:
					want[SlipJoinedLine]++
				default:
					want[SlipNoFinalNewline]++
				}
			}
			got3 := map[SlipKind]int{}
			for _, s := range slips {
				got3[s.Kind] = s.Count
			}
			for _, kind := range []SlipKind{SlipTakenEmptyLine, SlipJoinedLine, SlipNoFinalNewline} {
				if got3[kind] != want[kind] {
					t.Errorf("slip kind %d counts %d copies, want %d\nstart %q old %q new %q", kind, got3[kind], want[kind], start, old, repl)
				}
			}
			// None warned of, so it only added lines: every line the file
			// had is in what the edit left, with its ending and in order,
			// and there are more of them.
			if adds == n {
				b, a := bytes.SplitAfter(start, lf), bytes.SplitAfter(got, lf)
				i := 0
				for _, l := range a {
					if i < len(b) && bytes.Equal(l, b[i]) {
						i++
					}
				}
				if i != len(b) || len(a) <= len(b) {
					t.Errorf("not warned of, and the edit did more than add lines: %q\nstart %q old %q new %q", got, start, old, repl)
				}
			}
		}
		// And #169's shape is warned of, read off the lines rather than the
		// bytes: one copy of whole lines whose first and last have text,
		// nothing put back, and an empty line just above and just below. (An
		// old that takes an empty line of its own shortens the run, and is
		// warned of only if what is left is still longer than either side.)
		if n != 1 || len(repl) != 0 || !bytes.HasSuffix(old, lf) {
			return
		}
		at := bytes.Index(start, old)
		if at > 0 && start[at-1] != '\n' {
			return
		}
		realBefore := len(before)
		if before[realBefore-1] == "" {
			realBefore--
		}
		i := bytes.Count(start[:at], lf)
		j := i + bytes.Count(old, lf)
		if before[i] != "" && before[j-1] != "" && i > 0 && before[i-1] == "" && j < realBefore && before[j] == "" && !kinds[SlipJoinedEmptyLines] {
			t.Errorf("text between two empty lines taken out, and no warning: %+v\nstart %q old %q", slips, start, old)
		}
	})
}

// The emptied line's goldens (#150), on the field's shape, a row taken out of
// a markdown table, and under @@ old x2: applied, a dry run, whose remedy is
// the patch's, and --json, whose kind is #111's empty_line.
func TestAnEmptiedLineGoldens(t *testing.T) {
	files := map[string]string{
		"t.md":  "| a | b |\n| - | - |\n| 1 | 2 |\n| 3 | 4 |\n| 5 | 6 |\n",
		"x.txt": "x\ny\nx\n",
	}
	patch := "@@ file t.md\n@@ old\n| 3 | 4 |\n@@ new\n" +
		"@@ file x.txt\n@@ old x2\nx\n@@ new\n"
	t.Run("text", func(t *testing.T) {
		_, out, errOut := runCLI(t, cliTree(t, files), nil, patch)
		golden(t, "cli-slip-emptied", out+errOut)
	})
	t.Run("dry run", func(t *testing.T) {
		_, out, errOut := runCLI(t, cliTree(t, files), []string{"--dry-run"}, patch)
		golden(t, "cli-slip-emptied-dry-run", out+errOut)
	})
	t.Run("json", func(t *testing.T) {
		_, out, _ := runCLI(t, cliTree(t, files), []string{"--json"}, patch)
		golden(t, "cli-slip-emptied-json", out)
	})
}

// The taken empty line's goldens (#185), on the issue's shape, which is not
// warned of, and on the slip it shared a warning with, alone and under
// @@ old x2: applied, a dry run, whose remedy is the patch's, and --json,
// whose kind is its own, taken_empty_line.
func TestATakenEmptyLineGoldens(t *testing.T) {
	files := map[string]string{
		"notes.md": "# Log\n\n## Unreleased\n\n- second\n- third\n",
		"s.txt":    "a\n\nb\n",
		"x.txt":    "a\n\na\n\nc\n",
	}
	patch := "@@ file notes.md\n@@ old\n## Unreleased\n\n@@ new\n## Unreleased\n\n- first\n" +
		"@@ file s.txt\n@@ old\na\n\n@@ new\nA\n" +
		"@@ file x.txt\n@@ old x2\na\n\n@@ new\nA\n"
	t.Run("text", func(t *testing.T) {
		root := cliTree(t, files)
		_, out, errOut := runCLI(t, root, nil, patch)
		golden(t, "cli-slip-taken", out+errOut)
		for name, want := range map[string]string{
			"notes.md": "# Log\n\n## Unreleased\n\n- first\n- second\n- third\n",
			"s.txt":    "A\nb\n",
			"x.txt":    "A\nA\nc\n",
		} {
			if got := readFile(t, root, name); got != want {
				t.Errorf("%s = %q, want %q", name, got, want)
			}
		}
	})
	t.Run("dry run", func(t *testing.T) {
		_, out, errOut := runCLI(t, cliTree(t, files), []string{"--dry-run"}, patch)
		golden(t, "cli-slip-taken-dry-run", out+errOut)
	})
	t.Run("json", func(t *testing.T) {
		_, out, _ := runCLI(t, cliTree(t, files), []string{"--json"}, patch)
		golden(t, "cli-slip-taken-json", out)
		var r slipJSON
		must(t, json.Unmarshal([]byte(out), &r))
		if len(r.Warnings) != 2 {
			t.Fatalf("%d warnings: %s", len(r.Warnings), out)
		}
		for i, want := range []struct {
			hunk, line int
			path       string
		}{{2, 10, "s.txt"}, {3, 16, "x.txt"}} {
			w := r.Warnings[i]
			if w.Kind != "taken_empty_line" || w.Hunk != want.hunk || w.PatchLine != want.line || w.Path != want.path || w.Text != "A" || w.LinesAfter != nil {
				t.Errorf("warning %d = %+v, want %+v", i+1, w, want)
			}
		}
	})
	t.Run("under --each, by the patch's name, with the patch's remedy", func(t *testing.T) {
		p := filepath.Join(t.TempDir(), "p.hunk")
		must(t, os.WriteFile(p, []byte("@@ file s.txt\n@@ old\na\n\n@@ new\nA\n"), 0o644))
		code, out, errOut := runCLI(t, cliTree(t, files), []string{"--try", "grep -qx a s.txt", "--each", p}, "")
		if code != exitOK {
			t.Fatalf("exit %d: %s%s", code, out, errOut)
		}
		// The run's warning that nothing was built comes first (t163).
		want := []string{noBuildWarning, p + ` hunk 1 (line 2) takes the empty line after "A" out of s.txt: its old text ends in a newline and its new text does not, and the line after it was empty; if that was not meant, leave a blank line under its new text, as under its old text`}
		if got := slipWarningsIn(errOut); strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("warnings\n got %q\nwant %q", got, want)
		}
	})
}

// The goldens: one batch with every kind, applied; the same in --json; and
// --each.
func TestASlipGoldens(t *testing.T) {
	files := map[string]string{"e.txt": "a\nb\nc\n", "j.txt": "a\nb\nc\n", "z.txt": "a\nb\n", "m.txt": "x = 1\ny = 1\nz = 1\n"}
	patch := "@@ file e.txt\n@@ old\na\n@@ new\nA\n\n@@ old\nb\n@@ new\nB\n\n" +
		"@@ file j.txt\n@@ old\na\n\n@@ new\nA\n" +
		"@@ file z.txt\n@@ old\nb\n\n@@ new\nB\n" +
		"@@ file m.txt\n@@ old x3\n1\n@@ new\n2\n\n"
	t.Run("text", func(t *testing.T) {
		_, out, errOut := runCLI(t, cliTree(t, files), nil, patch)
		golden(t, "cli-slip", out+errOut)
	})
	t.Run("dry run", func(t *testing.T) {
		_, out, errOut := runCLI(t, cliTree(t, files), []string{"--dry-run"}, patch)
		golden(t, "cli-slip-dry-run", out+errOut)
	})
	t.Run("json", func(t *testing.T) {
		_, out, _ := runCLI(t, cliTree(t, files), []string{"--json"}, patch)
		golden(t, "cli-slip-json", out)
	})
	t.Run("each", func(t *testing.T) {
		p1 := filepath.Join(t.TempDir(), "p1.hunk")
		must(t, os.WriteFile(p1, []byte(slipPatch), 0o644))
		// One buffer for both, so the golden is in the order a terminal
		// shows: the summary on stdout, then the warning on stderr.
		var both bytes.Buffer
		root := cliTree(t, map[string]string{"a.txt": "a\nb\n"})
		if code := cli([]string{"--root", root, "--try", "grep -qx a a.txt", "--each", p1}, strings.NewReader(""), &both, &both); code != exitOK {
			t.Fatalf("exit %d: %s", code, both.String())
		}
		golden(t, "cli-each-slip", reTenths.ReplaceAllString(strings.ReplaceAll(both.String(), filepath.Dir(p1)+string(filepath.Separator), "$DIR/"), "(0.0s)"))
	})
}

// #227 and #230: the nightly's FuzzAnInverseUndoesThePatch worker was stopped
// by the fuzzer's 60-second limit, on 207,000 copies whose replacements each
// joined the next line on, all on one line in the end: the line was read again
// for each, for a quote that only the first one's slip keeps. A run of empty
// lines was counted again for each change in it the same way, which no fuzzer
// had met: 200,000 lines of one word each, emptied, took most of a minute.
//
// Every kind of slip a change can leave is here, each change on the line or in
// the run of all the others, and the slip is asserted as well, so that a row
// cannot pass by leaving none. It is timed, as
// TestCountingOneLinesCopiesIsLinear is and for its reason, that the
// quadratic work allocated nothing. A row's million changes take a tenth of a
// second. The rows that join lines or let empty lines touch, and the emptied
// lines, took 0.2 to 3.8 seconds at 40,000 before, and four times that for
// each doubling: minutes at this size.
func TestSlipsOnOneLineAreLinear(t *testing.T) {
	const n = 1 << 20
	x := func(s string) []byte { return bytes.Repeat([]byte(s), n) }
	joined := string(x("y"))
	for _, c := range []struct {
		name     string
		cur      []byte
		old, new string
		want     Slip
	}{
		{"joined lines", x("x\n"), "x\n", "y", Slip{Kind: SlipNoFinalNewline, Count: 1, Text: []byte(joined)}},
		{"joined lines, with text after", append(x("x\n"), "z\n"...), "x\n", "y", Slip{Kind: SlipJoinedLine, Count: n, Text: []byte(joined + "z")}},
		{"joined above", append([]byte("a"), x("\nx")...), "\nx", "y", Slip{Kind: SlipJoinedAbove, Count: n, Text: []byte("a" + joined)}},
		{"an empty line after each", x("x\n"), "x", "y\n", Slip{Kind: SlipEmptyLine, Count: n, Text: []byte("y")}},
		{"an empty line before each", x("x\n"), "x", "\ny", Slip{Kind: SlipEmptyLineBefore, Count: n, Text: []byte("y")}},
		{"a taken empty line each", x("x\n\n"), "x\n", "y", Slip{Kind: SlipTakenEmptyLine, Count: n, Text: []byte("y")}},
		{"emptied lines", x("x\n"), "x", "", Slip{Kind: SlipEmptiedLine, Count: n, Text: []byte("x")}},
		{"empty lines that touch", append([]byte("\n"), x("x\n\n")...), "x\n", "", Slip{Kind: SlipJoinedEmptyLines, Count: n, Text: []byte("x"), Run: n + 1, Kept: 1, Take: 1}},
		{"emptied lines between empty ones", append([]byte("\n"), x("x\n\n")...), "x", "", Slip{Kind: SlipJoinedEmptyLines, Count: n, Text: []byte("x"), Run: 2*n + 1, Kept: 1, Take: 1, Emptied: true}},
	} {
		t.Run(c.name, func(t *testing.T) {
			txn := &Txn{}
			done := make(chan time.Duration, 1)
			next := bytes.ReplaceAll(c.cur, []byte(c.old), []byte(c.new))
			go func() {
				start := time.Now()
				txn.noteSlips(1, Hunk{Count: n}, &file{cur: c.cur}, []byte(c.old), []byte(c.new), next)
				done <- time.Since(start)
			}()
			select {
			case took := <-done:
				t.Log(took)
			case <-time.After(10 * time.Second):
				t.Fatalf("the slips of %d changes took more than 10 s: the line or the run they share is being read for each (#227)", n)
			}
			c.want.Hunk, c.want.Of = 1, n
			for _, s := range txn.slips {
				if s.Kind != c.want.Kind {
					continue
				}
				if got, want := fmt.Sprintf("%+v", s.Slip), fmt.Sprintf("%+v", c.want); got != want {
					t.Errorf("the slip is not as wanted:\n%.300s\n%.300s", got, want)
				}
				return
			}
			t.Errorf("no slip of kind %d among %d", c.want.Kind, len(txn.slips))
		})
	}
}
