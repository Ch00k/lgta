package codex

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"strings"

	"github.com/Ch00k/lgta/internal/agent"
)

// errOtherModel stops a run that OpenAI continues with a model that the user did not choose.
var errOtherModel = errors.New("codex uses another model")

// event is one line of the output of "codex exec --json", with the fields of all types that matter here.
type event struct {
	Type    string  `json:"type"`
	Message string  `json:"message"` // on type error, which can be followed by another attempt
	Item    item    `json:"item"`    // on types item.started and item.completed
	Usage   usage   `json:"usage"`   // on type turn.completed
	Error   failure `json:"error"`   // on type turn.failed
}

type item struct {
	Type    string `json:"type"`
	Text    string `json:"text"`    // on types agent_message and reasoning
	Command string `json:"command"` // on type command_execution
	Message string `json:"message"` // on type error, which is only a warning
}

type usage struct {
	Input      int64 `json:"input_tokens"` // with the cached ones
	CacheRead  int64 `json:"cached_input_tokens"`
	CacheWrite int64 `json:"cache_write_input_tokens"`
	Output     int64 `json:"output_tokens"` // with reasoning
}

type failure struct {
	Message string `json:"message"`
}

// stream collects what matters from the output of one run.
type stream struct {
	finished  bool   // the model has answered
	answer    string // its last message
	usage     usage
	failure   string   // why there is no answer
	otherwise string   // Codex's text about continuing with another model
	steps     []string // see agent.Progress
}

// readLine reads one line of output. A line that is not an event is skipped: if it replaced something important, the
// answer is missing at the end.
func (s *stream) readLine(line []byte) error {
	var e event
	if err := json.Unmarshal(line, &e, jsontext.AllowInvalidUTF8(true)); err != nil {
		return nil //nolint:nilerr // see above
	}

	s.describe(e)

	switch e.Type {
	case "item.completed":
		switch {
		case e.Item.Type == "agent_message":
			s.answer = e.Item.Text
		case e.Item.Type == "error" && strings.HasPrefix(e.Item.Message, "model rerouted:"):
			s.otherwise = e.Item.Message
			return errOtherModel
		}
	case "turn.completed":
		s.finished = true
		s.usage = e.Usage
	case "turn.failed":
		s.failure = e.Error.Message
	case "error":
		s.failure = e.Message
	}

	return nil
}

// describe adds the step in an event. The review itself tells what the answer has.
func (s *stream) describe(e event) {
	switch {
	case e.Type == "item.started" && e.Item.Type == "command_execution":
		s.steps = append(s.steps, agent.StepCommand(e.Item.Command))
	case e.Type == "item.completed" && e.Item.Type == "reasoning":
		s.steps = append(s.steps, agent.StepSays("thinks", e.Item.Text))
	case e.Type == "item.completed" && e.Item.Type == "agent_message" && !jsontext.Value(e.Item.Text).IsValid():
		s.steps = append(s.steps, agent.StepSays("says", e.Item.Text))
	case e.Type == "item.completed" && e.Item.Type == "error":
		s.steps = append(s.steps, agent.StepSays("warning", e.Item.Message))
	case e.Type == "error":
		s.steps = append(s.steps, agent.StepSays("error", e.Message))
	}
}

func (s *stream) takeSteps() []string {
	steps := s.steps
	s.steps = nil

	return steps
}

func (s *stream) agentResult() agent.Result {
	result := agent.Result{Usage: agent.Usage{
		InputTokens:      max(s.usage.Input-s.usage.CacheRead-s.usage.CacheWrite, 0),
		CacheReadTokens:  s.usage.CacheRead,
		CacheWriteTokens: s.usage.CacheWrite,
		OutputTokens:     s.usage.Output,
	}}

	if output := jsontext.Value(s.answer); s.finished && output.IsValid() {
		result.Output = output
	}

	return result
}
