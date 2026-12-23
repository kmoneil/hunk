package main

// The classifier. This file is the artifact of the measurement, not the
// numbers: §1's table and §12's comparison are only meaningful if the rule that
// produced them is written down and can be argued with.
//
// Every boundary case here changes a published figure, so each one is a named
// function with a table test rather than a regexp buried in a walker.

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	// A python heredoc: "python3 - <<'PY'", "python <<EOF", with or without the
	// dash, and tolerating a redirect before it.
	rePythonHeredoc = regexp.MustCompile(`(?m)\bpython[23]?\b[^\n|;&]*<<-?\s*['"]?\w`)

	// The same, capturing the terminator, so "after the heredoc" means after
	// the payload rather than after its first line.
	reHeredocDelim = regexp.MustCompile(`(?m)\bpython[23]?\b[^\n|;&]*<<-?\s*['"]?(\w+)`)

	// A write, not merely a read. The corpus shape §1 counts is an edit, and a
	// heredoc that only inspects a file is a different thing.
	// The mode has to be open's second argument. Matching a quoted [wa]
	// anywhere inside the parentheses reads open('a') as an append, because the
	// filename starts with an a.
	reWrites = regexp.MustCompile(`write_text\s*\(|\.write\s*\(|open\s*\([^,)]*,\s*['"][wa]`)

	// The guard §1 measures the absence of: a check that the text to be replaced
	// is actually there, before replacing it. Both the positive and negative
	// spellings count, and so does a bare assert: the first draft required
	// "assert ... in" and missed 217 calls that check in another way.
	reGuard = regexp.MustCompile(`\bassert\b|\bif\s+[^\n]*\bin\b|\.count\s*\(|\braise\s+\w*Error`)

	// A count limit is not a guard, and this row exists because §1's figure
	// only reconciles if it was counted as one. ".replace(old, new, 1)" takes
	// the first match without checking there is only one, which is exactly the
	// silent wrong-occurrence edit §1.2 calls the most expensive failure in the
	// corpus. Reported separately so both readings are visible rather than one
	// being chosen quietly.
	reFirstOnly = regexp.MustCompile(`\.replace\s*\([^)]*,\s*1\s*\)|\.sub\([^)]*count\s*=\s*1`)

	// A verification bundled into the same shell call, after the heredoc.
	reVerify = regexp.MustCompile(`\b(make|go\s+(test|build|vet)|pytest|npm\s+(test|run)|cargo\s+(test|build)|gofmt|golangci-lint|ruff|mypy|tsc|jest|ctest|bazel)\b`)

	// A hand-rolled backup: the 4% in §1's table.
	reBackup = regexp.MustCompile(`\.bak\b|\.orig\b|\bcp\s+[^\n]*\s+/tmp/|\bcp\s+[^\n]*\.(backup|save)\b`)

	// Replacements performed, for §1's "replaces" column.
	reReplace = regexp.MustCompile(`\.replace\s*\(|\.sub\s*\(`)

	// The paths a heredoc edit targets. Two forms, because the corpus uses both
	// and only counting the first misses 69% of the calls:
	//
	//	p = pathlib.Path("docs/invariants.md")      a literal in the call
	//	p='internal/lexer/lexer_test.go'            a variable used later
	//
	// The second is the dominant shape and the first draft of this file did not
	// see it, which put file touches at a third of what §1 reports.
	rePathCall = regexp.MustCompile(`(?:Path|open)\s*\(\s*['"]([^'"\n]+)['"]`)
	rePathVar  = regexp.MustCompile(`(?m)^\s*\w+\s*=\s*['"]([^'"\n]+)['"]\s*$`)

	// A captured literal is a path only if it looks like one: no spaces, and
	// either a directory separator or an extension. Otherwise every string
	// assigned on its own line would count.
	rePathish = regexp.MustCompile(`^[^\s]*(?:/|\.[A-Za-z0-9]{1,6})[^\s]*$`)

	// A failed attempt, read off the tool result rather than guessed at.
	reFailed = regexp.MustCompile(`Traceback \(most recent call last\)|AssertionError|FileNotFoundError|SyntaxError|IndentationError`)

	// Any heredoc, capturing its terminator. Used to remove payloads before
	// looking for command words, which is not the same job reHeredocDelim does
	// for BundlesVerify.
	reAnyHeredoc = regexp.MustCompile(`<<-?\s*['"]?(\w+)`)

	// hunk in a command position: the start of the command, or after a
	// separator. **Not "anywhere in the string".**
	//
	// The corpus contains this project's own source, documentation and probe
	// scripts, so every rule that keys off a bare substring eventually matches
	// them. The previous rule was `HasPrefix(cmd, "hunk ") ||
	// Contains(cmd, "| hunk ")`, and the probe written to inspect these very
	// transcripts counted itself, because its python payload contained the
	// literal "| hunk " as part of its own matching rule. Two earlier versions
	// of the same bug: the eval grader matched \bhunk\b against a workspace
	// path, and a tool_result matched §5.2's documentation of a diagnostic.
	//
	// A path prefix counts: ./hunk, ../hunk and an absolute path all run it,
	// and requiring the bare name undercounted this repository's own calls by
	// 65 of 397 on 2026-09-07. The anchor is what keeps that safe: the name has
	// to be in command position, so "cat /tmp/notes/hunk" is still not a call.
	// The group is the invocation's name, which is where its flags start.
	reHunkCall = regexp.MustCompile(hunkAnchor + `((?:\S*/)?hunk)(?:\s|$)`)

	// The invocations that ask hunk what it is rather than to edit anything.
	// An agent checking what is available is not an application, and counting
	// it as one puts --help in the denominator of every rate in §12. It shares
	// the call's anchor: a probe the call rule saw and this rule did not would
	// be counted as an application.
	reHunkProbe = regexp.MustCompile(hunkAnchor + `(?:\S*/)?hunk\s+(?:format|--help|-h|--version)\b`)

	// "hunk quote", from 2026-10-12: it prints lines of a file as a hunk and
	// applies nothing, so on its own it is no application either. It is nearly
	// always in a brace group piped into the hunk that does apply, and that
	// call is the apply's: printsOnly asks whether a command has any other
	// invocation, and hunkInvocation reads past these to the one whose flags
	// are the batch's. The word boundary rather than a space after it, so the
	// match ends at the word and the next invocation's anchor is still there
	// to be found. "hunk invert", from 2026-10-26, prints the patch that
	// undoes a patch and applies nothing either, so it is read the same way.
	reHunkPrints = regexp.MustCompile(hunkAnchor + `(?:\S*/)?hunk\s+(?:quote|invert)\b`)
	rePrintsNext = regexp.MustCompile(`^\s*(?:quote|invert)\b`)
	reHunkInvert = regexp.MustCompile(hunkAnchor + `(?:\S*/)?hunk\s+invert\b`)

	// hunk's own report, exit by exit. Every one of these is goldened in
	// testdata/, and classify_test.go reads the golden files rather than copies
	// of them, so a reworded diagnostic fails this measurement rather than
	// quietly changing it. SPEC §8.1: "A reworded diagnostic is a contract
	// change."
	//
	// The failure lines are anchored to the start of a line because a verify
	// command's own output is in the same tool result, and it is agent-written
	// text this file has no control over.
	// --json says the exit outright, which is better evidence than any rule
	// about wording. Checked first for that reason, and stable because §5.2
	// makes this shape the contract an MCP server will return.
	reExitJSON    = regexp.MustCompile(`(?m)^\s*"exit":\s*(\d+)`)
	reExitApplied = regexp.MustCompile(`(?m)^\d+ files?, \d+ hunks?, [-+]`)
	reExitNoMatch = regexp.MustCompile(`(?m)^hunk: .*did not match.*nothing was written`)
	// The other exit 2: a path refusal that aborts the load before any hunk is
	// evaluated, so it has no per-hunk report to appear in. It shares the
	// report's default branch with the I/O errors and with exit 6, and what
	// makes it specific is the root, which the message has named since
	// 2026-09-06. Goldened as cli-path-refused and cli-path-refused-resolves,
	// one per branch of the message.
	reExitPathRefused = regexp.MustCompile(`(?m)^hunk: \S+: .*; the root is `)
	// Exits 3 and 4 differ by one clause, and that pair is what §11's open
	// question about --verify-may-format turns on, so they are separate rules
	// rather than one rule and a substring test.
	reExitRollbackIncomplete = regexp.MustCompile(`(?m)^hunk: applied .*(?:verify failed|verify timed out|interrupted by SIG[A-Z]+ during the verify).*left alone`)
	// --try's report, from 2026-09-22. Its exit is the command's status, which
	// is not hunk's verdict, so it is classified by what hunk did: the tree put
	// back is 0, and a file left alone is 4, as it is after a verify. The JSON
	// form is found by its "try" object before "exit" is read, since that exit
	// is the command's. Under --isolated, from 2026-10-28 (#130), the batch was
	// in a copy, nothing was put back, and the line says where it was instead.
	reExitTried          = regexp.MustCompile(`(?m)^(?:hunk: )?tried \d+ hunks? (?:and put back|in a copy of the tree)`)
	reExitTriedAlone     = regexp.MustCompile(`(?m)^(?:hunk: )?tried \d+ hunks? and put back .*left alone`)
	reTryJSON            = regexp.MustCompile(`(?m)^\s*"try":\s*\{`)
	reTryJSONNotRestored = regexp.MustCompile(`"not_restored"`)
	// --each's report (§4.3), from 2026-10-13: one line per patch and a
	// summary, each starting `tried`, with the wording tracking the exit one
	// to one, so the code is read off the summary, the stop's story or the
	// refusal header, never off a command's own status, which under --each
	// never passes through as the exit.
	// Under --isolated the summary says the run was in a copy where it would
	// say every file was put back, and a file not restored is in the copy,
	// which is 5 rather than 4: the tree was never written.
	// Under --measure (#154), from 2026-11-09, the run is of base and the
	// patches and no status is a catch, so "exited 0" in its summary is no
	// verdict: a run that timed out or did not build is 3, and anything else
	// 0. A stop is --each's, counted in runs rather than patches.
	// Under --jobs (#207), from 2026-12-06, the run is in several copies and
	// its summary says how many.
	reEachVerdict     = regexp.MustCompile(`(?m)^tried \d+ patch(?:es)? (?:and put back every file|in a copy of the tree|in \d+ copies of the tree); (.*)$`)
	reMeasureVerdict  = regexp.MustCompile(`(?m)^tried base and \d+ patch(?:es)?(?: in \d+ rounds)? (?:and put back every file|in a copy of the tree); (.*)$`)
	reEachStopped     = regexp.MustCompile(`(?m)^tried \d+ of \d+ (?:patch(?:es)?|runs?); `)
	reEachNotRestored = regexp.MustCompile(`(?m)^tried \d+ of \d+ (?:patch(?:es)?|runs?); stopped at .*: \d+ files? (?:was|were) not restored( in the copy)?`)
	reEachInterrupted = regexp.MustCompile(`(?m)^tried \d+ of \d+ (?:patch(?:es)?|runs?); interrupted by (SIG[A-Z]+)`)
	reEachDrift       = regexp.MustCompile(`(?m)^hunk: .* no longer applies; the preflight matched every patch`)
	reEachRefused     = regexp.MustCompile(`(?m)^hunk: (?:\d+ of )?\d+ patch(?:es)? (could not be read|would not apply|could not be checked); nothing was tried`)
	reEachDryRun      = regexp.MustCompile(`(?m)^\d+ patch(?:es)? would apply, .*$`)
	// --build's refusal, from 2026-10-15: a build that fails on the tree as
	// it is, before the first patch, is exit 1, nothing tried. A patch whose
	// build fails is a line, and the summary's "did not build" is 3. The
	// command's run there, from 2026-10-16 (#90), refuses in the same words
	// and at the same code.
	// --try-first's (#233), from 2026-12-23, is "the first command".
	reEachBaseline = regexp.MustCompile(`(?m)^hunk: the (?:build|command|first command) (?:exited \d+|timed out after \S+) with no patch applied`)
	// The same pair after the last patch, from 2026-10-22 (#110): a clause
	// after the summary's verdict, beginning ", but", where either did not
	// pass. A signal during them is its own exit, one that could not start
	// is 5, and a failure is 3 whatever the verdict before it says.
	reEachAfterInterrupted = regexp.MustCompile(`, but the check with no patch applied was interrupted by (SIG[A-Z]+)`)

	// A --verify or --try command that could not start, which is 5 whether it
	// was refused before writing (no sh) or rolled back after (an sh that
	// would not run). Since 2026-09-22 both leave the tree as it was. Under
	// --each the same sentence follows the stopping patch's name.
	// An --isolated run whose copy could not be made is 5 too, nothing run.
	reExitCannotStart  = regexp.MustCompile(`(?m)^hunk: (?:at .*: )?(?:could not run the (?:verify|--try|--try-first|--build) command|--(?:verify|try) runs its command with sh, which was not found|could not copy the tree for --isolated)`)
	reExitVerifyFailed = regexp.MustCompile(`(?m)^hunk: applied .*verify (?:failed|timed out)`)
	// --inverse-to's file that could not be written (#155), from 2026-11-09:
	// I/O, with nothing applied.
	reExitInverseUnwritten = regexp.MustCompile(`(?m)^hunk: could not write the inverse to `)
	// A signal to hunk while its command ran, from 2026-10-06: the batch went
	// back and hunk died of the signal, which a shell reports as 128 plus it.
	// The text names the signal, so the code is read from it, and a file that
	// could not be put back is 4 as it is after a verify. The --try form says
	// it before "tried" can claim it, and since #73's fix it has no `hunk: `
	// prefix, which transcripts from before keep, so both are read. The JSON
	// form carries interrupted_by.
	reExitInterrupted        = regexp.MustCompile(`(?m)^(?:hunk: (?:applied \d+ hunks?, )?|(?:hunk: )?tried \d+ hunks? (?:and put back .*|in a copy of the tree); )interrupted by (SIG[A-Z]+)`)
	reExitInterruptedNotBack = regexp.MustCompile(`(?m)^hunk: interrupted by SIG[A-Z]+ before .* could not be put back`)
	reTryJSONInterrupted     = regexp.MustCompile(`"interrupted_by"`)
	reExitChanged            = regexp.MustCompile(`changed on disk between being read and being written`)
	// Exit 1 is enumerable: a parse error carries its patch line, and the usage
	// errors are fixed strings in main.go. Exit 5 is not enumerable, because
	// its text is whatever the OS said, so it is never guessed at. Since #97 a
	// line that looks like a mistyped delimiter is refused at 1 too, in its own
	// words; under --allow-mistyped-delimiter its warning starts "warning:",
	// and says nothing of the exit.
	reExitUsage = regexp.MustCompile(`(?m)^hunk: (?:patch line \d+:|patch line \d+ is .*, which looks like a mistyped heredoc delimiter; |--[a-z-]+ |unexpected argument|format (?:takes no arguments|is a subcommand))`)

	// The note hunk printed on a trivial success through v0.2.4, and the only
	// line it printed that a caller was routinely right to ignore. Anchored to
	// the start of a line and matched on the half that did not vary: the tail
	// named Edit, Write or rm by operation.
	reTrivialNote = regexp.MustCompile(`(?m)^note: one replacement in one file`)

	// --marker's argument, read from the raw command rather than the skeleton,
	// because it is nearly always quoted and the skeleton is what removes
	// quoted spans. A patch that changes the marker changes what a directive
	// line looks like for the whole patch, so a rule assuming "@@" reports no
	// directives at all for the calls that edit a file which quotes a patch,
	// which is the case --marker exists for.
	reMarkerFlag = regexp.MustCompile(`--marker(?:=|\s+)('[^']*'|"[^"]*"|\S+)`)

	// -f PATCHFILE. The patch is then not in the transcript at all, so its
	// directives are unknown rather than absent, and the difference has to
	// reach the report.
	reHunkPatchFile = regexp.MustCompile(`(?:^|\s)-f(?:=|\s+)\S`)

	// A long flag on the invocation line.
	reHunkFlag = regexp.MustCompile(`--[a-z][a-z-]+`)

	// --verify's argument, from the raw command for the reason above.
	reVerifyArg = regexp.MustCompile(`--verify(?:=|\s+)('[^']*'|"[^"]*"|\S+)`)

	// A verify command that rewrites the files it checks. Exit 4 is only
	// reachable when the verify is one of these, so a corpus with none in it
	// cannot produce one, and its zero exit-4s says nothing at all about the
	// default §11's second open question asks about.
	//
	// A make or npm target has to end where the word does: until 2026-09-21
	// `make fmt-check`, this repository's own check target, read as a rewrite,
	// because \b matched at the hyphen.
	reFormattingVerify = regexp.MustCompile(`\bgofmt\s[^|;&]*-w|\bgo\s+fmt\b|\bgoimports\s[^|;&]*-w|` +
		`\bprettier\s[^|;&]*--write|\bmake\s+(?:fmt|format)(?:$|[\s)])|\bcargo\s+fmt\b|\bruff\s+format\b|` +
		`\bblack\s|\bsed\s+-i|\bnpm\s+run\s+(?:fmt|format)(?:$|[\s)])|\bdprint\s+fmt\b|\bzig\s+fmt\b`)

	// The non-writing modes of the formatters reFormattingVerify names: zig
	// fmt, cargo fmt, ruff format and black all take --check, and ruff and
	// black take --diff. A command that passes one checks its files and
	// leaves them alone. Until 2026-09-21 these counted as rewrites, and 11 of
	// the field's 17 formatting verifies were zig fmt --check.
	reCheckMode = regexp.MustCompile(`(?:^|\s)--(?:check|diff)\b`)

	// Where a verify command is cut into the commands it runs.
	reCommandBreak = regexp.MustCompile(`&&|\|\||;|\|`)
)

