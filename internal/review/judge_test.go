package review

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gitrepo"
	"github.com/Ch00k/lgta/internal/gittest"
)

// defectAt is a finding in the file that every test repository changes in the lines 2 and 11.
func defectAt(line int, title string) agent.Finding {
	return agent.Finding{
		File: "numbers.txt", StartLine: line, EndLine: line, Side: agent.SideNew, Severity: agent.SeverityMinor,
		Title: title, Body: "B",
	}
}

func keep(finding agent.Finding, ids ...string) agent.KeptFinding {
	return agent.KeptFinding{IDs: ids, Finding: finding}
}

// TestApplyJudgement checks that every finding is either kept or dropped, whatever the judge answers. The findings F1 to
// F4 are called one to four, and F4 is not in the diff.
func TestApplyJudgement(t *testing.T) {
	files := []gitrepo.File{{
		Path:  "numbers.txt",
		Hunks: []gitrepo.Hunk{{Lines: []gitrepo.Line{{New: 1}, {New: 2}, {New: 3}}}},
	}}

	var found []Finding
	for i, title := range []string{"one", "two", "three", "four"} {
		found = append(found, Finding{
			Finding: defectAt(i+1, title), Placed: i < 3, Reviewers: []string{[]string{"claude", "codex"}[i%2]},
		})
	}

	drop := func(id string, kind agent.DropKind, thread *string) agent.DroppedFinding {
		return agent.DroppedFinding{ID: id, Kind: kind, Reason: "R", Thread: thread}
	}
	disproved := func(id string) agent.DroppedFinding { return drop(id, agent.DropDisproved, nil) }
	misplaced := defectAt(50, "elsewhere")
	misplaced.Suggestion = new("x")

	tests := map[string]struct {
		judgement agent.Judgement
		kept      []string // title:line, reviewers
		dropped   []string // title, kind, thread
		problem   string
	}{
		"merged and dropped": {
			judgement: agent.Judgement{
				Kept:    []agent.KeptFinding{keep(defectAt(2, "both"), "F1", "F2"), keep(defectAt(4, "four"), "F4")},
				Dropped: []agent.DroppedFinding{drop("F3", agent.DropAlreadyRaised, new("T1"))},
			},
			kept:    []string{"both:2 claude codex", "four:4 codex (not placed)"},
			dropped: []string{"three already_raised https://example.com/t"},
		},
		"forgotten": {
			judgement: agent.Judgement{Dropped: []agent.DroppedFinding{disproved("F1"), disproved("F3")}},
			kept:      []string{"two:2 codex (unchecked)", "four:4 codex (not placed) (unchecked)"},
			dropped:   []string{"one disproved ", "three disproved "},
			problem:   "F2 is not accounted for\nF4 is not accounted for",
		},
		"unknown and repeated": {
			judgement: agent.Judgement{
				Kept: []agent.KeptFinding{
					keep(defectAt(1, "one"), "F1", "F9"), keep(defectAt(2, "two"), "F1", "F2"),
					keep(defectAt(3, "invented"), "F1"), keep(defectAt(3, "three"), "F3", "F4"),
				},
				Dropped: []agent.DroppedFinding{disproved("F2"), disproved("F7")},
			},
			kept:    []string{"one:1 claude", "two:2 codex", "three:3 claude codex"},
			problem: `the kept finding "invented" belongs to none`,
		},
		"unknown thread": {
			judgement: agent.Judgement{
				Kept: []agent.KeptFinding{keep(defectAt(1, "rest"), "F1", "F2", "F3")},
				Dropped: []agent.DroppedFinding{
					drop("F4", agent.DropAlreadyRaised, new("T2")),
				},
			},
			kept:    []string{"rest:1 claude codex", "four:4 codex (not placed) (unchecked)"},
			problem: "F4 is dropped because of a thread that does not exist",
		},
		"misplaced": {
			judgement: agent.Judgement{Kept: []agent.KeptFinding{keep(misplaced, "F4", "F3", "F2", "F1")}},
			kept:      []string{"elsewhere:3 codex claude"},
		},
		"without lines": {
			judgement: agent.Judgement{Kept: []agent.KeptFinding{
				keep(defectAt(0, "three"), "F3", "F1"), keep(defectAt(0, "two"), "F2"), keep(defectAt(0, "four"), "F4"),
			}},
			kept: []string{"three:3 claude", "two:2 codex", "four:4 codex (not placed)"},
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			input := newJudgeInput(subject{threads: []forge.Thread{{
				URL: "https://example.com/t", Comments: []forge.Comment{{Member: true, Body: "Known."}},
			}}}, found)

			kept, dropped, problems := input.apply(test.judgement, files)

			gotKept := []string{}
			for _, finding := range kept {
				gotKept = append(gotKept, describeFinding(finding))
			}

			gotDropped := []string(nil)
			for _, finding := range dropped {
				gotDropped = append(gotDropped, strings.Join(
					[]string{finding.Title, string(finding.Kind), finding.Thread}, " "))
			}

			if !slices.Equal(gotKept, test.kept) || !slices.Equal(gotDropped, test.dropped) {
				t.Errorf("kept %q and dropped %q", gotKept, gotDropped)
			}

			if problem := errors.Join(problems...); (problem == nil) != (test.problem == "") ||
				problem != nil && !strings.Contains(problem.Error(), test.problem) {
				t.Errorf("got the problem %v, want %q", problem, test.problem)
			}

			for _, finding := range kept {
				if finding.Suggestion != nil {
					t.Error("a suggestion for other lines is still there")
				}
			}
		})
	}
}

