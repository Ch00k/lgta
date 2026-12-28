package cli

import (
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/review"
	"github.com/Ch00k/lgta/internal/store"
)

// document is a review as "review --json" and "show --json" print it. Every key is always there: null says that there is
// no value or that nobody knows it. The lists that are pointers are null without a record on this machine.
type document struct {
	URL     *string      `json:"url"` // null for a branch, like the next two and the rounds
	Title   *string      `json:"title"`
	State   *forge.State `json:"state"`
	HeadSHA string       `json:"head_sha"` // of the change now, which the review may not cover
	// RunningSince is when a review began on this machine that is not finished.
	RunningSince  *time.Time `json:"running_since"`
	RoundsUsed    *int       `json:"rounds_used"`
	RoundsAllowed *int       `json:"rounds_allowed"`

	Review   documentReview    `json:"review"`
	Findings []documentFinding `json:"findings"`
	Earlier  []documentFinding `json:"earlier_findings"`

	BelowMinimum *int                `json:"below_min_severity"` // how many findings are not shown
	Dropped      *[]documentDropped  `json:"dropped"`
	Skipped      *[]documentSkipped  `json:"skipped"`
	LeftOut      *[]review.LeftOut   `json:"left_out"`
	Reviewers    *[]documentReviewer `json:"reviewers"`
	Judge        *documentJudge      `json:"judge"`
}

// documentReview is how the review went.
type documentReview struct {
	HeadSHA     string             `json:"head_sha"`
	Covers      *review.Coverage   `json:"covers"`
	LastReview  *review.PastReview `json:"last_review"` // the one before this
	Outcome     store.Outcome      `json:"outcome"`
	Result      *string            `json:"result"` // in a few words, once it is done
	Error       *string            `json:"error"`
	DryRun      bool               `json:"dry_run"`
	Time        time.Time          `json:"time"`         // when it ended, or when it began if it crashed
	URL         *string            `json:"url"`          // null unless it was posted
	Summary     *string            `json:"summary"`      // the posted text, only without a record on this machine
	ThisMachine bool               `json:"this_machine"` // has a record of it
}

type documentFinding struct {
	Severity  *agent.Severity `json:"severity"` // null when somebody has rewritten the comment
	Title     string          `json:"title"`
	File      *string         `json:"file"` // null for a comment on the change as a whole
	StartLine *int            `json:"start_line"`
	EndLine   *int            `json:"end_line"`
	Side      *agent.Side     `json:"side"`
	InDiff    bool            `json:"in_diff"`
	Reviewers []string        `json:"reviewers"`
	Unchecked bool            `json:"unchecked"` // by the judge
	// Settled says that the last review found an earlier finding fixed or answered. Its text is left out then.
	Settled    *bool           `json:"settled"`
	Body       *string         `json:"body"`
	Suggestion *string         `json:"suggestion"`
	Thread     *documentThread `json:"thread"` // null when the finding is not on the change
}

type documentThread struct {
	ID       string `json:"id"` // as the forge names it
	URL      string `json:"url"`
	Resolved bool   `json:"resolved"`
	// InSummary says that the finding has no thread of its own, so the thread is that of the whole review.
	InSummary bool            `json:"in_summary"`
	Replies   []documentReply `json:"replies"`
	// HasCommentsOfOthers says that people outside the project wrote there too, whose comments Replies leaves out.
	HasCommentsOfOthers bool `json:"has_comments_of_others"`
}

type documentReply struct {
	Author string    `json:"author"`
	Body   string    `json:"body"`
	Time   time.Time `json:"time"`
}

type documentDropped struct {
	Severity  agent.Severity `json:"severity"`
	Title     string         `json:"title"`
	File      string         `json:"file"`
	StartLine int            `json:"start_line"`
	EndLine   int            `json:"end_line"`
	Reviewers []string       `json:"reviewers"`
	Kind      agent.DropKind `json:"kind"`
	Reason    string         `json:"reason"`
	ThreadURL *string        `json:"thread_url"` // of the one that already raises it
}

// The fields of these hide those of the embedded types, whose keys are missing without a value.