// defaultMarker is the tool's, duplicated for the reason hunkDirectives is.
const defaultMarker = "@@"

// hunkAnchor is command position: the start of the command, a separator, a
// newline, or "{" and whitespace, which opens a brace group or a function
// body. Then what the shell lets stand between that and a command's name, as
// far as the corpus uses it: one of do, then or else; NAME=value assignments;
// and timeout with its duration.
//
// Until 2026-09-21 it was the separators alone, and every call in a loop, an
// assignment's scope or a function body was invisible: the field's own
// mutation-testing loops, `for p in mutants/*.patch; do hunk ...` and
// `out=$(timeout 600 hunk ...)`, and this repository's `GODEBUG=... hunk`.
// Each word is here because a transcript has it; time, env, nice and nohup
// are not, because none does.
//
// "{" needs the whitespace, because "${HOME}/go/bin/hunk" is an expansion, not
// a command.
const hunkAnchor = `(?:^|[;&|(]|\n|\{\s)\s*` +
	`(?:(?:do|then|else)\s+)?` +
	`(?:[A-Za-z_][A-Za-z0-9_]*=\S*\s+)*` +
	`(?:timeout\s+\S+\s+)?`

// hunkDirectives mirrors the tool's own set, because scripts/corpus is a
// separate module on purpose and cannot import it.
// TestTheDirectiveSetMatchesTheTool reads patch.go and fails when the two
// drift, which is the only thing standing between this table and a silent
// zero for an operation that shipped after it was written.
var hunkDirectives = map[string]bool{
	"file": true, "old": true, "new": true, "create": true,
	"delete": true, "append": true, "prepend": true, "patch": true,
	"end": true, "re": true,
}

