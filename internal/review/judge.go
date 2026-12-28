package review

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gitrepo"
)

// maxComment is how many bytes of a comment the judge gets, unless it is the summary of an earlier review.
const maxComment = 8 << 10

// JudgeError says that nobody checked the findings, so they must not be posted. The report that comes with it has them
// as the reviewers wrote them.
type JudgeError struct {
	Name string // of the judge
	Err  error
}

func (e *JudgeError) Error() string {
	return fmt.Sprintf("the review failed, because the judge %s did not check the findings: %s", e.Name,
		IndentRest(e.Err.Error()))
}

func (e *JudgeError) Unwrap() error { return e.Err }

// judgeInput is what the judge gets beyond the inputs of the reviewers.
type judgeInput struct {
	findings map[string]Finding // by the ID that the judge knows it by
	ids      []string           // of the findings, in order
	threads  map[string]forge.Thread
	readable []judgeThread              // the same threads, in order
	earlier  []string                   // the IDs of the threads that hold the open findings of earlier reviews
	texts    map[string]numberedFinding // of these findings, by the same ID; the number is 0 outside a summary
}

// judgeFinding is a finding as the judge reads it.
type judgeFinding struct {
	ID      string   `json:"id"`
	FoundBy []string `json:"found_by"`
	agent.Finding
	InDiff bool `json:"in_diff"`
}

// judgeThread is a thread as the judge reads it.
type judgeThread struct {
	ID       string `json:"id"`
	Earlier  bool   `json:"earlier_finding"`
	Resolved bool   `json:"resolved"`
	File     string `json:"file,omitzero"`
	Line     int    `json:"line,omitzero"`
	// BeforeChange says that the change removed the line.
	BeforeChange bool `json:"before_change,omitzero"`
	// LeftOut says that others wrote in the thread too.
	LeftOut  bool           `json:"has_comments_of_others"`
	Comments []judgeComment `json:"comments"`
}

type judgeComment struct {
	Author string    `json:"author"`
	Body   string    `json:"body"`
	Time   time.Time `json:"time"`
}

// judge has the findings in the report checked and puts the outcome there. When that fails, they are unchecked, and the
// error is a *JudgeError.
func (p *Pipeline) judge(ctx context.Context, report *Report, task agent.Task, provided inputs, input judgeInput,
	files []gitrepo.File,
) error {
	found := report.Findings
	provided.HasThreads = len(input.readable) > 0
	provided.HasEarlier = len(input.earlier) > 0

	if err := input.write(task.Inputs); err != nil {
		return err
	}

	what := count(len(found), "finding")
	if len(found) == 0 {
		what = count(len(input.earlier), "earlier finding")
	}

	p.logActivity("Checking %s with %s", what, p.Judge.Name)

	task.Prompt = judgePrompt(provided)
	task.Schema = agent.JudgementSchema()

	label := Activity{Name: p.Judge.Name, Role: agent.RoleJudge}.Label()

	answer, took, err := p.run(ctx, p.Judge, agent.RoleJudge, label, 0, task)
	if ctx.Err() != nil {
		return ctx.Err()
	}

	report.Judge = &JudgeReport{
		Name: p.Judge.Name, Model: p.Judge.Model, Seconds: seconds(took), Usage: answer.Usage,
	}

	var (
		judgement agent.Judgement
		problems  []error
	)

	if err == nil {
		judgement, problems, err = agent.ParseJudgement(answer.Output)
	}

	if err == nil {
		var unusable []error

		report.Findings, report.Dropped, unusable = input.apply(judgement, files)
		problems = append(problems, unusable...)

		if len(found) > 0 && !slices.ContainsFunc(report.Findings, isChecked) && len(report.Dropped) == 0 {
			err = fmt.Errorf("it accounted for none of them: %w", joinProblems(problems))
		}
	}

	if err != nil {
		report.Judge.Error = err.Error()
		report.Findings = unchecked(found)

		p.Judge.tracker.end("failed")
		p.logActivity("%s: failed; %s", label, describeUsage(took, answer.Usage))

		if limit, ok := errors.AsType[*agent.PlanLimitError](err); ok {
			report.Skipped = append(report.Skipped, atLimit(p.Judge.Name, limit))
		}

		return &JudgeError{Name: p.Judge.Name, Err: err}
	}

	unanswered := input.unanswered(judgement)
	problems = append(problems, unanswered...)

	if len(problems) > 0 {
		report.Judge.Error = joinProblems(problems).Error()
	}

	input.sortEarlier(report, judgement)
	report.EarlierChecked = len(unanswered) == 0

	outcome := fmt.Sprintf("%d kept, %d dropped", len(report.Findings), len(report.Dropped))

	p.Judge.tracker.end(outcome)
	p.logActivity("%s: %s; %s", label, outcome, describeUsage(took, answer.Usage))

	return nil
}

