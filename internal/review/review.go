// Package review runs a review: it gathers what the reviewers need, runs them, and checks what they return.
package review

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gitrepo"
	"github.com/Ch00k/lgta/internal/logfile"
)

// staleAfter is the age at which the files of a run are left over from a crash. No run takes this long.
const staleAfter = 48 * time.Hour

// Pipeline reviews changes with the same reviewers and settings.
type Pipeline struct {
	CacheDir       string // keeps the clones, and the files of a review while it runs
	Reviewers      []Reviewer
	Judge          Reviewer       // checks what the reviewers find; its focus does not matter
	Timeout        time.Duration  // for each run of a reviewer or the judge
	Slots          *Slots         // limits how many agents run at the same time
	MaxPlanPercent PlanPercent    // a subscription of which this much is used is left alone
	MinSeverity    agent.Severity // milder findings are kept in the report, but only their number is shown
	Progress       io.Writer      // gets one line at a time; several goroutines write to it
	// Log gets what only a log has: what the agents do and find. What Progress gets does not go there too. It can be nil.
	Log *logfile.Log
	// MaxUSDPerDay is what may be spent on API keys in a day. Spent returns what was spent since a time. When it fails,
	// reviewers on API keys are skipped.
	MaxUSDPerDay float64
	Spent        func(ctx context.Context, since time.Time) (float64, error)
	// OnRun gets every run of an agent when it ends, also when it failed, because that costs too. Several goroutines call
	// it.
	OnRun func(Run)
	// OnSize gets the size of the change as soon as it is known, before any agent runs. It can be nil.
	OnSize func(Size)
	// OnActivity gets what each reviewer and the judge do, whenever that changes. It has to return quickly. Several
	// goroutines call it. It can be nil.
	OnActivity func(Activity)
	// ShowsActivity says that the user can see what OnActivity gets, so that Progress needs no lines about it.
	ShowsActivity bool
	// Prepare makes everything ready that the reviewers need to start, which can take minutes. It is called once it is
	// certain that there is something to review, and before any time limit starts.
	Prepare func(context.Context) error
}

// maxRunning is how many agents run at the same time. Each takes a few hundred MB of memory, and Docker on a Mac has 8 GB
// or less by default.
const maxRunning = 4

// Slots are what a run of an agent needs before it can start. Each channel has an entry for everyone who has a place, and
// lets the others in by the order in which they came.
type Slots struct {
	agents chan struct{} // for each agent that runs
	turn   chan struct{} // for the one run that has the shared login, or gets it as soon as it has a place
}

// NewSlots returns the slots for as many agents as a laptop can run at the same time.
func NewSlots() *Slots { return newSlots(maxRunning) }

func newSlots(number int) *Slots {
	return &Slots{agents: make(chan struct{}, number), turn: make(chan struct{}, 1)}
}

// forRun waits until a run can start and returns a function that lets others start. A run that needs the shared login
// first waits for its turn, so that it does not keep agents from running that do not need it.
func (s *Slots) forRun(ctx context.Context, sharesLogin bool) (release func(), err error) {
	if sharesLogin {
		return take(ctx, s.turn, s.agents)
	}

	return take(ctx, s.agents)
}

// take waits for a place in each of the channels, one after the other, and returns a function that gives them up.
func take(ctx context.Context, needed ...chan struct{}) (release func(), err error) {
	taken := 0
	release = func() {
		for _, places := range needed[:taken] {
			<-places
		}
	}

	for _, places := range needed {
		select {
		case places <- struct{}{}:
			taken++
		case <-ctx.Done():
			release()
			return nil, ctx.Err()
		}
	}

	return release, nil
}

// Reviewer is an agent that looks for defects.
type Reviewer struct {
	Name  string
	Model string
	Focus string // what to look for; empty means everything
	Plan  string // the same for all that share a subscription; empty with an API key
	Agent agent.Agent
	// SharesLogin says that its login is one for all such reviewers, which only one run at a time can have.
	SharesLogin bool

	tracker *tracker // while it takes part in a review
}

// Run is what one run of an agent took.
type Run struct {
	Reviewer string // the name
	Role     agent.Role
	Model    string // that answered, see agent.Result
	Usage    agent.Usage
	Took     time.Duration
}

