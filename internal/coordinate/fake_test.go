package coordinate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gittest"
	"github.com/Ch00k/lgta/internal/review"
	"github.com/Ch00k/lgta/internal/store"
)

// fakeForge has one change with its threads and commit statuses, which several clients can use at the same time.
type fakeForge struct {
	forge.Forge // nil, so a call that the tests do not expect fails

	mutex    sync.Mutex
	change   forge.Change
	threads  []forge.Thread
	statuses map[string][]forge.Status // by commit
	lastID   int64

	refusal  error             // of everything about statuses
	lost     error             // of reading the change
	denied   error             // of resolving
	failures map[string]int    // by method: so many of the next calls fail
	before   map[string]func() // by method: runs once in front of the next call
}

var errNetwork = errors.New("no connection")

// alter changes the fields while others can use the forge.
func (f *fakeForge) alter(change func()) {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	change()
}

// enter runs what the test has planned for a call.
func (f *fakeForge) enter(method string) error {
	f.mutex.Lock()
	hook := f.before[method]
	delete(f.before, method)

	fails := f.failures[method] > 0
	f.failures[method]--
	f.mutex.Unlock()

	if hook != nil {
		hook()
	}

	if fails {
		return errNetwork
	}

	return nil
}

func (f *fakeForge) Login(context.Context) (string, error) { return "ada", f.enter("Login") }

func (f *fakeForge) Change(ctx context.Context, _ string, _ int) (forge.Change, error) {
	err := errors.Join(f.enter("Change"), ctx.Err())

	f.mutex.Lock()
	defer f.mutex.Unlock()

	if err := errors.Join(err, f.lost); err != nil {
		return forge.Change{}, err
	}

	return f.change, nil
}

func (f *fakeForge) Referenced(context.Context, forge.Change, int) ([]forge.Reference, error) {
	return nil, nil
}

func (f *fakeForge) Threads(context.Context, forge.Change) ([]forge.Thread, error) {
	err := f.enter("Threads")

	f.mutex.Lock()
	defer f.mutex.Unlock()

	return slices.Clone(f.threads), err
}

func (f *fakeForge) Post(_ context.Context, _ forge.Change, posted forge.Review) (string, error) {
	if err := f.enter("Post"); err != nil {
		return "", err
	}

	return f.comment(forge.Join(posted.Marker, posted.Summary)), nil
}

func (f *fakeForge) Resolve(ctx context.Context, _ forge.Change, id string) error {
	if err := errors.Join(f.enter("Resolve"), f.denied, ctx.Err()); err != nil {
		return err
	}

	f.mutex.Lock()
	defer f.mutex.Unlock()

	for i := range f.threads {
		if f.threads[i].ID == id {
			f.threads[i].Resolved = true
		}
	}

	return nil
}

// comment adds a comment of the token's account and returns its address.
func (f *fakeForge) comment(body string) string {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	url := fmt.Sprintf("https://example.com/7#%d", len(f.threads)+1)
	f.threads = append(f.threads, forge.Thread{
		ID: url, URL: url, Comments: []forge.Comment{{Own: true, Body: body, CreatedAt: time.Now()}},
	})

	return url
}

// addStatus adds a status that is as old as given.
func (f *fakeForge) addStatus(head string, status forge.Status, age time.Duration) forge.Status {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	f.lastID++
	status.ID, status.At = f.lastID, time.Now().Add(-age)
	f.statuses[head] = append(f.statuses[head], status)

	return status
}

func (f *fakeForge) allStatuses(head string) []forge.Status {
	f.mutex.Lock()
	defer f.mutex.Unlock()

	return slices.Clone(f.statuses[head])
}

func (f *fakeForge) SetStatus(ctx context.Context, _ forge.Change, head string, status forge.Status) error {
	if err := errors.Join(f.enter("SetStatus"), f.refusal, ctx.Err()); err != nil {
		return err
	}

	f.addStatus(head, status, 0)

	return nil
}

func (f *fakeForge) Status(_ context.Context, change forge.Change, head string) (forge.Status, error) {
	if err := errors.Join(f.enter("Status"), f.refusal); err != nil {
		return forge.Status{}, err
	}

	return forge.StatusFor(change, f.allStatuses(head)), nil
}

// Claim works as on GitHub. When it fails, the status is there all the same.
func (f *fakeForge) Claim(
	_ context.Context,
	change forge.Change,
	status forge.Status,
	leftover int64,
) (forge.Status, bool, error) {
	status.State = forge.StatusPending

	if err := f.enter("Claim, unsent"); err != nil {
		return forge.Status{}, false, err
	}

	own := f.addStatus(change.HeadSHA, status, 0)

	if err := f.enter("Claim"); err != nil {
		return own, false, err
	}

	holder := forge.ClaimHolder(f.allStatuses(change.HeadSHA), leftover)

	return holder, holder.ID == own.ID, nil
}

// newForge returns a forge with an open change. Its head does not exist in any repository.
func newForge() *fakeForge {
	return &fakeForge{
		change: forge.Change{
			Repo: "octo/app", Number: 7, URL: "https://example.com/7", Author: "ada", State: forge.StateOpen,
			HeadSHA: strings.Repeat("1", 40),
		},
		statuses: map[string][]forge.Status{}, failures: map[string]int{}, before: map[string]func(){},
	}
}

// addReview adds a review with two findings, which began after all comments.
func (f *fakeForge) addReview(head string, round int) {
	f.comment(review.Marker{
		Head: head, Base: strings.Repeat("b", 40), Round: round, Result: "done", Findings: 2,
		Seen: newestComment(f.threads),
	}.String() + "\n\nText")
}

// lockedBuffer is a buffer that several goroutines can use.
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

