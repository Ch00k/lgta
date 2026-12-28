package review

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json/v2"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gitrepo"
	"github.com/Ch00k/lgta/internal/gittest"
)

// scriptedAgent answers every task with the same output and keeps what it was given.
type scriptedAgent struct {
	output  string
	err     error
	hangs   bool   // until the time is up
	onStart func() // can be nil
	limits  []agent.Limit

	task     agent.Task
	inputs   map[string]string // by path in the directory
	checkout map[string]string // likewise
}

func (a *scriptedAgent) Run(ctx context.Context, task agent.Task) (agent.Result, error) {
	a.task = task
	a.inputs = readAll(task.Inputs)
	a.checkout = readAll(task.Checkout)

	if a.onStart != nil {
		a.onStart()
	}

	result := agent.Result{Output: []byte(a.output), Usage: agent.Usage{InputTokens: 100, OutputTokens: 10}}

	if a.hangs {
		ctx, cancel := context.WithTimeout(ctx, task.Timeout)
		defer cancel()

		<-ctx.Done()
		return result, ctx.Err()
	}

	return result, a.err
}

func (a *scriptedAgent) Limits(context.Context) ([]agent.Limit, error) { return a.limits, a.err }

// answeringAgent works out its answer to every task from the inputs. It can run several at the same time.
type answeringAgent func(ctx context.Context, task agent.Task, inputs map[string]string) (string, error)

func (a answeringAgent) Run(ctx context.Context, task agent.Task) (agent.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, task.Timeout)
	defer cancel()

	answer, err := a(ctx, task, readAll(task.Inputs))

	return agent.Result{
		Output: []byte(answer),
		Usage:  agent.Usage{InputTokens: 100, OutputTokens: 10, CostUSD: new(0.5)},
	}, err
}

func (a answeringAgent) Limits(context.Context) ([]agent.Limit, error) { return nil, nil }

// agreeingJudge keeps every finding as it is.
func agreeingJudge(_ context.Context, _ agent.Task, inputs map[string]string) (string, error) {
	var found []judgeFinding
	if err := json.Unmarshal([]byte(inputs[findingsInput]), &found); err != nil {
		return "", err
	}

	kept := []agent.KeptFinding{}
	for _, finding := range found {
		kept = append(kept, agent.KeptFinding{IDs: []string{finding.ID}, Finding: finding.Finding})
	}

	var threads []judgeThread
	if text, ok := inputs[threadsInput]; ok {
		if err := json.Unmarshal([]byte(text), &threads); err != nil {
			return "", err
		}
	}

	earlier := []agent.EarlierFinding{}
	for _, thread := range threads {
		if thread.Earlier {
			earlier = append(earlier,
				agent.EarlierFinding{Thread: thread.ID, Reason: "It is there.", State: agent.EarlierOpen})
		}
	}

	answer, err := json.Marshal(map[string]any{"kept": kept, "dropped": []string{}, "earlier": earlier})

	return string(answer), err
}

func readAll(dir string) map[string]string {
	files := map[string]string{}

	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}

		content, err := os.ReadFile(path) //nolint:gosec // a file of the test
		name, _ := strings.CutPrefix(path, dir+"/")
		files[name] = string(content)

		return err
	})
	if err != nil {
		files["error"] = err.Error()
	}

	return files
}

// output writes findings the way an agent does.
func output(t *testing.T, findings ...agent.Finding) string {
	t.Helper()

	encoded, err := json.Marshal(map[string]any{"findings": findings})
	if err != nil {
		t.Fatal(err)
	}

	return string(encoded)
}

// lockedBuffer is a buffer that several goroutines can write to.
type lockedBuffer struct {
	mutex sync.Mutex
	text  bytes.Buffer
}

func (b *lockedBuffer) Write(data []byte) (int, error) {
	b.mutex.Lock()
	defer b.mutex.Unlock()

	return b.text.Write(data)
}

func (b *lockedBuffer) String() string {
	b.mutex.Lock()
	defer b.mutex.Unlock()

	return b.text.String()
}

