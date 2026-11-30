package main

// The transaction (§6.1, §6.2, §6.4).
//
// §1 names the missing primitive and it is this file: "The missing primitive is
// not string replacement. It is the transaction."
//
// The phase order is the design. Nothing is written until every hunk is known
// to match and every target is known to be unchanged since it was read:
//
//	1. Parse    syntax error, exit 1, nothing read       (patch.go)
//	2. Load     read each file once; bytes, mode, SHA-256
//	3. Validate one walk, in order, in memory; a mismatch marks the file
//	            failed and skips its later hunks (§3.5)
//	4. Check    re-hash every target; any difference, exit 6, nothing written
//	5. Commit   temp, fsync, chmod, rename, per file          (paths.go)
//	6. Verify   and 7. Roll back are verify-and-rollback's card
//
// The batch is not atomic and the tool says so in --help rather than
// pretending otherwise (§6.2). Per-file replacement is atomic via rename(2); a
// crash between file three and file four leaves three files written. Neither
// gap has been observed, and both are repaired by the version control the tree
// is already under.

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"syscall"
	"time"
)

// EOL is the --eol mode (§6.4).
type EOL int

const (
	// EOLAuto converts a payload to the file's dominant line ending before
	// matching, and converts new the same way on write. Translation, not fuzzy
	// matching: a heredoc from an agent's shell is always LF, so without it a
	// CRLF file could not be edited at all.
	EOLAuto EOL = iota
	// EOLStrict matches bytes as given.
	EOLStrict
)

// Options are the knobs the transaction reads. The rest of §4's flags belong to
// later phases or to the CLI.
type Options struct {
	EOL EOL
	// Context caps the lines of file text echoed in a near-miss report (§4's
	// --context, default 20). Zero means the default.
	Context int
}

// DefaultContext is §4's default for --context. §11 keeps it at 20: the span is
// bounded by the length of old, so the cap rarely binds.
const DefaultContext = 20

func (o Options) context() int {
	if o.Context <= 0 {
		return DefaultContext
	}
	return o.Context
}

// diagnoseLimit is §7.2's cap of ten diagnosed hunks per batch.
const diagnoseLimit = 10

// A Failure is one hunk that did not apply, or one skipped because an earlier
// hunk against the same file did not. Both text and JSON reports render from
// this, so §5.2's promise that "--json carries everything the text does" is
// structural rather than maintained by hand.
type Failure struct {
	Hunk      int    // 1-based index in the patch
	Path      string // as the patch wrote it, which is what the agent can act on
	PatchLine int    // §5.2 prints "(patch line 9)"
	Expected  int    // occurrences the hunk claimed
	Found     int    // occurrences actually present
	// Matches says Expected and Found count an @@ re hunk's matches (#161).
	Matches bool

	// SkippedAfter is the hunk that failed first against this file. Non-zero
	// means this hunk was never evaluated, and Expected and Found are unset.
	SkippedAfter int

	// Near explains the miss (§7). Nil for a skipped hunk, and nil past
	// §7.2's cap of ten diagnosed hunks per batch.
	Near *Diagnosis

	// Refusal is why the hunk could not be attempted at all: the file is
	// missing, or already exists, or an earlier hunk in the batch deleted it.
	// Set instead of Expected and Found, which describe a text mismatch.
	//
	// It is a per-hunk failure rather than an error that aborts the load,
	// because §5.2 reports every failing hunk so one round trip fixes all of
	// them. Stopping at the first missing file wastes the round trip this tool
	// exists to save.
	Refusal string
}

// Skipped reports whether this hunk was never evaluated (§5.2 reports those
// separately, so the agent fixes one real mismatch rather than chasing
// phantoms).
func (f Failure) Skipped() bool { return f.SkippedAfter != 0 }

// A FileResult is one line of §5.1's success output.
type FileResult struct {
	Path string
	// Resolved is where Path led, when that is another name: through a
	// symlink, or respelled as its directory stores it (§6.5). Path is what
	// the patch wrote and Resolved is the name version control knows.
	Resolved string
	Op       string // "modify", "create" or "delete" (§6.6)
	Added    int
	Removed  int

	// SeamAdded means append ended the file's last line before appending,
	// because it had no newline: a byte the patch did not contain, which
	// depends on the file rather than the patch (§3.3). Reported rather than
	// done quietly, which is the whole reason normalizing the seam was
	// acceptable. The newline append or prepend gives its own payload is
	// predictable from the patch, and is not counted here.
	SeamAdded bool

	// NoFinalNewline means the batch created this file, overwrite included,
	// and the bytes it made do not end in a newline. create writes exactly
	// what it was given, so this is said rather than fixed (§3.3).
	NoFinalNewline bool
}

// A Result is a successful apply.
type Result struct {
	Files []FileResult
	Hunks int
	// Slips are the replacements whose ends disagree about a newline
	// (#111) and those that changed nothing (#118), in hunk order, warned
	// of after the report.
	Slips []Slip
}

// ValidationError is exit 2: one or more hunks did not match, and nothing was
// written. §4.1 calls this "the interesting one", and the exit an agent should
// expect to see routinely and act on without alarm.
type ValidationError struct{ Failures []Failure }

func (e *ValidationError) Error() string {
	bad, skipped := 0, 0
	for _, f := range e.Failures {
		if f.Skipped() {
			skipped++
		} else {
			bad++
		}
	}
	msg := fmt.Sprintf("%d hunks did not match", bad)
	if skipped > 0 {
		msg += fmt.Sprintf(", %d skipped", skipped)
	}
	return msg + "; nothing was written"
}

// ChangedError is exit 6: a file changed on disk between load and commit.
// Something else is writing the tree; re-read and retry.
type ChangedError struct {
	Path     string // as the patch wrote it
	Resolved string // where it led, when that is another name (§6.5)
}

func (e *ChangedError) Error() string {
	return withResolved(e.Path, e.Resolved) + " changed on disk between being read and being written; nothing was written"
}

// a loaded file, and the hunks' running effect on it
type file struct {
	target Target
	// resolved is where target led, as reports show it, when that is another
	// name than the patch wrote (Tree.ResolvesTo); "" when it is not.
	resolved string
	orig     []byte
	cur      []byte // as the hunks so far have left it
	mode     fs.FileMode
	sum      [sha256.Size]byte
	eol      string // the dominant line ending (§6.4)
	changed  bool
	// info is the file load read, from the descriptor it read the bytes
	// through, so Check can tell the same file from another one at the name.
	// Nil for a path that was absent.
	info fs.FileInfo

	// existed and deleted are the batch's final state for this path (§6.6).
	// Commit writes that state, not the sequence that produced it: a create
	// followed by a delete in one batch changes nothing and must touch nothing.
	//
	//	existed  deleted  commit
	//	yes      no       modify, if changed
	//	no       no       create
	//	yes      yes      delete
	//	no       yes      nothing at all
	existed bool
	deleted bool
	// created means a hunk in this batch made it. Distinct from existed, which
	// is only about the disk at load: a path the batch created is present for
	// every later hunk (§3.5 says a @@ old may follow a @@ create) while still
	// being a create at commit.
	created bool
	// createdBy is the last hunk that created it, which is the one a path
	// conflict names.
	createdBy int

	// madeDirs are directories create had to make, deepest first, so rollback
	// can unwind exactly the ones this tool created (§6.6), and only while each
	// is still the directory it made.
	madeDirs []MadeDir
	// pathDirs are the directories commit went through to write this file,
	// shallowest first, as it found them. Rollback acts on the file only while
	// every one is still the one commit used (§6.3).
	pathDirs []seenDir

	// inFile is the file on disk this path runs through, when a directory
	// above it is a file: as the patch spelled it, for the refusal, and as
	// the tree names it, to tell whether the batch deletes it. Such a path
	// cannot exist, and no hunk can make it.
	inFile, inFileName string

	// notAFile is what stands at the path when it is a named pipe, a socket
	// or a device: "a named pipe", and so on. Nothing was read from it, and
	// every hunk that names it is refused, so it is never committed.
	notAFile string

	// seamAdded records that append ended the file's last line first (§3.3).
	// Reported rather than done quietly, which is the whole reason normalizing
	// the seam was acceptable.
	seamAdded bool

	failedAt int // the first hunk against this file that did not match
	applied  int // hunks that changed this file before the current one
	// kept are the carriage returns replacements ended old and new on, where
	// the file had a CRLF, and taken the hunks that took one in with its
	// newline (takencrlf.go, #182). Followed under --eol auto only.
	kept    []keptCR
	taken   []takenCRLF
	added   int
	removed int

	// wrote is the hash of what commit put on disk. Rollback compares against
	// it to tell a formatter from a second writer (§6.3), which is
	// verify-and-rollback's card and the reason this is recorded here.
	wrote [sha256.Size]byte
	// committed means commit finished this file's operation: the rename or the
	// remove happened. Rollback undoes only these, which is what lets a commit
	// that fails part-way undo itself (§6.2) without calling the files it never
	// reached "rewritten by something else".
	committed bool
}