// Exit categories that are not exit codes. Negative, so they cannot collide
// with one.
const (
	// ExitProbe: the invocation asked hunk about itself, or only for lines of
	// a file as a hunk ("hunk quote"). Either way it applied nothing.
	ExitProbe = -1
	// ExitUnclassified: an application whose output this file does not
	// recognise. Counted and printed rather than folded into exit 5: defaulting
	// the unknown to the least-knowable code would make a reworded message look
	// like a rise in I/O errors.
	ExitUnclassified = -2

	// The two codes the §12 walk needs by name.
	ExitOK      = 0
	ExitNoMatch = 2
)

// commandSkeleton is what is left of a shell command once the text that is
// data rather than command has been removed: heredoc payloads and quoted
// spans. An invocation never lives inside either.
//
// The line introducing a heredoc survives, because that is where the command
// is: `hunk --verify 'make test' <<'HUNK'` keeps its first line and loses the
// patch. Escapes inside double quotes are not handled, which is an accepted
// imprecision: the alternative is a shell parser.
func commandSkeleton(cmd string) string {
	lines := strings.Split(cmd, "\n")
	var kept []string
	for i := 0; i < len(lines); i++ {
		kept = append(kept, lines[i])
		m := reAnyHeredoc.FindStringSubmatch(lines[i])
		if m == nil {
			continue
		}
		for i+1 < len(lines) && strings.TrimSpace(lines[i+1]) != m[1] {
			i++
		}
		i++ // and the terminator itself
	}
	return stripQuoted(strings.Join(kept, "\n"))
}

