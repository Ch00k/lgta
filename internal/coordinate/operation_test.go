package coordinate

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gittest"
	"github.com/Ch00k/lgta/internal/review"
	"github.com/Ch00k/lgta/internal/store"
)

const running = "pending Review in progress "

// must reviews the change and returns the result.
func (m *machine) must(t *testing.T, change forge.Change, request Request) Result {
	t.Helper()

	result, err := m.Review(t.Context(), change, request)
	if err != nil {
		t.Fatalf("%v\n%s", err, m.progress)
	}

	return result
}

// TestLife takes a change through its life: a dry run, a review, the same head again, a rebase, a push, a request.
func TestLife(t *testing.T) {
	s := newScene(t)
	m := s.machine()

	if report := m.must(t, s.change, Request{DryRun: true}).Report; report.ReviewURL != "" {
		t.Errorf("a dry run posted %s", report.ReviewURL)
	}

	s.check("", 0, 1)

	const first = running + "\nsuccess No findings https://example.com/7#1"

	m.must(t, s.change, Request{})
	s.check(first, 1, 2)

	if result := m.must(t, s.change, Request{}); result.Awaited || result.Report.Covers != review.CoversReviewed {
		t.Errorf("got %+v", result)
	}

	s.check(first, 1, 2)

	s.amend()

	for range 2 {
		m.must(t, s.change, Request{})
		s.check("success Nothing new to review https://example.com/7#1", 1, 2)
	}

	s.push("c\n")
	m.must(t, s.change, Request{})
	s.check(running+"\nsuccess No findings https://example.com/7#2", 2, 3)

	s.comment("lgta: review")
	m.must(t, s.change, Request{})
	s.check(running+"\nsuccess No findings https://example.com/7#2\n"+
		running+"\nsuccess No findings https://example.com/7#4", 4, 4)

	if body := s.threads[3].Comments[0].Body; !strings.Contains(body, " round=1 ") {
		t.Errorf("after a request, got %s", body)
	}
}

// TestRequestDuringReview checks that a comment that asks for a review while one is running is there for the next one.
func TestRequestDuringReview(t *testing.T) {
	s := newScene(t)
	m := s.machine()
	m.Rounds = 1
	s.onRun = func(context.Context) error {
		s.comment("lgta: review")
		s.onRun = nil

		return nil
	}

	m.must(t, s.change, Request{})
	s.push("c\n")

	for range 2 {
		m.must(t, s.change, Request{})
		s.check(running+"\nsuccess No findings https://example.com/7#3", 3, 2)
	}
}

// TestMissingStatus checks that a revision that is reviewed gets its status when that is missing or left over.
func TestMissingStatus(t *testing.T) {
	const reviewed = "success 2 findings https://example.com/7#1"

	tests := map[string]struct {
		status forge.Status
		age    time.Duration
		want   string
	}{
		"none":   {want: reviewed},
		"failed": {status: forge.Status{State: forge.StatusFailure}, want: "failure  \n" + reviewed},
		"leftover": {
			status: forge.Status{State: forge.StatusPending},
			age:    2 * staleAfter,
			want:   "pending  \n" + reviewed,
		},
		"running": {status: forge.Status{State: forge.StatusPending}, want: "pending  "},
		"of another change with the same head": {
			status: forge.Status{State: forge.StatusSuccess, TargetURL: "https://example.com/71"},
			want:   "success  https://example.com/71\n" + reviewed,
		},
		"of an earlier review": {
			status: forge.Status{State: forge.StatusSuccess, TargetURL: "https://example.com/7#0"},
			want:   "success  https://example.com/7#0\n" + reviewed,
		},
		"there": {
			status: forge.Status{
				State: forge.StatusSuccess, Description: "2 findings", TargetURL: "https://example.com/7#1",
			},
			want: reviewed,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			s := newScene(t)
			s.comment(review.Marker{
				Head: s.change.HeadSHA, Base: s.change.BaseSHA, Round: 1, Result: "done", Findings: 2,
			}.String())

			if test.status.State != "" {
				s.addStatus(s.change.HeadSHA, test.status, test.age)
			}

			s.machine().must(t, s.change, Request{})
			s.check(test.want, 1, 0)
		})
	}
}

