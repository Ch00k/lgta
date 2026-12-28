package gitrepo

import (
	"context"
	"errors"
	"slices"
)

// Revision is a state of a change.
type Revision struct {
	Head      string
	MergeBase string // the commit that the head is compared with
}

// Progress is what happened to a change since an earlier revision of it.
type Progress struct {
	// Changed says that something is different, also when Files is empty: a file can have the target branch's content
	// again, or be generated. After a rebase alone it is false.
	Changed bool

	// Files are those of the change with content that the earlier revision did not have, or that nobody saw in it, because
	// the file was left out or binary. Their patches show only that content. The numbers of old lines in them belong to no
	// revision, only those of new lines count.
	Files []File

	// Conflicts names those of Files in which the earlier revision does not fit onto the new merge base. What is new in
	// them cannot be told, so they are as in the whole change.
	Conflicts []string
}

// Since replays an earlier revision of a change onto the merge base of the current one and returns what the current one
// has beyond that. So what only came from the target branch does not count. The files are those of the whole change,
// from its merge base to its head.
func (r *Repo) Since(ctx context.Context, earlier, current Revision, files []File) (Progress, error) {
	tree, conflicts, err := r.replay(ctx, earlier, current.MergeBase)
	if err != nil {
		return Progress{}, err
	}

	changed, err := r.compare(ctx, tree, current.Head)
	if err != nil {
		return Progress{}, err
	}

	// The .gitattributes of the target branch at that time are unknown. Those of the merge base are close to them.
	reviewed, err := r.Diff(ctx, earlier.MergeBase, earlier.Head, earlier.MergeBase)
	if err != nil {
		return Progress{}, err
	}

	progress := Progress{Changed: len(changed) > 0}

	for _, file := range files {
		i := slices.IndexFunc(changed, func(f File) bool { return f.Path == file.Path })

		// Git can record a conflict under the name of the file before or after a move, or under one that it made up.
		names := []string{file.Path, file.OldPath}
		if i >= 0 {
			names = append(names, changed[i].OldPath)
		}

		inConflict := func(name string) bool { return slices.Contains(conflicts, name) }
		wasLeftOut := func(l LeftOut) bool { return slices.Contains(names, l.Path) }

		// The change removes a file that the earlier revision still had, or had moved to another name. The other comparison
		// can show that as a move to another name than this one does.
		var removed []string

		switch {
		case file.Status == StatusDeleted:
			removed = append(removed, file.Path)

			for _, f := range reviewed.Files {
				if f.OldPath == file.Path {
					removed = append(removed, f.Path)
				}
			}
		case file.OldPath != "":
			removed = append(removed, file.OldPath)
		}

		// Git shows no content when one of the two versions is binary, although the whole change can show it.
		wasBinary := i >= 0 && changed[i].Binary && !file.Binary

		isRemoval := func(f File) bool {
			return f.Path != file.Path && (slices.Contains(removed, f.OldPath) ||
				f.Status == StatusDeleted && slices.Contains(removed, f.Path))
		}

		switch {
		case slices.ContainsFunc(names, inConflict):
			progress.Files = append(progress.Files, file)
			progress.Conflicts = append(progress.Conflicts, file.Path)
		case wasBinary, slices.ContainsFunc(reviewed.LeftOut, wasLeftOut),
			slices.ContainsFunc(changed, isRemoval):
			progress.Files = append(progress.Files, file)
		case i >= 0:
			progress.Files = append(progress.Files, changed[i])
		}
	}

	return progress, nil
}

// replay applies what a revision changed to another merge base. It returns the resulting tree and the paths with
// conflicts, whose content in the tree is of no use.
func (r *Repo) replay(ctx context.Context, revision Revision, onto string) (string, []string, error) {
	out, err := r.git.limitedOutput(ctx, "merge-tree", "--write-tree", "-z", "--name-only", "--no-messages",
		"--merge-base="+revision.MergeBase, onto, revision.Head)

	// 1 means that there are conflicts.
	if err != nil && exitCode(err) != 1 {
		return "", nil, err
	}

	records := splitNUL(out)
	if len(records) == 0 {
		return "", nil, errors.Join(errors.New("git merge-tree printed no tree"), err)
	}

	return records[0], records[1:], nil
}
