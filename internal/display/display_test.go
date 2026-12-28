package display

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/review"
)

func check(t *testing.T, got, want string) {
	t.Helper()

	if got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// follow lets some time pass, so that everything is drawn.
func follow(duration time.Duration) {
	time.Sleep(duration)
	synctest.Wait()
}

// TestLiveReview follows a review on a terminal from the first step to the last. Messages stay above the live lines, and
// the lines of the agents stay once all have ended.
func TestLiveReview(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScreen(t, 80)
		d := start(t.Context(), s, s.size)

		_, _ = fmt.Fprintln(d, "Fetching octo/app")
		follow(12*time.Second + time.Millisecond)
		check(t, s.text(), "Fetching octo/app\n| Working, 12s\n")

		sonnet := review.Activity{Name: "sonnet", Role: agent.RoleReviewer, Parts: 5}
		judge := review.Activity{Name: "opus", Role: agent.RoleJudge, Parts: 1}

		d.Update(sonnet)
		d.Update(judge)
		_, _ = fmt.Fprintln(d, "Reviewing 9 files in 5 parts with sonnet")
		check(t, s.text(), "Fetching octo/app\nReviewing 9 files in 5 parts with sonnet\n"+
			"sonnet  waiting\njudge   waiting\n")

		sonnet.Begun, sonnet.Done = time.Now(), 2
		sonnet.Usage = agent.Usage{InputTokens: 20, CacheReadTokens: 100}
		d.Update(sonnet)
		follow(65 * time.Second)
		check(t, s.text(), "Fetching octo/app\nReviewing 9 files in 5 parts with sonnet\n"+
			"sonnet  running, 2 of 5 parts done  1m5s, 120 tokens in\njudge   waiting\n")

		sonnet.Outcome, sonnet.Ended, sonnet.Usage.OutputTokens = "3 findings", time.Now(), 40
		d.Update(sonnet)
		_, _ = fmt.Fprintln(d, "A container is left behind")

		judge.Begun = time.Now()
		judge.Outcome, judge.Ended = "2 kept, 1 dropped", time.Now().Add(5*time.Second)
		d.Update(judge)
		follow(4 * time.Second)

		atEnd := "Fetching octo/app\nReviewing 9 files in 5 parts with sonnet\nA container is left behind\n" +
			"sonnet  3 findings         1m5s, 120 tokens in, 40 out\n" +
			"judge   2 kept, 1 dropped  5s\n"
		check(t, s.text(), atEnd+"\\ Working, 4s\n")

		_, _ = fmt.Fprintln(d, "Posting the review")
		follow(4 * time.Second)
		d.Close()
		check(t, s.text(), atEnd+"Posting the review\n")
	})
}

// TestInterrupted checks what is left on the screen after Ctrl-C, which the terminal itself shows as ^C.
func TestInterrupted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		s := newScreen(t, 80)
		d := start(ctx, s, s.size)

		d.Update(review.Activity{Name: "sonnet", Parts: 2, Done: 1, Begun: time.Now()})
		d.Update(review.Activity{Name: "opus", Role: agent.RoleJudge, Parts: 1})
		follow(3 * time.Second)

		_, _ = io.WriteString(s, "^C")

		cancel()
		follow(4 * time.Second)
		check(t, s.text(), "Stopping\nsonnet  running, 1 of 2 parts done  7s\njudge   waiting\n")

		d.Close()
		check(t, s.text(), "Stopping\nsonnet  stopped, 1 of 2 parts done  7s\n"+
			"judge   not started\n")
	})
}

// TestSmallWindow has more reviewers than lines and texts that are too wide, and changes the size of the window.
func TestSmallWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScreen(t, 60)
		d := start(t.Context(), s, s.size)
		begun := time.Now()

		_, _ = fmt.Fprintln(d, "Reviewing")

		d.Update(review.Activity{Name: "ended", Parts: 1, Begun: begun, Outcome: "no findings", Ended: begun})
		d.Update(review.Activity{Name: "waits", Parts: 1})
		d.Update(review.Activity{Name: "\u4e16\u754c", Parts: 9, Begun: begun, Usage: agent.Usage{InputTokens: 7}})
		d.Update(review.Activity{Name: "skipped", Outcome: "skipped: " + strings.Repeat("reason ", 20)})
		follow(time.Second)

		wide := "ended    no findings                 0s\n" +
			"waits    waiting\n" +
			"\u4e16\u754c     running, 0 of 9 parts done  %ds, 7 tokens in\n" +
			"skipped  skipped: reason reason reason reason reason rea...\n"
		check(t, s.text(), "Reviewing\n"+fmt.Sprintf(wide, 1))

		s.resize(20, 24)
		follow(time.Second)
		check(t, s.text(), "Reviewing\nended    no find...\nwaits    waiting\n\u4e16\u754c     running...\n"+
			"skipped  skipped...\n")

		s.resize(60, 3)
		follow(time.Second)

		if !strings.HasSuffix(s.text(), "\n\u4e16\u754c  running, 0 of 9 parts done  3s, 7 tokens in\nand 3 more\n") {
			t.Errorf("got\n%s", s.text())
		}

		for _, size := range [][2]int{{1, 1}, {2, 2}, {200, 1}, {60, 24}} {
			s.resize(size[0], size[1])
			follow(time.Second)
		}

		d.Close()

		if !strings.Contains(s.text(), strings.TrimSpace(strings.Repeat("reason ", 20))) {
			t.Errorf("the reason is not whole at the end:\n%s", s.text())
		}
	})
}