// joinProblems describes the first of the problems with a judgement and counts the others. An agent can cause thousands of
// them, which would fill the report and the database.
func joinProblems(problems []error) error {
	const most = 40

	if more := len(problems) - most; more > 0 {
		problems = append(slices.Clone(problems[:most]), fmt.Errorf("%d more problems", more))
	}

	return errors.Join(problems...)
}

func isChecked(finding Finding) bool { return !finding.Unchecked }

// unchecked marks findings that the judge said nothing about.
func unchecked(findings []Finding) []Finding {
	marked := slices.Clone(findings)
	for i := range marked {
		marked[i].Unchecked = true
	}

	return marked
}

// newJudgeInput gives the findings and the threads the short IDs that the judge uses. Of the threads it takes only what
// members of the project and the user wrote, because a stranger could otherwise get a finding dropped.
func newJudgeInput(s subject, found []Finding) judgeInput {
	input := judgeInput{
		findings: map[string]Finding{}, threads: map[string]forge.Thread{}, texts: map[string]numberedFinding{},
	}

	for i, finding := range found {
		id := fmt.Sprintf("F%d", i+1)
		input.ids = append(input.ids, id)
		input.findings[id] = finding
	}

	for i, thread := range s.threads {
		read := judgeThread{
			ID:           fmt.Sprintf("T%d", i+1),
			Resolved:     thread.Resolved,
			File:         thread.File,
			Line:         thread.Line,
			BeforeChange: thread.BeforeChange,
		}

		_, isSummary := ReadMarker(thread)

		for number, comment := range thread.Comments {
			if !comment.Member && !comment.Own {
				read.LeftOut = true
				continue
			}

			body := comment.Body

			// A summary can have many findings, and the judge has to recognise all of them.
			if number > 0 || !isSummary {
				body = cut(body, maxComment)
			}

			read.Comments = append(read.Comments,
				judgeComment{Author: comment.Author, Body: body, Time: comment.CreatedAt})
		}

		if len(read.Comments) == 0 {
			continue
		}

		isOpen := !thread.Resolved && slices.Contains(s.earlier, thread.ID)
		read.Earlier = isOpen && !isSummary
		input.addThread(read, thread, numberedFinding{text: thread.Comments[0].Body})

		if !isOpen || !isSummary {
			continue
		}

		// Each finding in a summary is fixed on its own, so the judge gets it as a thread of its own too.
		_, inside := splitSummary(thread)
		for i, finding := range inside {
			comment := read.Comments[0]
			comment.Body = cut(finding.text, maxComment)
			input.addThread(judgeThread{
				ID: fmt.Sprintf("%s.%d", read.ID, i+1), Earlier: true, Comments: []judgeComment{comment},
			}, thread, finding)
		}
	}

	return input
}

// addThread adds what the judge reads of a thread. The finding counts only if it is an earlier one.
func (in *judgeInput) addThread(read judgeThread, thread forge.Thread, finding numberedFinding) {
	in.threads[read.ID] = thread
	in.readable = append(in.readable, read)

	if read.Earlier {
		in.earlier = append(in.earlier, read.ID)
		in.texts[read.ID] = finding
	}
}

// write creates the files that only the judge gets.
func (in judgeInput) write(dir string) error {
	findings := make([]judgeFinding, 0, len(in.ids))

	for _, id := range in.ids {
		finding := in.findings[id]
		findings = append(findings,
			judgeFinding{ID: id, FoundBy: finding.Reviewers, Finding: finding.Finding, InDiff: finding.Placed})
	}

	w := &inputWriter{dir: dir}
	w.writeJSON(findingsInput, findings)

	if len(in.readable) > 0 {
		w.writeJSON(threadsInput, in.readable)
	}

	return w.err
}

func (w *inputWriter) writeJSON(name string, content any) {
	encoded, err := json.Marshal(content, jsontext.WithIndent("  "), jsontext.AllowInvalidUTF8(true))
	if err != nil && w.err == nil {
		w.err = fmt.Errorf("writing the inputs of the judge: %w", err)
	}

	w.write(name, string(encoded))
}

