package cli

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/control"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/review"
	"github.com/Ch00k/lgta/internal/store"
)

// localReview is a review that this machine ran.
type localReview struct {
	store.Review
	report *review.Report // nil when it ended without one
	usages []store.Usage
}

// localReviews are those that this machine has kept of a change. Each is nil without one.
type localReviews struct {
	running *store.Review
	latest  *localReview // that is not running any more
	posted  *localReview // the last one on the change
}

// knownReviews are all reviews of a change. The posted and the loose ones are those of review.PostedReviews.
type knownReviews struct {
	local  localReviews
	posted []review.PostedReview
	loose  []review.PostedFinding
}

// shownReview is the last review of a change, or a review of a branch.
type shownReview struct {
	change        *forge.Change // as it is now, so the review may not cover its head; nil for a branch
	runningSince  *time.Time    // when a review began on this machine that is not finished; nil without one
	roundsUsed    int           // 0 when the forge shows no review
	roundsAllowed *int          // nil when that is not known

	localReview                      // without a record of this machine, what its summary says
	posted      *review.PostedReview // nil when this machine has a record of the review
	// findings are those of the review, resolved ones too. earlier has those of the reviews before it whose thread is not
	// resolved, also when the review found them settled.
	findings []shownFinding
	earlier  []shownFinding
}

// shownFinding is a finding with the thread in which to answer it.
type shownFinding struct {
	review.Finding
	settled *bool                 // fixed or answered, according to the last review; nil when that is not known
	posted  *review.PostedFinding // nil when it is not on the change
}

func showCommand(opts *options) *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "show <url>",
		Short: "Show the last review of a change",
		Long: `Show the last review of a pull request or merge request: its findings with their threads, and the unresolved findings
of earlier reviews. Cost and dropped findings show only on the machine that ran it.`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 || args[0] == "" {
				return misuseError{fmt.Errorf(`a URL is needed, such as "%s https://github.com/owner/name/pull/1"`,
					cmd.CommandPath())}
			}

			return atMost(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			files, err := opts.loadFiles(cmd)
			if err != nil {
				return err
			}

			place, err := files.ForReading(args[0])
			if err != nil {
				return misuseError{err}
			}

			found, err := findChange(cmd.Context(), place)
			if err != nil {
				return err
			}

			// After a move of the repository, a review can use another profile, or none.
			reviewed, _ := files.ForFound(found.file, found.change)
			found.file = reviewed.File

			shown, err := readLastReview(cmd.Context(), found, cmd.ErrOrStderr())
			if err != nil {
				return err
			}

			return shown.write(cmd.OutOrStdout(), asJSON)
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")

	return cmd
}

// readLastReview puts together what this machine and the forge know of the last review of a change.
func readLastReview(
	ctx context.Context,
	found foundChange,
	warnings io.Writer,
) (*shownReview, error) {
	known, err := readReviews(ctx, found, warnings)
	if err != nil {
		return nil, err
	}

	return known.last(ctx, found)
}

// readReviews reads the reviews of a change from this machine and from the forge. When this machine cannot read what it
// has kept, that is a warning, because the forge has the findings.
func readReviews(
	ctx context.Context,
	found foundChange,
	warnings io.Writer,
) (knownReviews, error) {
	threads, err := found.client.Threads(ctx, found.change)
	if err != nil {
		return knownReviews{}, fmt.Errorf("reading the threads on the change: %w", err)
	}

	posted, loose := review.PostedReviews(threads)

	local, err := readLocal(ctx, found.change, posted)
	if ctx.Err() != nil {
		return knownReviews{}, ctx.Err()
	}

	if err != nil {
		_, _ = fmt.Fprintln(warnings, "Cannot read the saved reviews:",
			review.Printable(err.Error()))
	}

	return knownReviews{local: local, posted: posted, loose: loose}, nil
}

// last returns the last review with what the forge knows of the change.
func (k knownReviews) last(ctx context.Context, found foundChange) (*shownReview, error) {
	shown, err := combine(found.change, k.local, k.posted, k.loose)
	if err != nil {
		return nil, err
	}

	shown.roundsAllowed = allowedRounds(ctx, found)

	return shown, nil
}