// TestStatusInTheWay checks that a rebase does not write over the pending status of another change with the same head.
func TestStatusInTheWay(t *testing.T) {
	s := newScene(t)
	m := s.machine()
	m.must(t, s.change, Request{})
	s.amend()
	s.addStatus(s.change.HeadSHA, forge.Status{State: forge.StatusPending}, 0)

	m.must(t, s.change, Request{})
	s.check("pending  ", 1, 1)
}

// TestTwoAtOnce starts two reviews of a change at the same time, from one machine and from two. One of them runs, and the
// other tells of it.
func TestTwoAtOnce(t *testing.T) {
	for name, sameMachine := range map[string]bool{"one machine": true, "two machines": false} {
		t.Run(name, func(t *testing.T) {
			s := newScene(t)
			dir := t.TempDir()
			machines := []*machine{s.machineIn(dir), s.machine()}

			if sameMachine {
				machines[1] = s.machineIn(dir)
			}

			// A busy machine can take long to start the second review.
			s.onRun = func(ctx context.Context) error {
				for !strings.Contains(machines[0].progress.String()+machines[1].progress.String(), "waiting for it") {
					if err := sleep(ctx, time.Millisecond); err != nil {
						return err
					}
				}

				return nil
			}

			var (
				waiting sync.WaitGroup
				results [2]Result
				errs    [2]error
			)

			for i, m := range machines {
				waiting.Go(func() { results[i], errs[i] = m.Review(t.Context(), s.change, Request{}) })
			}

			waiting.Wait()

			if err := errors.Join(errs[:]...); err != nil {
				t.Fatalf("%v\n%s\n%s", err, machines[0].progress, machines[1].progress)
			}

			if len(s.runs) != 1 || len(s.threads) != 1 || results[0].Awaited == results[1].Awaited {
				t.Errorf("got %d runs, %d reviews and %+v", len(s.runs), len(s.threads), results)
			}

			if last, _ := s.Status(t.Context(), s.change, s.change.HeadSHA); last.State != forge.StatusSuccess {
				t.Errorf("got the status %+v", last)
			}
		})
	}
}

// TestOtherEnds checks what a review does that waits for one of another machine.
func TestOtherEnds(t *testing.T) {
	tests := map[string]struct {
		during func(*scene) // while the other one runs
		err    string
		runs   int
	}{
		"failed": {
			during: func(s *scene) {
				s.addStatus(
					s.change.HeadSHA,
					forge.Status{State: forge.StatusFailure, Description: "The review failed"},
					0,
				)
			},
			err: "it failed: The review failed;",
		},
		"another change with the same head failed": {
			during: func(s *scene) {
				s.addStatus(
					s.change.HeadSHA,
					forge.Status{State: forge.StatusFailure, TargetURL: "https://example.com/6"},
					0,
				)
			},
			runs: 1,
		},
		"stopped": {
			during: func(s *scene) { s.addStatus(s.change.HeadSHA, forge.Status{State: forge.StatusStopped}, 0) },
			runs:   1,
		},
		"push": {during: func(s *scene) { s.push("c\n") }, runs: 1},
		"merged": {
			during: func(s *scene) { s.change.State = forge.StateMerged },
			err:    "is merged now, so there is nothing to review",
		},
		"network": {
			during: func(s *scene) {
				s.failures["Status"] = 2
				s.addStatus(s.change.HeadSHA, forge.Status{State: forge.StatusStopped}, 0)
			},
			runs: 1,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			s := newScene(t)
			s.addStatus(s.change.HeadSHA, forge.Status{State: forge.StatusPending}, time.Minute)

			m := s.machine()
			change := s.change
			s.before["Change"] = func() { test.during(s) }

			_, err := m.Review(t.Context(), change, Request{})
			if err == nil && test.err != "" ||
				err != nil && (test.err == "" || !strings.Contains(err.Error(), test.err)) {
				t.Errorf("got %v\n%s", err, m.progress)
			}

			if len(s.runs) != test.runs {
				t.Errorf("got %d runs", len(s.runs))
			}
		})
	}
}

// TestStoppedAfterFailure checks a review that waits for one that is stopped, on a forge that then shows the failure from
// before it, as GitLab does.
func TestStoppedAfterFailure(t *testing.T) {
	s := newScene(t)
	head := s.change.HeadSHA
	failed := s.addStatus(head, forge.Status{State: forge.StatusFailure}, 2*time.Minute)
	s.addStatus(head, forge.Status{State: forge.StatusPending}, time.Minute)
	s.before["Change"] = func() { s.statuses[head] = []forge.Status{failed} }

	s.machine().must(t, s.change, Request{})
	s.check("failure  \n"+running+"\nsuccess No findings https://example.com/7#1", 1, 1)
}