// apply turns the judgement into findings to show and dropped ones. Each finding of the reviewers ends up in exactly one
// of the two: whatever is wrong with the judgement, a finding that it does not clearly drop is kept.
func (in judgeInput) apply(judgement agent.Judgement, files []gitrepo.File) ([]Finding, []Dropped, []error) {
	var (
		kept     = []Finding{}
		dropped  = []Dropped{}
		problems []error
		done     = map[string]bool{}
	)

	for _, verdict := range judgement.Kept {
		var sources []Finding

		for _, id := range verdict.IDs {
			finding, ok := in.findings[id]
			if ok && !done[id] {
				done[id] = true
				sources = append(sources, finding)
			}
		}

		if len(sources) == 0 {
			problems = append(problems, fmt.Errorf("the kept finding %q belongs to none of the reviewers' findings",
				verdict.Title))
			continue
		}

		kept = append(kept, merge(verdict.Finding, sources, files))
	}

	for _, verdict := range judgement.Dropped {
		finding, ok := in.findings[verdict.ID]
		if !ok || done[verdict.ID] {
			continue
		}

		drop := Dropped{Finding: finding, Kind: verdict.Kind, Reason: strings.TrimSpace(verdict.Reason)}

		if verdict.Kind == agent.DropAlreadyRaised {
			thread, ok := in.threads[*verdict.Thread]
			if !ok {
				problems = append(
					problems,
					fmt.Errorf("%s is dropped because of a thread that does not exist", verdict.ID),
				)
				continue
			}

			drop.Thread = thread.URL
		}

		done[verdict.ID] = true
		dropped = append(dropped, drop)
	}

	for _, id := range in.ids {
		if !done[id] {
			problems = append(problems, fmt.Errorf("%s is not accounted for", id))
			kept = append(kept, unchecked([]Finding{in.findings[id]})...)
		}
	}

	return kept, dropped, problems
}

// merge returns the finding that the judge wrote for those of the reviewers. When its place is not in the diff, it gets
// that of a reviewer which is. Without lines it gets those of a reviewer who gave some in any case.
func merge(judged agent.Finding, sources []Finding, files []gitrepo.File) Finding {
	merged := Finding{}
	merged.Finding, merged.Placed = place(judged, files)

	for _, source := range sources {
		for _, reviewer := range source.Reviewers {
			if !slices.Contains(merged.Reviewers, reviewer) {
				merged.Reviewers = append(merged.Reviewers, reviewer)
			}
		}

		hasMore := source.Placed || merged.StartLine == 0 && source.StartLine != 0
		if !merged.Placed && hasMore {
			merged.File, merged.Side = source.File, source.Side
			merged.StartLine, merged.EndLine = source.StartLine, source.EndLine
			merged.Suggestion = nil
			merged.Placed = source.Placed
		}
	}

	return merged
}

// unanswered returns an error for each earlier finding that the judge said nothing about.
func (in judgeInput) unanswered(judgement agent.Judgement) []error {
	var problems []error

	for _, id := range in.earlier {
		isAnswer := func(e agent.EarlierFinding) bool { return e.Thread == id }
		if !slices.ContainsFunc(judgement.Earlier, isAnswer) {
			problems = append(problems, fmt.Errorf("the earlier finding %s is not accounted for", id))
		}
	}

	return problems
}

// sortEarlier puts each earlier finding into the list of the report that the judgement says it belongs to.
func (in judgeInput) sortEarlier(report *Report, judgement agent.Judgement) {
	report.StillOpen, report.Fixed, report.Answered = []OpenThread{}, []OpenThread{}, []OpenThread{}

	for _, id := range in.earlier {
		thread := in.threads[id]
		finding := OpenThread{
			ID: thread.ID, URL: thread.URL, Number: in.texts[id].number, Title: postedName(in.texts[id].text),
			File: thread.File, Line: thread.Line, BeforeChange: thread.BeforeChange,
		}

		switch earlierState(judgement, id) {
		case agent.EarlierFixed:
			report.Fixed = append(report.Fixed, finding)
		case agent.EarlierAnswered:
			report.Answered = append(report.Answered, finding)
		default:
			report.StillOpen = append(report.StillOpen, finding)
		}
	}
}

// earlierState returns what the judgement says about the earlier finding with this ID. Whatever is not clear counts as
// open, because the thread of any other gets resolved: no answer, several that differ, and a fixed one when a new finding is
// dropped because this thread raises the same defect.
func earlierState(judgement agent.Judgement, id string) agent.EarlierState {
	var state agent.EarlierState

	for _, answer := range judgement.Earlier {
		switch {
		case answer.Thread != id:
		case state == "" || state == answer.State:
			state = answer.State
		default:
			return agent.EarlierOpen
		}
	}

	isFoundAgain := func(d agent.DroppedFinding) bool { return d.Kind == agent.DropAlreadyRaised && *d.Thread == id }
	if state == "" || state == agent.EarlierFixed && slices.ContainsFunc(judgement.Dropped, isFoundAgain) {
		return agent.EarlierOpen
	}

	return state
}