// Size is how many lines a change adds and removes, and how many the patches that the reviewers get do. In a review of what
// is new, these start from the last review, except for files where it is not clear what is new. So they are not a part of
// the first two. Files that are left out do not count.
type Size struct {
	Added, Removed                 int
	ReviewedAdded, ReviewedRemoved int
}

// Report is the outcome of a review. The database keeps it as JSON.
type Report struct {
	URL       string           `json:"url,omitzero"` // empty without a pull request, like Title
	Title     string           `json:"title,omitzero"`
	Base      string           `json:"base"` // the name of the target branch
	HeadSHA   string           `json:"head_sha"`
	Covers    Coverage         `json:"covers"`
	Files     []string         `json:"files"` // that the reviewers got
	LeftOut   []LeftOut        `json:"left_out"`
	Skipped   []Skipped        `json:"skipped"`
	Reviewers []ReviewerReport `json:"reviewers"` // empty when there was nothing to review
	Judge     *JudgeReport     `json:"judge"`     // nil when there was nothing to check
	Findings  []Finding        `json:"findings"`  // worst first
	Dropped   []Dropped        `json:"dropped"`   // by the judge
	// BelowMinimum counts the findings that are milder than the configured minimum.
	BelowMinimum int `json:"below_min_severity"`
	// Milder are these findings. It is nil in the report of an lgta that did not keep them.
	Milder []Finding `json:"findings_below_min_severity"`
	// StillOpen are the findings of earlier reviews that are neither resolved nor in Fixed or Answered.
	StillOpen []OpenThread `json:"still_open"`
	// Fixed are those whose defect the judge found gone from the code. Once the review is posted, their threads get resolved,
	// see ToResolve.
	Fixed []OpenThread `json:"fixed"`
	// Answered are those that a member's reply settles. Their threads stay open, because closing a discussion is up to
	// people.
	Answered       []OpenThread `json:"answered"`
	EarlierChecked bool         `json:"earlier_checked"`     // the judge has said that all of StillOpen are open
	LastReview     *PastReview  `json:"last_review"`         // the one before this; nil without one
	ReviewURL      string       `json:"review_url,omitzero"` // empty unless the review was posted

	// Posting needs these too.
	files     []gitrepo.File
	mergeBase string
	round     int // how many reviews the change has had with this one, see Marker
	maxRounds int // how many reviews the change can have, or 0 without a limit
	seen      time.Time

	threads     []forge.Thread // on the change when the review began
	incomplete  bool           // the review failed, so there can be more to find
	minSeverity agent.Severity // only the number of milder findings is shown
}

// Threads returns the threads that were on the change when the review began.
func (r *Report) Threads() []forge.Thread { return r.threads }

// Rival returns a review that another lgta posted since this one began, and that makes this one superfluous if it is of the
// same revision, or nil. The threads are those on the change now.
//
// A review with news does not give way to a summary that only says that nothing was new. That one stands for the review
// before it, which covers its revision too.
func (r *Report) Rival(now []forge.Thread) *PastReview {
	head := ""

	for _, thread := range slices.Backward(now) {
		marker, ok := ReadMarker(thread)
		if !ok {
			continue
		}

		if slices.ContainsFunc(r.threads, func(known forge.Thread) bool { return known.URL == thread.URL }) {
			return nil
		}

		head = cmp.Or(head, marker.Head)

		if marker.Result != resultNothingNew || !r.HasNews() {
			return &PastReview{HeadSHA: head, URL: thread.URL, marker: marker}
		}
	}

	return nil
}

// LeftOut is a changed file that nobody reviewed, or a binary one, which the reviewers know only by name.
type LeftOut struct {
	File   string `json:"file"`
	Reason string `json:"reason"`
}

// Skipped is a reviewer that did not run, because its subscription is used too much, the vendor rejects its login, or
// enough was spent on API keys. It is also a reviewer or the judge that ran and reached the limit of its plan, if that
// stopped the review.
type Skipped struct {
	Name     string    `json:"name"`
	Reason   string    `json:"reason"`
	ResetsAt time.Time `json:"resets_at,omitzero"`

	unknown  bool  // nobody knows whether the limit is reached, so waiting does not help
	rejected error // why the vendor rejects the login, or nil when it is a limit
}

