package main

// The line nearest old, when no line of old is in the file (#219): the
// search, its edit distance, its column, its budget, and the report through
// the CLI.

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"unicode"
	"unicode/utf8"
)

// levenshtein is the edit distance worked out in full, the reference
// withinEdits is held to.
func levenshtein(a, b []rune) int {
	prev := make([]int, len(b)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(a); i++ {
		cur := make([]int, len(b)+1)
		cur[0] = i
		for j := 1; j <= len(b); j++ {
			sub := prev[j-1]
			if a[i-1] != b[j-1] {
				sub++
			}
			cur[j] = min(sub, prev[j]+1, cur[j-1]+1)
		}
		prev = cur
	}
	return prev[len(b)]
}

func TestWithinEdits(t *testing.T) {
	for _, c := range []struct {
		name, a, b string
		limit      int
		want       int
	}{
		{"the issue's: one substitution", "/// the docs line.", "//! the docs line.", 2, 1},
		{"equal", "abcd", "abcd", 1, 0},
		{"one deleted", "abcd", "abd", 1, 1},
		{"one inserted", "abd", "abcd", 1, 1},
		{"two apart, limit one: past it", "abcd", "abXY", 1, 2},
		{"two apart, limit two", "abcd", "abXY", 2, 2},
		{"lengths further apart than the limit", "abcdefgh", "ab", 3, 4},
		{"empty against a short one", "", "ab", 2, 2},
		{"both empty", "", "", 1, 0},
		{"a transposition is two", "abcd", "abdc", 2, 2},
		{"characters, not bytes", "café", "cafè", 1, 1},
		{"far apart, cut off early", "aaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbb", 2, 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			var rows [2][]int
			got, _ := withinEdits([]rune(c.a), []rune(c.b), c.limit, &rows)
			if got != c.want {
				t.Errorf("withinEdits(%q, %q, %d) = %d, want %d", c.a, c.b, c.limit, got, c.want)
			}
		})
	}
	// The cutoff: two lines far apart cost a few rows, not the whole table.
	var rows [2][]int
	a, b := []rune(strings.Repeat("a", 1000)), []rune(strings.Repeat("b", 1000))
	if _, cells := withinEdits(a, b, 2, &rows); cells > 5*5 {
		t.Errorf("worked out %d cells of two lines that differ at once, limit 2", cells)
	}
	// The band: two lines alike cost about their length times the band.
	b = []rune(strings.Repeat("a", 999) + "b")
	if got, cells := withinEdits(a, b, 2, &rows); got != 1 || cells > 1000*5 {
		t.Errorf("got %d in %d cells, want 1 in at most %d", got, cells, 1000*5)
	}
}

// FuzzWithinEdits: whatever the two lines and the limit, withinEdits is the
// full table's answer where that is within the limit, and limit+1 where it is
// not, with rows reused between calls of any size.
func FuzzWithinEdits(f *testing.F) {
	f.Add("/// the docs line.", "//! the docs line.", 2)
	f.Add("abcd", "", 3)
	f.Add("", "", 0)
	f.Add("kitten", "sitting", 3)
	f.Add("\xff\xfe", "é", 1)
	var rows [2][]int
	f.Fuzz(func(t *testing.T, x, y string, limit int) {
		if len(x) > 300 || len(y) > 300 {
			return
		}
		limit = max(limit%40, -limit%40, 0)
		a, b := []rune(x), []rune(y)
		got, cells := withinEdits(a, b, limit, &rows)
		want := min(levenshtein(a, b), limit+1)
		if got != want {
			t.Fatalf("withinEdits(%q, %q, %d) = %d, want %d", x, y, limit, got, want)
		}
		if cells > len(a)*(2*limit+1) {
			t.Fatalf("worked out %d cells, more than the band's %d", cells, len(a)*(2*limit+1))
		}
	})
}