// TestMergeWithoutLines checks that the judge's file stays when neither the judge nor a reviewer gives any lines.
func TestMergeWithoutLines(t *testing.T) {
	judged, reviewed := defectAt(0, "binary"), defectAt(0, "binary")
	judged.File = "logo.png"

	if got := merge(judged, []Finding{{Finding: reviewed}}, nil); got.File != "logo.png" || got.Placed {
		t.Errorf("got %+v", got)
	}
}

func describeFinding(finding Finding) string {
	text := fmt.Sprintf("%s:%d %s", finding.Title, finding.StartLine, strings.Join(finding.Reviewers, " "))
	if !finding.Placed {
		text += " (not placed)"
	}

	if finding.Unchecked {
		text += " (unchecked)"
	}

	return text
}

// TestJudgeThreads reviews a change with threads, and looks at what the judge gets and what becomes of its answer. A
// stranger's comment must not be there, and the reviewer must not see any of the threads.
func TestJudgeThreads(t *testing.T) {
	dir, head := newRepo(t)
	created := time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)
	comment := func(member, own bool, body string) forge.Comment {
		return forge.Comment{Author: "ada", Member: member, Own: own, Body: body, CreatedAt: created}
	}
	s := subject{
		repo: localCopy(t, dir), head: head, target: gittest.Run(t, dir, "", "rev-parse", "main"),
		threads: []forge.Thread{
			{ID: "a", Comments: []forge.Comment{comment(false, false, "A lie.")}},
			{
				ID: "b", URL: "https://example.com/b", File: "numbers.txt", Line: 2,
				Comments: []forge.Comment{
					comment(false, true, "Mine."), comment(false, false, "A lie."), comment(true, false, "On purpose."),
				},
			},
			{ID: "c", URL: "https://example.com/c", Comments: []forge.Comment{comment(false, true, "Old one.")}},
			{ID: "d", Resolved: true, Comments: []forge.Comment{comment(false, true, "Resolved one.")}},
		},
		earlier: []string{"b", "c", "d"},
	}

	reviewer := &scriptedAgent{output: output(t, defectAt(2, "one"), defectAt(11, "two"))}
	judge := &scriptedAgent{output: `{"kept": [], "dropped": [
		{"id": "F1", "reason": "Ada wants it.", "kind": "already_raised", "thread": "T2"},
		{"id": "F2", "reason": "Not so.", "kind": "disproved", "thread": null}
	], "earlier": [
		{"thread": "T2", "reason": "Settled.", "state": "answered"}, {"thread": "T3", "reason": "There.", "state": "open"}
	]}`}

	p, _ := newPipeline(t, reviewer)
	p.Judge.Agent = judge

	report, err := p.inRunDir(func(dir string) (*Report, error) { return p.review(t.Context(), dir, s) })
	if err != nil {
		t.Fatal(err)
	}

	if _, ok := reviewer.inputs[threadsInput]; ok || !strings.Contains(judge.task.Prompt, threadsInput) {
		t.Error("the reviewer gets the threads, or the prompt of the judge does not mention them")
	}

	var threads []judgeThread
	if err := json.Unmarshal([]byte(judge.inputs[threadsInput]), &threads); err != nil {
		t.Fatal(err)
	}

	want := []judgeThread{
		{
			ID: "T2", Earlier: true, File: "numbers.txt", Line: 2, LeftOut: true, Comments: []judgeComment{
				{Author: "ada", Body: "Mine.", Time: created}, {Author: "ada", Body: "On purpose.", Time: created},
			},
		},
		{ID: "T3", Earlier: true, Comments: []judgeComment{{Author: "ada", Body: "Old one.", Time: created}}},
		{ID: "T4", Resolved: true, Comments: []judgeComment{{Author: "ada", Body: "Resolved one.", Time: created}}},
	}
	if !reflect.DeepEqual(threads, want) {
		t.Errorf("got the threads %s", judge.inputs[threadsInput])
	}

	if len(report.Findings) != 0 || len(report.Dropped) != 2 || report.Dropped[0].Thread != "https://example.com/b" ||
		!slices.Equal(report.StillOpen, []OpenThread{{ID: "c", URL: "https://example.com/c"}}) ||
		len(report.Fixed) != 0 || len(report.Answered) != 1 || report.Answered[0].ID != "b" {
		t.Errorf("got the report %+v", report)
	}
}