// stripQuoted removes single- and double-quoted spans, keeping everything else
// in place. An unterminated quote takes the rest of the command with it, which
// is what the shell would do.
func stripQuoted(s string) string {
	var b strings.Builder
	var quote rune
	for _, r := range s {
		switch {
		case quote != 0:
			if r == quote {
				quote = 0
			}
		case r == '\'' || r == '"':
			quote = r
		default:
			b.WriteRune(r)
		}
	}
	return b.String()
}

// IsHunkCall reports whether a Bash command runs hunk, as opposed to merely
// mentioning it.
//
// A command that runs hunk more than once, in a loop, a function body or on
// two lines, is one call. §1.2 measures calls per successful edit, and a call
// is a round trip, which is what an agent spends: a loop over twenty mutants is
// one round trip. Its exit is whichever HunkExit's order of rules finds first,
// which for the text report is the worst the result shows. A loop that sent
// its output elsewhere is unclassified, and so is a call that never ran because
// the command before its && failed: the text cannot tell those two apart, and
// the report prints the unclassified count beside the exits for that reason.
// Decided 2026-09-21, by the card that widened the anchor.
func IsHunkCall(cmd string) bool { return reHunkCall.MatchString(commandSkeleton(cmd)) }

// HunkExit is the exit code a hunk invocation ended with, read from its output
// because the transcript does not record one.
//
// The tool_result carries `content` and `is_error` and no status, and is_error
// is the shell pipeline's verdict rather than hunk's: an agent that writes
// `hunk ...; echo "exit=$?"` to see the code, which this project's own
// transcripts are full of, makes every failure look like a success. So the
// output text is the signal, and the goldens are what make it a reliable one.
//
// Returns ExitProbe for an invocation that asked hunk about itself, and
// ExitUnclassified for output this file does not recognise.
func HunkExit(cmd, result string) int {
	if sk := commandSkeleton(cmd); reHunkProbe.MatchString(sk) || printsOnly(sk) {
		return ExitProbe
	}
	if reTryJSON.MatchString(result) {
		if reTryJSONNotRestored.MatchString(result) {
			return 4
		}
		if m := reExitJSON.FindStringSubmatch(result); m != nil && reTryJSONInterrupted.MatchString(result) {
			if code, err := strconv.Atoi(m[1]); err == nil {
				return code
			}
		}
		if m := reExitJSON.FindStringSubmatch(result); m != nil && m[1] == "5" && strings.Contains(result, `"error"`) {
			return 5 // the command could not start
		}
		return ExitOK
	}
	if m := reExitJSON.FindStringSubmatch(result); m != nil {
		// An unparseable number is not an exit code. Falling through to the
		// text rules is right: --json and the human report are not both
		// printed, so this is a malformed result rather than a mixed one.
		if code, err := strconv.Atoi(m[1]); err == nil {
			return code
		}
	}
	// --each first: its lines also start `tried`, but count patches where a
	// single run counts hunks, so the two sets of rules cannot claim each
	// other's reports.
	if reEachStopped.MatchString(result) {
		if m := reEachNotRestored.FindStringSubmatch(result); m != nil {
			if m[1] != "" {
				return 5
			}
			return 4
		}
		switch {
		case reExitCannotStart.MatchString(result):
			return 5
		case reEachDrift.MatchString(result):
			return ExitNoMatch
		case reExitChanged.MatchString(result):
			return 6
		}
		if m := reEachInterrupted.FindStringSubmatch(result); m != nil {
			return signalExit(m[1])
		}
		// The remaining stop is an I/O failure, whose text is the OS's.
		return 5
	}
	if m := reMeasureVerdict.FindStringSubmatch(result); m != nil {
		if strings.Contains(m[1], "timed out") || strings.Contains(m[1], "did not build") || strings.Contains(m[1], " stale and not tried") {
			return 3
		}
		return ExitOK
	}
	if m := reEachVerdict.FindStringSubmatch(result); m != nil {
		if a := reEachAfterInterrupted.FindStringSubmatch(m[1]); a != nil {
			return signalExit(a[1])
		}
		if strings.Contains(m[1], ", but ") && strings.Contains(m[1], " could not start with no patch applied") {
			return 5
		}
		if strings.Contains(m[1], "exited 0") || strings.Contains(m[1], "timed out") || strings.Contains(m[1], "did not build") ||
			strings.Contains(m[1], " now fails with no patch applied") || strings.Contains(m[1], " stale and not tried") {
			return 3
		}
		return ExitOK
	}
	if reEachBaseline.MatchString(result) {
		return 1
	}
	if m := reEachRefused.FindStringSubmatch(result); m != nil {
		switch m[1] {
		case "could not be read":
			return 1
		case "would not apply":
			return ExitNoMatch
		}
		return 5
	}
	if m := reEachDryRun.FindString(result); m != "" {
		// --skip-stale (#229), from 2026-12-23: 3 where a patch was left out.
		if strings.Contains(m, " stale and not tried") {
			return 3
		}
		return ExitOK
	}

	if m := reExitInterrupted.FindStringSubmatch(result); m != nil {
		if reExitTriedAlone.MatchString(result) || reExitRollbackIncomplete.MatchString(result) ||
			reExitInterruptedNotBack.MatchString(result) {
			return 4
		}
		return signalExit(m[1])
	}
	switch {
	case reExitTriedAlone.MatchString(result):
		return 4
	case reExitTried.MatchString(result):
		return ExitOK
	case reExitCannotStart.MatchString(result), reExitInverseUnwritten.MatchString(result):
		return 5
	case reExitChanged.MatchString(result):
		return 6
	case reExitRollbackIncomplete.MatchString(result):
		return 4
	case reExitVerifyFailed.MatchString(result):
		return 3
	case reExitNoMatch.MatchString(result), reExitPathRefused.MatchString(result):
		return ExitNoMatch
	case reExitUsage.MatchString(result):
		return 1
	case reExitApplied.MatchString(result):
		return ExitOK
	}
	return ExitUnclassified
}