func TestNearestLine(t *testing.T) {
	for _, c := range []struct {
		name      string
		old, file string
		want      nearLine
		ok        bool
	}{
		{"the issue's", "/// the docs line.", "//! the docs line.\nconst a = 1;\n", nearLine{0, 0, 1}, true},
		{"too far: two edits in a line of nine", "abcdefghi", "abcdefgXY\n", nearLine{}, false},
		{"one edit per eight characters: two in sixteen", "abcdefghijklmnop", "abcdefghijklmnXY\n", nearLine{0, 0, 2}, true},
		{"three in sixteen is too far", "abcdefghijklmnop", "abcdefghijklmXYZ\n", nearLine{}, false},
		{"a short line is not looked for", "abc", "abd\n", nearLine{}, false},
		{"four characters are", "abcd", "abce\n", nearLine{0, 0, 1}, true},
		{"spaces do not count toward the four", "a b c", "a b d\n", nearLine{}, false},
		{"whitespace at the ends is left out", "\t  abcdefgh  ", "abcdefgX\n", nearLine{0, 0, 1}, true},
		{"fewest edits wins", "abcdefghijklmnop\nqrstuvwxyzABCDEF", "abcdefghijklmnXY\nqrstuvwxyzABCDEX\n", nearLine{1, 1, 1}, true},
		{"a tie goes to the earlier line of old", "qrstuvwxyzABCDEF\nabcdefghijklmnop", "abcdefghijklmnoX\nqrstuvwxyzABCDEX\n", nearLine{0, 1, 1}, true},
		{"then to the earlier line of the file", "abcdefgh", "zzz\nabcdefgX\nabcdefgY\n", nearLine{0, 1, 1}, true},
		{"a line of old twice is looked for once, at its first", "abcdefgh\nabcdefgh", "abcdefgX\n", nearLine{0, 0, 1}, true},
		{"blank lines of old skipped", "\n\nabcdefgh", "abcdefgX\n", nearLine{2, 0, 1}, true},
		{"a CRLF file's line", "abcdefgh", "abcdefgX\r\n", nearLine{0, 0, 1}, true},
		{"an empty file", "abcdefgh", "", nearLine{}, false},
		// Found by FuzzNearestLine: an equal line ended the search at the
		// first line one edit away, which was not the nearest.
		{"a line equal to old's is not near", "abcdefgh", "abcdefgh\nabcdefgX\n", nearLine{0, 1, 1}, true},
		{"nor one equal but for its ends", "abcdefgh\nqrstuvwx", "  abcdefgh\t\nqrstuvwX\n", nearLine{1, 1, 1}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			got, ok := nearestLine(splitLines([]byte(c.old)), splitLines([]byte(c.file)), nearBudget)
			if ok != c.ok || ok && got != c.want {
				t.Errorf("nearestLine = %+v, %v; want %+v, %v", got, ok, c.want, c.ok)
			}
		})
	}
}