// ReviewerReport is how the runs of one reviewer went, one for each part of the change.
type ReviewerReport struct {
	Name        string      `json:"name"`
	Model       string      `json:"model"`
	Parts       int         `json:"parts"`
	FailedParts int         `json:"failed_parts"`
	Error       string      `json:"error,omitzero"` // why it failed, or why findings can be missing
	Seconds     float64     `json:"seconds"`        // of all runs together
	Usage       agent.Usage `json:"usage"`          // likewise
}

// JudgeReport is how the run of the judge went.
type JudgeReport struct {
	Name    string      `json:"name"`
	Model   string      `json:"model"`
	Error   string      `json:"error,omitzero"` // why it failed, or what of its answer could not be used
	Seconds float64     `json:"seconds"`
	Usage   agent.Usage `json:"usage"`
}

// Finding is a defect with who found it.
type Finding struct {
	agent.Finding
	// Placed says that the lines are in the diff, so that a comment can be attached to them.
	Placed    bool     `json:"placed"`
	Reviewers []string `json:"reviewers"`
	// Unchecked says that no judge looked at it.
	Unchecked bool `json:"unchecked,omitzero"`
}

// Dropped is a finding that the judge left out.
type Dropped struct {
	Finding
	Kind   agent.DropKind `json:"kind"`
	Reason string         `json:"reason"`
	Thread string         `json:"thread,omitzero"` // the address of the one that already raises it
}

// OpenThread is a thread on the forge that holds a finding of an earlier review, or the summary that has it.
type OpenThread struct {
	ID     string `json:"id"` // as the forge names it
	URL    string `json:"url"`
	Number int    `json:"number,omitzero"` // of the finding in that summary, or 0 when it has a thread of its own
	// Title is the severity and the title of the finding, or empty when somebody has rewritten the comment.
	Title string `json:"title,omitzero"`
	File  string `json:"file,omitzero"` // empty for a comment on the change as a whole
	Line  int    `json:"line,omitzero"` // 0 when the line is gone
	// BeforeChange says that the change removed the line, whose number is that in the old file.
	BeforeChange bool `json:"before_change,omitzero"`
}

// subject is what a review is about.
type subject struct {
	repo       *gitrepo.Repo
	change     *forge.Change // nil without a pull request
	references []forge.Reference
	threads    []forge.Thread
	// earlier has the IDs of the unresolved threads that hold findings of earlier reviews.
	earlier    []string
	request    Request
	last       *PastReview // nil without one
	lastIsGone bool        // its commits cannot be fetched any more
	head       string      // the commit to review
	target     string      // the commit of the target branch
	targetName string
}

// ReviewChange reviews a pull request or merge request. The token is for fetching the repository. After an earlier
// review it covers only what is new since then, unless the request says otherwise. When nothing is new, it costs nothing
// and the report says so, see Coverage. When the change has no round left, it fails with a *RoundsError before it costs
// anything.
//
// When the review fails after reviewers have found something, or while findings of earlier reviews are open, it returns
// the report too, with the new findings unchecked. It also does so with a *LimitError, and with an error that wraps an
// *agent.PlanLimitError because the limit of a plan stopped the review: the report says who has to wait for it.
func (p *Pipeline) ReviewChange(
	ctx context.Context,
	client forge.Forge,
	token string,
	change forge.Change,
	request Request,
) (*Report, error) {
	p.log("Fetching %s", change.Repo)

	cache := gitrepo.Cache{Dir: filepath.Join(p.CacheDir, "clones")}
	remote := gitrepo.Remote{URL: change.CloneURL, Token: token}

	repo, err := cache.Fetch(ctx, remote, change.HeadSHA, change.BaseSHA)
	if err != nil {
		return nil, err
	}

	if err := cache.RemoveUnused(ctx); err != nil {
		p.log("Could not remove clones that were not used for long: %v", err)
	}

	references, err := client.Referenced(ctx, change, maxReferences)

	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case err != nil:
		p.log("Reviewing without something that the description refers to: %v", err)
	}

	threads, err := client.Threads(ctx, change)
	if err != nil {
		return nil, fmt.Errorf("reading the threads on the change: %w", err)
	}

	last := LastReview(threads)
	lastIsGone := false

	if last != nil && !request.Full {
		// With all commits, in case that a damaged clone is made again.
		_, err := cache.Fetch(ctx, remote, change.HeadSHA, change.BaseSHA, last.marker.Head, last.marker.Base)
		lastIsGone = errors.Is(err, gitrepo.ErrCommitGone)

		if err != nil && !lastIsGone {
			return nil, err
		}
	}

	return p.inRunDir(func(dir string) (*Report, error) {
		return p.review(ctx, dir, subject{
			repo:       repo,
			change:     &change,
			references: references,
			threads:    threads,
			earlier:    openFindings(threads),
			request:    request,
			last:       last,
			lastIsGone: lastIsGone,
			head:       change.HeadSHA,
			target:     change.BaseSHA,
			targetName: change.BaseBranch,
		})
	})
}