// TestReviewedWhileFetching checks a review that finds another one, which was posted after this one began.
func TestReviewedWhileFetching(t *testing.T) {
	s := newScene(t)
	m := s.machine()
	setUp := m.SetUp

	m.SetUp = func(ctx context.Context, names []string) (*review.Pipeline, error) {
		s.comment(review.Marker{
			Head: s.change.HeadSHA, Base: s.change.BaseSHA, Round: 1, Result: "done", Findings: 2,
		}.String())

		return setUp(ctx, names)
	}

	m.must(t, s.change, Request{})
	s.check("success 2 findings https://example.com/7#1", 1, 0)

	// A review of everything was not that one.
	m.must(t, s.change, Request{Full: true})
	s.check(
		"success 2 findings https://example.com/7#1\n"+running+"\nsuccess No findings https://example.com/7#3",
		3,
		1,
	)
}

// TestLostAnswerWithoutStore checks that a review knows its own status again when the database cannot be used.
func TestLostAnswerWithoutStore(t *testing.T) {
	s := newScene(t)
	s.failures["Claim"] = 1

	m := s.machine()
	m.Store = nil

	m.must(t, s.change, Request{})
	s.check(running+"\n"+running+"\nsuccess No findings https://example.com/7#1", 1, 1)
}

// reviewUntilWaiting reviews the change until that waits for the review of another machine and looks at the change again.
func reviewUntilWaiting(t *testing.T, s *scene, m *machine) {
	t.Helper()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	s.before["Change"] = cancel

	if _, err := m.Review(ctx, s.change, Request{}); !errors.Is(err, context.Canceled) {
		t.Errorf("got %v", err)
	}
}

// TestClaimedBetweenAttempts checks that a review whose claim failed does not take the change from another machine that
// claimed it right after that.
func TestClaimedBetweenAttempts(t *testing.T) {
	s := newScene(t)
	head := s.change.HeadSHA
	s.failures["Claim, unsent"] = 1
	s.before["Claim, unsent"] = func() { s.addStatus(head, forge.Status{State: forge.StatusPending}, 0) }

	reviewUntilWaiting(t, s, s.machine())

	s.check("pending  ", 0, 0)
}

// TestClaimedBeforeLostAnswer checks that a review whose claim came second does not take the change from the first one
// because it did not learn that.
func TestClaimedBeforeLostAnswer(t *testing.T) {
	s := newScene(t)
	head := s.change.HeadSHA
	s.failures["Claim"] = 1
	s.before["Claim, unsent"] = func() { s.addStatus(head, forge.Status{State: forge.StatusPending}, 0) }

	reviewUntilWaiting(t, s, s.machine())

	s.check("pending  \n"+running+"\n"+running, 0, 0)
}

// TestLocalReviewFails checks that a review that waited for another one of its machine does not repeat its failure.
func TestLocalReviewFails(t *testing.T) {
	s := newScene(t)
	dir := t.TempDir()
	first, second := s.machineIn(dir), s.machineIn(dir)

	var (
		waiting sync.WaitGroup
		err     error
	)

	s.onRun = func(ctx context.Context) error {
		waiting.Go(func() { _, err = second.Review(ctx, s.change, Request{}) })

		for !strings.Contains(second.progress.String(), "waiting for it") {
			if err := sleep(ctx, time.Millisecond); err != nil {
				return err
			}
		}

		return errors.New("broken")
	}

	// The context of a run ends with it.
	if _, err := first.Review(t.Context(), s.change, Request{}); err == nil {
		t.Error("the first review did not fail")
	}

	waiting.Wait()

	if !errors.As(err, new(*StoppedElsewhereError)) || len(s.runs) != 1 {
		t.Errorf("got %v after %d runs", err, len(s.runs))
	}
}