// readLocal reads what this machine has kept of the reviews of a change. With an error it returns nothing else.
func readLocal(ctx context.Context, change forge.Change, posted []review.PostedReview) (localReviews, error) {
	history, err := openStore(ctx)
	if err != nil {
		return localReviews{}, err
	}

	read := func(saved *store.Review, err error) (*localReview, error) {
		if saved == nil || err != nil {
			return nil, err
		}

		local := &localReview{Review: *saved}

		if len(saved.Report) > 0 {
			local.report = &review.Report{}
			if err := json.Unmarshal(saved.Report, local.report); err != nil {
				return nil, fmt.Errorf("reading the saved review: %w", err)
			}
		}

		local.usages, err = history.ReviewUsage(ctx, saved.ID)

		return local, err
	}

	var (
		local localReviews
		errs  [4]error
	)

	local.running, errs[0] = history.RunningReview(ctx, change.URL)
	local.latest, errs[1] = read(history.LatestReview(ctx, change.URL))

	if len(posted) > 0 {
		local.posted, errs[2] = read(history.PostedReview(ctx, change.URL, posted[len(posted)-1].Thread.URL))
	}

	errs[3] = history.UpdateChange(ctx, change)

	if err := errors.Join(append(errs[:], history.Close())...); err != nil {
		return localReviews{}, err
	}

	return local, nil
}

// allowedRounds returns how many reviews a change can have, or nil when that is not known.
func allowedRounds(ctx context.Context, found foundChange) *int {
	if found.file == nil {
		return nil
	}

	login, err := found.client.Login(ctx)
	if err != nil {
		return nil
	}

	return new(control.ReadDescription(found.change, login).Rounds(found.file.Review.Rounds))
}

// combine takes the reviews and the loose findings of review.PostedReviews.
//
// The last review is the latest one that was posted, or one of this machine that began after that and was not posted: a
// dry run or a failure.
func combine(
	change forge.Change,
	local localReviews,
	posted []review.PostedReview,
	loose []review.PostedFinding,
) (*shownReview, error) {
	shown := &shownReview{change: &change}
	if local.running != nil {
		shown.runningSince = &local.running.Started
	}

	if len(posted) == 0 {
		switch {
		case local.latest == nil && local.running != nil:
			return nil, fmt.Errorf("the first review of %s is not finished; it began on %s", change.URL,
				formatTime(local.running.Started))
		case local.latest == nil:
			return nil, fmt.Errorf(`there is no review of %[1]s yet; run "lgta review %[1]s"`, change.URL)
		}

		shown.addLocal(*local.latest, nil)
		shown.addEarlier(nil, loose)

		return shown, nil
	}

	last := posted[len(posted)-1]
	shown.roundsUsed = last.Marker.Round

	// The clocks of this machine and the forge can differ.
	ended := last.Posted()
	if local.posted != nil {
		ended = local.posted.Finished
	}

	switch {
	case local.latest != nil && local.latest.ReviewURL == "" && local.latest.Started.After(ended):
		shown.addLocal(*local.latest, nil)
		shown.addEarlier(posted, loose)
	case local.posted != nil:
		shown.addLocal(*local.posted, last.Findings)
		shown.addEarlier(posted[:len(posted)-1], loose)
	default:
		shown.addPosted(last)
		shown.addEarlier(posted[:len(posted)-1], loose)
	}

	return shown, nil
}

// showRun shows a review that this process ran, as far as it knows the change from before. The change is nil for a
// branch.
func showRun(change *forge.Change, run localReview) *shownReview {
	shown := &shownReview{change: change}
	shown.addLocal(run, nil)

	posted, loose := review.PostedReviews(run.report.Threads())
	shown.addEarlier(posted, loose)

	if run.ReviewURL != "" {
		shown.roundsUsed = run.Round
	} else if len(posted) > 0 {
		shown.roundsUsed = posted[len(posted)-1].Marker.Round
	}

	return shown
}