// ReviewBranch reviews the commits that are checked out in a local repository and that base, a branch or another
// revision, does not have. It returns a report and an error in the same cases as ReviewChange.
func (p *Pipeline) ReviewBranch(ctx context.Context, local *gitrepo.Local, base string) (*Report, error) {
	head, err := local.Head(ctx)
	if err != nil {
		return nil, err
	}

	target, err := local.Commit(ctx, base)
	if err != nil {
		return nil, err
	}

	if upstream := local.NewerUpstream(ctx, base, head); upstream != "" {
		p.log("%s is behind %s, so the review also covers commits that are already there. Use --base %[2]s.",
			base, upstream)
	}

	return p.inRunDir(func(dir string) (*Report, error) {
		repo, err := local.Copy(ctx, filepath.Join(dir, "repo.git"))
		if err != nil {
			return nil, err
		}

		return p.review(ctx, dir, subject{repo: repo, head: head, target: target, targetName: base})
	})
}

// inRunDir calls run with a private directory that is removed afterwards.
func (p *Pipeline) inRunDir(run func(dir string) (*Report, error)) (report *Report, err error) {
	runs := filepath.Join(p.CacheDir, "runs")
	if err := os.MkdirAll(runs, 0o700); err != nil {
		return nil, fmt.Errorf("creating the cache: %w", err)
	}

	p.removeStale(runs)

	dir, err := os.MkdirTemp(runs, "")
	if err != nil {
		return nil, fmt.Errorf("creating a directory for the review: %w", err)
	}

	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			p.log("Could not remove the files of the review: %v", err)
		}
	}()

	return run(dir)
}

// removeStale removes the files of reviews that were killed.
func (p *Pipeline) removeStale(runs string) {
	entries, err := os.ReadDir(runs)
	if err != nil {
		p.log("Could not look for files that were left behind: %v", err)
		return
	}

	for _, entry := range entries {
		info, err := entry.Info()
		if err != nil || time.Since(info.ModTime()) < staleAfter {
			continue
		}

		if err := os.RemoveAll(filepath.Join(runs, entry.Name())); err != nil {
			p.log("Could not remove files that were left behind: %v", err)
		}
	}
}