// TestCrash checks that a machine takes over from its own crashed review at once, and leaves that of another alone.
func TestCrash(t *testing.T) {
	tests := map[string]struct {
		claimed func(status forge.Status) store.Claim
		unsent  int // how many attempts to claim the change fail
		taken   bool
	}{
		"own": {
			claimed: func(status forge.Status) store.Claim { return store.Claim{StatusID: status.ID} },
			taken:   true,
		},
		"own, with network errors": {
			claimed: func(status forge.Status) store.Claim { return store.Claim{StatusID: status.ID} },
			unsent:  2,
			taken:   true,
		},
		"before the answer": {
			claimed: func(status forge.Status) store.Claim { return store.Claim{Made: status.At.Add(-time.Second)} },
			taken:   true,
		},
		"before the answer, after an earlier status": {
			claimed: func(status forge.Status) store.Claim { return store.Claim{StatusID: status.ID - 1, Made: status.At} },
			taken:   true,
		},
		"another review": {
			claimed: func(status forge.Status) store.Claim { return store.Claim{StatusID: status.ID + 1} },
		},
		"another machine": {claimed: func(forge.Status) store.Claim { return store.Claim{Head: "2222"} }},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			s := newScene(t)
			s.failures["Claim, unsent"] = test.unsent

			m := s.machine()
			claim := test.claimed(s.addStatus(s.change.HeadSHA, forge.Status{State: forge.StatusPending}, time.Minute))
			claim.ChangeURL = s.change.URL

			if claim.Head == "" {
				claim.Head = s.change.HeadSHA
			}

			if err := m.Store.SaveClaim(t.Context(), claim); err != nil {
				t.Fatal(err)
			}

			if test.taken {
				m.must(t, s.change, Request{})
				s.check("pending  \n"+running+"\nsuccess No findings https://example.com/7#1", 1, 1)

				if left, err := m.Store.Claim(t.Context(), s.change.URL); err != nil || left != (store.Claim{}) {
					t.Errorf("the claim is left: %+v, %v", left, err)
				}

				return
			}

			reviewUntilWaiting(t, s, m)

			s.check("pending  ", 0, 0)
		})
	}
}