// printsOnly reports whether a command's skeleton runs hunk only as "hunk
// quote" or "hunk invert". One apply among them makes it an application,
// classified by the report the apply printed.
func printsOnly(skeleton string) bool {
	n := len(reHunkPrints.FindAllStringIndex(skeleton, -1))
	return n > 0 && n == len(reHunkCall.FindAllStringIndex(skeleton, -1))
}

// signalExit is the status a shell reports for a process the named signal
// killed, for the signals hunk catches, and ExitUnclassified for any other.
func signalExit(name string) int {
	switch name {
	case "SIGHUP":
		return 129
	case "SIGINT":
		return 130
	case "SIGTERM":
		return 143
	}
	return ExitUnclassified
}

// IsHeredocEdit reports whether a Bash command is the shape §1 counts: a python
// heredoc that writes a file.
func IsHeredocEdit(cmd string) bool {
	return rePythonHeredoc.MatchString(cmd) && reWrites.MatchString(cmd)
}

// HasUniquenessGuard reports whether the edit checks that what it is replacing
// is there. §1: 37% do not, and "a silent wrong-occurrence edit is the most
// expensive failure in the corpus".
func HasUniquenessGuard(cmd string) bool { return reGuard.MatchString(cmd) }

// BundlesVerify reports whether the same shell call also runs a build or a test
// suite. §1: 58% do, which is the figure --help quotes for why --verify exists
// and is optional. It said 66% until 2026-09-04, when re-deriving §1 found the
// draft had counted a verify word appearing anywhere in the command, including
// inside the python payload the edit was writing. This comment kept the
// retracted figure alive until 2026-09-07, which is the last place it survived.
func BundlesVerify(cmd string) bool {
	// Only what comes after the heredoc's terminator counts. Looking after its
	// opening instead counts a "go test" inside the python payload, which is a
	// string the edit writes and not a verification of it.
	m := reHeredocDelim.FindStringSubmatchIndex(cmd)
	if m == nil {
		return false
	}
	delim := cmd[m[2]:m[3]]
	rest := cmd[m[1]:]
	i := strings.Index(rest, "\n"+delim)
	if i < 0 {
		return false // unterminated: there is no "after"
	}
	return reVerify.MatchString(rest[i+1+len(delim):])
}