type documentSkipped struct {
	review.Skipped
	ResetsAt *time.Time `json:"resets_at"`
}

type documentReviewer struct {
	review.ReviewerReport
	Error *string `json:"error"`
}

type documentJudge struct {
	review.JudgeReport
	Error *string `json:"error"`
}

func (s *shownReview) document() document {
	d := document{
		HeadSHA: s.Head,
		Review: documentReview{
			HeadSHA: s.Head, Outcome: s.Outcome, Error: orNull(s.Error), DryRun: s.DryRun, Time: s.ended(),
			URL: orNull(s.ReviewURL), ThisMachine: s.posted == nil,
		},
		RunningSince: s.runningSince,
		Findings:     convert(s.findings, shownFinding.document),
		Earlier:      convert(s.earlier, shownFinding.document),
	}

	if s.change != nil {
		d.URL, d.Title, d.State, d.HeadSHA = &s.change.URL, &s.change.Title, &s.change.State, s.change.HeadSHA
		d.RoundsUsed, d.RoundsAllowed = &s.roundsUsed, s.roundsAllowed
	}

	if s.Outcome == store.OutcomeDone {
		d.Review.Result = orNull(s.Result)
	}

	if s.posted != nil {
		d.Review.Summary = new(s.posted.Summary())
	}

	if s.report != nil {
		d.addReport(s.report)
	}

	return d
}

// addReport adds what only the machine that ran the review knows.
func (d *document) addReport(report *review.Report) {
	d.Review.Covers, d.Review.LastReview = &report.Covers, report.LastReview
	d.BelowMinimum, d.LeftOut = &report.BelowMinimum, &report.LeftOut

	d.Dropped = new(convert(report.Dropped, func(dropped review.Dropped) documentDropped {
		return documentDropped{
			Severity: dropped.Severity, Title: dropped.Title, File: dropped.File, StartLine: dropped.StartLine,
			EndLine: dropped.EndLine, Reviewers: dropped.Reviewers, Kind: dropped.Kind, Reason: dropped.Reason,
			ThreadURL: orNull(dropped.Thread),
		}
	}))
	d.Skipped = new(convert(report.Skipped, func(skipped review.Skipped) documentSkipped {
		return documentSkipped{Skipped: skipped, ResetsAt: orNull(skipped.ResetsAt)}
	}))
	d.Reviewers = new(convert(report.Reviewers, func(reviewer review.ReviewerReport) documentReviewer {
		return documentReviewer{ReviewerReport: reviewer, Error: orNull(reviewer.Error)}
	}))

	if report.Judge != nil {
		d.Judge = &documentJudge{JudgeReport: *report.Judge, Error: orNull(report.Judge.Error)}
	}
}

func (f shownFinding) document() documentFinding {
	d := documentFinding{
		Severity:  orNull(f.Severity),
		Title:     f.Title,
		File:      orNull(f.File),
		StartLine: orNull(f.StartLine),
		EndLine:   orNull(f.EndLine),
		InDiff:    f.Placed,
		Reviewers: f.Reviewers,
		Unchecked: f.Unchecked,
		Settled:   f.settled,
	}

	if f.File != "" {
		d.Side = &f.Side
	}

	if f.settled == nil || !*f.settled {
		d.Body, d.Suggestion = &f.Body, f.Suggestion
	}

	if f.posted != nil {
		thread, replies := f.posted.Thread, f.replies()
		d.Thread = &documentThread{
			ID: thread.ID, URL: thread.URL, Resolved: thread.Resolved,
			InSummary: f.posted.InSummary,
			Replies: convert(replies, func(reply forge.Comment) documentReply {
				return documentReply{Author: reply.Author, Body: reply.Body, Time: reply.CreatedAt}
			}),
			HasCommentsOfOthers: len(replies) < len(thread.Comments)-1,
		}
	}

	return d
}

// orNull returns nil for the zero value, which stands for a missing one.
func orNull[T comparable](value T) *T {
	var zero T
	if value == zero {
		return nil
	}

	return &value
}

func convert[From, To any](list []From, one func(From) To) []To {
	converted := make([]To, len(list))
	for i, entry := range list {
		converted[i] = one(entry)
	}

	return converted
}