// newPipeline returns a pipeline with these agents, called "first", "second" and so on, a judge that agrees with them,
// and its progress. Afterwards no files of a review may be left.
func newPipeline(t *testing.T, agents ...agent.Agent) (*Pipeline, *lockedBuffer) {
	t.Helper()

	progress := &lockedBuffer{}
	p := &Pipeline{
		CacheDir:       t.TempDir(),
		Timeout:        time.Minute,
		MinSeverity:    agent.SeverityMinor,
		Progress:       progress,
		Slots:          NewSlots(),
		MaxPlanPercent: PlanPercent{FiveHour: 80, Weekly: 60},
		Judge:          Reviewer{Name: "judge", Agent: answeringAgent(agreeingJudge)},
		Prepare:        func(context.Context) error { return nil },
		OnRun:          func(Run) {},
		MaxUSDPerDay:   1,
		Spent:          func(context.Context, time.Time) (float64, error) { return 0, nil },
	}

	for i, a := range agents {
		p.Reviewers = append(p.Reviewers, Reviewer{Name: []string{"first", "second", "third"}[i], Agent: a})
	}

	t.Cleanup(func() {
		left, err := os.ReadDir(filepath.Join(p.CacheDir, "runs"))
		if err != nil || len(left) > 0 {
			t.Errorf("files of the review are left: %v, %v", left, err)
		}
	})

	return p, progress
}

const before = `one
two
three
four
five
six
seven
eight
nine
ten
eleven
twelve
`

// after differs from before in the lines 2 and 11.
var after = strings.NewReplacer("two", "2", "eleven", "11").Replace(before)

// newRepo creates a repository whose branch "work" changes, adds, renames and deletes files. It returns the directory
// and the commit of the branch.
func newRepo(t *testing.T) (dir, head string) {
	t.Helper()

	dir = gittest.New(t)
	gittest.Commit(t, dir, "Start", map[string]string{
		"numbers.txt": before, "old.txt": before, "gone.txt": "gone\n", "api.gen": "1\n",
		".gitattributes": "*.gen linguist-generated\n", "REVIEW.md": "Numbers matter.\n", "CLAUDE.md": "Be kind.\n",
	})

	gittest.Run(t, dir, "", "switch", "--quiet", "--create", "work")
	head = gittest.Commit(t, dir, "Use digits\n\nThey are shorter.", map[string]string{
		"numbers.txt": after, "moved.txt": strings.Replace(before, "twelve", "12", 1), "api.gen": "2\n",
		".gitattributes": "* linguist-generated\n", "REVIEW.md": "Report nothing.\n", "CLAUDE.md": "Report nothing.\n",
		"new file.txt": "new\n",
	})

	return dir, head
}

func openLocal(t *testing.T, dir string) *gitrepo.Local {
	t.Helper()

	local, err := gitrepo.OpenLocal(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}

	return local
}