// scene is a change whose code is on a server.
type scene struct {
	*fakeForge
	t    *testing.T
	dir  string // of the repository
	runs chan struct{}
	// onRun is what the reviewer does; nil finds nothing.
	onRun func(ctx context.Context) error
	limit float64 // how much of its subscription is used
	// earlier is what the judge says about earlier findings, as JSON. It runs only when there are some.
	earlier string
	judging error // of the judge
}

func newScene(t *testing.T) *scene {
	t.Helper()

	dir := gittest.New(t)
	server := httptest.NewServer(gittest.Handler(t, dir))
	t.Cleanup(server.Close)

	s := &scene{fakeForge: newForge(), t: t, dir: dir, runs: make(chan struct{}, 100)}
	s.change.CloneURL, s.change.BaseBranch = server.URL+"/repo/.git", "main"
	s.change.BaseSHA = gittest.Commit(t, dir, "Start", map[string]string{"a": "a\n"})
	gittest.Run(t, dir, "", "switch", "--quiet", "--create", "work")
	s.push("b\n")

	return s
}

// push gives the change another head, in which the file has this content.
func (s *scene) push(content string) {
	s.t.Helper()

	head := gittest.Commit(s.t, s.dir, "Change", map[string]string{"a": content})

	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.change.HeadSHA = head
}

// amend gives the change another head with the same content, as after a rebase.
func (s *scene) amend() {
	s.t.Helper()

	gittest.Run(s.t, s.dir, "", "commit", "--quiet", "--amend", "--message", "Same")

	s.mutex.Lock()
	defer s.mutex.Unlock()

	s.change.HeadSHA = gittest.Run(s.t, s.dir, "", "rev-parse", "HEAD")
}

type sceneAgent struct{ *scene }

func (a sceneAgent) Run(ctx context.Context, task agent.Task) (agent.Result, error) {
	if string(task.Schema) == string(agent.JudgementSchema()) {
		return agent.Result{Output: []byte(`{"kept": [], "dropped": [], "earlier": [` + a.earlier + `]}`)}, a.judging
	}

	a.runs <- struct{}{}

	var err error
	if a.onRun != nil {
		err = a.onRun(ctx)
	}

	return agent.Result{Output: []byte(`{"findings": []}`)}, err
}

func (a sceneAgent) Limits(context.Context) ([]agent.Limit, error) {
	return []agent.Limit{
		{Window: 5 * time.Hour, UsedPercent: a.limit, ResetsAt: time.Date(2099, 1, 2, 15, 4, 0, 0, time.UTC)},
	}, nil
}

// machine is an lgta with a data directory of its own.
type machine struct {
	*Operation
	progress *lockedBuffer
	picked   []string // the names of the reviewers of the last review
}

func (s *scene) machine() *machine {
	s.t.Helper()
	return s.machineIn(s.t.TempDir())
}

// machineIn returns another process of the machine with this directory.
func (s *scene) machineIn(dir string) *machine {
	s.t.Helper()

	history, err := store.Open(s.t.Context(), dir)
	if err != nil {
		s.t.Fatal(err)
	}

	s.t.Cleanup(func() { _ = history.Close() })

	m := &machine{progress: &lockedBuffer{}}
	m.Operation = &Operation{
		Client: s, Rounds: 3, DataDir: dir, Store: history, Progress: m.progress,
		poll: 20 * time.Millisecond, retry: time.Millisecond,
		SetUp: func(_ context.Context, names []string) (*review.Pipeline, error) {
			if slices.Contains(names, "nobody") {
				return nil, &config.PickError{Message: `there is no reviewer "nobody"; use "first"`}
			}

			m.picked = names
			reviewer := review.Reviewer{Name: "first", Plan: "plan", Agent: sceneAgent{s}}

			return &review.Pipeline{
				CacheDir:       filepath.Join(dir, "cache"),
				Reviewers:      []review.Reviewer{reviewer},
				Judge:          reviewer,
				Timeout:        time.Minute,
				Slots:          review.NewSlots(),
				MaxPlanPercent: review.PlanPercent{FiveHour: 80, Weekly: 80},
				MinSeverity:    agent.SeverityMinor,
				Progress:       m.progress,
				OnRun:          func(review.Run) {},
				Prepare:        func(context.Context) error { return nil },
			}, nil
		},
		Record: func(
			ctx context.Context,
			_ *review.Pipeline,
			change *forge.Change,
			dryRun bool,
			run func() (*review.Report, error),
		) (*review.Report, error) {
			ctx = context.WithoutCancel(ctx)

			recording, err := history.Begin(ctx, "v0", "work", change, dryRun)
			if err != nil {
				return nil, err
			}

			report, err := run()
			if err == nil || errors.As(err, new(*TakenError)) {
				return report, errors.Join(err, recording.Discard(ctx))
			}

			return report, errors.Join(err,
				recording.Finish(ctx, store.Ending{Outcome: store.OutcomeFailed, Error: err.Error()}))
		},
	}

	return m
}

// check compares what is on the change with what is wanted: the states and descriptions of the statuses of the head, the
// number of the threads, and how often the reviewer ran.
func (s *scene) check(statuses string, threads, runs int) {
	s.t.Helper()

	var got []string
	for _, status := range s.allStatuses(s.change.HeadSHA) {
		got = append(got, string(status.State)+" "+status.Description+" "+status.TargetURL)
	}

	if text := strings.Join(got, "\n"); text != statuses {
		s.t.Errorf("got the statuses\n%s\nwant\n%s", text, statuses)
	}

	if len(s.threads) != threads || len(s.runs) != runs {
		s.t.Errorf("got %d threads and %d runs, want %d and %d", len(s.threads), len(s.runs), threads, runs)
	}
}