// TestEndings checks the status that a review leaves when it does not get to its end.
func TestEndings(t *testing.T) {
	stopped, cancel := context.WithCancel(t.Context())
	cancel()

	const address = "https://example.com/7" // of the change

	earlier := forge.Status{State: forge.StatusSuccess, Description: "2 findings", TargetURL: address + "#1"}
	reset := time.Date(2099, 1, 2, 15, 4, 0, 0, time.UTC)

	tests := map[string]struct {
		prepare func(s *scene, stop func())
		request Request
		want    string
		runs    int
	}{
		"Ctrl-C": {
			prepare: func(s *scene, stop func()) {
				s.onRun = func(context.Context) error {
					stop()
					return stopped.Err()
				}
			},
			want: running + "\nstopped No review: it was stopped " + address, runs: 1,
		},
		"Ctrl-C while claiming": {
			prepare: func(s *scene, stop func()) { s.before["Claim"] = stop },
			want:    running + "\nstopped No review: it was stopped " + address,
		},
		"Ctrl-C with an earlier result": {
			prepare: func(s *scene, stop func()) {
				s.addStatus(s.change.HeadSHA, earlier, time.Minute)
				s.before["Claim"] = stop
			},
			want: "success 2 findings https://example.com/7#1\n" + running + "\nsuccess 2 findings https://example.com/7#1",
		},
		"Ctrl-C with the result of another change": {
			prepare: func(s *scene, stop func()) {
				s.addStatus(s.change.HeadSHA, forge.Status{
					State: forge.StatusSuccess, TargetURL: "https://example.com/6#1",
				}, time.Minute)
				s.before["Claim"] = stop
			},
			want: "success  https://example.com/6#1\n" + running + "\nstopped No review: it was stopped " + address,
		},
		"failed": {
			prepare: func(s *scene, _ func()) { s.onRun = func(context.Context) error { return errors.New("broken") } },
			want:    running + "\nfailure The review failed " + address, runs: 1,
		},
		"failed before it started": {
			prepare: func(s *scene, _ func()) { s.change.CloneURL += "x" },
			want:    "failure The review failed " + address,
		},
		"failed while another runs": {
			prepare: func(s *scene, _ func()) {
				s.change.CloneURL += "x"
				s.addStatus(s.change.HeadSHA, forge.Status{State: forge.StatusPending}, time.Minute)
			},
			want: "pending  ",
		},
		"not posted": {
			prepare: func(s *scene, _ func()) { s.failures["Post"] = 1 },
			want:    running + "\nfailure The review could not be posted " + address, runs: 1,
		},
		"limit": {
			prepare: func(s *scene, _ func()) { s.limit = 90 },
			want:    running + "\nstopped No review: a usage limit is reached until 2 January 2099 15:04 UTC " + address,
		},
		"limit of a reviewer": {
			prepare: func(s *scene, _ func()) {
				s.onRun = func(context.Context) error { return &agent.PlanLimitError{ResetsAt: reset} }
			},
			want: running + "\nstopped No review: a usage limit is reached until 2 January 2099 15:04 UTC " + address,
			runs: 1,
		},
		"limit of the judge": {
			prepare: func(s *scene, _ func()) {
				s.comment("<!-- lgta finding 1 -->\n\nOne")
				s.judging = &agent.PlanLimitError{}
			},
			want: running + "\nstopped No review: a usage limit is reached " + address, runs: 1,
		},
		"outage": {
			prepare: func(s *scene, _ func()) {
				s.onRun = func(context.Context) error { return agent.Unavailable("down") }
			},
			want: running + "\nstopped No review: the AI model is temporarily unavailable " + address, runs: 1,
		},
		"API key rejected": {
			prepare: func(s *scene, _ func()) {
				s.onRun = func(context.Context) error { return agent.Rejected("wrong key") }
			},
			want: running + "\nstopped No review: a login or an API key was rejected, or has no credit left " + address,
			runs: 1,
		},
		"no rounds left": {
			prepare: func(s *scene, _ func()) {
				s.addReview(gittest.Run(s.t, s.dir, "", "rev-parse", "main"), 3)
				s.push("c\n")
			},
		},
		"answer lost": {
			prepare: func(s *scene, _ func()) { s.failures["Claim"] = 1 },
			want:    running + "\n" + running + "\nsuccess No findings https://example.com/7#1", runs: 1,
		},
		"two answers lost": {
			prepare: func(s *scene, _ func()) { s.failures["Claim"] = 2 },
			want:    strings.Repeat(running+"\n", 3) + "success No findings https://example.com/7#1", runs: 1,
		},
		"failed after another machine took over": {
			prepare: func(s *scene, _ func()) {
				head := s.change.HeadSHA
				s.before["Claim"] = func() { s.statuses[head][0].At = time.Now().Add(-staleAfter) }
				s.onRun = func(context.Context) error {
					s.addStatus(head, forge.Status{State: forge.StatusPending}, 0)
					return errors.New("broken")
				}
			},
			want: running + "\npending  ", runs: 1,
		},
		"failed after another machine took over and finished": {
			prepare: func(s *scene, _ func()) {
				head := s.change.HeadSHA
				s.before["Claim"] = func() { s.statuses[head][0].At = time.Now().Add(-staleAfter) }
				s.onRun = func(context.Context) error {
					s.addStatus(head, earlier, 0)
					return errors.New("broken")
				}
			},
			want: running + "\nsuccess 2 findings https://example.com/7#1", runs: 1,
		},
		"failed late": {
			prepare: func(s *scene, _ func()) {
				head := s.change.HeadSHA
				s.addStatus(head, forge.Status{State: forge.StatusFailure}, 2*staleAfter)
				s.before["Claim"] = func() { s.statuses[head][1].At = time.Now().Add(-staleAfter) }
				s.onRun = func(context.Context) error { return errors.New("broken") }
			},
			want: "failure  \n" + running + "\nfailure The review failed " + address, runs: 1,
		},
		"every answer lost": {
			prepare: func(s *scene, _ func()) { s.failures["Claim"] = 9 },
			want:    running + "\n" + running + "\n" + running + "\nfailure The review failed " + address,
		},
		"unknown reviewer": {
			prepare: func(s *scene, _ func()) { s.change.Description = "lgta: reviewers=nobody" },
			want:    `failure No review: there is no reviewer "nobody"; use "first" ` + address,
		},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			s := newScene(t)
			ctx, stop := context.WithCancel(t.Context())

			defer stop()

			test.prepare(s, stop)

			threads := len(s.threads)

			_, err := s.machine().Review(ctx, s.change, test.request)
			if succeeds := strings.Contains(test.want, "No findings"); succeeds != (err == nil) {
				t.Errorf("got the error %v", err)
			}

			if err == nil {
				threads++
			}

			s.check(test.want, threads, test.runs)
		})
	}
}