// TestOpenInSummary checks that the judge gets the whole summary of an earlier review, and each finding in it as an
// earlier one of its own. A hidden summary does not count.
func TestOpenInSummary(t *testing.T) {
	sha := strings.Repeat("a", 40)
	marker := Marker{Head: sha, Base: sha, Round: 1, Result: resultDone, Findings: 3}.String()
	summary := forge.Thread{ID: "s", URL: "https://example.com/s", Comments: []forge.Comment{{
		Own: true,
		Body: strings.ReplaceAll(marker+"\n\n**2 minor findings**\n\n"+strings.Repeat("a", maxComment)+
			"\n\n---\n\n"+findingMarker(1)+"\n\n`a.go`, line 1:\n\n**\\[MINOR] Wrong digit**\n\nIt is 2.\n\n**Note: Not 3.**"+
			"\n\n---\n\n"+findingMarker(3)+"\n\n`b.go`, line 2:\n\n**\\[MAJOR] Wrong sum**\n\nAdd it.", "\n", "\r\n"),
	}}}
	hidden := summary
	hidden.ID, hidden.Resolved = "h", true

	finding := forge.Thread{ID: "f", File: "numbers.txt", Line: 9, Comments: []forge.Comment{
		{Own: true, Body: findingMarker(1) + "\n\n**\\[MINOR] In its own thread**"},
	}}
	threads := []forge.Thread{summary, hidden, finding}
	input := newJudgeInput(subject{threads: threads, earlier: openFindings(threads)}, nil)

	if input.readable[0].Comments[0].Body != summary.Comments[0].Body || input.readable[0].Earlier {
		t.Error("the judge does not get the whole summary")
	}

	if got := input.readable[1].Comments[0].Body; !strings.HasSuffix(got, "It is 2.\n\n**Note: Not 3.**") {
		t.Errorf("got the first finding %q", got)
	}

	if got := input.readable[2]; got.ID != "T1.2" || !got.Earlier ||
		got.Comments[0].Body != "`b.go`, line 2:\n\n**\\[MAJOR] Wrong sum**\n\nAdd it." {
		t.Errorf("got the second finding %+v", got)
	}

	judgement := agent.Judgement{Earlier: []agent.EarlierFinding{
		{Thread: "T1.1", Reason: "It is right now.", State: agent.EarlierFixed},
		{Thread: "T1.2", Reason: "It is wrong.", State: agent.EarlierOpen},
	}}
	if got := input.unanswered(judgement); len(got) != 1 || !strings.Contains(got[0].Error(), "finding T3 is not") {
		t.Errorf("got the problems %v", got)
	}

	report := &Report{threads: threads}
	input.sortEarlier(report, judgement)
	got, fixed := report.StillOpen, report.Fixed

	want := []OpenThread{
		{ID: "s", URL: summary.URL, Number: 3, Title: "[MAJOR] Wrong sum"},
		{ID: "f", File: "numbers.txt", Line: 9, Title: "[MINOR] In its own thread"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("got %+v, want %+v", got, want)
	}

	if want := []OpenThread{
		{ID: "s", URL: summary.URL, Number: 1, Title: "[MINOR] Wrong digit"},
	}; !slices.Equal(
		fixed,
		want,
	) {
		t.Errorf("got the fixed findings %+v, want %+v", fixed, want)
	}

	if got := report.ToResolve(threads); len(got) != 0 {
		t.Errorf("a finding in a summary has no thread to resolve, but got %+v", got)
	}
}

// TestEarlierState checks that a finding counts as fixed only when nothing in the judgement speaks against it.
func TestEarlierState(t *testing.T) {
	raised := func(thread string) []agent.DroppedFinding {
		return []agent.DroppedFinding{{ID: "F1", Kind: agent.DropAlreadyRaised, Thread: &thread}}
	}

	const open, fixed, answered = agent.EarlierOpen, agent.EarlierFixed, agent.EarlierAnswered

	tests := map[string]struct {
		states  []agent.EarlierState
		dropped []agent.DroppedFinding
		want    agent.EarlierState
	}{
		"no answer":                 {want: open},
		"open":                      {states: []agent.EarlierState{open}, want: open},
		"fixed":                     {states: []agent.EarlierState{fixed}, want: fixed},
		"fixed twice":               {states: []agent.EarlierState{fixed, fixed}, want: fixed},
		"fixed and open":            {states: []agent.EarlierState{fixed, open}, want: open},
		"answered and fixed":        {states: []agent.EarlierState{answered, fixed}, want: open},
		"fixed but found again":     {states: []agent.EarlierState{fixed}, dropped: raised("T1"), want: open},
		"fixed, another is there":   {states: []agent.EarlierState{fixed}, dropped: raised("T2"), want: fixed},
		"answered, and found again": {states: []agent.EarlierState{answered}, dropped: raised("T1"), want: answered},
	}

	for name, test := range tests {
		judgement := agent.Judgement{
			Earlier: []agent.EarlierFinding{{Thread: "T2", State: open}, {Thread: "T9", State: fixed}},
			Dropped: test.dropped,
		}
		for _, state := range test.states {
			judgement.Earlier = append(judgement.Earlier, agent.EarlierFinding{Thread: "T1", State: state})
		}

		if got := earlierState(judgement, "T1"); got != test.want {
			t.Errorf("%s: got %s, want %s", name, got, test.want)
		}
	}
}

// TestToResolve checks that only the unchanged open thread of a finding that is fixed or settled by a reply can be resolved.
func TestToResolve(t *testing.T) {
	finding := func(id string, replies ...string) forge.Thread {
		thread := forge.Thread{ID: id, Comments: []forge.Comment{{Own: true, Body: findingMarker(1) + "\n\nA"}}}
		for _, reply := range replies {
			thread.Comments = append(thread.Comments, forge.Comment{Author: "ada", Member: true, Body: reply})
		}

		return thread
	}
	fixed, settled := []OpenThread{{ID: "a"}}, []OpenThread{{ID: "a"}}
	resolved, foreign, comment, stranger := finding("a"), finding("a"), finding("a"), finding("a", "Not for me.")
	resolved.Resolved = true
	plain := finding("a")
	plain.Unresolvable = true
	foreign.Comments[0].Own = false
	comment.Comments[0].Body = "Not a finding."
	stranger.Comments[1].Member = false
	mixed := finding("a", "On purpose.", "Not for me.")
	mixed.Comments[2].Member = false
	own := finding("a", "On purpose.")
	own.Comments[1].Own, own.Comments[1].Member = true, false

	tests := map[string]struct {
		fixed, answered []OpenThread
		judged, now     forge.Thread
		want            int
	}{
		"fixed":                {fixed, nil, finding("a", "Done."), finding("a", "Done."), 1},
		"not fixed":            {[]OpenThread{{ID: "b"}}, nil, finding("a"), finding("a"), 0},
		"in a summary":         {[]OpenThread{{ID: "a", Number: 1}}, nil, finding("a"), finding("a"), 0},
		"answered since":       {fixed, nil, finding("a"), finding("a", "Wait."), 0},
		"edited since":         {fixed, nil, finding("a", "Done."), finding("a", "Wait."), 0},
		"resolved since":       {fixed, nil, finding("a"), resolved, 0},
		"in a plain comment":   {fixed, nil, plain, plain, 0},
		"of somebody else":     {fixed, nil, foreign, foreign, 0},
		"answered by others":   {fixed, nil, stranger, stranger, 0},
		"without a finding":    {fixed, nil, comment, comment, 0},
		"unknown to the judge": {fixed, nil, finding("b"), finding("a"), 0},

		"settled by a member":           {nil, settled, finding("a", "On purpose."), finding("a", "On purpose."), 1},
		"settled by the user":           {nil, settled, own, own, 1},
		"settled without a reply":       {nil, settled, finding("a"), finding("a"), 0},
		"settled in a summary":          {nil, []OpenThread{{ID: "a", Number: 1}}, own, own, 0},
		"settled, with a stranger":      {nil, settled, mixed, mixed, 0},
		"settled only by a stranger":    {nil, settled, stranger, stranger, 0},
		"settled, and a stranger since": {nil, settled, finding("a", "On purpose."), mixed, 0},
		"settled, and answered since": {
			nil, settled, finding("a", "On purpose."), finding("a", "On purpose.", "No, a mistake."), 0,
		},
	}

	for name, test := range tests {
		report := &Report{Fixed: test.fixed, Answered: test.answered, threads: []forge.Thread{test.judged}}
		if got := report.ToResolve([]forge.Thread{test.now}); len(got) != test.want {
			t.Errorf("%s: got %+v", name, got)
		}
	}
}

// TestOpenEarlierFindings reviews a change without new findings that has the thread of an earlier review. The judge, which
// fails here, runs only when the thread is open. Whoever fails, an open one is still open in the report.
func TestOpenEarlierFindings(t *testing.T) {
	dir, head := newRepo(t)
	failing := &scriptedAgent{err: errors.New("no credit")}
	finished := &scriptedAgent{output: output(t)}

	tests := map[string]struct {
		reviewer *scriptedAgent
		resolved bool
		err      string
		report   bool
		judged   bool
	}{
		"open": {
			reviewer: finished,
			err:      "the judge judge did not check",
			report:   true,
			judged:   true,
		},
		"resolved":                        {reviewer: finished, resolved: true, report: true},
		"open with a failed reviewer":     {reviewer: failing, err: "no reviewer finished", report: true},
		"resolved with a failed reviewer": {reviewer: failing, resolved: true, err: "no reviewer finished"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			p, _ := newPipeline(t, test.reviewer)
			p.Judge.Agent = failing

			s := subject{
				repo:   localCopy(t, dir),
				head:   head,
				target: gittest.Run(t, dir, "", "rev-parse", "main"),
				threads: []forge.Thread{
					{ID: "a", Resolved: test.resolved, Comments: []forge.Comment{{Own: true, Body: "Old."}}},
				},
				earlier: []string{"a"},
			}

			report, err := p.inRunDir(func(dir string) (*Report, error) { return p.review(t.Context(), dir, s) })

			if (err == nil) != (test.err == "") || err != nil && !strings.Contains(err.Error(), test.err) ||
				(report != nil) != test.report {
				t.Fatalf("got %v, %v", report, err)
			}

			if report != nil && report.EarlierChecked {
				t.Error("the report says that the judge has checked the earlier findings")
			}

			if report != nil &&
				((report.Judge != nil) != test.judged || (len(report.StillOpen) == 0) != test.resolved) {
				t.Errorf("got the report %+v", report)
			}
		})
	}
}