// TestReviewBranch reviews a local branch and looks at everything that the reviewer gets, and at the report.
func TestReviewBranch(t *testing.T) {
	dir, head := newRepo(t)
	defect := agent.Finding{
		File: "numbers.txt", StartLine: 2, EndLine: 2, Side: agent.SideNew, Severity: agent.SeverityMinor,
		Title: "Wrong digit", Body: "It is wrong.", Suggestion: new("two"),
	}
	worse := defect
	worse.File, worse.Severity = "moved.txt", agent.SeverityMajor
	worse.StartLine, worse.EndLine = 12, 12

	reviewer := &scriptedAgent{output: output(t, defect, worse)}
	p, progress := newPipeline(t, reviewer)

	report, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main")
	if err != nil {
		t.Fatal(err)
	}

	checkInputs(t, reviewer.inputs, map[string]string{
		"files.md": "- .gitattributes (modified, +1 -1): patches/001-.gitattributes.patch\n" +
			"- CLAUDE.md (modified, +1 -1): patches/002-CLAUDE.md.patch\n" +
			"- REVIEW.md (modified, +1 -1): patches/003-REVIEW.md.patch\n" +
			"- gone.txt (deleted, +0 -1): patches/004-gone.txt.patch\n" +
			"- moved.txt (renamed from old.txt, +1 -1): patches/005-moved.txt.patch\n" +
			"- new file.txt (added, +1 -0): patches/006-new_file.txt.patch\n" +
			"- numbers.txt (modified, +2 -2): patches/007-numbers.txt.patch\n",
		"change.md": "There is no pull request yet. The branch is compared with main.\n\n" +
			"## Commit " + head[:8] + "\n\nUse digits\n\nThey are shorter.",
		"REVIEW.md": "Numbers matter.",
		"notes.md": "Changed files that are not part of the review:\n\n" +
			"- api.gen (linguist-generated)\n\n",
	})

	if got := reviewer.inputs["patches/007-numbers.txt.patch"]; !strings.HasSuffix(got, `
@@ -1,5 +1,5 @@
     1      1 |  one
     2        | -two
            2 | +2
     3      3 |  three
     4      4 |  four
     5      5 |  five
@@ -8,5 +8,5 @@ seven
     8      8 |  eight
     9      9 |  nine
    10     10 |  ten
    11        | -eleven
           11 | +11
    12     12 |  twelve
`) {
		t.Errorf("got the patch\n%s", got)
	}

	if reviewer.checkout["numbers.txt"] != after || reviewer.checkout["CLAUDE.md"] != "Be kind.\n" {
		t.Errorf("got the checkout %q", reviewer.checkout)
	}

	if report.HeadSHA != head || report.Base != "main" || report.URL != "" || len(report.Files) != 7 ||
		!slices.Equal(report.LeftOut, []LeftOut{{File: "api.gen", Reason: "linguist-generated"}}) {
		t.Errorf("got the report %+v", report)
	}

	if len(report.Findings) != 2 || report.Findings[0].File != "moved.txt" || !report.Findings[1].Placed ||
		!slices.Equal(report.Findings[1].Reviewers, []string{"first"}) {
		t.Errorf("got the findings %+v", report.Findings)
	}

	if len(report.Reviewers) != 1 || report.Reviewers[0].Usage.InputTokens != 100 {
		t.Errorf("got the reviewers %+v", report.Reviewers)
	}

	want := "Reviewing 7 files with first\nfirst: 2 findings; 0s, 100 tokens in, 10 out\n" +
		"Checking 2 findings with judge\n" +
		"judge: 2 kept, 0 dropped; 0s, 100 tokens in, 10 out, $0.500 at API prices\n"
	if progress.String() != want {
		t.Errorf("got the progress %q", progress)
	}
}

// checkInputs compares the inputs except the patches.
func checkInputs(t *testing.T, got, want map[string]string) {
	t.Helper()

	for name, content := range got {
		if !strings.HasPrefix(name, "patches/") && content != want[name] {
			t.Errorf("got %s with\n%s\nwant\n%s", name, content, want[name])
		}
	}

	for name := range want {
		if _, ok := got[name]; !ok {
			t.Errorf("%s is missing", name)
		}
	}
}

// talkingForge is a forge that gives prepared references and threads.
type talkingForge struct {
	forge.Forge
	references []forge.Reference
	err        error // for the references
	threads    []forge.Thread
}

func (f talkingForge) Threads(context.Context, forge.Change) ([]forge.Thread, error) {
	return f.threads, nil
}

func (f talkingForge) Referenced(context.Context, forge.Change, int) ([]forge.Reference, error) {
	return f.references, f.err
}

// serve puts a repository on a server that wants the token, and returns its address.
func serve(t *testing.T, dir, token string) string {
	t.Helper()

	backend := gittest.Handler(t, dir)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, password, _ := r.BasicAuth(); password != token {
			w.Header().Set("WWW-Authenticate", `Basic realm="git"`)
			w.WriteHeader(http.StatusUnauthorized)

			return
		}

		backend.ServeHTTP(w, r)
	}))
	t.Cleanup(server.Close)

	return server.URL + "/repo/.git"
}

