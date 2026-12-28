package claude

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"math"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
)

// errPaidCredits stops a run that is no longer covered by the plan.
var errPaidCredits = errors.New("claude uses paid credits")

// windows are the limits of a plan that apply to every model.
var windows = map[string]time.Duration{
	"five_hour": 5 * time.Hour,
	"seven_day": 7 * 24 * time.Hour,
}

// message is one line of Claude Code's stream-json output, with the fields of all types that matter here.
type message struct {
	Type string `json:"type"`

	Error   string         `json:"error"`   // on type assistant: the kind of failure
	Message jsontext.Value `json:"message"` // on type assistant: one block of the model's message

	RateLimit rateLimit `json:"rate_limit_info"` // on type rate_limit_event
}

type rateLimit struct {
	Status        string                 `json:"status"`        // allowed, allowed_warning or rejected
	Limit         string                 `json:"rateLimitType"` // the window that decided about this request
	ResetsAt      int64                  `json:"resetsAt"`      // of that window
	IsUsingCredit bool                   `json:"isUsingOverage"`
	Windows       map[string]limitWindow `json:"unifiedWindows"`
}

type limitWindow struct {
	Utilization float64 `json:"utilization"` // 1 means used up
	ResetsAt    int64   `json:"resetsAt"`    // Unix time in seconds
	Status      string  `json:"status"`
}

func (w limitWindow) usedUp() bool {
	return w.Status == "rejected" || w.Utilization >= 1
}

// modelMessage is a message of the model. Claude Code prints it once for each of its blocks, with the same ID and usage.
type modelMessage struct {
	ID    string `json:"id"`
	Model string `json:"model"` // the exact name, or notFromModel
	Usage struct {
		Input      int64 `json:"input_tokens"`
		CacheRead  int64 `json:"cache_read_input_tokens"`
		CacheWrite int64 `json:"cache_creation_input_tokens"`
	} `json:"usage"` // the output tokens there are those of the moment when the message began
}

// notFromModel is the model in a message that Claude Code wrote itself, such as one about a rejected login.
const notFromModel = "<synthetic>"

// block is a part of a message of the model.
type block struct {
	Type     string         `json:"type"`
	Text     string         `json:"text"`     // on type text
	Thinking string         `json:"thinking"` // on type thinking
	Tool     string         `json:"name"`     // on type tool_use
	Input    jsontext.Value `json:"input"`    // likewise
}

// answerTool is the tool with which the model gives its answer in the requested format.
const answerTool = "StructuredOutput"

// resultMessage is the last line, which sums up the run.
type resultMessage struct {
	Subtype          string                `json:"subtype"`
	IsError          bool                  `json:"is_error"`
	APIStatus        int                   `json:"api_error_status"` // the HTTP status, or 0
	EndedBy          string                `json:"terminal_reason"`
	Text             string                `json:"result"`
	Errors           []string              `json:"errors"`
	StructuredOutput jsontext.Value        `json:"structured_output"`
	CostUSD          float64               `json:"total_cost_usd"`
	Models           map[string]modelUsage `json:"modelUsage"`
}

type modelUsage struct {
	Input      int64 `json:"inputTokens"`
	CacheRead  int64 `json:"cacheReadInputTokens"`
	CacheWrite int64 `json:"cacheCreationInputTokens"`
	Output     int64 `json:"outputTokens"`
}

// stream collects what matters from the output of one run.
type stream struct {
	refuseCredits bool // stop when the plan no longer covers the run

	finished  bool // result is set
	result    resultMessage
	errorKind string // of the last failed request, such as "authentication_failed"
	rateLimit rateLimit
	lastID    string      // of the model's last message
	model     string      // that wrote it; the result also lists models that only helped
	soFar     agent.Usage // of all its messages, without what it wrote
	steps     []string    // see agent.Progress
}