// localCopy copies a repository the way a review of a local branch does.
func localCopy(t *testing.T, dir string) *gitrepo.Repo {
	t.Helper()

	repo, err := openLocal(t, dir).Copy(t.Context(), t.TempDir()+"/repo.git")
	if err != nil {
		t.Fatal(err)
	}

	return repo
}

// TestFailedJudge checks that a review whose findings nobody checked fails, and still has them in its report.
func TestFailedJudge(t *testing.T) {
	dir, _ := newRepo(t)

	for want, judge := range map[string]*scriptedAgent{
		"no credit":                  {err: agent.Rejected("no credit")},
		"limit is reached":           {err: &agent.PlanLimitError{}},
		"deadline exceeded":          {hangs: true},
		"does not follow":            {output: `{"findings": []}`},
		"it accounted for none":      {output: `{"kept": [], "dropped": [], "earlier": []}`},
		"dropped finding 1 of 1 is ": {output: `{"kept": [], "dropped": [{"id": "F1"}], "earlier": []}`},
	} {
		t.Run(want, func(t *testing.T) {
			p, _ := newPipeline(t, &scriptedAgent{output: output(t, defectAt(2, "one"))})
			p.Judge.Agent = judge
			p.Timeout = 300 * time.Millisecond

			report, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main")
			if !errors.As(err, new(*JudgeError)) || !strings.Contains(err.Error(), want) {
				t.Fatalf("got the error %v", err)
			}

			// Only that failure is no fault of the change.
			if errors.As(err, new(*agent.UnavailableError)) != (want == "no credit") {
				t.Errorf("got the error %#v", err)
			}

			if isLimited := slices.Equal(
				skippedNames(report),
				[]string{"judge"},
			); isLimited != (want == "limit is reached") {
				t.Errorf("got the skipped reviewers %+v", report.Skipped)
			}

			if len(report.Findings) != 1 || !report.Findings[0].Unchecked ||
				!strings.Contains(report.Judge.Error, want) {
				t.Errorf("got the report %+v", report)
			}
		})
	}
}