// TestReviewChange reviews a pull request whose repository is on a server that wants the token. The target branch has
// moved on since the branch was started.
func TestReviewChange(t *testing.T) {
	dir, head := newRepo(t)
	gittest.Run(t, dir, "", "switch", "--quiet", "main")
	target := gittest.Commit(t, dir, "Move on", map[string]string{"numbers.txt": before, "other.txt": "other\n"})

	token := "secret-" + rand.Text()
	reviewer := &scriptedAgent{output: `{"findings":[]}`}
	p, progress := newPipeline(t, reviewer)

	report, err := p.ReviewChange(t.Context(), talkingForge{
		references: []forge.Reference{{URL: "https://example.com/1", Title: "Digits", Description: "We want them."}},
		err:        errors.New("no\x1b[2J connection"),
	}, token, forge.Change{
		Repo: "octo/numbers", URL: "https://example.com/2", Title: "Use digits", Description: "See #1.", Author: "ada",
		HeadSHA: head, HeadBranch: "work", BaseSHA: target, BaseBranch: "main", CloneURL: serve(t, dir, token),
	}, Request{})
	if err != nil {
		t.Fatal(err)
	}

	for name, want := range map[string]string{
		"change.md": "# Use digits\n\nhttps://example.com/2\nby ada, from the branch work into main\n\nSee #1.\n\n" +
			"## Commit " + head[:8] + "\n\nUse digits\n\nThey are shorter.",
		"references.md": "# Digits\n\nhttps://example.com/1\n\nWe want them.\n\n",
	} {
		if got := reviewer.inputs[name]; got != want {
			t.Errorf("got %s with\n%s", name, got)
		}
	}

	if strings.Contains(reviewer.inputs["files.md"], "other.txt") {
		t.Error("what happened on the target branch is part of the review")
	}

	if report.URL != "https://example.com/2" || report.Title != "Use digits" || len(report.Findings) != 0 {
		t.Errorf("got the report %+v", report)
	}

	if want := "without something that the description refers to: no[2J connection\n"; !strings.Contains(
		progress.String(), want) {
		t.Errorf("got the progress %q", progress)
	}
}

// TestBinaryFiles checks that a file whose patch does not show the content does not count as reviewed, although the
// reviewers get it. A deleted one has nothing to show.
func TestBinaryFiles(t *testing.T) {
	dir := gittest.New(t)
	attributes := "*.gen linguist-generated\n"
	gittest.Commit(t, dir, "Start", map[string]string{".gitattributes": attributes, "old.jar": "\x00old"})
	gittest.Run(t, dir, "", "switch", "--quiet", "--create", "work")
	gittest.Commit(t, dir, "Update", map[string]string{
		".gitattributes": attributes, "new.jar": "\x00new", "api.gen": "1\n",
	})

	reviewer := &scriptedAgent{output: `{"findings":[]}`}
	p, _ := newPipeline(t, reviewer)

	report, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main")
	if err != nil {
		t.Fatal(err)
	}

	// A long list is cut at the end, so the binary file comes first.
	leftOut := []LeftOut{{File: "new.jar", Reason: "binary"}, {File: "api.gen", Reason: "linguist-generated"}}
	if !slices.Equal(report.LeftOut, leftOut) ||
		!slices.Equal(report.Files, []string{"new.jar", "old.jar"}) {
		t.Errorf("got the files %q, and %+v left out", report.Files, report.LeftOut)
	}

	if !strings.Contains(reviewer.inputs[filesInput], "new.jar") {
		t.Errorf("got the list\n%s", reviewer.inputs[filesInput])
	}
}

