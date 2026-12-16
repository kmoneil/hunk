package main

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// Every concession this suite makes to the platform it runs on, in one file, so
// that a reader can find all of them by opening one file rather than by
// grepping for runtime.GOOS.
//
// The suite tests real filesystem behaviour against a real filesystem on
// purpose: symlinks, modes, renames and permission failures are the subject,
// and a mock of os.Rename proves nothing about os.Rename. That decision is what
// makes running on three operating systems worth the minutes, and it is also
// what makes two of them disagree.

// native renders a slash-separated expectation for the running platform.
//
// Tree.toName returns OS-native separators because that is what it hands to
// os.Root, so on Windows an internal name is "sub\\in.txt". A patch always
// contains slashes, so the expectations are written with slashes and converted
// here rather than spelled twice.
//
// This form never reaches anybody: a report prints the path as the patch wrote
// it, which is Target.Orig and is compared without conversion in the same
// tests. If that ever stops being true, these conversions are the wrong fix and
// the separator is leaking into the product.
func native(p string) string { return filepath.FromSlash(p) }

// needsPOSIXPerms skips a test whose subject Windows does not have.
//
// Two kinds of test need it, and both are about permission bits rather than
// about hunk:
//
//   - a test that asserts a file mode survives a write. Windows has no POSIX
//     permission bits for it to survive, and every file reads back 0666.
//   - a test that forces a failure by removing permission from a directory.
//     On Windows chmod does not make a directory unreadable or unwritable, the
//     operation succeeds, and the assertion fires as though the guard under
//     test were missing when what is missing is the way of provoking it.
//
// Skipping is the honest option and it is narrower than it looks: what goes
// untested on Windows is the mode plumbing and the negative paths, not the
// transaction, the matching, the diagnosis or the rollback bookkeeping. The
// alternative was excluding Windows from CI, which would have made the same
// concession without recording it. See issue #1.
func needsPOSIXPerms(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no POSIX permission bits, and chmod does not restrict a directory: issue #1")
	}
}

// tookTime reports whether seconds is a time a copy can have been measured to
// take. Go's monotonic clock on Windows moves in timer ticks rather than
// nanoseconds, so copying a 4-byte file measured 0s there on 2026-11-05
// (TestIsolatedInJSON, "a --try"), where the assertion was "more than 0".
// Elsewhere a copy never measures 0, so 0 stays a failure; below 0 is one
// everywhere.
func tookTime(seconds float64) bool {
	if runtime.GOOS == "windows" {
		return seconds >= 0
	}
	return seconds > 0
}

// needsUmask skips a test that runs hunk under a umask it chooses. Windows has
// no umask and no POSIX bits for one to clear: a file is created writable or
// read-only, and that is all. The test sets the umask through sh, which Windows
// does not have either.
func needsUmask(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no umask, and no POSIX permission bits for one to clear")
	}
}

// needsSignals skips a test that kills a process with a signal to see how its
// exit is reported. Windows has no signal for "kill -9 $$" to send, and a
// process there always ends with an exit code.
func needsSignals(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows processes end with an exit code, not a signal")
	}
}

// needsGit skips a test that checks a count against git's own, where there is
// no git to ask. Every CI runner has one, so this is for a bare machine, not
// for a platform: what git counts as a line is the same everywhere.
func needsGit(t *testing.T) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("no git on PATH to compare the counts with")
	}
}

// needsMake skips a test that runs this repository's Makefile. Its recipes are
// POSIX shell and the developer workflow they serve runs on macOS and Linux;
// the Windows job tests the binary, and has neither make nor the sh the
// recipes are written for on its PATH by default.
func needsMake(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the Makefile is POSIX shell and is not part of the Windows job")
	}
}

// needsBash skips a test that runs a workflow's Linux step under bash, as
// Actions does on ubuntu-latest. The script is the subject, not the platform,
// and the Windows job has no bash it could be sure was the same one.
func needsBash(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a Linux workflow step is bash, and the Windows job is not where it runs")
	}
}