func (p *Pipeline) review(ctx context.Context, dir string, s subject) (*Report, error) {
	mergeBase, err := s.repo.MergeBase(ctx, s.target, s.head)
	if err != nil {
		return nil, err
	}

	diff, err := s.repo.Diff(ctx, mergeBase, s.head, s.target)
	if err != nil {
		return nil, err
	}

	report := newReport(s, diff)
	report.files, report.mergeBase = diff.Files, mergeBase

	toReview, err := p.scope(ctx, s, report)
	if err != nil {
		return nil, err
	}

	if p.OnSize != nil {
		size := Size{}
		size.Added, size.Removed = countLines(diff.Files...)
		size.ReviewedAdded, size.ReviewedRemoved = countLines(toReview...)
		p.OnSize(size)
	}

	for _, file := range toReview {
		report.Files = append(report.Files, file.Path)
	}

	// The code can have lost everything to review while findings are open, which the judge has to check then.
	isNeeded := report.HasNews() && (len(toReview) > 0 || len(s.earlier) > 0)

	if err := report.setRound(s.request, isNeeded); err != nil {
		return nil, err
	}

	// Until the judge says that some are fixed, all earlier findings count as open.
	newJudgeInput(s, nil).sortEarlier(report, agent.Judgement{})

	if !isNeeded {
		return report, nil
	}

	task := agent.Task{Checkout: filepath.Join(dir, "checkout"), Inputs: filepath.Join(dir, "inputs")}

	deviations, err := s.repo.Checkout(ctx, task.Checkout, s.head, s.target)
	if err != nil {
		return nil, err
	}

	provided, parts, err := writeInputs(ctx, task.Inputs, s, diff, toReview, report.Covers == CoversNew, deviations)
	if err != nil {
		return nil, err
	}

	// This comes last before the agents run, because it can show on the change that a review is running.
	if err := p.Prepare(ctx); err != nil {
		return nil, err
	}

	// Without files, only the judge has something to do.
	reviewers := slices.Clone(p.Reviewers)
	if len(toReview) == 0 {
		reviewers = nil
	}

	for i := range reviewers {
		reviewers[i].tracker = p.track(reviewers[i].Name, agent.RoleReviewer, parts)
	}

	p.Judge.tracker = p.track(p.Judge.Name, agent.RoleJudge, 1)

	reviewers, err = p.withinLimits(ctx, report, reviewers)
	if errors.As(err, new(*LimitError)) {
		report.incomplete = true
		return report, err
	}

	if err != nil {
		return nil, err
	}

	found, err := p.findDefects(ctx, report, reviewers, task, provided, parts)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	if err != nil {
		if len(found) == 0 && len(report.StillOpen) == 0 && !errors.As(err, new(*agent.PlanLimitError)) {
			return nil, err
		}

		report.Findings, report.incomplete = unchecked(found), true
		p.sortOut(report)

		return report, err
	}

	input := newJudgeInput(s, found)
	report.Findings = found

	if len(found) > 0 || len(input.earlier) > 0 {
		err = p.judge(ctx, report, task, provided, input, diff.Files)
		if err != nil && !errors.As(err, new(*JudgeError)) {
			return nil, err
		}
	} else {
		p.Judge.tracker.end("nothing to check")
	}

	report.incomplete = err != nil
	p.sortOut(report)

	return report, err
}

// findDefects runs the reviewers and puts how they did into the report. When it returns an error, what they found is
// still good. Without parts nobody runs.
func (p *Pipeline) findDefects(
	ctx context.Context,
	report *Report,
	reviewers []Reviewer,
	task agent.Task,
	provided inputs,
	parts int,
) ([]Finding, error) {
	if parts == 0 {
		return []Finding{}, nil
	}

	p.log("Reviewing %s with %s", describeSize(len(report.Files), parts), names(reviewers))

	return collect(report, reviewers, p.runReviewers(ctx, reviewers, task, provided, report.files, parts))
}

func newReport(s subject, diff gitrepo.Diff) *Report {
	report := &Report{
		Base:       s.targetName,
		HeadSHA:    s.head,
		Covers:     CoversEverything,
		Files:      []string{},
		LeftOut:    []LeftOut{},
		Skipped:    []Skipped{},
		Reviewers:  []ReviewerReport{},
		Findings:   []Finding{},
		Milder:     []Finding{},
		Dropped:    []Dropped{},
		StillOpen:  []OpenThread{},
		Fixed:      []OpenThread{},
		Answered:   []OpenThread{},
		LastReview: s.last,
		threads:    s.threads,
	}

	if s.change != nil {
		report.URL = s.change.URL
		report.Title = s.change.Title
	}

	// The binary files come first, because a long list is cut, and the project has not asked to leave them out. Of a deleted
	// one there is nothing to show.
	for _, file := range diff.Files {
		if file.Binary && file.Status != gitrepo.StatusDeleted {
			report.LeftOut = append(report.LeftOut, LeftOut{File: file.Path, Reason: "binary"})
		}
	}

	for _, file := range diff.LeftOut {
		report.LeftOut = append(report.LeftOut, LeftOut{File: file.Path, Reason: file.Reason})
	}

	return report
}

func names(reviewers []Reviewer) string {
	names := make([]string, len(reviewers))
	for i, reviewer := range reviewers {
		names[i] = reviewer.Name
	}

	return strings.Join(names, ", ")
}

func describeSize(files, parts int) string {
	size := count(files, "file")
	if parts > 1 {
		size += fmt.Sprintf(" in %d parts", parts)
	}

	return size
}

// runResult is what one run of a reviewer gave.
type runResult struct {
	findings []Finding
	err      error // why it failed
	unusable error // why findings can be missing
	took     time.Duration
	usage    agent.Usage
}

