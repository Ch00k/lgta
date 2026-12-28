package review

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gitrepo"
)

// nothingNew is the outcome of a review that had nothing to look at which the last one did not cover.
const nothingNew = "Nothing new to review"

// nothingToReview is the outcome of a review of a change without files to review.
const nothingToReview = "Nothing to review"

// maxListed is how many entries a list in the summary has. The author reads the summary, not an inventory.
const maxListed = 10

// Post puts the review on the change that it is of, and its address into the report. The report has to come from
// ReviewChange without an error. When nothing is new, a short summary goes up, whose marker says that the revision counts
// as reviewed. A revision that is already reviewed has nothing to post.
func (p *Pipeline) Post(ctx context.Context, client forge.Forge, change forge.Change, report *Report) error {
	p.log("Posting the review")

	review := forge.Review{
		HeadSHA:      report.HeadSHA,
		MergeBaseSHA: report.mergeBase,
		Marker:       report.Marker().String(),
		Summary:      report.summary(),
		Log:          p.log,
	}

	for i, finding := range report.Findings {
		review.Comments = append(review.Comments, finding.comment(i+1, report.files))
	}

	address, err := client.Post(ctx, change, review)
	report.ReviewURL = address

	return err
}

// Marker returns the marker for the summary of the review.
func (r *Report) Marker() Marker {
	marker := Marker{
		Head:     r.HeadSHA,
		Base:     r.mergeBase,
		Round:    r.round,
		Result:   resultDone,
		Findings: len(r.Findings),
		Open:     len(r.StillOpen),
		Seen:     r.seen,
	}

	switch {
	case r.Covers == CoversNothingNew:
		// The list from which countOpen reads what is fixed can be cut, but nobody has found anything since.
		last := r.LastReview.marker
		marker.Result, marker.Open = resultNothingNew, min(countOpen(r.threads), last.Findings+last.Open)
	case r.isEmpty():
		marker.Result = resultNothing
	}

	return marker
}

// uncheckedNote follows the reviewers of a finding that the judge did not check.
const uncheckedNote = ", not checked by the judge"

// comment returns the finding as it is posted. The number is that in the review, from 1.
func (f Finding) comment(number int, files []gitrepo.File) forge.ReviewComment {
	// As code, because a forge could take a name such as "GPT-5" for an issue.
	reviewers := make([]string, len(f.Reviewers))
	for i, name := range f.Reviewers {
		reviewers[i] = forge.CodeSpan(name)
	}

	origin := "Found by " + strings.Join(reviewers, ", ")
	if f.Unchecked {
		origin += uncheckedNote
	}

	comment := forge.ReviewComment{
		Place:      f.commentPlace(files),
		Body:       forge.Join(f.headline(), f.Body),
		Suggestion: f.Suggestion,
		Marker:     findingMarker(number),
		Footer:     "<sub>" + origin + "</sub>",
	}

	if comment.Place == nil {
		comment.Body = forge.Join(f.location()+":", comment.Body)
	}

	return comment
}

// commentPlace returns where in the diff the finding belongs, or nil when the diff does not show its lines.
func (f Finding) commentPlace(files []gitrepo.File) *forge.Place {
	file, ok := fileOf(f.Finding, files)
	if !ok || !f.Placed {
		return nil
	}

	for _, hunk := range file.Hunks {
		find := func(number int) int {
			return slices.IndexFunc(hunk.Lines, func(line gitrepo.Line) bool { return lineOn(f.Side, line) == number })
		}

		if first, last := find(f.StartLine), find(f.EndLine); first >= 0 && last >= 0 {
			place := &forge.Place{
				Path:    file.Path,
				OldPath: file.OldPath,
				First:   forge.Line(hunk.Lines[first]),
				Last:    forge.Line(hunk.Lines[last]),
			}

			if place.OldPath == "" {
				place.OldPath = file.Path
			}

			return place
		}
	}

	return nil
}

func (f Finding) location() string {
	return forge.Location(f.File, f.StartLine, f.EndLine, f.Side == agent.SideOld)
}

// signature ends every summary, because the review comes from the user's account.
const signature = "Reviewed by [lgta](https://github.com/Ch00k/lgta)."

// howToAnswer is in a summary with findings that somebody can answer. It mentions no thread, because the forge can put
// findings into the summary itself.
const howToAnswer = "If a finding is intended, a project member can reply with the reason, and later reviews leave it out."

// howToAnswerLast takes the place of howToAnswer after the last review, because it must not promise later ones.
const howToAnswerLast = "If a finding is intended, a project member can reply with the reason."

// lastNote says that the change can have no other review, or returns nothing. It counts the reviews instead of the rounds,
// which a comment can have started again. It does not say how to get another review, because agents read it.
func (r *Report) lastNote() string {
	if r.maxRounds == 0 || r.round < r.maxRounds || r.isEmpty() {
		return ""
	}

	earlier, _ := PostedReviews(r.threads)
	earlier = slices.DeleteFunc(earlier, func(past PostedReview) bool { return past.Marker.Result == resultNothing })

	if len(earlier) == 0 {
		return "This was the only review."
	}

	return fmt.Sprintf("This was the last of %d reviews.", len(earlier)+1)
}