// LimitsToFirstMatch reports whether the call caps the replacement at one
// occurrence without checking there is only one. Not a guard: it makes a
// wrong-occurrence edit quiet rather than impossible.
func LimitsToFirstMatch(cmd string) bool { return reFirstOnly.MatchString(cmd) }

// HandRollsBackup reports whether the call saves a copy to restore from. §1: 4%.
func HandRollsBackup(cmd string) bool { return reBackup.MatchString(cmd) }

// CountReplaces is §1's "replaces" column: how many substitutions one call
// performs. §1 reports a mean of 2.0 and a max of 21, which is the measurement
// that says the tool must take many hunks per invocation.
func CountReplaces(cmd string) int { return len(reReplace.FindAllString(cmd, -1)) }

// Paths are the files an edit targets, in order of first appearance and
// deduplicated. §1 counts 6,094 file-touches over 5,767 calls.
func Paths(cmd string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(p string) {
		if p == "" || seen[p] || !rePathish.MatchString(p) {
			return
		}
		seen[p] = true
		out = append(out, p)
	}
	for _, m := range rePathCall.FindAllStringSubmatch(cmd, -1) {
		add(m[1])
	}
	for _, m := range rePathVar.FindAllStringSubmatch(cmd, -1) {
		add(m[1])
	}
	return out
}