// makeFIFO makes a named pipe at name, or skips. Windows has no named pipes in
// a filesystem (its pipes live under \\.\pipe\, which no tree contains), so
// there is nothing for load to meet there. The mkfifo command rather than
// syscall.Mkfifo, which does not exist on Windows and would stop this file
// compiling there.
func makeFIFO(t *testing.T, name string) {
	t.Helper()
	needsNamedPipes(t)
	if out, err := exec.Command("mkfifo", name).CombinedOutput(); err != nil {
		t.Fatalf("mkfifo %s: %v: %s", name, err, out)
	}
}

// needsNamedPipes skips a test whose command makes a named pipe with mkfifo,
// for the reason makeFIFO gives.
func needsNamedPipes(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no named pipes in a filesystem")
	}
}

// needsUnixSocketFiles skips a test that binds a unix socket in the tree.
// Windows has AF_UNIX since 2018, as a reparse point, but whether os.Stat
// reports one as ModeSocket there has not been seen on a runner, and a row
// that asserted it would be asserting a guess.
func needsUnixSocketFiles(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("a unix socket file's mode on Windows has not been observed; see needsUnixSocketFiles")
	}
}

// needsDeviceFiles skips a test that links to /dev/null and /dev/zero. Windows
// has no device nodes in a filesystem; its NUL is a reserved name, which
// os.Root refuses and which no tree holds.
func needsDeviceFiles(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no /dev")
	}
}

// needsPOSIXNames skips a test whose subject is a file name Windows cannot
// hold. The skill's loop is tested against directory names carrying a line
// break and a literal backslash, because those are the two ways a name reached
// a patch through a glob; Windows refuses the first and reads the second as a
// separator, so the tree cannot be built there and there is nothing to inject.
func needsPOSIXNames(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows file names cannot hold a line break, and a backslash is a separator")
	}
}

// needsSymlinks skips a test of --isolated-link (#140) where this process
// cannot make a symbolic link to a directory, which Windows allows only to an
// account with the privilege or in developer mode. There hunk refuses the run
// at exit 5, which TestALinkThatCannotBeMadeEndsTheRun asserts everywhere by
// standing in a link that fails; what goes untested here is the link itself.
func needsSymlinks(t *testing.T) {
	t.Helper()
	dir := t.TempDir()
	if err := os.Symlink(dir, filepath.Join(dir, "probe")); err != nil {
		t.Skipf("this process cannot make a symbolic link to a directory: %v", err)
	}
}

// needsShellSymlinks skips a test whose verify command makes a symbolic link
// with ln -s. That is the realistic shape of a build rewiring a tree, and the
// rollback tests use it on purpose; but Git for Windows' ln -s copies the file
// or directory instead of linking it unless MSYS is set to ask for native
// links, so on Windows the verify would not make what the test is about.
func needsShellSymlinks(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Git for Windows' ln -s copies rather than links by default")
	}
}

// needsShellSwap skips a test that puts a symbolic link to the real sh first on
// PATH and has a command swap it mid-run for a file that cannot run, which is
// how a shell that starts the patches' commands and then cannot start the run
// after the last patch is reached. Windows finds sh.exe by its extension, and
// a link to Git for Windows' sh needs a privilege the runner does not grant;
// brokenShell, which fails from the start, is the half Windows does test.
func needsShellSwap(t *testing.T) {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("Windows finds sh.exe by its extension, and making the link needs a privilege")
	}
}

// brokenShell returns a directory to use as PATH in which exec.LookPath finds
// an sh that cannot run: garbage, marked executable where there is such a
// mark. It is how a verify command that is found and still cannot start is
// reached, which is what hunk's rollback is the backstop for when the check
// for sh before writing passes. Windows finds a program by its extension, not
// a mode bit, so there it is sh.exe.
func brokenShell(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	name := "sh"
	if runtime.GOOS == "windows" {
		name = "sh.exe"
	}
	must(t, os.WriteFile(filepath.Join(dir, name), []byte("not a program\n"), 0o755))
	return dir
}

