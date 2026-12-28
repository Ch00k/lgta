package review

import (
	"context"
	"fmt"
	"time"

	"github.com/Ch00k/lgta/internal/gitrepo"
)

// Request says what is wanted of a review of a change that may have been reviewed before. The zero value is an ordinary
// review without a limit on the rounds.
type Request struct {
	// Full reviews everything again, also what an earlier review has covered.
	Full bool
	// Again says that somebody asked for a review, which starts the rounds again. When nothing is new since the last review,
	// everything is reviewed.
	Again bool
	// MaxRounds is how many reviews a change can have, or 0 without a limit.
	MaxRounds int
	// Seen is the time of the newest comment that Again and Full take into account. It goes into the marker.
	Seen time.Time
}

// RoundsError says that a change has had as many reviews as it can have.
type RoundsError struct {
	Used int
	Max  int
}

func (e *RoundsError) Error() string {
	return fmt.Sprintf("the change has had %s, and the limit is %d", count(e.Used, "round")+" of review", e.Max)
}

// Coverage says how much of a change a review covers. When only the earlier findings had to be checked, the report has no
// reviewers.
type Coverage string

const (
	// CoversEverything is a review of the whole change.
	CoversEverything Coverage = "everything"
	// CoversNew is a review of what is new since the last one.
	CoversNew Coverage = "new"
	// CoversNothingNew says that there is nothing to review that the last review did not cover, as after a rebase. The
	// change can have taken code back since. Nobody ran, and it counts as no round.
	CoversNothingNew Coverage = "nothing_new"
	// CoversReviewed says that the last review was of this revision. Nobody ran.
	CoversReviewed Coverage = "already_reviewed"
)

// HasNews reports whether the review had something to look at that the last one did not cover.
func (r *Report) HasNews() bool { return r.Covers != CoversNothingNew && r.Covers != CoversReviewed }

// PastReview is an earlier review of a change.
type PastReview struct {
	HeadSHA string `json:"head_sha"`
	URL     string `json:"url"` // of its summary

	marker Marker
}

// Marker returns what its summary says about it.
func (r *PastReview) Marker() Marker { return r.marker }

// Seen returns the time of the newest comment that it took into account, or zero without any. A later one that asks for a
// review is not answered, although the review can have been posted after it.
func (r *PastReview) Seen() time.Time { return r.marker.Seen }

// scope returns the files to review and puts into the report how much of the change that is. In a follow-up review, the
// patches of the files show what is new.
func (p *Pipeline) scope(ctx context.Context, s subject, report *Report) ([]gitrepo.File, error) {
	if s.last == nil || s.request.Full {
		return report.files, nil
	}

	last := gitrepo.Revision{Head: s.last.marker.Head, MergeBase: s.last.marker.Base}
	current := gitrepo.Revision{Head: s.head, MergeBase: report.mergeBase}

	if last == current {
		return s.withoutNews(report, CoversReviewed), nil
	}

	if s.lastIsGone {
		p.log(
			"Reviewing everything, because the server does not have %.8s any more, which was reviewed last",
			last.Head,
		)
		return report.files, nil
	}

	progress, err := s.repo.Since(ctx, last, current, report.files)
	if err != nil {
		return nil, err
	}

	// A push can fix the earlier findings without leaving anything to review.
	if len(progress.Files) == 0 && (!progress.Changed || len(s.earlier) == 0) {
		return s.withoutNews(report, CoversNothingNew), nil
	}

	if conflicts := len(progress.Conflicts); conflicts > 0 {
		p.log("Reviewing %s as a whole, because the last review does not fit onto the changed target branch there",
			count(conflicts, "file"))
	}

	report.Covers = CoversNew

	return progress.Files, nil
}

// withoutNews returns what to review when there is nothing new.
func (s subject) withoutNews(report *Report, covers Coverage) []gitrepo.File {
	if s.request.Again {
		return report.files
	}

	report.Covers = covers

	return nil
}

// setRound puts the number of the review into the report. One for which no agent has to run does not count. It fails with a
// *RoundsError when the change can have no other review.
func (r *Report) setRound(request Request, isNeeded bool) error {
	r.seen, r.maxRounds = request.Seen, request.MaxRounds

	used := 0
	if r.LastReview != nil && !request.Again {
		used = r.LastReview.marker.Round
	}

	r.round = used
	if !isNeeded {
		return nil
	}

	r.round++

	if request.MaxRounds > 0 && r.round > request.MaxRounds {
		return &RoundsError{Used: used, Max: request.MaxRounds}
	}

	return nil
}