// A Txn is one invocation's transaction over a Tree.
type Txn struct {
	tree  *Tree
	opt   Options
	files []*file          // first-appearance order, which is §5.1's output order
	index map[string]*file // by resolved name, so one file is one entry
	// spellings gives each file one spelling for the batch, where a directory
	// folds case (§3.5).
	spellings *Spellings
	// per hunk, filled by Load. Validate indexes rather than resolving again:
	// resolving twice is both wasted work and a second error path that cannot
	// happen, since Load would already have refused it.
	hunkFile []*file
	// hunkTarget is where each hunk's own path led. A file is keyed by its
	// resolved name and keeps the target of the first hunk that named it, so
	// whether a later hunk reached it through a link has to be kept here.
	hunkTarget []Target
	// crlfPatch is Patch.CRLF, kept by Load for convert and created.
	crlfPatch bool
	// slips are what Validate found, for the Result (#111).
	slips []noted
	// beforeCommit runs after the check and before the first write, when it is
	// set. The CLI installs its signal handler there: earlier, a signal still
	// kills a load or a validation that writes nothing, and a hung one with it.
	beforeCommit func()
	// inverseTo is --inverse-to's file (#155), "" for none. Validate records
	// every edit while it is set, and Run writes there the patch that undoes
	// the batch, before the commit. inverse is what was written, until it is
	// taken back out because the batch did not stay.
	inverseTo string
	edits     []edit
	inverse   *Inverse
	// inverseMarker is the batch's --marker, which the inverse is written
	// under where its payloads allow, and inverseArgs the arguments it is
	// applied with whatever it holds: the batch's --root and
	// --allow-outside-root, so that its paths lead where the batch's did.
	inverseMarker string
	inverseArgs   []string
	// undoLeftAlone is set where a rollback leaves a file alone in the tree
	// itself (#197): under --verify, --try and --each, outside a copy.
	// Validate records every edit then too, and Rollback writes, for a
	// modified file it leaves alone, the patch that takes the batch's edits
	// back out of it (undo.go).
	undoLeftAlone bool
}

// recordEdits reports whether Validate keeps every edit it applies: for
// --inverse-to's patch, or for the one that takes a batch back out of a file
// rollback leaves alone.
func (x *Txn) recordEdits() bool {
	return x.inverseTo != "" || x.undoLeftAlone
}

func NewTxn(tree *Tree, opt Options) *Txn {
	return &Txn{tree: tree, opt: opt, index: map[string]*file{}, spellings: tree.Spellings()}
}

// Run performs phases 2 through 5. On any error nothing has been written,
// except that a commit failure part-way through leaves the files before it
// written, which is §6.2's stated limit.
//
// Under --inverse-to the inverse is written once the batch validates and
// before the check (#155), so that a file that cannot be written stops the
// batch with nothing applied. Taking it back out when the batch does not
// stay, a check or a commit that fails here or a verify that rolls back
// after, is the caller's, which alone sees every one of those ends.
func (x *Txn) Run(p *Patch) (*Result, error) {
	if err := x.Load(p); err != nil {
		return nil, err
	}
	if failures := x.Validate(p); len(failures) > 0 {
		return nil, &ValidationError{Failures: failures}
	}
	if err := x.writeInverse(); err != nil {
		return nil, err
	}
	if err := x.Check(); err != nil {
		return nil, err
	}
	if x.beforeCommit != nil {
		x.beforeCommit()
	}
	if err := x.Commit(); err != nil {
		return nil, err
	}
	return x.result(len(p.Hunks)), nil
}

// Preview is --dry-run: load and validate, and stop (§4). Nothing is written,
// so there is no check phase either; the check exists to protect a commit from
// a second writer and there is no commit to protect.
func (x *Txn) Preview(p *Patch) (*Result, error) {
	if err := x.Load(p); err != nil {
		return nil, err
	}
	if failures := x.Validate(p); len(failures) > 0 {
		return nil, &ValidationError{Failures: failures}
	}
	return x.result(len(p.Hunks)), nil
}

// Load reads every referenced file once (§6.1 step 2), recording bytes, mode
// and a SHA-256 of the original.
//
// A missing file is exit 2 rather than exit 5, because the fix is in the patch.
// §6.1 draws that line explicitly and the rule generalizes: if editing the
// patch would fix it, it is a validation failure.
func (x *Txn) Load(p *Patch) error {
	x.crlfPatch = p.CRLF
	x.hunkFile = make([]*file, len(p.Hunks))
	x.hunkTarget = make([]Target, 0, len(p.Hunks))
	for i, h := range p.Hunks {
		f, err := x.load(h)
		if err != nil {
			return err
		}
		x.hunkFile[i] = f
	}
	return nil
}

// requireState enforces §6.1 step 2's classification for one hunk: a missing
// file for anything but create, or an existing one for create, is exit 2 rather
// than exit 5, because the fix is in the patch.
//
// "Existing" means as the batch has left it, not as the disk has it. A create
// after a delete in the same batch is legal (§6.6) and a replace after one is
// not, and the message says an earlier hunk deleted it rather than "no such
// file", which would send the agent looking at the disk.
//
// A path through a file on disk is refused for every op, and the reason names
// the file. For a create, deleting that file in the same batch does not help:
// the batch would have to make a directory where a file stood, which commit
// and rollback cannot do in order, so it is refused rather than half-supported
// and deletesAbove says so in the message.
func requireState(f *file, h Hunk, root string, deletesAbove bool) *PathRefusal {
	// For every op, create included: a create would rename a regular file
	// over the pipe, which is the thing this refuses.
	if f.notAFile != "" {
		return &PathRefusal{Path: h.Path, Root: root, Reason: "it is " + f.notAFile + ", not a file"}
	}
	if f.inFile != "" {
		reason := "no such file; " + f.inFile + " is a file, so nothing can be inside it"
		if h.Op == OpCreate {
			reason = "it is inside " + f.inFile + ", which is a file, not a directory"
			if deletesAbove {
				reason += "; deleting it in the same batch does not make room, " +
					"because one batch cannot turn a file into a directory"
			}
		}
		return &PathRefusal{Path: h.Path, Root: root, Reason: reason}
	}
	present := (f.existed || f.created) && !f.deleted
	if h.Op == OpCreate {
		if present {
			return &PathRefusal{
				Path: h.Path, Root: root,
				Reason: "it already exists; delete it first in the same batch to replace it wholesale",
			}
		}
		return nil
	}
	if present {
		return nil
	}
	if f.deleted {
		return &PathRefusal{
			Path: h.Path, Root: root,
			Reason: "an earlier hunk in this batch deleted it",
		}
	}
	return &PathRefusal{
		Path: h.Path, Root: root,
		Reason: "no such file; only " + DefaultMarker + " create makes one",
	}
}