// assertMode checks a mode on the platforms that have one: the permission bits
// and setuid, setgid and sticky, everything a chmod sets. Until 2026-10-07 it
// compared Perm(), which leaves those three out, so no test could see a rewrite
// drop them, and every rewrite did.
//
// Preferred over needsPOSIXPerms wherever the mode is one assertion inside a
// test that checks other things too: skipping the whole test to skip one line
// would take the write cycle and the read-back with it, and those work
// everywhere.
func assertMode(t *testing.T, got fs.FileMode, want fs.FileMode) {
	t.Helper()
	if runtime.GOOS == "windows" {
		return // no POSIX permission bits to assert; see needsPOSIXPerms
	}
	if got := got & chmodBits; got != want {
		t.Errorf("mode %v, want %v", got, want)
	}
}

// chmodBits is what assertMode compares. Spelled out here rather than taken
// from the code under test, so that a mistake in the code's set is not made
// in the test's too.
const chmodBits = fs.ModePerm | fs.ModeSetuid | fs.ModeSetgid | fs.ModeSticky

// withSpecialMode gives the file p mode, which may hold setuid, setgid or
// sticky, after putting p and its directory in the invoker's own group: macOS
// drops setgid, silently, from a file in a group the caller is not in, and a
// directory made under /tmp there is in wheel. A platform that still refuses
// or drops a bit for the file's own owner is a fact about it, not about hunk,
// and skips.
func withSpecialMode(t *testing.T, p string, mode fs.FileMode) {
	t.Helper()
	must(t, os.Chown(filepath.Dir(p), -1, os.Getegid()))
	must(t, os.Chown(p, -1, os.Getegid()))
	if err := os.Chmod(p, mode); err != nil {
		t.Skipf("chmod %v is refused here for the file's owner: %v", mode, err)
	}
	fi, err := os.Stat(p)
	must(t, err)
	if got := fi.Mode() & chmodBits; got != mode {
		t.Skipf("chmod %v leaves %v here, for the file's owner", mode, got)
	}
}

// ownedBy is fi as if its owner were uid and its group gid, for a keepOwner
// that must not be able to keep them: giving a real file another owner needs
// privilege. Set through reflect, as groupOf reads, so that this file compiles
// on Windows, where syscall.Stat_t does not exist.
func ownedBy(t *testing.T, fi fs.FileInfo, uid, gid int) fs.FileInfo {
	t.Helper()
	st := reflect.New(reflect.TypeOf(fi.Sys()).Elem())
	st.Elem().Set(reflect.ValueOf(fi.Sys()).Elem())
	st.Elem().FieldByName("Uid").SetUint(uint64(uid))
	st.Elem().FieldByName("Gid").SetUint(uint64(gid))
	return fakeOwner{fi, st.Interface()}
}

type fakeOwner struct {
	fs.FileInfo
	sys any
}

func (f fakeOwner) Sys() any { return f.sys }

// groupOf is the group a file belongs to. The tests that ask are POSIX ones and
// call needsPOSIXPerms first, since Windows has no file groups. The field is
// read by name, through reflect, because syscall.Stat_t does not exist on
// Windows and naming it would stop this file compiling there.
func groupOf(t *testing.T, path string) int {
	t.Helper()
	fi, err := os.Lstat(path)
	must(t, err)
	gid := reflect.ValueOf(fi.Sys()).Elem().FieldByName("Gid")
	if !gid.IsValid() {
		t.Fatalf("%s: %T has no Gid", path, fi.Sys())
	}
	return int(gid.Uint())
}

// newFileGroup is the group a new file in dir gets: the directory's on macOS and
// the BSDs, and the process's on Linux unless the directory is setgid. A file
// hunk rewrites is a new file in its directory, so this is the group it ends up
// in when hunk does nothing about it.
func newFileGroup(t *testing.T, dir string) int {
	t.Helper()
	probe := filepath.Join(dir, ".probe")
	must(t, os.WriteFile(probe, nil, 0o600))
	defer os.Remove(probe)
	return groupOf(t, probe)
}

// otherGroup is a group the invoker is in that is not but, or skips the test.
// A runner whose user is in one group cannot give a file a group that a rewrite
// would lose, and that is a fact about the runner, not about hunk.
func otherGroup(t *testing.T, but int) int {
	t.Helper()
	groups, err := os.Getgroups()
	must(t, err)
	for _, g := range append(groups, os.Getegid()) {
		if g != but {
			return g
		}
	}
	t.Skipf("the invoker is in no group but %d, so no file can have a group a rewrite would lose", but)
	return 0
}