// summary returns the text that goes above the findings.
func (r *Report) summary() string {
	if r.Covers == CoversNothingNew {
		return forge.Join("**"+r.Outcome()+"**", r.origin(), signature)
	}

	parts := []string{"**" + r.Outcome() + "**"}

	var unplaced, leftOut []string

	for _, finding := range r.Findings {
		if !finding.Placed {
			unplaced = append(unplaced, finding.location())
		}
	}

	for _, file := range r.LeftOut {
		leftOut = append(leftOut, fmt.Sprintf("%s (%s)", forge.CodeSpan(file.File), forge.CodeSpan(file.Reason)))
	}

	parts = append(
		parts,
		list("Not on a line of the diff:", unplaced),
		list(r.openHeading(), describeAll(r.StillOpen)),
		list(settledHeading, describeAll(r.settled())),
		list(againHeading, describeAll(r.foundAgain())),
	)

	if r.BelowMinimum > 0 {
		parts = append(
			parts,
			fmt.Sprintf("Not shown: %s below the minimum severity.", count(r.BelowMinimum, "finding")),
		)
	}

	parts = append(parts, list("Not reviewed:", leftOut))

	for _, skipped := range r.Skipped {
		parts = append(parts, fmt.Sprintf("The reviewer %s was skipped.", skipped.Name))
	}

	for _, reviewer := range r.Reviewers {
		switch {
		case reviewer.FailedParts > 0 && reviewer.Parts > 1:
			parts = append(parts, fmt.Sprintf("The reviewer %s failed on %d of %d parts of the change.", reviewer.Name,
				reviewer.FailedParts, reviewer.Parts))
		case reviewer.FailedParts > 0:
			parts = append(parts, fmt.Sprintf("The reviewer %s failed.", reviewer.Name))
		case reviewer.Error != "":
			parts = append(parts, fmt.Sprintf("Some findings of %s may be missing.", reviewer.Name))
		}
	}

	last := r.lastNote()
	parts = append(parts, r.origin(), last)

	if len(r.Findings)+len(r.StillOpen) > 0 {
		answer := howToAnswer
		if last != "" {
			answer = howToAnswerLast
		}

		parts = append(parts, answer)
	}

	return forge.Join(append(parts, signature)...)
}

// Outcome returns the result in one line.
func (r *Report) Outcome() string {
	switch {
	case r.Covers == CoversNothingNew:
		return r.Marker().Outcome()
	case r.isEmpty():
		return nothingToReview
	case len(r.Findings) == 0:
		return withOpen(r.nothingFound(), len(r.StillOpen))
	default:
		return withOpen(r.countFindings(), len(r.StillOpen))
	}
}

// countFindings counts the findings by severity.
func (r *Report) countFindings() string {
	var counts []string

	for _, severity := range agent.Severities {
		number := 0

		for _, finding := range r.Findings {
			if finding.Severity == severity {
				number++
			}
		}

		if number == len(r.Findings) {
			return count(number, string(severity)+" finding")
		}

		if number > 0 {
			counts = append(counts, fmt.Sprintf("%d %s", number, severity))
		}
	}

	return count(len(r.Findings), "finding") + ": " + strings.Join(counts, ", ")
}

// The headings of the lists of earlier findings. PostedReview.Settled looks for the first two.
const (
	openHeading    = "Still open from earlier reviews:"
	settledHeading = "Fixed or settled from earlier reviews:"
	againHeading   = "Found again, but its thread is resolved:"
)

// openHeading returns the heading for StillOpen. The change can have fixed these findings, as long as nobody has checked.
func (r *Report) openHeading() string {
	if r.EarlierChecked {
		return openHeading
	}

	return "Unresolved from earlier reviews:"
}

// settled returns the earlier findings that are not open any more.
func (r *Report) settled() []OpenThread { return slices.Concat(r.Answered, r.Fixed) }

// ToResolve returns those of the threads now on the change that can be resolved, because the judge found the defect fixed
// in the code or settled by a reply. Each was started by a finding of lgta, is still open, and has exactly the comments that
// the judge read, which are none of strangers. A settled one needs a reply there, whatever the judge says. A finding in a
// summary has no thread of its own, and one in a plain comment cannot be resolved.
func (r *Report) ToResolve(now []forge.Thread) []forge.Thread {
	var threads []forge.Thread

	for _, thread := range now {
		isIt := func(settled OpenThread) bool { return settled.ID == thread.ID && settled.Number == 0 }
		isAnswered := len(thread.Comments) > 1 && slices.ContainsFunc(r.Answered, isIt)
		isUnchanged := func(judged forge.Thread) bool {
			return judged.ID == thread.ID && slices.EqualFunc(judged.Comments, thread.Comments, isSameComment)
		}

		isOfStranger := func(comment forge.Comment) bool { return !comment.Member && !comment.Own }

		if IsFinding(thread) && !thread.Resolved && !thread.Unresolvable &&
			(isAnswered || slices.ContainsFunc(r.Fixed, isIt)) &&
			slices.ContainsFunc(r.threads, isUnchanged) && !slices.ContainsFunc(thread.Comments, isOfStranger) {
			threads = append(threads, thread)
		}
	}

	return threads
}