// addLocal adds a review that this machine ran, with its findings on the change if it is posted.
func (s *shownReview) addLocal(local localReview, posted []review.PostedFinding) {
	s.localReview = local

	if local.report == nil {
		return
	}

	for i, finding := range local.report.Findings {
		shown := shownFinding{Finding: finding, settled: new(false)}

		// Somebody can have deleted it.
		at := slices.IndexFunc(posted, func(p review.PostedFinding) bool { return p.Number == i+1 })
		if at >= 0 {
			shown.posted = &posted[at]
		}

		s.findings = append(s.findings, shown)
	}
}

// addPosted adds a review of which this machine has no record, mostly because another one ran it.
func (s *shownReview) addPosted(posted review.PostedReview) {
	s.localReview = localReview{Review: store.Review{
		Finished: posted.Posted(),
		Ending: store.Ending{
			Outcome: store.OutcomeDone, Head: posted.Marker.Head, Round: posted.Marker.Round,
			Result: posted.Marker.Outcome(), ReviewURL: posted.Thread.URL,
		},
	}}
	s.posted = &posted

	for _, finding := range posted.Findings {
		s.findings = append(s.findings, showPosted(finding, new(false)))
	}
}

// addEarlier adds those findings of earlier reviews that are not resolved. The last review has to be there already,
// because it says which of them are settled.
func (s *shownReview) addEarlier(earlier []review.PostedReview, loose []review.PostedFinding) {
	var findings []review.PostedFinding
	for _, posted := range earlier {
		findings = append(findings, posted.Findings...)
	}

	for _, finding := range append(findings, loose...) {
		if !finding.Thread.Resolved {
			s.earlier = append(s.earlier, showPosted(finding, s.isSettled(finding)))
		}
	}
}

// isSettled reports whether the last review found a finding of an earlier one fixed or settled, or nil when nobody knows.
func (s *shownReview) isSettled(earlier review.PostedFinding) *bool {
	switch {
	case s.posted != nil:
		return s.posted.Settled(earlier)
	case s.report == nil:
		return nil
	}

	number := 0
	if earlier.InSummary {
		number = earlier.Number // because the findings of a summary share its thread
	}

	isListed := func(list []review.OpenThread) bool {
		return slices.ContainsFunc(list, func(listed review.OpenThread) bool {
			return listed.ID == earlier.Thread.ID && listed.Number == number
		})
	}

	switch {
	case isListed(s.report.Fixed), isListed(s.report.Answered):
		return new(true)
	case s.report.EarlierChecked && isListed(s.report.StillOpen):
		return new(false)
	default:
		return nil
	}
}

// showPosted describes a finding by its thread, whose line can have moved since, or be gone.
func showPosted(finding review.PostedFinding, settled *bool) shownFinding {
	thread := finding.Thread

	side := agent.SideNew
	if thread.BeforeChange {
		side = agent.SideOld
	}

	return shownFinding{
		Finding: review.Finding{
			Finding: agent.Finding{
				File: thread.File, StartLine: thread.Line, EndLine: thread.Line, Side: side,
				Severity: finding.Severity, Title: cmp.Or(finding.Title, "The comment was edited"), Body: finding.Body,
			},
			Placed: thread.File != "", Reviewers: finding.Reviewers, Unchecked: finding.Unchecked,
		},
		settled: settled,
		posted:  &finding,
	}
}

// write prints the review for a person or as JSON.
func (s *shownReview) write(w io.Writer, asJSON bool) error {
	if asJSON {
		return review.WriteJSON(w, s.document())
	}

	_, err := io.WriteString(w, review.Printable(s.format()))

	return err
}

// format returns the text for a person about the review of a change.
func (s *shownReview) format() string {
	var text strings.Builder

	fmt.Fprintf(&text, "%s\n%s (%s)\n", oneLine(s.change.Title), s.change.URL, s.change.State)
	s.formatDetails(&text)
	text.WriteString("\n")

	for i, finding := range s.findings {
		finding.WriteText(&text, i+1, finding.notes()...)
	}

	if s.report != nil {
		review.WriteDropped(&text, s.report.Dropped)
	}

	if len(s.earlier) > 0 {
		text.WriteString("Unresolved from earlier reviews:\n\n")
	}

	for i, finding := range s.earlier {
		finding.WriteHead(&text, i+1, finding.notes()...)
		text.WriteString("\n")
	}

	if s.report != nil {
		s.report.WriteProblems(&text)
	}

	if len(s.usages) > 0 {
		if !strings.HasSuffix(text.String(), "\n\n") {
			text.WriteString("\n")
		}

		writeUsage(&text, s.usages)
	}

	return strings.TrimRight(text.String(), "\n") + "\n"
}