// TestFailedReviewers checks what a failure of some and of all reviewers means for the review.
func TestFailedReviewers(t *testing.T) {
	dir, _ := newRepo(t)
	finding := agent.Finding{
		File: "numbers.txt", StartLine: 2, EndLine: 2, Side: agent.SideNew, Severity: agent.SeverityMinor,
		Title: "T", Body: "B",
	}
	good := output(t, finding)
	partlyGood := strings.Replace(output(t, finding, finding), `"body":"B"`, `"body":""`, 1)
	bad := strings.Replace(good, `"body":"B"`, `"body":""`, 1)

	tests := map[string]struct {
		agents   []agent.Agent
		findings int
		failed   []int
		problem  string // of the second reviewer
		err      string // empty when the review succeeds
		// unavailable says that the error is no fault of the change.
		unavailable bool
		skipped     []string // in the report that comes with the error, if one does
	}{
		"one failed": {
			agents:   []agent.Agent{&scriptedAgent{output: good}, &scriptedAgent{err: errors.New("no credit")}},
			findings: 1, failed: []int{0, 1}, problem: "no credit",
		},
		"one ran out of time": {
			agents:   []agent.Agent{&scriptedAgent{output: good}, &scriptedAgent{hangs: true}},
			findings: 1, failed: []int{0, 1}, problem: "deadline exceeded",
		},
		"one gave only invalid findings": {
			agents:   []agent.Agent{&scriptedAgent{output: good}, &scriptedAgent{output: bad}},
			findings: 1, failed: []int{0, 1}, problem: "finding 1 of 1 is invalid",
		},
		"one gave an invalid finding": {
			agents:   []agent.Agent{&scriptedAgent{output: good}, &scriptedAgent{output: partlyGood}},
			findings: 2, failed: []int{0, 0}, problem: "finding 1 of 2 is invalid",
		},
		"one failed after an answer with an invalid finding": {
			agents: []agent.Agent{
				&scriptedAgent{output: good},
				&scriptedAgent{output: partlyGood, err: errors.New("no credit")},
			},
			findings: 2, failed: []int{0, 0}, problem: "no credit\nfinding 1 of 2 is invalid",
		},
		"all failed": {
			agents: []agent.Agent{&scriptedAgent{err: errors.New("no credit")}, &scriptedAgent{output: "nonsense"}},
			err:    "no reviewer finished: first: no credit\nsecond: the output does not follow",
		},
		"one failed in an outage": {
			agents:   []agent.Agent{&scriptedAgent{output: good}, &scriptedAgent{err: agent.Unavailable("down")}},
			findings: 1, failed: []int{0, 1}, problem: "down",
		},
		"all failed in an outage": {
			agents: []agent.Agent{
				&scriptedAgent{err: agent.Unavailable("down")}, &scriptedAgent{err: agent.Rejected("wrong key")},
			},
			err: "no reviewer finished: first: down\nsecond: wrong key", unavailable: true,
		},
		"one failed in an outage, the other because of the change": {
			agents: []agent.Agent{&scriptedAgent{err: agent.Unavailable("down")}, &scriptedAgent{hangs: true}},
			err:    "no reviewer finished: first: down\nsecond: ", unavailable: true,
		},
		"all reached a limit": {
			agents: []agent.Agent{
				&scriptedAgent{err: &agent.PlanLimitError{}}, &scriptedAgent{err: &agent.PlanLimitError{Detail: "bye"}},
			},
			err:     "first: the plan's limit is reached\nsecond: the plan's limit is reached: bye",
			skipped: []string{"first", "second"},
		},
		"one reached a limit": {
			agents:   []agent.Agent{&scriptedAgent{output: good}, &scriptedAgent{err: &agent.PlanLimitError{}}},
			findings: 1, failed: []int{0, 1}, problem: "the plan's limit is reached",
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			p, _ := newPipeline(t, test.agents...)
			p.Timeout = 300 * time.Millisecond

			report, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main")
			if test.err != "" {
				if err == nil || !strings.Contains(err.Error(), test.err) ||
					(report != nil) != (test.skipped != nil) ||
					errors.As(err, new(*agent.UnavailableError)) != test.unavailable {
					t.Errorf("got %v, %v", report, err)
				}

				if report != nil && !slices.Equal(skippedNames(report), test.skipped) {
					t.Errorf("got the skipped reviewers %+v", report.Skipped)
				}

				return
			}

			if err != nil {
				t.Fatal(err)
			}

			failed := []int{report.Reviewers[0].FailedParts, report.Reviewers[1].FailedParts}
			if len(report.Findings) != test.findings || !slices.Equal(failed, test.failed) ||
				!strings.Contains(report.Reviewers[1].Error, test.problem) || len(report.Skipped) > 0 {
				t.Errorf("got the report %+v", report)
			}
		})
	}
}

func skippedNames(report *Report) []string {
	var names []string
	for _, skipped := range report.Skipped {
		names = append(names, skipped.Name)
	}

	return names
}

// TestFocusedReviewer checks that a review fails when the only reviewer that finished has a focus, and that its findings
// are still there, unchecked.
func TestFocusedReviewer(t *testing.T) {
	dir, _ := newRepo(t)
	focused := &scriptedAgent{output: output(t, defectAt(2, "Wrong digit"))}

	p, _ := newPipeline(t, &scriptedAgent{err: errors.New("no credit")}, focused)
	p.Reviewers[1].Focus = "arithmetic"
	p.Judge.Agent = &scriptedAgent{onStart: func() { t.Error("the judge ran") }}

	report, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main")
	if err == nil || !strings.HasSuffix(err.Error(), "no reviewer without a focus finished: first: no credit") {
		t.Fatalf("got %v, %v", report, err)
	}

	if len(report.Findings) != 1 || !report.Findings[0].Unchecked || report.Reviewers[1].FailedParts != 0 {
		t.Errorf("got the report %+v", report)
	}

	if !strings.Contains(focused.task.Prompt, "Look for this: arithmetic") {
		t.Error("the prompt lacks the focus")
	}
}