func isSameComment(a, b forge.Comment) bool {
	return a.Author == b.Author && a.Body == b.Body && a.CreatedAt.Equal(b.CreatedAt)
}

// foundAgain returns the resolved threads because of which the judge dropped findings of this review, each with the first
// of them. Whoever resolved one can have believed that the defect was fixed.
func (r *Report) foundAgain() []OpenThread {
	var again []OpenThread

	for _, dropped := range r.Dropped {
		isResolved := func(thread forge.Thread) bool { return thread.Resolved && thread.URL == dropped.Thread }
		isListed := func(thread OpenThread) bool { return thread.URL == dropped.Thread }

		if dropped.Kind == agent.DropAlreadyRaised && dropped.Severity.AtLeast(r.minSeverity) &&
			slices.ContainsFunc(r.threads, isResolved) && !slices.ContainsFunc(again, isListed) {
			again = append(again, OpenThread{
				URL: dropped.Thread, Title: dropped.name(), File: dropped.File, Line: dropped.StartLine,
				BeforeChange: dropped.Side == agent.SideOld,
			})
		}
	}

	return again
}

// isEmpty reports whether nobody had anything to look at.
func (r *Report) isEmpty() bool { return len(r.Reviewers) == 0 && r.Judge == nil }

// nothingFound says that there are no findings to show, or only no new ones.
func (r *Report) nothingFound() string {
	isRaised := func(dropped Dropped) bool { return dropped.Kind == agent.DropAlreadyRaised }

	if len(r.StillOpen) > 0 || slices.ContainsFunc(r.Dropped, isRaised) {
		return "No new findings"
	}

	return "No findings"
}

// origin says what was reviewed, and who did it.
func (r *Report) origin() string {
	revision := shortID(r.HeadSHA)

	if r.Covers == CoversNothingNew {
		return fmt.Sprintf("%s has nothing to review that %s did not have.", revision, shortID(r.LastReview.HeadSHA))
	}

	if r.isEmpty() {
		return "Revision: " + revision
	}

	if len(r.Reviewers) == 0 {
		nothing := "Nothing to review at " + revision
		if r.Covers == CoversNew {
			nothing = fmt.Sprintf("Nothing new to review between %s and %s", shortID(r.LastReview.HeadSHA), revision)
		}

		return fmt.Sprintf("%s. Earlier findings checked by %s.", nothing, withModel(r.Judge.Name, r.Judge.Model))
	}

	var reviewers []string

	for _, reviewer := range r.Reviewers {
		if reviewer.FailedParts < reviewer.Parts {
			reviewers = append(reviewers, withModel(reviewer.Name, reviewer.Model))
		}
	}

	covered := revision
	if r.Covers == CoversNew {
		covered = fmt.Sprintf("only what is new between %s and %s,", shortID(r.LastReview.HeadSHA), revision)
	}

	text := fmt.Sprintf("Reviewed %s with %s.", covered, strings.Join(reviewers, ", "))
	if r.Judge != nil {
		text += fmt.Sprintf(" Findings checked by %s.", withModel(r.Judge.Name, r.Judge.Model))
	}

	return text
}

// shortID returns a commit ID the way people write it.
func shortID(commit string) string { return forge.CodeSpan(fmt.Sprintf("%.8s", commit)) }

// withModel names a reviewer together with its model.
func withModel(name, model string) string { return fmt.Sprintf("%s (%s)", name, forge.CodeSpan(model)) }

// describe names the finding of the thread, with a link to it.
func (t OpenThread) describe() string {
	place := "comment"

	switch {
	case t.File != "" && t.Line != 0:
		place = forge.Location(t.File, t.Line, t.Line, t.BeforeChange)
	case t.File != "":
		place = forge.CodeSpan(t.File)
	}

	link := fmt.Sprintf("[%s](%s)", place, t.URL)
	if t.Title == "" {
		return link
	}

	// The link comes first, because a title with an odd backtick could take it in.
	return link + ": " + escapeName(t.Title)
}

func describeAll(threads []OpenThread) []string {
	entries := make([]string, len(threads))
	for i, thread := range threads {
		entries[i] = thread.describe()
	}

	return entries
}

// list returns a Markdown list under a heading, or nothing without entries.
func list(heading string, entries []string) string {
	if len(entries) == 0 {
		return ""
	}

	if more := len(entries) - maxListed; more > 0 {
		entries = append(slices.Clone(entries[:maxListed]), fmt.Sprintf("and %d more", more))
	}

	return heading + "\n\n- " + strings.Join(entries, "\n- ")
}