// inGroup reports whether the invoker is in group g, and so may chown a file to it.
func inGroup(t *testing.T, g int) bool {
	t.Helper()
	groups, err := os.Getgroups()
	must(t, err)
	return g == os.Getegid() || slices.Contains(groups, g)
}

// notExistPhrase is what the operating system says when a file is not there.
//
// Asserting the exact prose of an OS error is asserting the OS, but dropping
// the assertion would stop checking that the reason reaches the user at all,
// which is the part that is hunk's. So it is selected per platform rather than
// removed.
func notExistPhrase() string {
	if runtime.GOOS == "windows" {
		return "cannot find the path"
	}
	return "no such file"
}

// slashPaths folds path separators in a golden that would otherwise differ by
// platform.
//
// Unlike native() above, this one is about a string that does reach the reader.
// PathRefusal.Resolved is filepath.Clean's output, so where a path genuinely
// resolves somewhere else, the clause naming it renders natively: on Windows
// "sub/../../outside.txt" resolves to "..\outside.txt" and the message says so.
// That is where the path led rather than what the patch wrote, so a native
// separator is defensible there and this stays a test fix. What it costs is
// exactly this: one golden that cannot be compared across platforms unless the
// separators are folded first.
//
// The neighbouring case was not defensible and is not handled here. A path that
// resolved to itself with the slashes turned round printed a clause that said
// nothing, because the check for a redundant clause was a string comparison
// between a native path and a written one. Detail() folds separators before
// deciding now. The Windows job found it against testdata/cli-path-refused.txt
// on this card's first run, which is the argument for these goldens existing.
//
// Applied on every platform rather than only on Windows, so all three compare
// the same bytes. Nothing else in these reports contains a backslash.
func slashPaths(s string) string { return strings.ReplaceAll(s, `\`, "/") }

// climbingPastTheTopResolves reports whether the platform walks a symlink whose
// relative destination climbs above the top of the filesystem by staying at the
// top, as POSIX does with "/..".
//
// Windows does not walk it. On the windows-latest runner (run 35231243591),
// Resolve returned such a path unresolved, as written and with no error, and the
// only way it does that is the fallback for a path the operating system will not
// traverse: the Lstat made before the walk failed with something other than "does
// not exist", and load is left to report it. Symlinks otherwise work there, the
// directory links in the same test included, so it is this destination and not
// links. The expectation is what the runner showed rather than a skip, so the
// fallback stays tested on the one platform that takes it. Reading a ".." as
// text on Windows (2026-10-07) did not change it: run 37636843960 came back the
// same, since the kernel stops before hunk's walk starts.
func climbingPastTheTopResolves() bool { return runtime.GOOS != "windows" }

// dotDotIsWalked reports whether the operating system resolves a ".." in a path
// or a link's destination by walking it, as POSIX does, rather than possibly
// cleaning the text before anything walks it, as Windows does.
//
// Most of what resolveLinks answers rests on os.Root's walk and its own, the
// same Go code on all three platforms, and those rows hold everywhere. Three
// things rest on the operating system instead. Unconfined, the Lstat made
// before the walk is its own, and on Windows "nd.link\..\c.txt" is cleaned to
// "c.txt" before the kernel sees it, so a row pinning the fallback for a ".."
// after a file or a loop has no failure to pin. An absolute link's
// destination is stored by CreateSymbolicLinkW, which may clean it the same
// way, and Readlink returns what was stored. And the kernel's own answer, which
// the rows compare with, is the platform's.
//
// That was a prediction when the rows were written. The first windows-latest
// run, on 2026-10-06, showed more: os.Root on Windows is its own code, and it
// walks the confined links the rows pin as refused too. A ".." after a file
// came back as text cleans it, nine directory links were followed, and a link
// to itself was stopped by resolveLinks' own hop limit with its own words. So
// on Windows the fallback those rows exercise is never reached.
//
// Which file Windows itself opens was asked on 2026-10-07, by a probe on
// windows-latest: it cleans a ".." in a link's destination as text, and hunk
// has done the same there since (Tree.dotsAsText).
// TestADotDotInALinkReadsAsTheKernelReadsIt pins both rules on every platform,
// and on Windows against the kernel. This still says what the kernel does, for
// the rows that compare with it.
func dotDotIsWalked() bool { return runtime.GOOS != "windows" }

// dotDotAnswer is a row's answer through a ".." in a link's destination: walked
// where the kernel walks it, and as text where it reads it as text.
func dotDotAnswer(walked, text string) string {
	if dotDotIsWalked() {
		return walked
	}
	return text
}

// unreadableLink makes a symlink at name that Lstat finds and Readlink cannot
// read, where the platform can, and reports whether it did.
//
// macOS enforces a symlink's own mode on readlink, and "chmod -h 000" sets
// it; the standard library has no lchmod there, so the command is run. Linux
// keeps no mode on a link and Windows has no chmod, so both report false and
// the test skips. It is a probe rather than a GOOS check, like foldsCase,
// because what matters is whether the read fails, not which system said so.
func unreadableLink(tb testing.TB, name string) bool {
	tb.Helper()
	if err := os.Symlink("anything", name); err != nil {
		tb.Fatal(err)
	}
	if exec.Command("chmod", "-h", "000", name).Run() != nil {
		return false
	}
	_, err := os.Readlink(name)
	return err != nil
}

// foldsCase reports whether the filesystem the test's temporary directories are
// on folds case, by making a file and looking it up in the other case.
//
// It is not a concession but a fact the assertions need. What a batch does with
// two spellings of one name has two right answers, and which is right depends
// on the filesystem: macOS and Windows fold by default, as does this machine's
// /workspace, which is the Mac's disk; Linux does not. Running the suite with
// TMPDIR on a folding filesystem exercises the other answer.
func foldsCase(tb testing.TB) bool {
	tb.Helper()
	return sameFileUnderTwoNames(tb, "probe.txt", "PROBE.TXT")
}

// foldsNormalization reports the same for the two Unicode normalizations of
// one name. APFS folds them; NTFS and Linux do not.
func foldsNormalization(tb testing.TB) bool {
	tb.Helper()
	return sameFileUnderTwoNames(tb, "\u00e9.txt", "e\u0301.txt")
}

func sameFileUnderTwoNames(tb testing.TB, made, looked string) bool {
	tb.Helper()
	dir := tb.TempDir()
	if err := os.WriteFile(filepath.Join(dir, made), []byte("probe\n"), 0o644); err != nil {
		tb.Fatal(err)
	}
	a, err := os.Lstat(filepath.Join(dir, made))
	if err != nil {
		tb.Fatal(err)
	}
	b, err := os.Lstat(filepath.Join(dir, looked))
	if errors.Is(err, fs.ErrNotExist) {
		return false
	}
	if err != nil {
		tb.Fatal(err)
	}
	return os.SameFile(a, b)
}

// pidsFromShAreReal reports whether a process ID that sh prints ($$, $!) names
// a process the test can look up and signal. Git for Windows' sh prints its own
// MSYS IDs, which no Windows API knows, so there the checks that a command's
// processes were ended, or left running, are not made. What is asserted there
// is the exit, the report and the tree, and on Windows a timeout or an
// interrupt ends sh alone: there is no process group to end, which is said in
// command_other.go.
func pidsFromShAreReal() bool { return runtime.GOOS != "windows" }

// longSleep is a command that outlasts any timeout these tests set. On POSIX
// the tests end it, through the command's process group or by its ID. On
// Windows nothing can find what sh started (pidsFromShAreReal), so it is kept
// short enough to end by itself soon after the test, rather than linger on the
// runner for the length a POSIX test can afford.
func longSleep() string {
	if runtime.GOOS == "windows" {
		return "sleep 6"
	}
	return "sleep 20"
}

// needsTreeLock skips a test of the tree lock where hunk takes none (#128).
// The lock is flock(2) on directories, and Windows has no flock in the
// standard library: LockFileEx is a DLL call there, and locks a handle that
// would also have to stay open across the rename that replaces each file. So
// two runs at once in one tree are there as they were before the lock, which
// README says. Asked of the build rather than of runtime.GOOS, so a platform
// the lock does build for cannot skip its test.
func needsTreeLock(t *testing.T) {
	t.Helper()
	if sysFlock == nil {
		t.Skip("no flock(2) on this platform, so hunk takes no tree lock: #128")
	}
}

// withoutShellTmpWarning is a report with Git for Windows' bash's warning
// about /tmp taken out of a command's output, and the line it added to the
// "(last N of M lines)" count under that output taken off the count. bash
// checks at startup that /tmp is there, and says so when it cannot find it.
// Since the windows-2025 image of 2026-11-23 it has said so now and then on
// the runner in a test whose TMP and TEMP name a directory that exists: two
// runs of three on one tree, 2026-12-16 (t186), why not yet known. The line is
// the shell talking about its environment, which hunk passes on as it passes
// on all the command printed, and not what any test here is about; keep_test.go
// tolerates it for the same reason. Elsewhere the line never comes, and s comes
// back as it is.
func withoutShellTmpWarning(s string) string {
	at := reShellTmpWarning.FindStringIndex(s)
	if at == nil {
		return s
	}
	rest := s[at[1]:]
	if m := reOutputTail.FindStringSubmatchIndex(rest); m != nil {
		n, _ := strconv.Atoi(rest[m[2]:m[3]])
		of, _ := strconv.Atoi(rest[m[4]:m[5]])
		rest = rest[:m[0]] + fmt.Sprintf("(last %d of %d lines)", n-1, of-1) + rest[m[1]:]
	}
	return s[:at[0]] + rest
}

// reShellTmpWarning is the line, under whatever name the shell was started
// by: bash.exe on the runner, though hunk asks for sh.
var reShellTmpWarning = regexp.MustCompile(`(?m)^[^\s:]+: warning: could not find /tmp, please create!\n`)

// reOutputTail is the count a report puts under a command's output.
var reOutputTail = regexp.MustCompile(`\(last (\d+) of (\d+) lines\)`)

// TestWithoutShellTmpWarning: the warning Git for Windows' bash gives of /tmp
// comes out of a report, and so does the line it added to the count under the
// command's output; a report without it is left as it is (t186).
func TestWithoutShellTmpWarning(t *testing.T) {
	const refusal = "hunk: the command exited 1 with no patch applied\n\n$ false\n"
	for _, c := range []struct {
		name, in, want string
	}{
		{"none", refusal + "the port is taken\n(last 1 of 1 lines)\n", refusal + "the port is taken\n(last 1 of 1 lines)\n"},
		{
			"as the runner printed it, 2026-12-16",
			refusal + "bash.exe: warning: could not find /tmp, please create!\nthe port is taken\n(last 2 of 2 lines)\n",
			refusal + "the port is taken\n(last 1 of 1 lines)\n",
		},
		{
			"under the name sh",
			refusal + "sh.exe: warning: could not find /tmp, please create!\nthe port is taken\n(last 2 of 2 lines)\n",
			refusal + "the port is taken\n(last 1 of 1 lines)\n",
		},
		{
			"a tail cut short counts the lines left",
			refusal + "bash.exe: warning: could not find /tmp, please create!\nb\nc\n(last 3 of 12 lines)\n",
			refusal + "b\nc\n(last 2 of 11 lines)\n",
		},
		{
			"the count after the warning, not one before it",
			"(last 5 of 5 lines)\n" + refusal + "bash.exe: warning: could not find /tmp, please create!\nx\n(last 2 of 2 lines)\n",
			"(last 5 of 5 lines)\n" + refusal + "x\n(last 1 of 1 lines)\n",
		},
		{
			"no count under it",
			refusal + "bash.exe: warning: could not find /tmp, please create!\nx\n",
			refusal + "x\n",
		},
		{
			"the words inside a line are not the warning",
			refusal + "echo bash.exe: warning: could not find /tmp, please create!\n(last 1 of 1 lines)\n",
			refusal + "echo bash.exe: warning: could not find /tmp, please create!\n(last 1 of 1 lines)\n",
		},
	} {
		if got := withoutShellTmpWarning(c.in); got != c.want {
			t.Errorf("%s:\n got %q\nwant %q", c.name, got, c.want)
		}
	}
}
