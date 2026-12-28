package review

import (
	"path"
	"slices"
	"sort"

	"github.com/Ch00k/lgta/internal/gitrepo"
)

const (
	// partSize is how many bytes of patches one reviewer gets at most, unless a single file has more. With more to read,
	// reviewers overlook most defects.
	partSize = 40 << 10

	// maxParts bounds what a review of a gigantic change costs. Its parts are larger.
	maxParts = 20

	// deletedSize is what a deleted file counts, unless its patch is even shorter. Reviewers look for what still uses it, and
	// read its patch only when they need to.
	deletedSize = 256
)

// part is what one run of a reviewer covers.
type part struct {
	files []gitrepo.File
}

// size is how much a reviewer has to read, in bytes of patches.
func (p part) size() int {
	size := 0
	for _, file := range p.files {
		if file.Status == gitrepo.StatusDeleted {
			size += min(len(file.Patch), deletedSize)
		} else {
			size += len(file.Patch)
		}
	}

	return size
}

// split divides the changed files into parts of similar size. It keeps the files of a directory together, and
// directories next to each other, as far as the size allows. A file that is too large for a part is one by itself.
func split(files []gitrepo.File) []part {
	limit := partSize
	parts := divide(files, limit)

	// The limit does not follow from the size of the change, because one huge file would then make all other parts larger.
	for len(parts) > maxParts {
		limit += limit / 4
		parts = divide(files, limit)
	}

	return parts
}

// divide does what split does, with a given limit for the size of a part.
func divide(files []gitrepo.File, limit int) []part {
	var (
		parts       []part
		directories []part // each with the files of one directory, or some of them when they are too large together
		byDirectory = map[string][]part{}
		order       []string
	)

	for _, file := range files {
		single := part{files: []gitrepo.File{file}}
		if single.size() > limit {
			parts = append(parts, single)
			continue
		}

		directory := path.Dir(file.Path)
		if byDirectory[directory] == nil {
			order = append(order, directory)
		}

		byDirectory[directory] = append(byDirectory[directory], single)
	}

	for _, directory := range order {
		directories = append(directories, combine(byDirectory[directory], limit)...)
	}

	return append(parts, combine(directories, limit)...)
}

// combine joins neighbouring parts into as few as the limit allows, and among those ways takes the one whose largest
// part is smallest. No part may be larger than the limit.
func combine(parts []part, limit int) []part {
	fewest := len(fill(parts, limit))
	lowest := sort.Search(limit, func(size int) bool { return len(fill(parts, size)) <= fewest })

	return fill(parts, lowest)
}

// fill joins neighbouring parts, each time until the next one would exceed the limit. A part that is larger by itself
// stays alone.
func fill(parts []part, limit int) []part {
	var (
		filled []part
		size   int // of the last one
	)

	for _, next := range parts {
		nextSize := next.size()

		if last := len(filled) - 1; last >= 0 && size+nextSize <= limit {
			filled[last].files = append(filled[last].files, next.files...)
			size += nextSize

			continue
		}

		// Clipped, so that adding to it leaves the files of the original alone.
		filled = append(filled, part{files: slices.Clip(next.files)})
		size = nextSize
	}

	return filled
}