// TestWithoutPermission checks a token that cannot write statuses: one warning, and a summary after a rebase, which says
// what the status cannot.
func TestWithoutPermission(t *testing.T) {
	s := newScene(t)
	s.refusal = &forge.PermissionError{Message: "add statuses=write"}

	m := s.machine()
	m.must(t, s.change, Request{})
	s.check("", 1, 1)

	if got := strings.Count(m.progress.String(), "add statuses=write"); got != 1 {
		t.Errorf("got %d warnings in\n%s", got, m.progress)
	}

	s.amend()

	for range 2 {
		m.must(t, s.change, Request{})
		s.check("", 2, 1)
	}

	if body := s.threads[1].Comments[0].Body; !strings.Contains(body, " round=1 result=nothing_new ") {
		t.Errorf("got the summary %s", body)
	}
}

// TestRival checks that a review is not posted when another one came first, unless that is of an older revision, or only
// says that nothing is new since a review that this one knew.
func TestRival(t *testing.T) {
	older := strings.Repeat("a", 40)
	nothingNew := func(s *scene) {
		s.comment(review.Marker{
			Head: s.change.HeadSHA, Base: s.change.BaseSHA, Round: 1, Result: "nothing_new",
		}.String())
	}

	tests := map[string]struct {
		rebased bool // since a review
		full    bool
		others  func(s *scene) // post this before the review is posted
		posted  bool
		address string // of the rival
	}{
		"same revision":  {others: func(s *scene) { s.addReview(s.change.HeadSHA, 1) }, address: "#1"},
		"older revision": {others: func(s *scene) { s.addReview(older, 1) }, posted: true},
		"nothing new since a known review": {
			rebased: true, full: true, others: nothingNew, posted: true,
		},
		"nothing new since another review": {
			rebased: true, full: true, address: "#2", others: func(s *scene) {
				s.addReview(older, 2)
				nothingNew(s)
			},
		},
		"both found nothing new": {rebased: true, others: nothingNew, address: "#2"},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			s := newScene(t)
			s.refusal = &forge.PermissionError{}
			m := s.machine()

			if test.rebased {
				m.must(t, s.change, Request{})
				s.amend()
			}

			// Posting reads the threads for the third time.
			s.before["Threads"] = func() {
				s.before["Threads"] = func() {
					s.before["Threads"] = func() { test.others(s) }
				}
			}

			result := m.must(t, s.change, Request{Full: test.full})

			if posted := result.Report.ReviewURL != ""; posted != test.posted {
				t.Errorf("got the address %q", result.Report.ReviewURL)
			}

			if log := m.progress.String(); !test.posted &&
				!strings.Contains(log, s.change.HeadSHA[:8]+" meanwhile: https://example.com/7"+test.address+"\n") {
				t.Errorf("got the log\n%s", log)
			}
		})
	}
}

// TestControlLines checks what the description decides, and that the command line beats it.
func TestControlLines(t *testing.T) {
	s := newScene(t)
	s.change.Description = "lgta: reviewers=a, b\n\nlgta: once\n\nlgta: twice"
	m := s.machine()

	m.must(t, s.change, Request{})

	if got := strings.Join(m.picked, " "); got != "a b" {
		t.Errorf("got the reviewers %s", got)
	}

	m.must(t, s.change, Request{DryRun: true, Reviewers: []string{"c"}})

	if got := strings.Join(m.picked, " "); got != "c" {
		t.Errorf("got the reviewers %s", got)
	}

	if !strings.Contains(m.progress.String(), "does not know: lgta: twice\n") {
		t.Errorf("got the progress\n%s", m.progress)
	}

	s.push("c\n")

	_, err := m.Review(t.Context(), s.change, Request{})
	if !errors.As(err, new(*review.RoundsError)) || !strings.Contains(err.Error(), `remove "lgta: once"`) {
		t.Errorf("got %v", err)
	}

	s.change.Author = "mallory"
	m.must(t, s.change, Request{})

	if m.picked != nil {
		t.Errorf("got the reviewers %s from the description of somebody else", m.picked)
	}
}

