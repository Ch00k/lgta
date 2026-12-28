// Package display shows the user how a review goes: on a terminal with lines that change in place, and elsewhere with
// plain ones.
package display

import (
	"context"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"golang.org/x/term"

	"github.com/Ch00k/lgta/internal/review"
)

const (
	redrawEvery = 200 * time.Millisecond
	// maxSilence is how long nothing is printed outside a terminal, where a review would otherwise look stuck.
	maxSilence = 3 * time.Minute
	// quickStep is how long a step may take before the user sees that it still runs.
	quickStep = 2 * time.Second

	// spinner has what turns in front of the live line of a step, one character for each time that it is drawn.
	spinner = `|/-\`
)

// Display prints messages, and what the agents of a review do. Several goroutines can use it.
//
// The live lines are always the last ones on the screen, and the cursor is below them. It stays visible, so a killed
// process leaves nothing behind that the user has to repair.
type Display struct {
	ctx  context.Context
	out  io.Writer
	size func() (width, height int) // nil when the output is no terminal

	// A terminal can stop taking output for any time, which must not hold up the agents. So Update needs only this one.
	agentsMutex sync.Mutex
	agents      []review.Activity

	outputMutex sync.Mutex
	drawn       []string  // the live lines on the screen
	isPaused    bool      // no live lines
	lastMessage time.Time // when the last one was printed
	stepBegun   time.Time // at the last message or when the agents ended, for the live line of a step without agents

	closing chan struct{}
	closed  chan struct{}
}

// New returns a display that writes to out until Close. When ctx ends, it says that everything is being stopped, except
// during a Pause.
func New(ctx context.Context, out io.Writer) *Display {
	return start(ctx, out, terminalSize(out))
}

// terminalSize returns a function for the size of the terminal, or nil when out is none that can move its cursor.
func terminalSize(out io.Writer) func() (width, height int) {
	file, ok := out.(*os.File)
	if name := os.Getenv("TERM"); !ok || name == "" || name == "dumb" || !term.IsTerminal(int(file.Fd())) {
		return nil
	}

	return func() (int, int) {
		width, height, err := term.GetSize(int(file.Fd()))
		if err != nil || width <= 0 || height <= 0 {
			return 80, 24
		}

		return width, height
	}
}

func start(ctx context.Context, out io.Writer, size func() (width, height int)) *Display {
	d := &Display{
		ctx: ctx, out: out, size: size, lastMessage: time.Now(), stepBegun: time.Now(),
		closing: make(chan struct{}), closed: make(chan struct{}),
	}

	go d.keepUp()

	return d
}

// IsLive reports whether the user sees what Update gets.
func (d *Display) IsLive() bool { return d.size != nil }

// Write prints a message of one or more whole lines, above the live ones. What a terminal could obey is removed.
func (d *Display) Write(message []byte) (int, error) {
	d.outputMutex.Lock()
	defer d.outputMutex.Unlock()

	d.lastMessage = time.Now()
	d.stepBegun = d.lastMessage

	return len(message), d.print(strings.TrimSuffix(review.Printable(string(message)), "\n") + "\n")
}

// Update takes the news about an agent. They are on the screen within a second.
func (d *Display) Update(news review.Activity) {
	d.agentsMutex.Lock()
	defer d.agentsMutex.Unlock()

	for i, known := range d.agents {
		if known.Name == news.Name && known.Role == news.Role {
			d.agents[i] = news
			return
		}
	}

	d.agents = append(d.agents, news)
}

// Pause removes the live lines until Resume, for a command that can ask the user something on the same terminal.
func (d *Display) Pause() { d.setPaused(true) }

// Resume ends a Pause.
func (d *Display) Resume() { d.setPaused(false) }

// Begin ends a Pause for a new step.
func (d *Display) Begin() {
	d.outputMutex.Lock()
	d.stepBegun = time.Now()
	d.outputMutex.Unlock()

	d.Resume()
}

// During shows that a step still runs, on a display that is paused before it and after it.
func (d *Display) During(step func()) {
	d.Begin()
	defer d.Pause()

	step()
}

func (d *Display) setPaused(isPaused bool) {
	d.outputMutex.Lock()
	defer d.outputMutex.Unlock()

	d.isPaused = isPaused
	_ = d.print("")
}

// Close leaves how far each agent got on the screen. After it, nothing changes there any more.
func (d *Display) Close() {
	close(d.closing)
	<-d.closed

	d.outputMutex.Lock()
	defer d.outputMutex.Unlock()

	d.agentsMutex.Lock()
	for i := range d.agents {
		d.agents[i] = d.agents[i].Stopped()
	}
	d.agentsMutex.Unlock()

	d.isPaused = true
	_ = d.print("")
}

// keepUp prints what changes with time until Close.
func (d *Display) keepUp() {
	defer close(d.closed)

	ticker := time.NewTicker(redrawEvery)
	defer ticker.Stop()

	interrupted := d.ctx.Done()

	for {
		select {
		case <-d.closing:
			return
		case <-interrupted:
			interrupted = nil
			d.sayStopping()
		case <-ticker.C:
			d.tick()
		}
	}
}

func (d *Display) sayStopping() {
	d.outputMutex.Lock()
	defer d.outputMutex.Unlock()

	if !d.isPaused {
		_ = d.print("Stopping\n")
	}
}

func (d *Display) tick() {
	d.outputMutex.Lock()
	defer d.outputMutex.Unlock()

	if d.IsLive() {
		// Drawing the same again would only get in the way of a user who selects text.
		if d.isPaused || !slices.Equal(d.drawn, d.liveLines(d.size())) {
			_ = d.print("")
		}

		return
	}

	if time.Since(d.lastMessage) >= maxSilence {
		d.lastMessage = time.Now()
		_ = d.print("Still working" + d.summary() + "\n")
	}
}

// summary describes in one line the agents that have not ended.
func (d *Display) summary() string {
	d.agentsMutex.Lock()
	defer d.agentsMutex.Unlock()

	var unfinished []string

	for _, agent := range d.agents {
		if agent.Outcome != "" {
			continue
		}

		text := agent.Label() + " " + agent.State()
		if spent := agent.Spent(); spent != "" {
			text += ", " + spent
		}

		unfinished = append(unfinished, text)
	}

	if len(unfinished) == 0 {
		return ""
	}

	return review.Printable(": " + strings.Join(unfinished, "; "))
}

// print writes a message, and on a terminal draws the live lines below it anew. The caller holds outputMutex.
func (d *Display) print(message string) error {
	if !d.IsLive() {
		_, err := io.WriteString(d.out, message)
		return err
	}

	width, height := d.size()
	ended := d.takeEnded()
	text := d.erase(width) + strings.Join(ended, "") + message
	d.drawn = nil

	if len(ended) > 0 {
		d.stepBegun = time.Now()
	}

	if !d.isPaused {
		for _, line := range d.liveLines(width, height) {
			d.drawn = append(d.drawn, line)
			text += line + "\n"
		}
	}

	_, err := io.WriteString(d.out, text)

	return err
}

// erase returns what removes the live lines. A window that became narrower has wrapped them. Each row is cleared by itself,
// because tmux keeps a copy of the window in its history when all of it is cleared at once.
func (d *Display) erase(width int) string {
	rows := 0
	for _, drawn := range d.drawn {
		rows += max((textWidth(drawn)+width-1)/width, 1)
	}

	if rows == 0 {
		return ""
	}

	return "\r\x1b[K" + strings.Repeat("\x1b[A\x1b[K", rows)
}

// takeEnded returns the lines of the agents once all of them have ended, and forgets the agents. These lines stay on the
// screen, so they are whole.
func (d *Display) takeEnded() []string {
	d.agentsMutex.Lock()
	defer d.agentsMutex.Unlock()

	for _, agent := range d.agents {
		if agent.Outcome == "" {
			return nil
		}
	}

	lines := table(d.agents)
	for i := range lines {
		lines[i] += "\n"
	}

	d.agents = nil

	return lines
}

// liveLines returns the lines that change, in a size that fits the window.
func (d *Display) liveLines(width, height int) []string {
	d.agentsMutex.Lock()
	defer d.agentsMutex.Unlock()

	var lines []string

	if len(d.agents) > 0 {
		// The cursor needs a line too.
		shown, hidden := choose(d.agents, height-1)

		lines = table(shown)
		if hidden > 0 {
			lines = append(lines, fmt.Sprintf("and %d more", hidden))
		}
	} else if took := time.Since(d.stepBegun); took >= quickStep {
		turn := spinner[int(took/redrawEvery)%len(spinner)]
		lines = []string{string(turn) + " Working, " + took.Round(time.Second).String()}
	}

	for i, line := range lines {
		// Some terminals begin a new line after a character in the last column.
		lines[i] = fit(line, width-1)
	}

	return lines[:min(len(lines), max(height-1, 0))]
}

// choose returns the agents to show in as many lines as there are, and how many it left out. Those that run matter most,
// and those that have ended least.
func choose(agents []review.Activity, lines int) (shown []review.Activity, hidden int) {
	if len(agents) <= lines {
		return agents, 0
	}

	importance := func(agent review.Activity) int {
		switch {
		case agent.Outcome != "":
			return 0
		case agent.Begun.IsZero():
			return 1
		default:
			return 2
		}
	}

	room := max(lines-1, 0)
	chosen := map[int]bool{}

	for wanted := 2; wanted >= 0; wanted-- {
		for i, agent := range agents {
			if len(chosen) < room && importance(agent) == wanted {
				chosen[i] = true
			}
		}
	}

	for i, agent := range agents {
		if chosen[i] {
			shown = append(shown, agent)
		}
	}

	return shown, len(agents) - len(shown)
}
