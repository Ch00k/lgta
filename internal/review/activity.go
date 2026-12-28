package review

import (
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
)

// Activity is what a reviewer or the judge is doing, with all parts of the change together.
type Activity struct {
	Name       string
	Role       agent.Role
	Parts      int       // of the change that it has to do
	Done       int       // parts that ended, also those that failed
	AskedAgain bool      // because an answer could not be used, in a run that has not ended
	Outcome    string    // how it ended; empty until then
	Begun      time.Time // zero before the first run
	Ended      time.Time // zero until then
	// Usage is what is known so far. It is that of the runs that ended, and of the others what their tools have reported.
	Usage agent.Usage
}

// Label names the agent. The judge is a reviewer from the profile, whose name says what it does otherwise.
func (a Activity) Label() string {
	if a.Role == agent.RoleJudge {
		return string(agent.RoleJudge)
	}

	return a.Name
}

// State says what the agent does, or how it ended.
func (a Activity) State() string {
	switch {
	case a.Outcome != "":
		return a.Outcome
	case a.Begun.IsZero():
		return "waiting"
	case a.AskedAgain:
		return "running" + a.partsDone() + ", asked again"
	default:
		return "running" + a.partsDone()
	}
}

func (a Activity) partsDone() string {
	if a.Parts < 2 {
		return ""
	}

	return fmt.Sprintf(", %d of %d parts done", a.Done, a.Parts)
}

// Spent says how long the agent has worked and what it used, or nothing before it begins.
func (a Activity) Spent() string {
	if a.Begun.IsZero() {
		return ""
	}

	until := a.Ended
	if until.IsZero() {
		until = time.Now()
	}

	return describeUsage(until.Sub(a.Begun), a.Usage)
}

// Stopped returns the activity of an agent whose review ended before it did.
func (a Activity) Stopped() Activity {
	if a.Outcome != "" {
		return a
	}

	a.Outcome, a.Ended = "stopped"+a.partsDone(), time.Now()
	if a.Begun.IsZero() {
		a.Outcome = "not started"
	}

	return a
}

// tracker keeps the activity of one agent and passes on every change of it. A nil tracker does nothing.
type tracker struct {
	show func(Activity)

	mutex sync.Mutex
	now   Activity
	runs  []trackedRun // by part
}

type trackedRun struct {
	usage      agent.Usage
	askedAgain bool
}

// track begins to follow an agent, or returns nil when nobody wants to know.
func (p *Pipeline) track(name string, role agent.Role, parts int) *tracker {
	if p.OnActivity == nil {
		return nil
	}

	t := &tracker{
		show: p.OnActivity, now: Activity{Name: name, Role: role, Parts: parts}, runs: make([]trackedRun, parts),
	}
	t.change(func(*Activity) {})

	return t
}

func (t *tracker) change(apply func(*Activity)) {
	if t == nil {
		return
	}

	t.mutex.Lock()
	defer t.mutex.Unlock()

	apply(&t.now)
	t.show(t.now)
}

// begin says that a run has its slot.
func (t *tracker) begin() {
	t.change(func(now *Activity) {
		if now.Begun.IsZero() {
			now.Begun = time.Now()
		}
	})
}

// use sets what the run on a part, counted from 0, has used so far.
func (t *tracker) use(part int, usage agent.Usage) {
	t.change(func(now *Activity) {
		t.runs[part].usage = usage
		now.Usage = agent.Usage{}

		for _, run := range t.runs {
			now.Usage = now.Usage.Plus(run.usage)
		}
	})
}

// askAgain says that the run on a part begins once more.
func (t *tracker) askAgain(part int) {
	t.change(func(now *Activity) {
		t.runs[part].askedAgain = true
		now.AskedAgain = true
	})
}

func (t *tracker) finishPart(part int) {
	t.change(func(now *Activity) {
		t.runs[part].askedAgain = false
		now.AskedAgain = slices.ContainsFunc(t.runs, func(run trackedRun) bool { return run.askedAgain })
		now.Done++
	})
}

// end says how the agent ended, also when it never ran.
func (t *tracker) end(outcome string) {
	t.change(func(now *Activity) { now.Outcome, now.Ended = outcome, time.Now() })
}