// TestResolveSettled reviews a push after a review with two findings, of which the judge finds the first one fixed or
// settled by a reply. Its thread is resolved after the review is up and before the last status, unless something speaks
// against it. The review counts in any case.
func TestResolveSettled(t *testing.T) {
	const (
		fixed    = `{"thread": "T2", "reason": "Gone.", "state": "fixed"}, `
		answered = `{"thread": "T2", "reason": "On purpose.", "state": "answered"}, `
		open     = `{"thread": "T2", "reason": "Still there.", "state": "open"}, `
	)

	reply := func(s *scene, comment forge.Comment) {
		s.alter(func() { s.threads[1].Comments = append(slices.Clone(s.threads[1].Comments), comment) })
	}
	reason, stranger := forge.Comment{Member: true, Body: "On purpose."}, forge.Comment{Body: "Wait."}

	tests := map[string]struct {
		first    string // what the judge says about the first finding
		dryRun   bool
		prepare  func(s *scene, stop func())
		log      string
		resolved bool
	}{
		"fixed": {
			first:    fixed,
			log:      "Resolved the thread of a settled finding: https://example.com/7#2",
			resolved: true,
		},
		"answered": {
			first:    answered,
			prepare:  func(s *scene, _ func()) { reply(s, reason) },
			log:      "Resolved the thread of a settled finding: https://example.com/7#2",
			resolved: true,
		},
		"answered without a reply": {first: answered},
		"answered, with a comment of a stranger": {first: answered, prepare: func(s *scene, _ func()) {
			reply(s, stranger)
			reply(s, reason)
		}},
		"answered, and again while the review runs": {first: answered, prepare: func(s *scene, _ func()) {
			reply(s, reason)
			s.before["Post"] = func() { reply(s, forge.Comment{Member: true, Body: "No, a mistake."}) }
		}},
		"answered, and pushed while the review runs": {
			first: answered, log: "was pushed meanwhile", prepare: func(s *scene, _ func()) {
				reply(s, reason)
				s.before["Post"] = func() { s.push("d\n") }
			},
		},
		"open in spite of a reply": {first: open, prepare: func(s *scene, _ func()) { reply(s, reason) }},
		"no answer":                {},
		"dry run":                  {first: fixed, dryRun: true},
		"answered while the review runs": {first: fixed, prepare: func(s *scene, _ func()) {
			s.before["Post"] = func() { reply(s, stranger) }
		}},
		"pushed while the review runs": {first: fixed, log: "was pushed meanwhile", prepare: func(s *scene, _ func()) {
			s.before["Post"] = func() { s.push("d\n") }
		}},
		"not permitted": {first: fixed, log: "Could not resolve", prepare: func(s *scene, _ func()) {
			s.denied = &forge.PermissionError{Message: "No."}
		}},
		"threads cannot be read again": {first: fixed, log: "stay open", prepare: func(s *scene, _ func()) {
			s.before["Post"] = func() { s.alter(func() { s.failures["Threads"] = 1 }) }
		}},
		"stopped while posting": {first: fixed, resolved: true, prepare: func(s *scene, stop func()) {
			s.before["Post"] = stop
		}},
	}

	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			s := newScene(t)
			s.addReview(s.change.HeadSHA, 1)
			s.threads[0].Comments[0].Body = strings.Replace(s.threads[0].Comments[0].Body, strings.Repeat("b", 40),
				s.change.BaseSHA, 1)
			s.comment("<!-- lgta finding 1 -->\n\nOne")
			s.comment("<!-- lgta finding 2 -->\n\nTwo")
			s.push("c\n")
			s.earlier = test.first + `{"thread": "T3", "reason": "There.", "state": "open"}`

			ctx, stop := context.WithCancel(t.Context())
			defer stop()

			if test.prepare != nil {
				test.prepare(s, stop)
			}

			s.before["Resolve"] = func() {
				statuses := s.allStatuses(s.change.HeadSHA)
				if len(s.threads) != 4 || statuses[len(statuses)-1].State != forge.StatusPending {
					t.Errorf("resolving with %d threads and the statuses %+v", len(s.threads), statuses)
				}
			}

			m, head := s.machine(), s.change.HeadSHA

			if _, err := m.Review(ctx, s.change, Request{DryRun: test.dryRun}); err != nil {
				t.Fatalf("%v\n%s", err, m.progress)
			}

			if s.threads[1].Resolved != test.resolved || s.threads[0].Resolved || s.threads[2].Resolved ||
				!strings.Contains(m.progress.String(), test.log) {
				t.Errorf("got %+v and the log\n%s", s.threads, m.progress)
			}

			if statuses := s.allStatuses(head); !test.dryRun &&
				statuses[len(statuses)-1].State != forge.StatusSuccess {
				t.Errorf("got the statuses %+v", statuses)
			}
		})
	}
}
