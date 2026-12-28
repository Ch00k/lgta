package gitrepo

import (
	"bytes"
	"path"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// instructionNames are the files and directories from which coding agents take instructions, wherever they are in the
// repository. They are in folded case.
var instructionNames = func() []string {
	names := []string{
		"CLAUDE.md", "CLAUDE.local.md", "AGENTS.md", "AGENTS.override.md", ".mcp.json",
		".claude", ".codex", ".agents", ".pi",
	}

	for i, name := range names {
		names[i] = foldCase(name)
	}

	return names
}()

// isInstruction reports whether agents could take instructions from a file. Upper and lower case do not matter, because
// they do not on the disk of a Mac.
func isInstruction(filePath string) bool {
	return slices.ContainsFunc(strings.Split(foldCase(filePath), "/"), func(part string) bool {
		return slices.Contains(instructionNames, part)
	})
}

// foldCase makes paths equal that a Mac's disk takes for the same: those that differ only in upper and lower case, in the
// way that accents are stored, or in invisible characters, which older disks ignore.
func foldCase(filePath string) string {
	return strings.Map(func(r rune) rune {
		switch {
		case r >= 0x200c && r <= 0x200f, r >= 0x202a && r <= 0x202e, r >= 0x206a && r <= 0x206f, r == 0xfeff:
			return -1
		}

		// The smallest of the characters that count as the same letter.
		smallest := r
		for other := unicode.SimpleFold(r); other != r; other = unicode.SimpleFold(other) {
			smallest = min(smallest, other)
		}

		return smallest
	}, norm.NFD.String(filePath))
}

// importReference is how an instruction file includes another one: "@docs/style.md". A space in the path has a
// backslash in front. The other kinds of white space in Unicode end the path too, as they do in JavaScript.
var importReference = regexp.MustCompile(`@((?:\\ |[^\s\v\p{Z}\x{FEFF}\\])+)`)

// importChecker finds the imports of instruction files that lead to something the change can have written.
type importChecker struct {
	target map[string]treeEntry // by path in folded case
	head   map[string]treeEntry // likewise
	read   func(treeEntry) ([]byte, error)
}

// byFoldedPath makes entries available by their path in folded case. When several paths differ only in case, nobody
// knows which of them a reference leads to. They become a symbolic link to nowhere, which nothing trusts.
func byFoldedPath(entries []treeEntry) map[string]treeEntry {
	byPath := make(map[string]treeEntry, len(entries))

	for _, entry := range entries {
		key := foldCase(entry.path)
		if _, ambiguous := byPath[key]; ambiguous {
			entry = treeEntry{mode: modeSymlink}
		}

		byPath[key] = entry
	}

	return byPath
}

// disarm removes the "@" of the imports in an instruction file that can lead to something the change has written. The
// name of the file stays as plain text. If it has an "@" too, that one goes as well, because it could start an import.
func (c importChecker) disarm(filePath string, content []byte) ([]byte, error) {
	var failed error

	result := importReference.ReplaceAllFunc(content, func(reference []byte) []byte {
		safe, err := c.isSafe(filePath, reference)
		if err != nil {
			failed = err
		}

		if safe {
			return reference
		}

		return bytes.ReplaceAll(reference, []byte("@"), nil)
	})

	return result, failed
}

// isSafe reports whether an import gives the target branch's version, with everything that it imports in turn. A
// reference that leads to no file is safe too, because most of them are not imports at all.
func (c importChecker) isSafe(from string, reference []byte) (bool, error) {
	seen := map[string]bool{}

	waiting, clear := importedPaths(from, reference)
	if !clear {
		return false, nil
	}

	for len(waiting) > 0 {
		imported := waiting[0]
		waiting = waiting[1:]
		key := foldCase(imported)

		// The checkout has the target branch's version of an instruction file, with its own imports disarmed.
		if seen[key] || isInstruction(imported) {
			continue
		}

		seen[key] = true

		entry, exists := c.head[key]

		switch {
		case c.throughSymlink(key):
			return false, nil
		case !exists || entry.mode == modeSubmodule:
			continue
		case entry.mode == modeSymlink || c.target[key] != entry:
			return false, nil
		}

		content, err := c.read(entry)
		if err != nil {
			return false, err
		}

		for _, nested := range importReference.FindAll(content, -1) {
			paths, clear := importedPaths(entry.path, nested)
			if !clear {
				return false, nil
			}

			waiting = append(waiting, paths...)
		}
	}

	return true, nil
}

// importedPaths returns the paths that a reference in the file at from can mean. Agents differ in how they treat an
// anchor and the punctuation behind a reference. The paths are clear unless a ".." follows the name of a directory: that
// leads somewhere else when the directory is a symbolic link.
func importedPaths(from string, reference []byte) (paths []string, clear bool) {
	name := strings.ReplaceAll(string(reference[1:]), `\ `, " ")
	withoutAnchor, _, _ := strings.Cut(name, "#")
	withoutPunctuation := strings.TrimRight(withoutAnchor, ".,;:!?)]}'\"*_`")

	for _, variant := range []string{name, withoutAnchor, withoutPunctuation} {
		paths = append(paths, path.Join(path.Dir(from), variant))
	}

	_, clear = stepsUp(name)

	return slices.Compact(paths), clear
}

// throughSymlink reports whether a directory on the way to the path is a symbolic link in the change.
func (c importChecker) throughSymlink(key string) bool {
	for dir := path.Dir(key); dir != "." && dir != "/"; dir = path.Dir(dir) {
		if c.head[dir].mode == modeSymlink {
			return true
		}
	}

	return false
}
