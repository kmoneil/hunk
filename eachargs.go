package main

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// --each's arguments (§4.3): patch files, and since #231 one patch of a break
// set, FILE:NAME.
//
// A set takes as long as its patches, 36 of them over an hour under a suite of
// 90 seconds, and after three were changed there was no way to try those
// three: they were copied into a second file by hand, which can drift from the
// set. FILE:NAME is how every line of the report, --json and HUNK_PATCH name a
// patch, so it is what was typed first, and a line of the last run can be
// pasted back.

// eachArg reads one argument: the file it names, and the patch of it where it
// names one. A file that has the argument's whole name is that file, whatever
// colons are in it. Otherwise the longest part before a colon that is a file
// is the set, since a patch's name may hold a colon too, and the rest is the
// patch. With no such file it is the argument as it stands, for the refusal to
// say it is not there.
func eachArg(arg string, isFile func(string) bool) (file, patch string, one bool) {
	if isFile(arg) {
		return arg, "", false
	}
	for i := strings.LastIndexByte(arg, ':'); i > 0; i = strings.LastIndexByte(arg[:i], ':') {
		if isFile(arg[:i]) {
			return arg[:i], arg[i+1:], true
		}
	}
	return arg, "", false
}

// isPatchFile reports whether name can be read as a patch: there, and not a
// directory.
func isPatchFile(name string) bool {
	fi, err := os.Stat(name)
	return err == nil && !fi.IsDir()
}

// readEach reads and parses the patches --each's arguments name, in order,
// and says which file each argument is of. An argument that cannot be read, or
// names a patch its file does not have, is one entry with its error, and so
// is a patch that does not parse; any of them refuses the run. So does a patch
// named twice, by its name and with the whole of its file, since its two
// results would have one name. The patches of a set that are not named are not
// parsed: only a fault in its headings, without which there are no names,
// is theirs to refuse.
func readEach(cfg eachConfig) (patches []*eachPatch, files []string) {
	named := map[string]bool{}
	for _, arg := range cfg.names {
		file, want, one := eachArg(arg, isPatchFile)
		files = append(files, file)
		src, err := os.ReadFile(file)
		var secs []patchSection
		if err == nil {
			secs, err = splitPatchSet(src, cfg.marker)
		}
		if err == nil && one {
			secs, err = pickSection(secs, want, cfg.marker)
		}
		if err != nil {
			patches = append(patches, &eachPatch{name: arg, loadErr: err})
			continue
		}
		for _, sec := range secs {
			ep := &eachPatch{name: sec.shown(file)}
			patches = append(patches, ep)
			if named[ep.name] {
				ep.loadErr = errors.New("this patch is named twice, by its name and with the whole of its file; leave one out")
				continue
			}
			named[ep.name] = true
			ep.p, ep.loadErr = parseSection(sec, cfg)
		}
	}
	return patches, files
}

// parseSection is one patch of the run parsed, its faults named by the
// file's own lines, or why it cannot be: lines that look like a mistyped
// delimiter are refused unless the run allows them (#97).
func parseSection(sec patchSection, cfg eachConfig) (*Patch, error) {
	p, err := Parse(sec.src, cfg.marker)
	if err = sec.renumber(p, err); err != nil {
		return nil, err
	}
	if len(p.Strays) > 0 && !cfg.allowStrays {
		return nil, &MistypedDelimiters{Strays: p.Strays}
	}
	return p, nil
}

// pickLimit is how many of a set's names the refusal of a name it does not
// have lists; the rest are counted.
const pickLimit = 10

// pickSection is the section of a set headed name, on its own, or why there is
// none, with the names there are.
func pickSection(secs []patchSection, name, marker string) ([]patchSection, error) {
	if secs[0].name == "" {
		return nil, fmt.Errorf("the file has no %q heading, so its one patch has no name; give the file alone", marker+" patch NAME")
	}
	var has []string
	for _, sec := range secs {
		if sec.name == name {
			return []patchSection{sec}, nil
		}
		has = append(has, sec.name)
	}
	if more := len(has) - pickLimit; more > 0 {
		has = append(has[:pickLimit], fmt.Sprintf("%d more", more))
	}
	return nil, fmt.Errorf("the set has no patch named %q; it has %s", name, andList(has))
}