// Past its budget the search names nothing rather than a line that may not be
// the nearest, and the budget counts every line looked at.
func TestNearestLineBudget(t *testing.T) {
	old := splitLines([]byte("abcdefgh"))
	file := splitLines([]byte(strings.Repeat("zzzzzzzz\n", 99) + "abcdefgX\n"))
	if _, ok := nearestLine(old, file, 100+100); ok {
		t.Error("named a line on a budget too small to look at every one")
	}
	if got, ok := nearestLine(old, file, nearBudget); !ok || got != (nearLine{0, 99, 1}) {
		t.Errorf("nearestLine = %+v, %v; want line 99, one edit", got, ok)
	}
	// Past the budget after a line was found, it names none either: a later
	// line of old may have a nearer one, as the second line of old does here,
	// at the file's last line. Every budget short of the whole search names
	// nothing, and the first that reaches it names that line.
	old2 := splitLines([]byte("abcdefghijklmnop\nqrstuvwxyzABCDEF"))
	file2 := splitLines([]byte("abcdefghijklmnXY\n" + strings.Repeat("qrstuvwxyzABCDXY\n", 20) + "qrstuvwxyzABCDEX\n"))
	found := false
	for b := 0; b < 1<<16 && !found; b++ {
		var got nearLine
		if got, found = nearestLine(old2, file2, b); found && got != (nearLine{1, 21, 1}) {
			t.Errorf("on a budget of %d, nearestLine = %+v: a line named before the search ended", b, got)
		}
	}
	if !found {
		t.Error("no budget reached the line")
	}
	// A line of another length costs its pair alone, and that is counted
	// too: 301 lines counted, then 100 pairs, and the near one is the 301st.
	short := splitLines([]byte(strings.Repeat("z\n", 300) + "abcdefgX\n"))
	if _, ok := nearestLine(old, short, 301+100); ok {
		t.Error("named a line past the budget's pairs")
	}
	if got, ok := nearestLine(old, short, 301+301+8+8*3); !ok || got != (nearLine{0, 300, 1}) {
		t.Errorf("nearestLine = %+v, %v; want line 300 on a budget that reaches it", got, ok)
	}
	// A file of many lines near old's length, none near it, ends within its
	// budget.
	big := splitLines(bytes.Repeat([]byte("qwertyuiopasdfgh\n"), 1<<20))
	if _, ok := nearestLine(splitLines([]byte("abcdefghijklmnop\nzxcvbnmlkjhgfdsa")), big, nearBudget); ok {
		t.Error("named a line in a file of lines none of which is near")
	}
}

func TestNearColumn(t *testing.T) {
	for _, c := range []struct {
		name, old, file string
		want            int
	}{
		{"the issue's", "/// the docs line.", "//! the docs line.", 3},
		{"at the first character", "xbcd", "abcd", 1},
		{"at the end: one missing", "abcd", "abc", 4},
		{"after old's own indentation", "\t\tabcX", "    abcd", 6},
		{"the file's indentation does not count", "abcX", "\t\t\tabcd", 4},
		{"a character the two begin alike is pointed at whole", "caf\xc3\xa9!", "caf\xc3\xa8!", 4},
		// Each byte that is no character's is one: backing up to a byte
		// that starts a character went back over both to column 1, where
		// the lines agree.
		{"bytes that are no character's are one each", "a\x80\x80b", "a\x80\x81b", 3},
		{"a lone byte at the start", "\x80bcd", "\x81bcd", 1},
		{"the file's line ends inside old's character", "ab\xc3\xa9", "ab\xc3", 3},
	} {
		t.Run(c.name, func(t *testing.T) {
			if got := nearColumn([]byte(c.old), []byte(c.file)); got != c.want {
				t.Errorf("nearColumn(%q, %q) = %d, want %d", c.old, c.file, got, c.want)
			}
		})
	}
}