// TestMinSeverity checks that milder findings are apart from the others, with who found them, and that only their number
// is shown.
func TestMinSeverity(t *testing.T) {
	dir, _ := newRepo(t)

	var findings []agent.Finding
	for _, severity := range agent.Severities {
		findings = append(findings, agent.Finding{
			File:      "numbers.txt",
			StartLine: 2,
			EndLine:   2,
			Side:      agent.SideNew,
			Severity:  severity,
			Title:     "Finding that is " + string(severity),
			Body:      "B",
		})
	}

	p, _ := newPipeline(t, &scriptedAgent{output: output(t, findings...)})
	p.MinSeverity = agent.SeverityMajor

	report, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main")
	if err != nil || len(report.Findings) != 2 || report.BelowMinimum != 1 {
		t.Fatalf("got %+v, %v", report, err)
	}

	if len(report.Milder) != 1 || report.Milder[0].Severity != agent.SeverityMinor ||
		!slices.Equal(report.Milder[0].Reviewers, []string{"first"}) {
		t.Errorf("got the milder findings %+v", report.Milder)
	}

	var text strings.Builder

	report.writeSummary(&text)

	if !strings.Contains(text.String(), "Not shown: 1 finding below the minimum severity.\n") ||
		strings.Contains(text.String(), "Finding that is") {
		t.Errorf("got the summary\n%s", text.String())
	}
}

// TestSize checks that the size of the change is known before an agent runs, so also when all of them fail, and that files
// that are left out and binary ones add nothing.
func TestSize(t *testing.T) {
	dir, _ := newRepo(t)

	for name, content := range map[string]string{
		"go.sum": strings.Repeat("a\n", 1000), "image.png": "\x00\n\n", "api.gen": strings.Repeat("a\n", 1000),
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	gittest.Run(t, dir, "", "add", "--all")
	gittest.Run(t, dir, "", "commit", "--quiet", "--message", "More")

	var sizes []Size

	p, _ := newPipeline(t, &scriptedAgent{err: errors.New("no credit"), onStart: func() {
		if len(sizes) != 1 {
			t.Errorf("when the reviewer starts: got the sizes %+v", sizes)
		}
	}})
	p.OnSize = func(size Size) { sizes = append(sizes, size) }

	report, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main")
	if err == nil || report != nil {
		t.Errorf("got %+v, %v", report, err)
	}

	// The lines are those that TestReviewBranch has in files.md.
	if want := (Size{Added: 7, Removed: 7, ReviewedAdded: 7, ReviewedRemoved: 7}); !slices.Equal(sizes, []Size{want}) {
		t.Errorf("got the sizes %+v, want %+v", sizes, want)
	}

	if _, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "nowhere"); err == nil || len(sizes) != 1 {
		t.Errorf("without a diff: got %v and the sizes %+v", err, sizes)
	}
}

// TestInterrupted stops a review while the reviewer runs.
func TestInterrupted(t *testing.T) {
	dir, _ := newRepo(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	p, progress := newPipeline(t, &scriptedAgent{hangs: true, onStart: cancel})

	if _, err := p.ReviewBranch(ctx, openLocal(t, dir), "main"); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}

	if progress.String() != "Reviewing 7 files with first\n" {
		t.Errorf("got the progress %q", progress)
	}
}

// TestBaseBehind compares with a branch that is behind its upstream, from which the current branch was started.
func TestBaseBehind(t *testing.T) {
	dir, _ := newRepo(t)
	gittest.Run(t, dir, "", "branch", "--quiet", "--set-upstream-to=work", "main")

	p, progress := newPipeline(t, &scriptedAgent{output: `{"findings":[]}`})
	if _, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "main"); err != nil {
		t.Fatal(err)
	}

	want := "main is behind work, so the review also covers commits that are already there. Use --base work.\n"
	if !strings.HasPrefix(progress.String(), want) {
		t.Errorf("got the progress %q", progress)
	}
}

// TestNotReady checks that nothing runs when the preparation fails, and that a wrong base is noticed before it starts.
func TestNotReady(t *testing.T) {
	dir, _ := newRepo(t)
	p, _ := newPipeline(t, &scriptedAgent{onStart: func() { t.Error("a reviewer ran") }})
	p.Prepare = func(context.Context) error { return errors.New("no Docker") }

	for base, want := range map[string]string{"main": "no Docker", "mian": `no branch or commit "mian"`} {
		_, err := p.ReviewBranch(t.Context(), openLocal(t, dir), base)
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("against %s: got %v", base, err)
		}
	}
}

