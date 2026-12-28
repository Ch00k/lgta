package pi

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"strings"

	"github.com/Ch00k/lgta/internal/agent"
)

// event is one line of pi's JSON output, with the fields of all types that matter here.
type event struct {
	Type    string  `json:"type"`
	Message message `json:"message"` // on types message_start and message_end
	Usage   usage   `json:"usage"`   // on type message_update: of the unfinished message
	Result  struct {
		Usage usage `json:"usage"`
	} `json:"result"` // on type compaction_end: the summary that replaced a long conversation
}

type message struct {
	Role         string    `json:"role"`
	Provider     string    `json:"provider"`
	Model        string    `json:"model"`
	AnsweredBy   string    `json:"responseModel"` // only when the provider names another model than pi asked for
	Effort       string    `json:"thinkingLevel"` // only in message_end
	Content      []content `json:"content"`
	Usage        usage     `json:"usage"`
	StopReason   string    `json:"stopReason"` // stop, toolUse, length, error or aborted
	ErrorMessage string    `json:"errorMessage"`
}

type content struct {
	Type     string         `json:"type"`
	Text     string         `json:"text"`      // on type text
	Thinking string         `json:"thinking"`  // on type thinking
	Tool     string         `json:"name"`      // on type toolCall
	Input    jsontext.Value `json:"arguments"` // likewise
}

type usage struct {
	Input      int64 `json:"input"`
	Output     int64 `json:"output"` // with reasoning
	CacheRead  int64 `json:"cacheRead"`
	CacheWrite int64 `json:"cacheWrite"`
	Cost       struct {
		Total float64 `json:"total"`
	} `json:"cost"`
}

// text returns the answer without the model's thoughts.
func (m message) text() string {
	var text strings.Builder

	for _, part := range m.Content {
		if part.Type == "text" {
			text.WriteString(part.Text)
		}
	}

	return text.String()
}

// stream collects what matters from the output of one run.
type stream struct {
	model  string // the provider and model that have to answer
	effort string // the effort they have to use, or empty for any

	finished  bool        // pi has nothing left to do, such as another attempt after an error
	last      message     // the last complete message of the model
	usedModel string      // the provider and model of the last one without an error, by the name that the provider gives it
	usage     agent.Usage // of all complete messages
	partial   usage       // of the message that is being written; most providers report it only at the end
	steps     []string    // see agent.Progress
}

// readLine reads one line of output. A line that is not an event is skipped: if it replaced something important, the
// last message or the end is missing.
func (s *stream) readLine(line []byte) error {
	var received event
	if err := json.Unmarshal(line, &received, jsontext.AllowInvalidUTF8(true)); err != nil {
		return nil //nolint:nilerr // see above
	}

	fromModel := received.Message.Role == "assistant"

	switch {
	case received.Type == "message_start" && fromModel:
		return s.checkModel(received.Message)
	case received.Type == "message_update":
		s.partial = received.Usage
	case received.Type == "message_end" && fromModel:
		s.partial = usage{}
		s.last = received.Message
		s.usage = sum(s.usage, received.Message.Usage)
		s.describe(received.Message)

		// Without an answer, pi names the model that it asked for.
		if received.Message.ErrorMessage == "" {
			s.usedModel = received.Message.Provider + "/" +
				cmp.Or(received.Message.AnsweredBy, received.Message.Model)
		}

		return s.checkModel(received.Message)
	case received.Type == "compaction_end":
		s.usage = sum(s.usage, received.Result.Usage)
	case received.Type == "agent_settled":
		s.finished = true
	}

	return nil
}

// describe adds the steps in a message. The review itself tells what the answer has.
func (s *stream) describe(message message) {
	for _, part := range message.Content {
		switch {
		case part.Type == "toolCall":
			s.steps = append(s.steps, agent.StepTool(part.Tool, part.Input))
		case part.Type == "thinking" && part.Thinking != "":
			s.steps = append(s.steps, agent.StepSays("thinks", part.Thinking))
		case part.Type == "text" && message.StopReason == "toolUse":
			s.steps = append(s.steps, agent.StepSays("says", part.Text))
		}
	}

	if message.ErrorMessage != "" {
		s.steps = append(s.steps, agent.StepSays("error", message.ErrorMessage))
	}
}

func (s *stream) takeSteps() []string {
	steps := s.steps
	s.steps = nil

	return steps
}

// checkModel stops a run with another model or effort than the configured one. pi takes a name that it does not know for
// a part of one that it knows, and an effort that the model does not have for the nearest one.
func (s *stream) checkModel(answer message) error {
	model := answer.Provider + "/" + answer.Model

	switch {
	case model != s.model:
		return fmt.Errorf("stopped, because pi took model %q for %q; change the reviewer's model to the exact name",
			s.model, model)
	case s.effort != "" && answer.Effort != "" && answer.Effort != s.effort:
		return fmt.Errorf("stopped, because model %q has no effort %q and pi used %q; change the reviewer's effort",
			s.model, s.effort, answer.Effort)
	default:
		return nil
	}
}

// totalUsage includes what is known about a message that was interrupted.
func (s *stream) totalUsage() agent.Usage {
	if s.partial == (usage{}) {
		return s.usage
	}

	return sum(s.usage, s.partial)
}

// agentResult returns what the run gave, with this answer.
func (s *stream) agentResult(output jsontext.Value) agent.Result {
	return agent.Result{Output: output, Model: s.usedModel, Usage: s.totalUsage()}
}

func sum(total agent.Usage, more usage) agent.Usage {
	cost := more.Cost.Total
	if total.CostUSD != nil {
		cost += *total.CostUSD
	}

	return agent.Usage{
		InputTokens:      total.InputTokens + more.Input,
		CacheReadTokens:  total.CacheReadTokens + more.CacheRead,
		CacheWriteTokens: total.CacheWriteTokens + more.CacheWrite,
		OutputTokens:     total.OutputTokens + more.Output,
		CostUSD:          &cost,
	}
}