// runReviewers runs every reviewer on every part and waits for all of them. The results are by reviewer, then by part.
func (p *Pipeline) runReviewers(
	ctx context.Context,
	reviewers []Reviewer,
	task agent.Task,
	provided inputs,
	files []gitrepo.File,
	parts int,
) [][]runResult {
	results := make([][]runResult, len(reviewers))
	left := make([]atomic.Int64, len(reviewers)) // parts of each reviewer

	var running sync.WaitGroup

	for i, reviewer := range reviewers {
		results[i] = make([]runResult, parts)
		left[i].Store(int64(parts))

		for number := range parts {
			running.Go(func() {
				results[i][number] = p.runReviewer(
					ctx, reviewer, number, task, provided.forPart(number+1, parts), files)

				// Whoever finishes the last part sees the results of the others.
				if ctx.Err() == nil && left[i].Add(-1) == 0 {
					reviewer.tracker.end(describeRuns(results[i]))
				}
			})
		}
	}

	running.Wait()

	return results
}

// describeRuns says in a few words how all runs of a reviewer went.
func describeRuns(runs []runResult) string {
	found, failed, areMissing := 0, 0, false

	for _, run := range runs {
		found += len(run.findings)
		areMissing = areMissing || run.unusable != nil

		if run.err != nil {
			failed++
		}
	}

	outcome := count(found, "finding")

	switch {
	case failed == len(runs):
		return "failed"
	case failed > 0:
		return fmt.Sprintf("%s, %d of %d parts failed", outcome, failed, len(runs))
	case areMissing:
		return outcome + ", some may be missing"
	default:
		return outcome
	}
}

func (p *Pipeline) runReviewer(
	ctx context.Context,
	reviewer Reviewer,
	part int, // from 0
	task agent.Task,
	provided inputs,
	files []gitrepo.File,
) runResult {
	task.Prompt = reviewerPrompt(provided, reviewer.Focus)
	task.Schema = agent.FindingsSchema()

	name := reviewer.Name
	if provided.Part > 0 {
		name += fmt.Sprintf(", part %d of %d", provided.Part, provided.Parts)
	}

	answer, took, err := p.run(ctx, reviewer, agent.RoleReviewer, name, part, task)
	result := runResult{took: took, usage: answer.Usage}

	var found []agent.Finding

	// After a failure, the output can hold findings that are still good.
	if err == nil || len(answer.Output) > 0 {
		var invalid error

		found, invalid = agent.ParseFindings(answer.Output)
		err = errors.Join(err, invalid)
	}

	for _, finding := range found {
		p.Log.Debug(name + ": found " + onOneLine(finding))

		placed, ok := place(finding, files)
		result.findings = append(result.findings,
			Finding{Finding: placed, Placed: ok, Reviewers: []string{reviewer.Name}})
	}

	if len(found) == 0 {
		result.err = err
	} else {
		result.unusable = err
	}

	if ctx.Err() == nil {
		p.logResult(name, result)
	}

	return result
}

// run waits for a free slot and lets the reviewer's agent do the task there. The wait does not count towards the time
// limit, which the agent itself applies.
func (p *Pipeline) run(
	ctx context.Context,
	reviewer Reviewer,
	role agent.Role,
	label string, // for the log
	part int, // from 0
	task agent.Task,
) (agent.Result, time.Duration, error) {
	release, err := p.Slots.forRun(ctx, reviewer.SharesLogin)
	if err != nil {
		return agent.Result{}, 0, err
	}
	defer release()

	task.Timeout = p.Timeout
	task.OnProgress = func(progress agent.Progress) {
		reviewer.tracker.use(part, progress.Usage)

		for _, step := range progress.Steps {
			p.Log.Debug(label + ": " + step)
		}

		if progress.AskedAgain {
			reviewer.tracker.askAgain(part)

			if p.OnActivity != nil {
				p.logActivity("%s is asked again, because its answer did not have the requested format", label)
			}
		}
	}

	reviewer.tracker.begin()
	p.Log.Debug(label + ": started")

	started := time.Now()
	result, err := reviewer.Agent.Run(ctx, task)
	took := time.Since(started)

	reviewer.tracker.use(part, result.Usage)

	if ctx.Err() == nil {
		reviewer.tracker.finishPart(part)
	}

	p.OnRun(Run{Reviewer: reviewer.Name, Role: role, Model: result.Model, Usage: result.Usage, Took: took})

	return result, took, err
}