// FuzzNearestLine: whatever old and the file, the search ends and names a
// line or none; a line it names is a line of old that is looked for and a line
// of the file within its limit that differs from it, and no pair of lines that
// differ is nearer, nor as near and earlier.
func FuzzNearestLine(f *testing.F) {
	f.Add("/// the docs line.", "//! the docs line.\nconst a = 1;\n")
	f.Add("abcdefgh\nabcdefgh", "abcdefgX\nabcdefgY\n")
	f.Add("a\nb", "c\n")
	f.Add("caf\xc3\xa9 au lait", "caf\xc3\xa8 au lait\r\n")
	f.Fuzz(func(t *testing.T, old, file string) {
		if len(old) > 400 || len(file) > 2000 {
			return
		}
		oldLines, fileLines := splitLines([]byte(old)), splitLines([]byte(file))
		got, ok := nearestLine(oldLines, fileLines, nearBudget)
		best := nearLine{edits: -1}
		for i, o := range oldLines {
			a := []rune(string(bytes.TrimSpace(o)))
			if nonSpace(bytes.TrimSpace(o)) < nearMin {
				continue
			}
			limit := max(1, len(a)/nearPer)
			for j, l := range fileLines {
				d := levenshtein(a, []rune(string(bytes.TrimSpace(l))))
				if d > 0 && d <= limit && (best.edits < 0 || d < best.edits) {
					best = nearLine{i, j, d}
				}
			}
		}
		if ok != (best.edits >= 0) || ok && got != best {
			t.Fatalf("nearestLine = %+v, %v; the full search finds %+v", got, ok, best)
		}
		if ok {
			// The column is where a character of old's line starts, as Go
			// reads it, past its leading whitespace; the two agree before it.
			o, l := oldLines[got.old], fileLines[got.file]
			col := nearColumn(o, l)
			lead := len(o) - len(bytes.TrimLeftFunc(o, unicode.IsSpace))
			at := lead
			for at < col-1 {
				_, n := utf8.DecodeRune(o[at:])
				at += n
			}
			if col < lead+1 || at != col-1 || !bytes.HasPrefix(bytes.TrimSpace(l), o[lead:col-1]) {
				t.Fatalf("column %d in %q against %q", col, o, l)
			}
		}
	})
}

// The issue's case through the CLI: the text names the line, the column and
// both lines, --json carries them, and the exit is 2 with nothing written.
func TestNoAnchorNamesTheNearestLine(t *testing.T) {
	const file = "//! the docs line.\nconst a = 1;\n"
	patch := "@@ file f.zig\n@@ old\n/// the docs line.\n@@ new\n//! the docs line, and more.\n"
	root := cliTree(t, map[string]string{"f.zig": file})
	code, out, errOut := runCLI(t, root, []string{"-f", writePatch(t, t.TempDir(), "p.hunk", patch)}, "")
	want := "  no anchor found: not one line of your old appears in the file,\n" +
		"  even ignoring whitespace. Nearest, line 1, differs at column 3:\n" +
		"    old:  /// the docs line.\n" +
		"    file: //! the docs line.\n"
	if code != exitNoMatch || out != "" || !strings.HasSuffix(errOut, want) {
		t.Errorf("exit %d, stdout %q, stderr:\n%s\nwant it to end:\n%s", code, out, errOut, want)
	}
	if readFile(t, root, "f.zig") != file {
		t.Error("f.zig was written")
	}

	_, out, _ = runCLI(t, root, []string{"--json", "-f", writePatch(t, t.TempDir(), "p.hunk", patch)}, "")
	var r struct {
		Failures []struct {
			NearMiss struct {
				Cause   string `json:"cause"`
				Line    int    `json:"line"`
				Span    string `json:"span"`
				OldLine int    `json:"old_line"`
				Column  int    `json:"column"`
			} `json:"near_miss"`
		} `json:"failures"`
	}
	must(t, json.Unmarshal([]byte(out), &r))
	if n := r.Failures[0].NearMiss; n.Cause != "no anchor" || n.Line != 1 || n.Span != "//! the docs line." || n.OldLine != 1 || n.Column != 3 {
		t.Errorf("near_miss = %+v", n)
	}

	// Nothing near: the report and the object are as they were.
	far := "@@ file f.zig\n@@ old\nnothing like this\n@@ new\nx\n"
	_, _, errOut = runCLI(t, root, []string{"-f", writePatch(t, t.TempDir(), "far.hunk", far)}, "")
	if !strings.HasSuffix(errOut, "  even ignoring whitespace. The text is not there.\n") || strings.Contains(errOut, "Nearest") {
		t.Errorf("a line named where none is near:\n%s", errOut)
	}
	_, out, _ = runCLI(t, root, []string{"--json", "-f", writePatch(t, t.TempDir(), "far.hunk", far)}, "")
	if !strings.Contains(out, "\"near_miss\": {\n        \"cause\": \"no anchor\"\n      }") {
		t.Errorf("near_miss carries more than its cause:\n%s", out)
	}
}