func (x *Txn) load(h Hunk) (*file, error) {
	tg, err := x.tree.Resolve(h.Path)
	if err != nil {
		return nil, err
	}
	tg = x.spellings.Respell(tg)
	x.hunkTarget = append(x.hunkTarget, tg)
	// Keyed by resolved name, so "a.go", "./a.go", a symlink to it, a path
	// through a symlinked directory and, where the directory folds case, "A.go"
	// are one file, read once and written once (§3.5).
	if f, ok := x.index[tg.name]; ok {
		return f, nil
	}
	f := &file{target: tg, resolved: x.tree.ResolvesTo(tg), mode: createMode, eol: "\n"}
	// One open for the mode and the bytes, so they are the same file's: commit
	// and rollback write these bytes with this mode, and from two lookups by
	// name they could be two files'.
	fi, b, err := x.tree.ReadTarget(tg)
	switch {
	case err == nil && fi.IsDir():
		return nil, &PathRefusal{
			Path: h.Path, Root: x.tree.Shown(),
			Reason: "it is a directory, not a file",
		}
	case err == nil && notAFile(fi) != "":
		// Refused per hunk by requireState, so the batch's other failures are
		// reported beside it. Until 2026-10-06 a named pipe held load in its
		// open, and the mismatch beside it was never reported at all.
		f.notAFile = notAFile(fi)
	case err == nil:
		f.existed = true
		f.info = fi
		f.orig, f.cur = b, b
		f.mode = fi.Mode() & keptMode
		f.sum = sha256.Sum256(b)
		f.eol = dominantEOL(b)
	default:
		// Absent, or unreachable because a directory above it is a file.
		// Neither is an error here: whether its absence is legal is
		// requireState's call, per hunk, because create needs it absent and
		// the rest need it present. A file in the way is refused there too,
		// so it is reported beside the batch's other failures. Until
		// 2026-09-21 it aborted load as exit 5, printing a syscall and hiding
		// every other failure in the batch.
		if shown, name, ok := x.tree.FileAbove(tg); ok {
			f.inFile, f.inFileName = shown, name
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	x.index[tg.name] = f
	x.files = append(x.files, f)
	return f, nil
}

// createMode is the mode of a file @@ create makes, before the umask. §6.6 does
// not say, and 0644 before umask is the only sane default. A created shell
// script wants 0755 and the format has no way to ask; if that turns out to
// matter, the directive grammar has room for a suffix.
//
// The umask is applied by the kernel, at the open in CreateAtomic. Until
// 2026-10-06 this was set with a chmod after it, which the umask does not
// filter, so "before umask" was true of the comment and not of the file.
const createMode fs.FileMode = 0o644

// keptMode is the part of a file's mode that load records, the check compares
// and every rewrite puts back: the permission bits, and setuid, setgid and
// sticky, which is what a chmod sets and what §6.1 means by "the original
// mode". Until 2026-10-07 it was Perm(), which in Go is the nine permission
// bits alone, so every rewrite dropped the other three, including a rollback
// that reported the file back with the same bytes and mode. keepOwner decides
// which of setuid and setgid the rewritten file may keep.
const keptMode = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

// Validate walks the hunks in order, applying each in memory against the file
// as previous hunks have left it (§6.1 step 3, §3.5). Nothing is written.
//
// A hunk that fails marks its file, and every later hunk against that file is
// reported skipped rather than failed. If hunk 2 was going to create the text
// hunk 3 matches, hunk 3's failure is not information, it is noise, and an
// agent that tries to fix both wastes the round trip this tool exists to save.
// Hunks against other files are still evaluated and still reported.
func (x *Txn) Validate(p *Patch) []Failure {
	var failures []Failure
	diagnosed := 0
	// Every file the batch deletes, for the one refusal that has to say so: a
	// create under a file on disk that the batch also deletes.
	deletes := map[string]bool{}
	for i, h := range p.Hunks {
		if h.Op == OpDelete {
			deletes[x.hunkFile[i].target.name] = true
		}
	}
	for i, h := range p.Hunks {
		n := i + 1
		f := x.hunkFile[i]
		if tg := x.hunkTarget[i]; h.Op == OpDelete && tg.named {
			// Resolving the link is what lets a write go through it (§6.5),
			// and a delete resolved the same way removed the file it leads to
			// and left the link, reporting the link's name as deleted. A link
			// is not hunk's to remove, and the file it leads to was not named,
			// so both ways out are left to the agent. Until 2026-10-06 the
			// destination was deleted.
			f.failedAt = n
			failures = append(failures, Failure{
				Hunk: n, Path: h.Path, PatchLine: h.Line,
				// The destination is in the reason rather than in Resolved,
				// because it is half of the remedy and has to come before it.
				Refusal: (&PathRefusal{
					Path: h.Path, Root: x.tree.Shown(),
					Reason: "it is a symlink to " + tg.name + ", and hunk deletes files, not links; " +
						"name " + tg.name + " to delete that file, or remove the link outside hunk",
				}).Detail(),
			})
			// Later hunks are classified against the batch as written, so a
			// create after it is skipped rather than told to delete first.
			x.applyWhole(f, h)
			continue
		}
		if err := requireState(f, h, x.tree.Shown(), deletes[f.inFileName]); err != nil {
			// Load's classification is per hunk, because the same path can be
			// legally absent for one hunk and present for the next.
			f.failedAt = n
			failures = append(failures, Failure{
				Hunk: n, Path: h.Path, PatchLine: h.Line,
				Refusal: err.Detail(),
			})
			continue
		}
		if f.failedAt != 0 {
			failures = append(failures, Failure{
				Hunk: n, Path: h.Path, PatchLine: h.Line, SkippedAfter: f.failedAt,
			})
			continue
		}
		if h.Op == OpRegex {
			// What a pattern rewrote is not followed, and a patch that holds
			// one has no inverse for a kept carriage return to be lost from.
			f.kept = nil
			if fail := x.validateRegex(n, h, f, &diagnosed); fail != nil {
				f.failedAt = n
				failures = append(failures, *fail)
			}
			continue
		}
		if h.Op != OpReplace {
			// Neither is followed past a whole-file hunk. A delete, an append
			// and a prepend have no inverse, and a create replaces the text a
			// kept or taken line ending was in, as a delete takes it out.
			f.kept = nil
			if h.Op == OpCreate || h.Op == OpDelete {
				f.taken = nil
			}
			before, applied := f.cur, f.applied
			x.applyWhole(f, h)
			if h.Op == OpCreate {
				f.createdBy = n
			}
			if x.recordEdits() && f.applied > applied {
				x.edits = append(x.edits, edit{n: n, h: h, f: f, before: before})
			}
			continue
		}
		old := x.convert(h.Old, f.eol)
		found := bytes.Count(f.cur, old)
		// The count is left to right and skips what it has passed, and under
		// --eol auto it sees only the copies in the file's dominant ending, so
		// it can be right about what it saw and still have missed a copy. Then
		// whichever copies it did see, editing them is a guess (§3.4), and
		// that is refused however many the hunk claimed.
		missed := x.missed(f.cur, h.Old, old, found)
		if found != h.Count || missed != nil {
			f.failedAt = n
			fail := Failure{
				Hunk: n, Path: h.Path, PatchLine: h.Line,
				Expected: h.Count, Found: found,
			}
			if missed != nil {
				fail.Found = missed.Found
			}
			// §7.2 caps diagnosis at ten hunks per batch. Beyond that the
			// failure is still reported; only the near-miss block is dropped,
			// because a diagnostic that blows the context window is a worse
			// failure than no diagnostic.
			if diagnosed < diagnoseLimit {
				diagnosed++
				switch {
				case missed != nil:
					fail.Near = missed
				case found == 0:
					fail.Near = Diagnose(old, f.cur, x.opt.context())
				default:
					fail.Near = DiagnoseTooMany(old, f.cur)
				}
				// Validation writes nothing, so the file on disk is still the
				// one loaded. Any hunk that already changed it in memory has
				// shifted the line numbers away from what the agent can see.
				fail.Near.Shifted = f.applied
			}
			failures = append(failures, fail)
			continue
		}
		repl := x.convert(h.New, f.eol)
		// Under --eol auto no copy is edited that old misreads, a CRLF line
		// ending where old has a carriage return and a line break (#170), nor
		// one whose replacement would part a CRLF's two bytes (#122), or join a
		// carriage return to a newline that did not follow it (#126). Each
		// diagnosis is attached past §7.2's cap as well: it prints no span to
		// fill a context window, and without it the failure would read
		// "expected 1 occurrence, found 1".
		if x.opt.EOL != EOLStrict {
			crlfFault := DiagnoseMisreadCRLF(f.cur, old, h.Count, f.eol)
			if crlfFault == nil {
				crlfFault = DiagnoseSplitCRLF(f.cur, old, repl, h.Count)
			}
			if crlfFault == nil {
				crlfFault = DiagnoseJoinedCRLF(f.cur, old, repl, h.Count, f.eol)
			}
			if crlfFault != nil {
				f.failedAt = n
				crlfFault.Shifted = f.applied
				failures = append(failures, Failure{
					Hunk: n, Path: h.Path, PatchLine: h.Line,
					Expected: h.Count, Found: found, Near: crlfFault,
				})
				continue
			}
		}
		next := bytes.Replace(f.cur, old, repl, h.Count)
		// A hunk whose new text equals its old text matched, and changed
		// nothing. Rewriting the file anyway would move its mtime and
		// invalidate a build cache for no reason, so it does not count as a
		// change and the file is not listed in the diffstat. It is warned of
		// instead (#118).
		if bytes.Equal(next, f.cur) {
			x.noteNoChange(n, h, f)
		} else {
			if x.opt.EOL != EOLStrict {
				f.trackKept(n, old, repl, h.Count)
			}
			f.changed = true
			f.applied++
			// The file's lines the replacement changed, per occurrence
			// (counts.go, #111): an "@@ old x2" that rewrites two lines
			// changed two lines, and one that rewrites two words on one line
			// changed one.
			a, r := replaceCounts(f.cur, old, repl, h.Count)
			f.added += a
			f.removed += r
			x.noteSlips(n, h, f, old, repl, next)
			if x.recordEdits() {
				x.edits = append(x.edits, edit{n: n, h: h, f: f, old: old, repl: repl, at: copiesAt(f.cur, old, h.Count)})
			}
		}
		f.cur = next
	}
	// A path conflict is a property of the final state, and so is a file's
	// line ending, which says whether a taken one is refused. Both can only
	// be found once the walk is over, and their failures join the others in
	// hunk order.
	if late := append(x.pathConflicts(p), x.takenCRLFs(p)...); len(late) > 0 {
		failures = append(failures, late...)
		sort.SliceStable(failures, func(i, j int) bool { return failures[i].Hunk < failures[j].Hunk })
	}
	return failures
}

// pathConflicts refuses a batch that needs one path to be both a file and a
// directory: a create inside a path the batch creates as a file, in either
// order. Both paths are absent at load, so requireState passes them and so does
// the check. Until the nightly fuzz sweep found it (issue #11), commit wrote the
// first, failed on the second, and left the first behind.
//
// It reads the final state, as commit does (§6.6), so a file created and then
// deleted is no obstacle to a directory in its place. Only creates can
// conflict: a path under a file on disk fails at load, and a path that is a
// directory on disk is refused there. A file whose own hunks failed takes no
// part, because the delete that would have removed the conflict may be among
// the hunks skipped after it.
//
// The later hunk of a pair is reported, naming the earlier, and a hunk in
// several conflicts names the earliest. Each created path looks its ancestors
// up in a set, so the cost is the batch's total path depth, not the square of
// its file count.
func (x *Txn) pathConflicts(p *Patch) []Failure {
	created := map[string]*file{}
	for _, f := range x.files {
		if f.failedAt == 0 && f.finalOp() == "create" {
			created[f.target.name] = f
		}
	}
	type conflict struct {
		with   int  // the earlier hunk
		inside bool // the reported path is inside the file that hunk creates
	}
	byHunk := map[int]conflict{}
	for _, f := range x.files {
		if created[f.target.name] != f {
			continue
		}
		for d := filepath.Dir(f.target.name); ; d = filepath.Dir(d) {
			if outer, ok := created[d]; ok {
				n, c := f.createdBy, conflict{with: outer.createdBy, inside: true}
				if outer.createdBy > f.createdBy {
					n, c = outer.createdBy, conflict{with: f.createdBy}
				}
				if seen, ok := byHunk[n]; !ok || c.with < seen.with {
					byHunk[n] = c
				}
			}
			if filepath.Dir(d) == d {
				break
			}
		}
	}

	hunks := make([]int, 0, len(byHunk))
	for n := range byHunk {
		hunks = append(hunks, n)
	}
	sort.Ints(hunks)
	failures := make([]Failure, 0, len(hunks))
	for _, n := range hunks {
		c := byHunk[n]
		h, other := p.Hunks[n-1], p.Hunks[c.with-1]
		reason := fmt.Sprintf("hunk %d creates %s inside it, so it cannot also be a file", c.with, other.Path)
		if c.inside {
			reason = fmt.Sprintf("it is inside %s, which hunk %d creates as a file", other.Path, c.with)
		}
		refusal := &PathRefusal{Path: h.Path, Root: x.tree.Shown(), Reason: reason}
		failures = append(failures, Failure{
			Hunk: n, Path: h.Path, PatchLine: h.Line,
			Refusal: refusal.Detail(),
		})
	}
	return failures
}

// applyWhole performs the four ops that do not match text (§6.6). None of them
// can fail against the file's contents, so none produces a Failure: whether the
// path may be created or deleted is requireState's call, already made.
func (x *Txn) applyWhole(f *file, h Hunk) {
	eol := []byte(f.eol)
	before := f.cur
	switch h.Op {
	case OpCreate:
		// §6.4 converts a payload to the file's dominant ending, and a file
		// that does not exist yet has none to convert to. So the payload is
		// written exactly as given and the new file's ending is sampled from
		// it, falling back to LF when it has no newline at all.
		//
		// Converting first, as an earlier draft did, normalized every created
		// file to LF and made this sampling a no-op: a CRLF payload created an
		// LF file, and a later append to it then used the wrong seam byte. A
		// mutation check found it, by surviving.
		f.cur = x.created(h.Body)
		f.deleted = false
		f.created = true
		f.eol = dominantEOL(f.cur)
		// These two sums stand only for an overwrite, a delete and then a
		// create of a file that exists, which commits as a modify: every line
		// removed and every line added, as the patch said. A file that ends
		// created or deleted is counted from its bytes by result (#111).
		f.added += lineCount(f.cur)

	case OpDelete:
		f.removed += lineCount(f.cur)
		f.deleted = true
		f.cur = nil

	case OpAppend:
		// The seam: a weld happens when the text on the left of it does not end
		// in a newline, which for append is the file (§3.3). The inserted byte
		// is recorded so the report can say it happened.
		//
		// The three newline checks in this function ask whether text ends in
		// \n, which is what §3.3 says, and add the file's ending when it does
		// not. Until 2026-09-21 they asked whether it ended in the file's
		// ending, so a CRLF file whose last line ended in a bare \n, or a
		// payload under --eol strict, got a second newline: a blank line
		// nobody wrote.
		base := f.cur
		if len(base) > 0 && !bytes.HasSuffix(base, lf) {
			base = append(append([]byte{}, base...), eol...)
			f.seamAdded = true
		}
		body := x.convert(h.Body, f.eol)
		// And the far end: §3.3 never gives a payload a trailing newline, and
		// this payload is the new end of the file, so without this the default
		// spelling leaves the file unterminated. It did for every append in the
		// field until 2026-09-21. This byte is not reported. Append adds whole
		// lines, as cat >> with a heredoc does, so the caller can predict it
		// from the patch alone. The seam byte depends on the file, which is
		// why that one is reported.
		if len(body) > 0 && !bytes.HasSuffix(body, lf) {
			body = endedLine(body, eol)
		}
		f.cur = append(append([]byte{}, base...), body...)
		f.added += lineCount(body)
		// Ending the file's last line changed it, as git counts it (#111).
		if len(base) > len(before) {
			f.added++
			f.removed++
		}

	case OpPrepend:
		// The mirror: for prepend the text on the left of the seam is the
		// payload, and §3.3 never gives a payload a trailing newline, so
		// without this it would weld by default. Not reported, since
		// 2026-09-22: the newline is the payload's own and predictable from
		// the patch, as the one append gives the end of its payload is, and
		// reporting it put "(added a final newline)" on every prepend.
		body := x.convert(h.Body, f.eol)
		if len(body) > 0 && !bytes.HasSuffix(body, lf) {
			body = endedLine(body, eol)
		}
		f.cur = append(append([]byte{}, body...), f.cur...)
		f.added += lineCount(body)
	}
	// An append or prepend that leaves every byte as it was changed nothing,
	// like a replace whose new text equals its old: counting it would rewrite
	// the file, move its mtime and list it as "M +0 -0". Create and delete
	// count regardless, since an overwrite with the same bytes can still
	// change the mode.
	if (h.Op == OpAppend || h.Op == OpPrepend) && bytes.Equal(before, f.cur) {
		return
	}
	f.changed = true
	f.applied++
}

// endedLine is body with eol after it, in a slice of its own. Under --eol
// strict convert hands back the payload itself, a slice of the patch's text
// or of whatever the caller built the hunk from, and appending to it in
// place wrote the ending into the caller's bytes past the payload's end: in
// the CLI the newline after it and the next directive's first byte, after
// the parse, so nothing showed; in a fuzz target, another of its inputs,
// which FuzzInverseToUndoesTheBatch found on main on 2026-11-09. The capacity
// is cut to the length so that the append always copies.
func endedLine(body []byte, eol []byte) []byte {
	return append(body[:len(body):len(body)], eol...)
}

// finalOp is what commit does for this path: the batch's final state, not the
// sequence that produced it (§6.6). An empty string means the batch ends up
// changing nothing here.
func (f *file) finalOp() string {
	switch {
	case !f.existed && f.deleted:
		return "" // created and then deleted in one batch: touch nothing
	case f.deleted:
		return "delete"
	case !f.existed:
		return "create"
	case f.changed:
		return "modify"
	}
	return ""
}

// Check re-reads every target and compares it to what load read (§6.1 step 4):
// the hash, and since 2026-10-06 the file's identity and mode, which commit
// writes back. Any difference is exit 6 with nothing written: something else
// is writing the tree. This closes the concurrent-writer window to
// microseconds; §6.2 says plainly that it does not eliminate it, and no lock
// file is used.
func (x *Txn) Check() error {
	for _, f := range x.files {
		if !f.existed {
			// A path that was absent at load has no hash to compare. The guard
			// is that it is still absent: a second writer creating it between
			// load and commit is exactly the case exit 6 exists for, and
			// create would otherwise overwrite it.
			//
			// Asked with Lstat, so a symlink is something there however its
			// destination reads. Until 2026-10-07 Stat followed it, a dangling
			// or looping link read as absent, and commit renamed a regular file
			// over it, which §6.5 says hunk never does. An error that is not
			// ENOENT, a directory above it hunk cannot read, is left for commit
			// to meet at the same place and report.
			if _, err := x.tree.lstat(f.target.name); err == nil {
				return &ChangedError{Path: f.target.Orig(), Resolved: f.resolved}
			}
			continue
		}
		// The same bytes are not enough. Commit writes them with the mode load
		// recorded, so the file at the name has to be the one load read and
		// still have that mode: another file put there with the same bytes,
		// or a chmod since load, is a second writer too, and committing would
		// silently undo it. Until 2026-10-07 this compared Perm(), so a chmod
		// of setuid, setgid or sticky passed and was undone.
		fi, b, err := x.tree.ReadTarget(f.target)
		if err != nil || sha256.Sum256(b) != f.sum ||
			!os.SameFile(fi, f.info) || fi.Mode()&keptMode != f.mode {
			return &ChangedError{Path: f.target.Orig(), Resolved: f.resolved}
		}
	}
	return nil
}

// Commit writes each changed file once (§6.1 step 5), through Tree.WriteAtomic
// so a symlinked target is written through rather than replaced (§6.5).
func (x *Txn) Commit() error {
	for _, f := range x.files {
		if err := x.commit(f); err != nil {
			// Undo what this commit wrote, decided 2026-09-21: a write that
			// fails part-way, a full disk or a name the filesystem refuses, used
			// to leave every file before it written, deletes included. The hash
			// check stays on, because the verify has not run, so a file that
			// changed since commit wrote it is somebody else's and is named
			// rather than overwritten. A crash cannot be undone this way: the
			// process has to be alive (§6.2).
			restored, notRestored, _, _ := x.Rollback(false)
			return &CommitError{
				Path: f.target.Orig(), Resolved: f.resolved, Op: f.finalOp(), Err: cause(err),
				Restored: restored, NotRestored: notRestored,
			}
		}
	}
	return nil
}

// commit writes one file's final state and marks it committed once it is on
// disk, which is what Rollback undoes.
func (x *Txn) commit(f *file) error {
	switch f.finalOp() {
	case "delete":
		f.pathDirs = x.tree.dirsOn(f.target)
		if err := x.tree.Remove(f.target); err != nil {
			return err
		}
	case "create":
		made, err := x.tree.MkdirAll(f.target)
		f.madeDirs = made // recorded even on failure, so rollback unwinds what was made
		if err != nil {
			return err
		}
		f.pathDirs = x.tree.dirsOn(f.target)
		if err := x.tree.CreateAtomic(f.target, f.cur, createMode); err != nil {
			return err
		}
		f.wrote = sha256.Sum256(f.cur)
	case "modify":
		// An overwrite, a delete then a create of one path, is a modify too,
		// and keeps the mode the file had (§6.6).
		f.pathDirs = x.tree.dirsOn(f.target)
		if err := x.tree.WriteAtomic(f.target, f.cur, f.mode, f.info); err != nil {
			return err
		}
		f.wrote = sha256.Sum256(f.cur)
	default:
		return nil
	}
	f.committed = true
	return nil
}

// A CommitError is a write that failed part-way through commit. Commit has
// already put back what it wrote before it (§6.2), so the tree is as it was,
// unless NotRestored names a file it could not put back. It is exit 5 either
// way: the tree is fine or the message says where it is not.
type CommitError struct {
	Path        string // as the patch wrote it
	Resolved    string // where it led, when that is another name (§6.5)
	Op          string // "create", "modify" or "delete"
	Err         error  // the cause, without the syscall and the temp file's name
	Restored    int
	NotRestored []NotRestored
}

func (e *CommitError) Error() string {
	verb := map[string]string{"create": "creating", "modify": "writing", "delete": "deleting"}[e.Op]
	msg := fmt.Sprintf("%s %s failed: %v; ", verb, withResolved(e.Path, e.Resolved), e.Err)
	written := e.Restored + len(e.NotRestored)
	switch {
	case len(e.NotRestored) > 0:
		return msg + fmt.Sprintf("%d of the %s written before it could not be put back",
			len(e.NotRestored), count(written, "file"))
	case written == 1:
		return msg + "the file written before it was put back, so nothing was written"
	case written > 1:
		return msg + fmt.Sprintf("the %d files written before it were put back, so nothing was written", written)
	}
	return msg + "nothing was written"
}

func (e *CommitError) Unwrap() error { return e.Err }

// cause strips the operation and the paths from a filesystem error. The path
// in a failed rename is a temp file's, ".hunk-2wmz7zih4mhgx.tmp", which names
// nothing the caller wrote; CommitError names the file instead.
func cause(err error) error {
	var le *os.LinkError
	if errors.As(err, &le) {
		return le.Err
	}
	var pe *fs.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// exitStatus is the status a shell would report: the exit code, or 128 plus
// the signal when the command was killed by one, which is what --try exits
// with (§4.1). A command sh runs and a signal kills already comes back from sh
// as 128 plus the signal; this is for when sh itself is the one killed.
func exitStatus(e *exec.ExitError) int {
	if ws, ok := e.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return e.ExitCode()
}

// A Stop is what ends a --verify or --try command before it ends itself: a
// timeout, a signal to hunk, or neither. A nil Signals never fires.
type Stop struct {
	Timeout time.Duration
	Signals <-chan os.Signal
}

// verifyGrace is how long a command's process group has to go after the signal
// that ends it, before SIGKILL; verifyWaitDelay is how long hunk goes on
// reading the command's output once sh has exited. Variables so that a test
// can shorten them; nothing else sets them.
var (
	verifyGrace     = 5 * time.Second
	verifyWaitDelay = 5 * time.Second
)

// RunVerify is phase 6 (§6.1 step 6): run cmd via sh -c with cwd root and
// capture combined output.
//
// A command that cannot start is not a failed verify. Exit 3 means the verify
// ran and said no; a missing shell means nothing was verified at all, and
// reporting that as "the tests failed" would be a lie about the tree. That case
// returns an error, which the CLI maps to exit 5.
//
// Until 2026-10-06 this waited for as long as the command ran and for as long
// as anything held its output open, and a signal killed hunk where it stood:
// the batch stayed applied, --try's included, and the command ran on. Now
// stop can end it, by --timeout or by a signal to hunk, and either way the
// command's whole process group goes with it (end). And sh exiting is the end
// of the command even when something it started still holds the pipe, a
// server a test started for instance: hunk reads on for verifyWaitDelay and
// then stops, and the report says so. That process is left running, because a
// command that exits normally may have started it on purpose.
//
// The pipe is hunk's own rather than one exec makes, which is what lets it be
// cut whatever the command's status: exec.Cmd.WaitDelay does the same and
// reports it only when the command succeeded.
//
// env is added to hunk's own environment, a variable in both taking env's
// value: under --each --measure, which entry and round the run is (#154).
func RunVerify(command, root string, tailLines int, stop Stop, env ...string) (*Verify, error) {
	v := &Verify{Ran: true, Command: command}
	cmd := exec.Command("sh", "-c", command)
	cmd.Dir = root
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	ownGroup(cmd)
	start := time.Now()
	r, w, err := os.Pipe()
	if err == nil {
		cmd.Stdout, cmd.Stderr = w, w
		err = cmd.Start()
		// The command holds its own copies now. Holding this one too would keep
		// the pipe open after everything the command started had exited.
		_ = w.Close()
	}
	// exited is how the command ended, and a command that could not start, for
	// want of a pipe or of sh, ended there: it is reported below where a Wait
	// that failed would be. A nil r, when the pipe could not be made, reads as
	// an error at once, which ends the copy.
	exited := make(chan error, 1)
	if err != nil {
		exited <- err
	} else {
		go func() { exited <- cmd.Wait() }()
	}
	var out bytes.Buffer
	read := make(chan struct{})
	go func() {
		_, _ = io.Copy(&out, r)
		close(read)
	}()

	// A command that never started has nothing to stop, so neither the timeout
	// nor a signal is waited on: the select picks among ready cases at random,
	// and either one would have had end signal a process that does not exist.
	var timeout <-chan time.Time
	signals := stop.Signals
	if err != nil {
		signals = nil
	} else if stop.Timeout > 0 {
		t := time.NewTimer(stop.Timeout)
		defer t.Stop()
		timeout = t.C
	}
	var waitErr error
	select {
	case waitErr = <-exited:
	case <-timeout:
		v.TimedOut = stop.Timeout
		waitErr = end(cmd.Process, syscall.SIGTERM, exited)
	case sig := <-signals:
		v.Signal = sig
		waitErr = end(cmd.Process, sig, exited)
	}
	v.Seconds = time.Since(start).Seconds()

	// What closing the read end does to the copy is how exec stops its own
	// copies after WaitDelay, on every platform.
	select {
	case <-read:
	case <-time.After(verifyWaitDelay):
		v.Cut = true
		_ = r.Close()
		<-read
	}
	_ = r.Close()

	var exitErr *exec.ExitError
	switch {
	case waitErr == nil:
		v.OK = v.TimedOut == 0 && v.Signal == nil
	case errors.As(waitErr, &exitErr):
		v.OK = false
		v.Status = exitStatus(exitErr)
	default:
		return nil, waitErr
	}

	lines := strings.Split(strings.TrimRight(out.String(), "\n"), "\n")
	if len(lines) == 1 && lines[0] == "" {
		lines = nil
	}
	v.TotalLines = len(lines)
	v.Tail = tailOf(lines, tailLines)
	return v, nil
}

// end stops a command that is still running: sig to its whole process group,
// then SIGKILL to whatever of the group is left after verifyGrace. It returns
// what Wait said about sh.
func end(p *os.Process, sig os.Signal, exited <-chan error) error {
	signalGroup(p, sig)
	deadline := time.NewTimer(verifyGrace)
	defer deadline.Stop()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	var err error
	gone := false
	for {
		select {
		case err = <-exited:
			gone, exited = true, nil
		case <-tick.C:
		case <-deadline.C:
			killGroup(p)
			if !gone {
				err = <-exited
			}
			return err
		}
		if gone && !groupAlive(p) {
			return err
		}
	}
}

// Rollback is phase 7 (§6.3). It restores each file this transaction wrote,
// after checking that the file on disk is still the one it wrote.
//
// The hash comparison is the design. A file that still hashes to what commit
// left is restored. A file that does not was rewritten by something after hunk
// wrote it, and there are two possibilities the tool cannot tell apart: a
// formatter run by --verify, or a second agent working the same tree.
//
// By default such a file is left alone and named, because silently reverting
// another writer's work is the one behaviour that would make this tool
// dangerous. mayFormat is the caller asserting the first case: that the verify
// command is expected to rewrite files and nothing else is writing the tree.
//
// A file the verify deleted counts as differing. Restoring it could not discard
// anybody's work, but the tool cannot tell a formatter's cleanup from a
// deliberate removal, which is the whole reason the default refuses.
//
// Except a file this transaction created. Rolling a create back means the path
// is absent, and it is, so a created file that is gone is rolled back under
// either flag, decided 2026-09-21. Until then it was exit 4 on a tree exactly as
// it was before, with a message calling a missing file "something else". gone
// names those files: something other than hunk removed them, and the report
// says so without calling the tree inconsistent.
//
// A file that holds its original bytes again is put back as one still holding
// hunk's would be, under either flag, decided 2026-10-20 (#106). A command that
// wrote it back as it was, a lint's --fix undoing what the patch made stale or
// a checkout recreating a file the batch deleted, left nothing of its own in
// it to discard. Until then that was exit 4 on a tree exactly as it was, and
// under --each it stopped the run. The restore still writes, so the mode comes
// back with the bytes (§6.6): a recreated file has the umask's.
//
// Every step asks what stands at the name before acting on it, with Lstat, and
// leaves anything that is not what hunk left there. Until 2026-10-07 it asked
// through symlinks: a create's removal read a link's destination and removed
// the link, a delete's restore and a modify's restore renamed a regular file
// over a link the verify had put there, and a link of any kind to nothing read
// as a file already gone.
func (x *Txn) Rollback(mayFormat bool) (restored int, notRestored []NotRestored, gone []string, left []LeftDir) {
	for _, f := range x.files {
		op := f.finalOp()
		if op == "" || !f.committed {
			continue
		}
		// Every directory on the way first. A name is walked again here, after
		// the verify, and through whatever the verify left: until 2026-10-07 a
		// directory it had swapped for a link was followed, and the original
		// written, created or removed wherever the link led, at exit 3.
		if dir, state := x.pathChanged(f); dir != "" {
			if op == "create" && state == "is gone" {
				// Nothing can be at the name with a directory above it gone,
				// which is what rolling a create back leaves.
				gone = append(gone, f.target.Orig())
				restored++
				continue
			}
			did := map[string]string{"create": "created it in", "delete": "deleted it from", "modify": "wrote it in"}[op]
			after := "so hunk wrote nothing there."
			if op == "create" {
				after = "so hunk did not look for it there."
			}
			notRestored = append(notRestored, NotRestored{
				Path: f.target.Orig(), Resolved: f.resolved,
				Reason: fmt.Sprintf("%s, the directory hunk %s, %s,\n%s", dir, did, state, after),
			})
			continue
		}
		// What stands at the name now. Only ENOENT says nothing does: any other
		// error leaves the step below to meet it and say so.
		fi, lerr := x.tree.lstat(f.target.name)
		there := lerr == nil
		if op == "create" {
			// Rollback of a create removes the file. The directories its
			// commit made go after every file is back, in removeMadeDirs.
			if errors.Is(lerr, fs.ErrNotExist) {
				gone = append(gone, f.target.Orig())
				restored++
				continue
			}
			if there && !fi.Mode().IsRegular() {
				notRestored = append(notRestored, NotRestored{
					Path: f.target.Orig(), Resolved: f.resolved,
					Reason: fmt.Sprintf("hunk created it as a file, and it is now %s, which hunk did not make,\n"+
						"so hunk left it.", kindOf(fi)),
				})
				continue
			}
			if !mayFormat {
				now, err := x.tree.ReadFile(f.target)
				if err != nil || sha256.Sum256(now) != f.wrote {
					notRestored = append(notRestored, NotRestored{
						Path: f.target.Orig(), Resolved: f.resolved,
						Reason: fmt.Sprintf("hunk created it and wrote %s; it is now something else,\n"+
							"so removing it could discard somebody's work.\n"+
							"--verify-may-format says the verify command is expected to rewrite files.",
							shortHash(f.wrote)),
					})
					continue
				}
			}
			if err := x.tree.Remove(f.target); err != nil {
				notRestored = append(notRestored, NotRestored{
					Path: f.target.Orig(), Resolved: f.resolved, Reason: "It could not be removed: " + err.Error(),
				})
				continue
			}
			restored++
			continue
		}
		if op == "delete" {
			// Rollback of a delete restores bytes and mode (§6.6). If something
			// put a file back at that path, it is not hunk's to overwrite, and
			// a symbolic link is not overwritten under either flag: restoring
			// would replace it with a regular file, which §6.5 says hunk never
			// does, and no formatter makes one.
			if there && fi.Mode()&fs.ModeSymlink != 0 {
				notRestored = append(notRestored, NotRestored{
					Path: f.target.Orig(), Resolved: f.resolved,
					Reason: "hunk deleted it and something has since put a symbolic link there,\n" +
						"so restoring would replace that link with a file.",
				})
				continue
			}
			if !mayFormat && there && !(fi.Mode().IsRegular() && x.holdsOriginal(f)) {
				notRestored = append(notRestored, NotRestored{
					Path: f.target.Orig(), Resolved: f.resolved,
					Reason: "hunk deleted it and something has since created it there,\n" +
						"so restoring would overwrite that.\n" +
						"--verify-may-format says the verify command is expected to do that.",
				})
				continue
			}
			if err := x.tree.WriteAtomic(f.target, f.orig, f.mode, f.info); err != nil {
				notRestored = append(notRestored, NotRestored{
					Path: f.target.Orig(), Resolved: f.resolved, Reason: "It could not be written: " + err.Error(),
				})
				continue
			}
			restored++
			continue
		}
		// A modify. Whatever is at the name now that is not a regular file is
		// not hunk's file, under either flag: writing the original back would
		// replace it.
		if there && !fi.Mode().IsRegular() {
			notRestored = append(notRestored, NotRestored{
				Path: f.target.Orig(), Resolved: f.resolved,
				Reason: fmt.Sprintf("hunk wrote %s there, and it is now %s, which hunk did not make,\n"+
					"so restoring would replace it with a file.", shortHash(f.wrote), kindOf(fi)),
			})
			continue
		}
		if !mayFormat {
			now, err := x.tree.ReadFile(f.target)
			if err != nil {
				notRestored = append(notRestored, NotRestored{
					Path: f.target.Orig(), Resolved: f.resolved,
					Reason: fmt.Sprintf("It is gone from disk, so something removed it after hunk\n"+
						"wrote %s there.\n"+
						"--verify-may-format says the verify command is expected to do that.",
						shortHash(f.wrote)),
				})
				continue
			}
			if sum := sha256.Sum256(now); sum != f.wrote && sum != f.sum {
				n := NotRestored{
					Path: f.target.Orig(), Resolved: f.resolved,
					Reason: fmt.Sprintf("Something rewrote it after hunk did, and restoring could\n"+
						"discard that work. hunk wrote %s; the file is now %s.\n"+
						"--verify-may-format says the verify command is expected to rewrite files.",
						shortHash(f.wrote), shortHash(sum)),
				}
				// What hunk wrote can still be taken back out of what is
				// there now, wherever the other writer left it be (#197).
				n.Undo, n.UndoErr = x.writeUndo(f)
				notRestored = append(notRestored, n)
				continue
			}
		}
		if err := x.tree.WriteAtomic(f.target, f.orig, f.mode, f.info); err != nil {
			notRestored = append(notRestored, NotRestored{
				Path: f.target.Orig(), Resolved: f.resolved,
				Reason: "It could not be written: " + err.Error(),
			})
			continue
		}
		restored++
	}
	left = x.removeMadeDirs()
	return restored, notRestored, gone, left
}

// holdsOriginal reports whether f's name holds the bytes load read, which
// rollback counts as nobody's work (#106). Asked only of a regular file: a
// named pipe would hold the read open.
func (x *Txn) holdsOriginal(f *file) bool {
	now, err := x.tree.ReadFile(f.target)
	return err == nil && sha256.Sum256(now) == f.sum
}

// pathChanged names the first directory on f's path that is not the one
// commit went through, shallowest first, and what it is now; "" when every one
// still is. Shallowest first is what keeps the walk honest: once a directory
// is a link, every name below it is somewhere else, and Lstat would answer
// about wherever that is.
func (x *Txn) pathChanged(f *file) (dir, state string) {
	for _, d := range f.pathDirs {
		shown := filepath.ToSlash(d.name)
		fi, err := x.tree.lstat(d.name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
			return shown, "is gone"
		case err != nil:
			return shown, "could not be checked (" + cause(err).Error() + ")"
		case fi.Mode()&fs.ModeSymlink != 0 || !fi.IsDir():
			return shown, "is now " + kindOf(fi)
		case !os.SameFile(fi, d.info):
			return shown, "is now another directory"
		}
	}
	return "", ""
}

// A LeftDir is a directory commit made that rollback left where it is, and
// what it is now: not empty, or no longer the directory hunk made. The batch's
// own changes are undone either way, so it is said, at exit 3, and is not a
// file left alone.
type LeftDir struct {
	Path  string // in this tree's terms, with slashes
	State string // "is not empty", "is now a symbolic link", ...
}

// kindOf names what fi is, for a message about something at a name that hunk
// did not put there.
func kindOf(fi fs.FileInfo) string {
	m := fi.Mode()
	switch {
	case m&fs.ModeSymlink != 0:
		return "a symbolic link"
	case m.IsDir():
		return "a directory"
	case m.IsRegular():
		return "a file"
	case notAFile(fi) != "":
		return notAFile(fi)
	}
	return "something else"
}

// removeMadeDirs removes every directory commit made that is empty now that
// the files are back (§6.6), and returns the ones it left.
//
// It runs once, after every file, rather than beside each create. Two creates
// can share a directory the first of them made, and until 2026-09-21 that
// directory was tried beside the first create's file, while it still held the
// second's, and never again: exit 3 said the tree was untouched, and the
// directory stayed.
//
// Reverse commit order is deepest first across creates as well as within one.
// MkdirAll makes only what is missing when it runs, and an earlier create has
// already made every ancestor of its own directories, so a later create never
// made an ancestor of an earlier one's.
//
// A directory is removed only while Lstat says it is the one MkdirAll made.
// Until 2026-10-07 it was removed by name, and the remove that takes an empty
// directory takes a file or a symbolic link as readily: the verify's file, or
// its link, standing where hunk's directory had been, was deleted under exit
// 3. One that will not go, for either reason, keeps every directory above it,
// since each of those holds it, and is named. One already gone does not: the
// directory above it may still be hunk's to remove, and until the same day it
// was left behind, empty.
func (x *Txn) removeMadeDirs() (left []LeftDir) {
	for _, f := range slices.Backward(x.files) {
	unwind:
		for _, d := range f.madeDirs {
			shown := filepath.ToSlash(d.Name)
			fi, err := x.tree.lstat(d.Name)
			switch {
			case errors.Is(err, fs.ErrNotExist):
				continue
			case err != nil:
				left = append(left, LeftDir{shown, "could not be checked (" + cause(err).Error() + ")"})
				break unwind
			case !fi.IsDir() || fi.Mode()&fs.ModeSymlink != 0:
				left = append(left, LeftDir{shown, "is now " + kindOf(fi)})
				break unwind
			case !os.SameFile(fi, d.Info):
				left = append(left, LeftDir{shown, "is now another directory"})
				break unwind
			}
			if err := x.tree.RemoveDir(d.Name); err != nil {
				state := "could not be removed (" + cause(err).Error() + ")"
				if names, rerr := x.tree.readDirNames(d.Name); rerr == nil && len(names) > 0 {
					state = "is not empty"
				}
				left = append(left, LeftDir{shown, state})
				break unwind
			}
		}
	}
	return left
}

// Applied is how many hunks actually changed something, for §5.3's first line:
// "applied 4 hunks, verify failed, rolled back 3 files". Hunks, not files, and
// not the size of the patch: a hunk whose new text equalled its old matched and
// changed nothing, and saying it was applied would overstate what the rollback
// has to undo.
func (x *Txn) Applied() int {
	n := 0
	for _, f := range x.files {
		n += f.applied
	}
	return n
}

// shortHash is what a message can carry without becoming unreadable. Enough to
// compare two by eye, which is the only thing it is for.
func shortHash(sum [sha256.Size]byte) string {
	return fmt.Sprintf("%x", sum[:6])
}

func (x *Txn) result(hunks int) *Result {
	r := &Result{Hunks: hunks}
	for _, s := range x.slips {
		if s.stands() {
			r.Slips = append(r.Slips, s.Slip)
		}
	}
	for _, f := range x.files {
		op := f.finalOp()
		if op == "" {
			continue
		}
		// A file the batch created is every line it ends with, and one it
		// deleted every line it had, whatever hunks came between (#111): a
		// create and then a replace in it is one new file, as git shows it,
		// not the sum of the two.
		added, removed := f.added, f.removed
		switch op {
		case "create":
			added, removed = lineCount(f.cur), 0
		case "delete":
			added, removed = 0, lineCount(f.orig)
		}
		r.Files = append(r.Files, FileResult{
			Path: f.target.Orig(), Resolved: f.resolved, Op: op, Added: added, Removed: removed,
			SeamAdded: f.seamAdded,
			// Read off the bytes the batch ends with, not the create's payload:
			// a later hunk can take the newline away or give it back, and a
			// delete then create commits as a modify.
			NoFinalNewline: f.created && len(f.cur) > 0 && !bytes.HasSuffix(f.cur, lf),
		})
	}
	return r
}

// convert applies --eol (§6.4). Under EOLStrict the payload is matched as
// given.
//
// Under auto, the payload of a patch whose every line ends in CRLF loses one
// trailing CR per line first, because there the CR is the patch's line
// terminator and not text. toEOL already folds a CR before an LF, so what this
// adds is the last line's: a payload never carries its final newline (§3.3),
// and the CR that came before it was left behind, alone, where no file has
// one. Against an LF file that byte was refused until 2026-10-06.
func (x *Txn) convert(b []byte, eol string) []byte {
	if x.opt.EOL == EOLStrict {
		return b
	}
	if x.crlfPatch {
		b = stripCR(b)
	}
	return toEOL(b, eol)
}

// created is a create's payload as the new file's bytes. §6.4 has no file to
// convert to, so the payload is written as given and the file's ending is
// sampled from it. A CRLF patch's payload under auto is its lines with CRLF
// endings: the CR is a terminator, as convert says, and the file it makes is
// CRLF, as the patch was. Written exactly as given, the blank line that gives a
// payload its final newline left a lone CR at the end of the file.
func (x *Txn) created(b []byte) []byte {
	if x.opt.EOL == EOLStrict || !x.crlfPatch {
		return append([]byte{}, b...)
	}
	return toEOL(stripCR(b), "\r\n")
}

var (
	cr   = []byte("\r")
	lf   = []byte("\n")
	crlf = []byte("\r\n")
)

// dominantEOL is the line ending the majority of the file's terminators use.
//
// A file with no newline at all is LF: there is no evidence either way, and LF
// is what a heredoc produces. A mixed file gets the majority, and the minority
// then stops matching; that is the argument for a "mixed line endings" cause in
// the near-miss report rather than for a different rule here.
func dominantEOL(b []byte) string {
	nCRLF := bytes.Count(b, crlf)
	nLF := bytes.Count(b, lf) - nCRLF
	if nCRLF > nLF {
		return "\r\n"
	}
	return "\n"
}

// toEOL rewrites b to use eol.
//
// It normalizes to LF first in both directions, which is what makes it
// idempotent: converting LF to CRLF on a payload that already uses CRLF would
// otherwise produce "\r\r\n". Probed, not assumed.
func toEOL(b []byte, eol string) []byte {
	norm := bytes.ReplaceAll(b, crlf, lf)
	if eol == "\n" {
		return norm
	}
	return bytes.ReplaceAll(norm, lf, crlf)
}

// missed reports the copies of a replace hunk's old that a count of n did not
// see, as the refusal to give, or nil when it saw them all. file is the file
// as the batch has left it, payload the old as the patch wrote it, and old
// the same converted for --eol.
//
// Two ways a copy goes unseen, both decided on 2026-10-06. Copies that overlap
// share bytes, so the count, which skips what it has passed, sees only the
// leftmost: "x\nx\n" is in "x\nx\nx\n" twice and counted once. And under --eol
// auto the payload is translated to the file's dominant ending before it is
// counted, so in a file with both endings an old that spans a line break
// misses its copies in the other one. Until that day both applied at exit 0
// to the copy the count happened to see.
//
// The checks cost nothing to a hunk that matches nowhere, and the scans stop
// at the first copy past n, so the common case pays for n+1 searches and the
// full count is taken only to refuse.
func (x *Txn) missed(file, payload, old []byte, n int) *Diagnosis {
	if n == 0 {
		return nil
	}
	if copiesPast(file, old, n) {
		return DiagnoseOverlap(old, file)
	}
	if x.opt.EOL == EOLStrict || !bytes.Contains(old, lf) || !mixedEndings(file) {
		return nil
	}
	if copiesPast(toEOL(file, "\n"), toEOL(payload, "\n"), n) {
		return DiagnoseMixedEndings(payload, file)
	}
	return nil
}

// copiesPast reports whether text holds more than n copies of pat, counting
// overlapping ones. It resumes one byte past each copy and stops at the first
// past n, so it makes at most n+1 searches, which between them read text once
// plus pat once per copy; and n copies of pat already fit in text without
// overlapping, so that is linear in text. No run of one repeated byte makes it
// quadratic, which an unbounded overlapping scan of this kind is.
func copiesPast(text, pat []byte, n int) bool {
	past, _ := countCopies(text, pat, n)
	return past
}

// countCopies is copiesPast with the number of searches it made, which is the
// cost its comment promises. A scan that forgot to stop allocates nothing more
// and changes no answer, so this is the only place a test can see it.
func countCopies(text, pat []byte, n int) (past bool, searches int) {
	if len(pat) == 0 {
		return false, 0
	}
	seen := 0
	for off := 0; ; {
		searches++
		i := bytes.Index(text[off:], pat)
		if i < 0 {
			return false, searches
		}
		seen++
		if seen > n {
			return true, searches
		}
		off += i + 1
	}
}

// mixedEndings reports whether b has both CRLF and bare LF line breaks.
func mixedEndings(b []byte) bool {
	n := bytes.Count(b, crlf)
	return n > 0 && bytes.Count(b, lf) > n
}

// lineCount is §5.1's diffstat unit: a run ending in a newline, plus a final
// run that does not, which is what git counts as a line.
func lineCount(b []byte) int {
	if len(b) == 0 {
		return 0
	}
	n := bytes.Count(b, lf)
	if b[len(b)-1] != '\n' {
		n++
	}
	return n
}
