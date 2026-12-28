// Package agent describes the agents that review code: the task they get and what comes back.
package agent

import (
	"cmp"
	"context"
	"encoding/json/jsontext"
	"fmt"
	"time"
)

// Kind is the command line tool that an agent runs.
type Kind string

// The supported tools.
const (
	KindClaude Kind = "claude"
	KindCodex  Kind = "codex"
	KindPi     Kind = "pi"
)

// ReportsPrice says whether the tool reports what its runs cost, so that spending on an API key can be counted.
func (k Kind) ReportsPrice() bool { return k != KindCodex }

// SharesLogin says whether all runs of the tool on a subscription use one login, which only one of them can have at a
// time.
func (k Kind) SharesLogin() bool { return k == KindCodex }

// Auth is how an agent pays for its model.
type Auth string

// The ways to pay.
const (
	AuthSubscription Auth = "subscription"
	AuthAPIKey       Auth = "api-key"
)

// Role is what an agent does in a review.
type Role string

// The roles.
const (
	RoleReviewer Role = "reviewer"
	RoleJudge    Role = "judge"
)

// Where every agent sees the directories of its Task. Prompts use these paths.
const (
	CheckoutDir = "/checkout"
	InputsDir   = "/inputs"
)

// LimitsTimeout is how long a tool has to say how much of a subscription is used. An answer takes seconds.
const LimitsTimeout = 2 * time.Minute

// Agent runs one configured reviewer: a tool with its model, effort and credential.
type Agent interface {
	// Run carries out a task and stops when its time is up or ctx ends. After a failure the Result still holds the usage
	// and limits that the tool reported, because a failed run costs too.
	Run(ctx context.Context, task Task) (Result, error)
	// Limits asks how much of the subscription is used, which can cost a very small part of it. It returns nothing for
	// an API key. The tool has LimitsTimeout. Time that the agent waits for its turn does not count, as with Task.Timeout.
	Limits(ctx context.Context) ([]Limit, error)
}

// Task is one piece of work: reviewing a part of a change, or judging findings.
type Task struct {
	Checkout string         // host directory with the code after the change; also the agent's working directory
	Inputs   string         // host directory with everything the prompt refers to, such as patches
	Prompt   string         // the instructions
	Schema   jsontext.Value // the JSON schema that the output has to follow
	// Timeout limits the run itself. Time that an agent waits for its turn, because another run uses the same login, does
	// not count.
	Timeout time.Duration
	// OnProgress is called while the task runs, by one goroutine at a time, and has to return quickly. It can be nil.
	OnProgress func(Progress)
}

// Report tells who gave the task how it goes.
func (t Task) Report(progress Progress) {
	if t.OnProgress != nil {
		t.OnProgress(progress)
	}
}

// Progress is how far a run is.
type Progress struct {
	// Usage is what the run has used so far. It leaves out what the tool reports only at the end.
	Usage      Usage
	Steps      []string // what the agent has done since the last time, each on one line, for the log
	AskedAgain bool     // the first answer could not be used, so the task runs once more
}

// Result is what a run of an agent produced.
type Result struct {
	// Output is the structured answer. A tool that cannot enforce the schema leaves checking it to the caller, so it is
	// untrusted. After a failure it is empty, or an earlier answer of the same run that may be usable in part.
	Output jsontext.Value
	// Model is the exact name of the model that answered, as the tool reported it. It is empty when no model answered, and
	// always with Codex, which does not report it.
	Model  string
	Usage  Usage
	Limits []Limit // empty with an API key, or when the tool does not report them with a run
}

// Usage counts what a run consumed.
type Usage struct {
	InputTokens      int64 `json:"input_tokens"` // without the cached ones below
	CacheReadTokens  int64 `json:"cache_read_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	OutputTokens     int64 `json:"output_tokens"` // with reasoning
	// CostUSD is the price at API rates, also on a subscription. It is nil when the tool does not report one.
	CostUSD *float64 `json:"cost_usd"`
}

// Plus adds the usage of another run. The price is that of the runs that reported one.
func (u Usage) Plus(other Usage) Usage {
	sum := Usage{
		InputTokens:      u.InputTokens + other.InputTokens,
		CacheReadTokens:  u.CacheReadTokens + other.CacheReadTokens,
		CacheWriteTokens: u.CacheWriteTokens + other.CacheWriteTokens,
		OutputTokens:     u.OutputTokens + other.OutputTokens,
		CostUSD:          cmp.Or(u.CostUSD, other.CostUSD),
	}

	if u.CostUSD != nil && other.CostUSD != nil {
		sum.CostUSD = new(*u.CostUSD + *other.CostUSD)
	}

	return sum
}

// Limit is how much of a subscription's allowance is used.
type Limit struct {
	Window      time.Duration // 5 hours or 7 days, or 0 when it is not known which of them
	UsedPercent float64       // 0 to 100
	ResetsAt    time.Time
}

// Name returns what users know the limit as, such as "weekly limit".
func (l Limit) Name() string {
	switch l.Window {
	case 0:
		return "limit"
	case 5 * time.Hour:
		return "5-hour limit"
	case 7 * 24 * time.Hour:
		return "weekly limit"
	default:
		return l.Window.String() + " limit"
	}
}

// PlanLimitError says that a subscription has nothing left until one of its limits resets.
type PlanLimitError struct {
	ResetsAt time.Time // zero when the tool did not say
	Detail   string    // what the tool said, or empty
}

func (e *PlanLimitError) Error() string {
	message := "the plan's limit is reached"

	if !e.ResetsAt.IsZero() {
		message += " and resets on " + e.ResetsAt.Local().Format("2 January at 15:04")
	}

	if e.Detail != "" {
		message += ": " + e.Detail
	}

	return message
}

// UnavailableError says that a run failed for a reason that lies with the vendor or the login and not with the task: the
// vendor has an outage, gets too many requests, or rejects the login. A task that is hostile can cause such an error too,
// so whoever repeats a task after one has to limit how often.
type UnavailableError struct {
	Rejected bool // the vendor rejects the login or the API key, or there is no credit left, so waiting alone does not help
	Message  string
}

func (e *UnavailableError) Error() string { return e.Message }

// Unavailable returns an *UnavailableError for a vendor that does not answer now.
func Unavailable(format string, args ...any) error {
	return &UnavailableError{Message: fmt.Sprintf(format, args...)}
}

// Rejected returns an *UnavailableError for a login or an API key that the vendor does not accept, or without credit.
func Rejected(format string, args ...any) error {
	return &UnavailableError{Rejected: true, Message: fmt.Sprintf(format, args...)}
}

// OutOfTime explains that a tool reached the time limit of its Task.
func OutOfTime(tool string, err error) error {
	return fmt.Errorf("%s did not finish in time; raise review.reviewer_timeout, or use a faster model or a lower "+
		"effort: %w", tool, err)
}