func (s *shownReview) formatDetails(text *strings.Builder) {
	kind := "Review"
	if s.DryRun {
		kind = "Dry run"
	}

	result := string(s.Outcome)
	if s.Outcome == store.OutcomeDone {
		result = cmp.Or(s.Result, "finished")
	}

	fmt.Fprintf(text, "%s of %.8s on %s: %s\n", kind, s.Head, formatTime(s.ended()), result)

	if s.ReviewURL != "" {
		round := fmt.Sprintf("Round %d", s.Round)

		switch {
		// A review with nothing to review does not count.
		case s.Round == 0:
			round = "Posted"
		// The limit can have been lowered since.
		case s.roundsAllowed != nil && *s.roundsAllowed >= s.Round:
			round += fmt.Sprintf(" of %d", *s.roundsAllowed)
		}

		fmt.Fprintf(text, "%s: %s\n", round, s.ReviewURL)
	}

	switch {
	case s.report == nil:
	case s.report.Covers == review.CoversEverything:
		text.WriteString("Covers the whole change.\n")
	case s.report.Covers == review.CoversNew && len(s.report.Reviewers) == 0:
		fmt.Fprintf(
			text,
			"Only checked earlier findings; nothing new since %.8s: %s\n",
			s.report.LastReview.HeadSHA,
			s.report.LastReview.URL,
		)
	case s.report.Covers == review.CoversNew:
		fmt.Fprintf(text, "Covers only what is new since %.8s: %s\n", s.report.LastReview.HeadSHA,
			s.report.LastReview.URL)
	}

	if s.change.HeadSHA != s.Head {
		fmt.Fprintf(text, "The change has a newer revision: %.8s\n", s.change.HeadSHA)
	}

	if s.runningSince != nil {
		fmt.Fprintf(text, "Another review has been running since %s.\n", formatTime(*s.runningSince))
	}

	if s.Error != "" {
		fmt.Fprintf(text, "Error: %s\n", review.IndentRest(s.Error))
	}

	if s.posted != nil {
		fmt.Fprintf(
			text,
			"Reviewed on another machine, so cost and dropped findings are unknown.\n\n%s\n",
			review.Indent(s.posted.Summary()),
		)
	}
}

// ended returns when the review ended, or when it began if it crashed.
func (r localReview) ended() time.Time {
	if r.Finished.IsZero() {
		return r.Started
	}

	return r.Finished
}

// notes say where to answer the finding, who has, and whether the last review found it settled.
func (f shownFinding) notes() []string {
	if f.posted == nil {
		return []string{"without a thread on the change"}
	}

	var (
		notes   []string
		authors []string
	)

	switch thread := f.posted.Thread; {
	case f.posted.InSummary:
		notes = append(notes, "in the summary, without a thread: "+thread.URL)
	case thread.Resolved:
		notes = append(notes, fmt.Sprintf("resolved in the thread %s: %s", thread.ID, thread.URL))
	default:
		notes = append(notes, fmt.Sprintf("open in the thread %s: %s", thread.ID, thread.URL))
	}

	for _, reply := range f.replies() {
		if !slices.Contains(authors, reply.Author) {
			authors = append(authors, reply.Author)
		}
	}

	if len(authors) > 0 {
		notes = append(notes, "answered by "+strings.Join(authors, ", "))
	}

	if f.settled != nil && *f.settled {
		notes = append(notes, "fixed or settled, according to the last review")
	}

	return notes
}

// replies returns what the user and the members of the project answered in the thread. What others write does not count,
// so the judge does not see it either.
func (f shownFinding) replies() []forge.Comment {
	return slices.DeleteFunc(slices.Clone(f.posted.Thread.Comments[1:]), func(comment forge.Comment) bool {
		return !comment.Member && !comment.Own
	})
}

func formatTime(moment time.Time) string { return moment.Local().Format("2 January at 15:04") }