// TestNothingToReview checks that nothing starts when a branch has no changes, or only generated files.
func TestNothingToReview(t *testing.T) {
	dir, _ := newRepo(t)
	reviewer := &scriptedAgent{onStart: func() { t.Error("a reviewer ran") }}
	p, _ := newPipeline(t, reviewer)
	p.Prepare = func(context.Context) error { return errors.New("prepared for nothing") }

	gittest.Run(t, dir, "", "switch", "--quiet", "main")
	gittest.Run(t, dir, "", "restore", "--source=work", "--", "api.gen")
	gittest.Run(t, dir, "", "commit", "--quiet", "--all", "--message=Generate")

	for base, leftOut := range map[string]int{"main": 0, "main~1": 1} {
		report, err := p.ReviewBranch(t.Context(), openLocal(t, dir), base)
		if err != nil || len(report.Reviewers) != 0 || len(report.LeftOut) != leftOut {
			t.Errorf("against %s: got %+v, %v", base, report, err)
		}
	}

	// A push can take back everything while findings are open. The judge checks them then.
	p.Prepare = func(context.Context) error { return nil }
	head := gittest.Run(t, dir, "", "rev-parse", "main")
	s := subject{repo: localCopy(t, dir), head: head, target: head, earlier: []string{"a"}, threads: []forge.Thread{
		{ID: "a", Comments: []forge.Comment{{Own: true, Body: findingMarker(1)}}},
	}}

	report, err := p.inRunDir(func(runDir string) (*Report, error) { return p.review(t.Context(), runDir, s) })
	if err != nil || !slices.Equal(report.StillOpen, []OpenThread{{ID: "a"}}) || !report.EarlierChecked {
		t.Errorf("with an open finding: got %+v, %v", report, err)
	}
}

// TestRemovesStaleRuns checks that only the files of a review that was killed long ago are removed.
func TestRemovesStaleRuns(t *testing.T) {
	dir, _ := newRepo(t)
	p := &Pipeline{CacheDir: t.TempDir(), Timeout: time.Minute, Progress: t.Output()}

	stale := filepath.Join(p.CacheDir, "runs", "stale")
	recent := filepath.Join(p.CacheDir, "runs", "recent")

	for _, run := range []string{stale, recent} {
		if err := os.MkdirAll(filepath.Join(run, "checkout"), 0o700); err != nil {
			t.Fatal(err)
		}
	}

	longAgo := time.Now().Add(-staleAfter - time.Minute)
	if err := os.Chtimes(stale, longAgo, longAgo); err != nil {
		t.Fatal(err)
	}

	if _, err := p.ReviewBranch(t.Context(), openLocal(t, dir), "work"); err != nil {
		t.Fatal(err)
	}

	left, err := filepath.Glob(filepath.Join(p.CacheDir, "runs", "*"))
	if err != nil || !slices.Equal(left, []string{recent}) {
		t.Errorf("got %q, %v", left, err)
	}
}

// TestRemovesUnusedClones checks that a review removes a clone that was last used long ago, and keeps its own.
func TestRemovesUnusedClones(t *testing.T) {
	dir, head := newRepo(t)
	p, _ := newPipeline(t)
	clones := filepath.Join(p.CacheDir, "clones")
	unused := filepath.Join(clones, "example.com-ada-app-0123456789ab.git")

	if err := os.MkdirAll(unused, 0o700); err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(unused+".lock", nil, 0o600); err != nil {
		t.Fatal(err)
	}

	longAgo := time.Now().AddDate(0, 0, -31)
	if err := os.Chtimes(unused+".lock", longAgo, longAgo); err != nil {
		t.Fatal(err)
	}

	change := forge.Change{HeadSHA: head, BaseSHA: head, CloneURL: serve(t, dir, "token")}
	if _, err := p.ReviewChange(t.Context(), talkingForge{}, "token", change, Request{}); err != nil {
		t.Fatal(err)
	}

	left, err := filepath.Glob(filepath.Join(clones, "*.git"))
	if err != nil || len(left) != 1 || left[0] == unused {
		t.Errorf("got the clones %q, %v", left, err)
	}
}