// Failed reports whether a tool result shows the edit did not happen. Read off
// the result rather than inferred, because an assertion that fired is the
// signal §12's "calls per successful edit" is counting.
func Failed(result string) bool { return reFailed.MatchString(result) }

// PrintsTrivialNote reports whether hunk's output carried the note it printed
// on a successful apply that bought nothing the tool offers: one replacement
// in one file, with no --verify. v0.1.0 through v0.2.4 printed it, and it was
// dropped on 2026-09-21 after its rate here was about half of all successes.
// Transcripts from those versions still carry it, so the rule stays: the rate
// falling to zero on later versions is how the drop shows.
//
// --json carried the same verdict as "trivial": true and printed no prose. That
// is deliberately not counted: the note's cost was that it was read, and a JSON
// field is not read by anybody. The field used --json five times, so the two
// rules would differ by about that much.
func PrintsTrivialNote(result string) bool { return reTrivialNote.MatchString(result) }

// Marker is the directive prefix a call used: --marker's argument, or "@@".
func Marker(cmd string) string {
	if m := reMarkerFlag.FindStringSubmatch(cmd); m != nil {
		return strings.Trim(m[1], `'"`)
	}
	return defaultMarker
}

// hunkInvocation is the part of a command that runs hunk: from the invocation
// to the end of its line. A flag on the other side of a && belongs to another
// command, and a patch payload is not a flag at all.
//
// The first one that is not "hunk quote" or "hunk invert": in `{ hunk quote
// a.go 4 9 --new n; } | hunk --verify 'go build ./...'` the flags of the batch
// are the second invocation's, and --new is not a flag an application was
// given. A command that only quotes or inverts has no such part.
func hunkInvocation(cmd string) string {
	sk := commandSkeleton(cmd)
	var loc []int
	for _, m := range reHunkCall.FindAllStringSubmatchIndex(sk, -1) {
		if !rePrintsNext.MatchString(sk[m[3]:]) {
			loc = m
			break
		}
	}
	if loc == nil {
		return ""
	}
	// From the name, not the anchor. What stands between them, an
	// assignment's value or timeout's duration, is not hunk's.
	line := sk[loc[2]:]
	// Stop at the end of this command rather than the end of the line. A
	// `hunk -f p.patch && git status --porcelain` is two commands, and
	// --porcelain is not hunk's: the corpus had three of exactly that shape,
	// and they put git's flags in the adoption table on their first run.
	rest := loc[3] - loc[2]
	if i := strings.IndexAny(line[rest:], "\n;&|"); i >= 0 {
		line = line[:rest+i]
	}
	return line
}