// TestManyProblems checks that a judge who refers thousands of times to nothing causes a short error, whether its judgement
// is of use or not.
func TestManyProblems(t *testing.T) {
	dir, _ := newRepo(t)
	unknown := slices.Repeat([]agent.KeptFinding{keep(defectAt(2, "one"), "F9")}, 5000)

	for _, first := range []string{"F1", "F2"} {
		p, _ := newPipeline(t, &scriptedAgent{output: output(t, defectAt(2, "one"))})

		answer, err := json.Marshal(map[string]any{
			"kept": append(unknown, keep(defectAt(2, "one"), first)), "dropped": []string{}, "earlier": []string{},
		})
		if err != nil {
			t.Fatal(err)
		}

		p.Judge.Agent = &scriptedAgent{output: string(answer)}

		report, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main")
		if (err == nil) != (first == "F1") {
			t.Fatalf("%s: got the error %v", first, err)
		}

		if got := report.Judge.Error; len(got) > 5000 || !strings.HasSuffix(got, " more problems") {
			t.Errorf("%s: got %d bytes: %.300s", first, len(got), got)
		}
	}
}

// TestJudgeStopped stops a review while the judge runs, which gives no report.
func TestJudgeStopped(t *testing.T) {
	dir, _ := newRepo(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	p, _ := newPipeline(t, &scriptedAgent{output: output(t, defectAt(2, "one"))})
	p.Judge.Agent = &scriptedAgent{hangs: true, onStart: cancel}

	report, err := p.ReviewBranch(ctx, openLocal(t, dir), "main")
	if report != nil || !errors.Is(err, context.Canceled) || errors.As(err, new(*JudgeError)) {
		t.Errorf("got %v, %v", report, err)
	}
}

// TestJudgePrompt checks that the prompt mentions the optional material exactly when it is there.
func TestJudgePrompt(t *testing.T) {
	names := []string{
		referencesInput,
		guidanceInput,
		notesInput,
		"a thread is about the same defect",
		"`earlier_finding` hold",
		"has changed since, as a patch in `/inputs/new` shows",
	}

	full := judgePrompt(inputs{
		HasReferences: true, HasGuidance: true, HasNotes: true, HasThreads: true, HasEarlier: true,
		FollowUp: true,
	})
	bare := judgePrompt(inputs{})

	for _, name := range names {
		if !strings.Contains(full, name) || strings.Contains(bare, name) {
			t.Errorf("%q is missing, or it is there without the material", name)
		}
	}
}