func (p *Pipeline) logResult(name string, result runResult) {
	outcome := count(len(result.findings), "finding")

	switch {
	case result.err != nil:
		p.Log.Error(name + " failed: " + result.err.Error())

		outcome = "failed"
	case result.unusable != nil:
		outcome += " (" + result.unusable.Error() + ")"
	}

	p.logActivity("%s: %s; %s", name, outcome, describeUsage(result.took, result.usage))
}

// describeUsage leaves out what is not known.
func describeUsage(took time.Duration, usage agent.Usage) string {
	line := took.Round(time.Second).String()

	if read := usage.InputTokens + usage.CacheReadTokens + usage.CacheWriteTokens; read > 0 {
		line += fmt.Sprintf(", %d tokens in", read)
	}

	if usage.OutputTokens > 0 {
		line += fmt.Sprintf(", %d out", usage.OutputTokens)
	}

	if usage.CostUSD != nil {
		line += fmt.Sprintf(", $%.3f at API prices", *usage.CostUSD)
	}

	return line
}

func seconds(took time.Duration) float64 { return took.Round(time.Second).Seconds() }

// collect puts how the reviewers did into the report and returns what they found. When no reviewer without a focus
// finished one of the parts, it returns an error as well, because nobody looked for everything there. That is an
// *agent.UnavailableError when it can succeed later, and wraps an *agent.PlanLimitError when it can after a reset.
func collect(report *Report, reviewers []Reviewer, results [][]runResult) ([]Finding, error) {
	var (
		found    = []Finding{}
		failures []error
		parts    = len(results[0])
		reviewed = map[int]bool{} // by number of the part
		who      = "no reviewer"
		limited  []Skipped
	)

	for i, runs := range results {
		reviewer := reviewers[i]
		summary := ReviewerReport{Name: reviewer.Name, Model: reviewer.Model, Parts: len(runs)}

		var (
			took     time.Duration
			problems []string
		)

		for number, result := range runs {
			took += result.took
			summary.Usage = summary.Usage.Plus(result.usage)
			found = append(found, result.findings...)

			switch {
			case result.err != nil:
				summary.FailedParts++
			case reviewer.Focus == "":
				reviewed[number] = true
			default:
				who = "no reviewer without a focus"
			}

			// Often every part fails for the same reason.
			if err := cmp.Or(result.err, result.unusable); err != nil && !slices.Contains(problems, err.Error()) {
				problems = append(problems, err.Error())
			}
		}

		summary.Seconds = seconds(took)
		summary.Error = strings.Join(problems, "\n")
		report.Reviewers = append(report.Reviewers, summary)

		if summary.FailedParts > 0 {
			failures = append(failures, fmt.Errorf("%s: %s", summary.Name, IndentRest(summary.Error)))
		}

		if limit := latestLimit(runs); limit != nil {
			limited = append(limited, atLimit(reviewer.Name, limit))
		}
	}

	if missing := parts - len(reviewed); missing > 0 {
		what := ""
		if parts > 1 {
			what = fmt.Sprintf(" %d of the %d parts", missing, parts)
		}

		err := blame(reviewers, results, reviewed, fmt.Errorf(
			"the review failed, because %s finished%s: %w",
			who,
			what,
			errors.Join(failures...),
		))
		if errors.As(err, new(*agent.PlanLimitError)) {
			report.Skipped = append(report.Skipped, limited...)
		}

		return found, err
	}

	return found, nil
}

// latestLimit returns the limit that stopped runs of a reviewer, or nil. Of several it returns the one that resets last,
// because its plan can be used only after that.
func latestLimit(runs []runResult) *agent.PlanLimitError {
	var latest *agent.PlanLimitError

	for _, run := range runs {
		if limit, ok := errors.AsType[*agent.PlanLimitError](run.err); ok &&
			(latest == nil || limit.ResetsAt.After(latest.ResetsAt)) {
			latest = limit
		}
	}

	return latest
}

// atLimit returns the entry in the report for a reviewer or the judge that reached the limit of its plan while it ran.
func atLimit(name string, limit *agent.PlanLimitError) Skipped {
	return Skipped{Name: name, Reason: limit.Error(), ResetsAt: limit.ResetsAt}
}

// stoppedError is the error of a review that the limits of plans stopped. That of a limit does not say who reached it.
type stoppedError struct {
	message string
	limit   *agent.PlanLimitError
}

func (e *stoppedError) Error() string { return e.message }
func (e *stoppedError) Unwrap() error { return e.limit }