// TestPause checks that nothing is drawn while a command can ask the user something.
func TestPause(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScreen(t, 80)
		d := start(t.Context(), s, s.size)
		defer d.Close()

		follow(5 * time.Second)
		check(t, s.text(), "/ Working, 5s\n")

		d.Pause()
		follow(5 * time.Second)
		check(t, s.text(), "\n")

		d.Resume()
		check(t, s.text(), "- Working, 10s\n")
	})
}

// TestDuring shows a step between questions: the time starts with it, and nothing is drawn before or after it, also not when
// the user stops at a question.
func TestDuring(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		s := newScreen(t, 80)
		d := start(ctx, s, s.size)
		defer d.Close()

		d.Pause()
		follow(time.Minute)
		check(t, s.text(), "\n")

		d.During(func() {
			_, _ = fmt.Fprintln(d, "Building")
			follow(3 * time.Second)
			check(t, s.text(), "Building\n\\ Working, 3s\n")
			follow(200 * time.Millisecond)
			check(t, s.text(), "Building\n| Working, 3s\n")
		})
		check(t, s.text(), "Building\n")

		cancel()
		follow(time.Second)
		check(t, s.text(), "Building\n")
	})
}

// TestPlain checks the output outside a terminal: messages, and during a long silence a line now and then.
func TestPlain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var out bytes.Buffer

		d := New(t.Context(), &out)

		_, _ = fmt.Fprintln(d, "Fetching")
		follow(maxSilence + time.Second)

		d.Update(review.Activity{Name: "ended", Outcome: "3 findings"})
		d.Update(review.Activity{Name: "sonnet", Parts: 1, Begun: time.Now(), AskedAgain: true})
		d.Update(review.Activity{Name: "opus", Role: agent.RoleJudge, Parts: 1})
		follow(maxSilence)

		_, _ = fmt.Fprintln(d, "Checking")
		follow(maxSilence - time.Second)
		d.Close()

		check(t, out.String(), "Fetching\nStill working\n"+
			"Still working: sonnet running, asked again, 2m59s; judge waiting\nChecking\n")
	})
}

// TestNoEscapes checks that no text can make the terminal do something, on a terminal and elsewhere.
func TestNoEscapes(t *testing.T) {
	const hostile = "a\x1b[2Jb\x1b]0;title\x07c\u202ed\r"

	synctest.Test(t, func(t *testing.T) {
		s := newScreen(t, 80)

		var plain bytes.Buffer

		for _, d := range []*Display{start(t.Context(), s, s.size), New(t.Context(), &plain)} {
			_, _ = fmt.Fprintln(d, hostile)
			d.Update(review.Activity{Name: hostile, Outcome: hostile + "\n" + hostile})
			d.Close()
		}

		const clean = "a[2Jb]0;titlecd"
		check(t, s.text(), clean+"\n"+clean+"  "+clean+" "+clean+"\n")
		check(t, plain.String(), clean+"\n")
	})
}

// blocked is a terminal that takes no output, as after Ctrl-S.
type blocked struct{ released chan struct{} }

func (b blocked) Write(data []byte) (int, error) {
	<-b.released
	return len(data), nil
}

// TestBlockedTerminal checks that agents can go on while the terminal takes no output.
func TestBlockedTerminal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		terminal := blocked{make(chan struct{})}
		d := start(t.Context(), terminal, func() (int, int) { return 80, 24 })
		follow(5 * time.Second)

		for range 100 {
			d.Update(review.Activity{Name: "sonnet"})
		}

		close(terminal.released)
		d.Close()
	})
}

// TestConcurrentUse is for the race detector.
func TestConcurrentUse(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newScreen(t, 80)
		d := start(t.Context(), s, s.size)

		var using sync.WaitGroup

		for i := range 10 {
			using.Go(func() {
				for range 50 {
					d.Update(review.Activity{Name: fmt.Sprint(i), Begun: time.Now()})
					_, _ = fmt.Fprintln(d, "message")
					time.Sleep(300 * time.Millisecond)
				}
			})
		}

		using.Wait()
		d.Close()

		if got := strings.Count(s.text(), "message\n"); got != 500 {
			t.Errorf("got %d messages", got)
		}

		if got := strings.Count(s.text(), "stopped"); got != 10 {
			t.Errorf("got %d lines of agents", got)
		}
	})
}

// TestTerminalSize checks what counts as a terminal with live lines.
func TestTerminalSize(t *testing.T) {
	t.Setenv("TERM", "xterm")

	file, err := os.Create(t.TempDir() + "/log")
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close() //nolint:errcheck // an empty file

	if terminalSize(file) != nil || terminalSize(&bytes.Buffer{}) != nil {
		t.Error("a file or a buffer counts as a terminal")
	}
}