// readLine reads one line of output. A line that is not a message is skipped: if it replaced something important, the
// result is missing at the end.
func (s *stream) readLine(line []byte) error {
	var msg message
	if err := json.Unmarshal(line, &msg, jsontext.AllowInvalidUTF8(true)); err != nil {
		return nil //nolint:nilerr // see above
	}

	switch msg.Type {
	case "assistant":
		s.errorKind = msg.Error
		s.count(msg.Message)
		s.describe(msg.Message)
	case "rate_limit_event":
		s.rateLimit = msg.RateLimit

		if s.refuseCredits && msg.RateLimit.IsUsingCredit {
			return errPaidCredits
		}
	case "result":
		var result resultMessage
		if err := json.Unmarshal(line, &result, jsontext.AllowInvalidUTF8(true)); err != nil {
			return nil //nolint:nilerr // see above
		}

		s.result = result
		s.finished = true
	}

	return nil
}

// count adds the usage of a message, unless it was counted with an earlier block.
func (s *stream) count(content jsontext.Value) {
	var message modelMessage
	if err := json.Unmarshal(content, &message, jsontext.AllowInvalidUTF8(true)); err != nil || message.ID == s.lastID {
		return
	}

	s.lastID = message.ID

	if message.Model != notFromModel {
		s.model = message.Model
	}

	s.soFar = s.soFar.Plus(agent.Usage{
		InputTokens:      message.Usage.Input,
		CacheReadTokens:  message.Usage.CacheRead,
		CacheWriteTokens: message.Usage.CacheWrite,
	})
}

// describe adds the steps in a message. The review itself tells what the answer has.
func (s *stream) describe(content jsontext.Value) {
	var message struct {
		Content []block `json:"content"`
	}
	if err := json.Unmarshal(content, &message, jsontext.AllowInvalidUTF8(true)); err != nil {
		return
	}

	for _, block := range message.Content {
		switch {
		case block.Type == "tool_use" && block.Tool != answerTool:
			s.steps = append(s.steps, agent.StepTool(block.Tool, block.Input))
		case block.Type == "text":
			s.steps = append(s.steps, agent.StepSays("says", block.Text))
		case block.Type == "thinking" && block.Thinking != "":
			s.steps = append(s.steps, agent.StepSays("thinks", block.Thinking))
		}
	}
}

func (s *stream) takeSteps() []string {
	steps := s.steps
	s.steps = nil

	return steps
}

// totalUsage returns what the run used. Until the result is there, that is only what the model read.
func (s *stream) totalUsage() agent.Usage {
	if !s.finished {
		return s.soFar
	}

	total := agent.Usage{CostUSD: new(s.result.CostUSD)}

	for _, usage := range s.result.Models {
		total.InputTokens += usage.Input
		total.CacheReadTokens += usage.CacheRead
		total.CacheWriteTokens += usage.CacheWrite
		total.OutputTokens += usage.Output
	}

	return total
}

func (s *stream) agentResult() agent.Result {
	result := agent.Result{Output: s.result.StructuredOutput, Model: s.model, Usage: s.totalUsage()}

	for _, name := range []string{"five_hour", "seven_day"} {
		window, ok := s.rateLimit.Windows[name]
		if !ok {
			continue
		}

		result.Limits = append(result.Limits, agent.Limit{
			Window:      windows[name],
			UsedPercent: min(math.Round(window.Utilization*100), 100),
			ResetsAt:    time.Unix(window.ResetsAt, 0),
		})
	}

	return result
}

// planResetsAt returns when the plan can be used again, if a limit is reached. The time is zero when Claude Code did not
// say. A window for a single model counts only when it decided about the request, because it can be another model's.
func (s *stream) planResetsAt() (resetsAt time.Time, reached bool) {
	latest := int64(0)

	if s.rateLimit.Status == "rejected" {
		reached = true
		latest = s.rateLimit.ResetsAt
	}

	for name, window := range s.rateLimit.Windows {
		_, everyModel := windows[name]
		if window.usedUp() && (everyModel || name == s.rateLimit.Limit) {
			reached = true
			latest = max(latest, window.ResetsAt)
		}
	}

	if latest == 0 {
		return time.Time{}, reached
	}

	return time.Unix(latest, 0), reached
}