// blame returns the error of a review as an *agent.UnavailableError when an outage or a rejected login stopped a reviewer
// without a focus at each part that is missing. That one can finish the part once the model works again, whatever went
// wrong in the other runs. When some of these parts can only be finished after the reset of a plan's limit, the error wraps
// an *agent.PlanLimitError with the time of the first reset.
func blame(reviewers []Reviewer, results [][]runResult, reviewed map[int]bool, err error) error {
	var (
		rejected = false
		limited  []Skipped // those without a focus
		mustWait = false   // for a reset, at one part or more
	)

	for i, runs := range results {
		if limit := latestLimit(runs); limit != nil && reviewers[i].Focus == "" {
			limited = append(limited, atLimit(reviewers[i].Name, limit))
		}
	}

	for number := range results[0] {
		if reviewed[number] {
			continue
		}

		isUnavailable, isLimited := false, false

		for i, runs := range results {
			if reviewers[i].Focus != "" {
				continue
			}

			if unavailable, ok := errors.AsType[*agent.UnavailableError](runs[number].err); ok {
				isUnavailable = true
				rejected = rejected || unavailable.Rejected
			}

			isLimited = isLimited || errors.As(runs[number].err, new(*agent.PlanLimitError))
		}

		if !isUnavailable && !isLimited {
			return err
		}

		mustWait = mustWait || !isUnavailable
	}

	if mustWait {
		return &stoppedError{message: err.Error(), limit: &agent.PlanLimitError{ResetsAt: firstReset(limited)}}
	}

	return &agent.UnavailableError{Rejected: rejected, Message: err.Error()}
}

// sortOut separates the findings below the minimum severity from the others and puts the worst of these first.
func (p *Pipeline) sortOut(report *Report) {
	report.minSeverity = p.MinSeverity

	isShown := func(finding Finding) bool { return finding.Severity.AtLeast(p.MinSeverity) }
	isMilder := func(finding Finding) bool { return !isShown(finding) }

	report.Milder = slices.DeleteFunc(slices.Clone(report.Findings), isShown)
	report.BelowMinimum = len(report.Milder)
	report.Findings = slices.DeleteFunc(report.Findings, isMilder)

	slices.SortStableFunc(report.Findings, func(a, b Finding) int {
		return cmp.Or(
			cmp.Compare(slices.Index(agent.Severities, a.Severity), slices.Index(agent.Severities, b.Severity)),
			cmp.Compare(a.File, b.File),
			cmp.Compare(a.StartLine, b.StartLine),
		)
	})
}

func (p *Pipeline) log(format string, args ...any) {
	_, _ = fmt.Fprintln(p.Progress, Printable(fmt.Sprintf(format, args...)))
}

// logActivity logs what OnActivity tells too, unless the user sees it there.
func (p *Pipeline) logActivity(format string, args ...any) {
	if p.ShowsActivity {
		p.Log.Info(fmt.Sprintf(format, args...))
		return
	}

	p.log(format, args...)
}

// onOneLine returns the finding for the log.
func onOneLine(finding agent.Finding) string {
	place := displayPath(finding.File)
	if finding.StartLine != 0 {
		place += fmt.Sprintf(":%d", finding.StartLine)
	}

	if finding.Side == agent.SideOld {
		place += " (before the change)"
	}

	return fmt.Sprintf("%s %s: %s", finding.Severity, place, oneLine(finding.Title))
}

// LogOutcome logs what the review found, what the judge left out and why, and what went wrong.
func (r *Report) LogOutcome(log *logfile.Log) {
	for _, finding := range r.Findings {
		log.Info("Finding: " + onOneLine(finding.Finding) + " (" + strings.Join(finding.Reviewers, ", ") + ")")
	}

	if r.BelowMinimum > 0 {
		log.Info(count(r.BelowMinimum, "finding") + " below the minimum severity")
	}

	for _, dropped := range r.Dropped {
		log.Info("Dropped: " + onOneLine(dropped.Finding.Finding) + ": " + oneLine(dropped.Reason))
	}

	var problems strings.Builder

	r.WriteProblems(&problems)

	log.Info(problems.String())
}

// count writes a number with what it counts, such as "2 files".
func count(number int, thing string) string {
	if number != 1 {
		thing += "s"
	}

	return fmt.Sprintf("%d %s", number, thing)
}
