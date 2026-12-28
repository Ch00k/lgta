package review

import (
	"slices"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/gitrepo"
)

// place finds the lines of a finding in the diff, which is where the forges accept comments. When the diff shows only
// some of them, the finding shrinks to those of one hunk and loses its suggestion, which was for all of them. Without
// any, or when the finding has no lines, it is returned as it is.
func place(finding agent.Finding, files []gitrepo.File) (agent.Finding, bool) {
	file, ok := fileOf(finding, files)
	if !ok || finding.StartLine == 0 {
		return finding, false
	}

	for _, hunk := range file.Hunks {
		first, last := shownLines(hunk, finding)
		if first == 0 {
			continue
		}

		if first != finding.StartLine || last != finding.EndLine {
			finding.Suggestion = nil
		}

		finding.File, finding.StartLine, finding.EndLine = file.Path, first, last

		return finding, true
	}

	return finding, false
}

// fileOf finds the changed file of a finding, which can name it the way the list of files shows it. One about deleted
// lines can name the file as it was called before.
func fileOf(finding agent.Finding, files []gitrepo.File) (gitrepo.File, bool) {
	isNamed := func(filePath string) bool {
		return finding.File == filePath || finding.File == displayPath(filePath)
	}

	i := slices.IndexFunc(files, func(f gitrepo.File) bool { return isNamed(f.Path) })
	if i < 0 && finding.Side == agent.SideOld {
		i = slices.IndexFunc(files, func(f gitrepo.File) bool { return isNamed(f.OldPath) })
	}

	if i < 0 {
		return gitrepo.File{}, false
	}

	return files[i], true
}

// lineOn returns the number that a line has on one side of the diff, or 0 when it is not there.
func lineOn(side agent.Side, line gitrepo.Line) int {
	if side == agent.SideOld {
		return line.Old
	}

	return line.New
}

// shownLines returns the first and the last line of the finding that a hunk shows, or 0 when it shows none.
func shownLines(hunk gitrepo.Hunk, finding agent.Finding) (first, last int) {
	for _, line := range hunk.Lines {
		number := lineOn(finding.Side, line)
		if number < finding.StartLine || number > finding.EndLine {
			continue
		}

		if first == 0 {
			first = number
		}

		last = number
	}

	return first, last
}