// HunkFlags are the long flags a hunk invocation passed, in order of first
// appearance and deduplicated. The adoption question is whether an agent
// reaches for a flag at all, so a flag passed twice in one call is one use.
func HunkFlags(cmd string) []string {
	var out []string
	seen := map[string]bool{}
	for _, f := range reHunkFlag.FindAllString(hunkInvocation(cmd), -1) {
		if !seen[f] {
			seen[f] = true
			out = append(out, f)
		}
	}
	return out
}

// ReadsPatchFromFile reports whether -f gave the patch, which puts it outside
// the transcript. Directives then returns nothing, and nothing has to mean
// unknown rather than none. An apply of what hunk invert printed is outside
// it too, whatever the invert read: the inverse is never in the command.
func ReadsPatchFromFile(cmd string) bool {
	apply := hunkInvocation(cmd)
	return reHunkPatchFile.MatchString(apply) || (apply != "" && reHunkInvert.MatchString(commandSkeleton(cmd)))
}

// Directives are the operations a patch used, in order of first appearance and
// deduplicated. The rule is the tool's own: the marker at column 0, then a
// space or tab, then a word from the directive set.
//
// Deduplicated per call for the same reason as HunkFlags: this counts whether
// an operation was reached for, not how many hunks a patch had.
func Directives(cmd string) []string {
	marker := Marker(cmd)
	var out []string
	seen := map[string]bool{}
	for _, line := range strings.Split(cmd, "\n") {
		rest, ok := strings.CutPrefix(strings.TrimRight(line, "\r"), marker)
		if !ok || rest == "" || (rest[0] != ' ' && rest[0] != '\t') {
			continue
		}
		w := strings.TrimLeft(rest, " \t")
		if i := strings.IndexAny(w, " \t"); i >= 0 {
			w = w[:i]
		}
		if !hunkDirectives[w] || seen[w] {
			continue
		}
		seen[w] = true
		out = append(out, w)
	}
	return out
}

// VerifyRewritesFiles reports whether --verify's command formats in place, and
// so whether this call could have produced the exit 4 that §11's second open
// question turns on.
func VerifyRewritesFiles(cmd string) bool {
	m := reVerifyArg.FindStringSubmatch(cmd)
	if m == nil {
		return false
	}
	// Command by command, because one verify can check one file and rewrite
	// another: in `zig fmt --check a.zig && gofmt -w b.go`, the first
	// command's --check does not excuse the second.
	for _, c := range reCommandBreak.Split(strings.Trim(m[1], `'"`), -1) {
		if reFormattingVerify.MatchString(c) && !reCheckMode.MatchString(c) {
			return true
		}
	}
	return false
}
