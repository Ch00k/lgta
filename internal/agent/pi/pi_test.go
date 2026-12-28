package pi

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"math"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/container"
)

const (
	testCredential = "made-up-credential"
	testModel      = "deepseek/deepseek-flash"

	noFindings = `{"findings": []}`
	incomplete = `{"findings": [{"file": "a.go"}]}` // a finding without most of its properties
)

// replay stands in for containers: each run passes on the next output and then returns err.
type replay struct {
	outputs [][]byte
	err     error
	tasks   []container.Task
}

func (r *replay) Run(_ context.Context, task container.Task) error {
	output := r.outputs[len(r.tasks)]
	r.tasks = append(r.tasks, task)

	var refused error

	for line := range bytes.Lines(output) {
		if err := task.Output(bytes.TrimSuffix(line, []byte("\n"))); err != nil && refused == nil {
			refused = err
		}
	}

	if refused != nil {
		return refused
	}

	return r.err
}

// recorded reads a real run of the pinned pi with DeepSeek, without identifiers and most of the lines that pi.go skips.
func recorded(t *testing.T, name string) []byte {
	t.Helper()

	content, err := os.ReadFile("testdata/" + name + ".jsonl") //nolint:gosec // the names are in this file
	if err != nil {
		t.Fatal(err)
	}

	return content
}

// finished is the output of a run that ends with this message, written after the documentation of pi. It costs 0.5 USD.
func finished(t *testing.T, stopReason, text, errorMessage string) []byte {
	t.Helper()

	line, err := json.Marshal(map[string]any{"type": "message_end", "message": map[string]any{
		"role": "assistant", "provider": "deepseek", "model": "deepseek-flash",
		"content":    []any{map[string]any{"type": "text", "text": text}},
		"usage":      map[string]any{"input": 10, "output": 20, "cost": map[string]any{"total": 0.5}},
		"stopReason": stopReason, "errorMessage": errorMessage,
	}})
	if err != nil {
		t.Fatal(err)
	}

	return append(line, []byte("\n"+`{"type":"agent_settled","aborted":false}`+"\n")...)
}

func newPi(t *testing.T, runner runner, effort string) *Pi {
	t.Helper()

	p, err := New(runner, Options{Model: testModel, Effort: effort, Credential: testCredential})
	if err != nil {
		t.Fatal(err)
	}

	return p
}

func testTask() agent.Task {
	return agent.Task{
		Checkout: "/host/checkout",
		Inputs:   "/host/inputs",
		Prompt:   "Review it.",
		Schema:   agent.FindingsSchema(),
	}
}

// checkUsage compares the usage, with room for rounding in the cost.
func checkUsage(t *testing.T, got, want agent.Usage) {
	t.Helper()

	if got.CostUSD == nil || math.Abs(*got.CostUSD-*want.CostUSD) > 1e-9 {
		t.Errorf("got cost %v, want %v", got.CostUSD, *want.CostUSD)
	}

	got.CostUSD, want.CostUSD = nil, nil
	if got != want {
		t.Errorf("got usage %+v, want %+v", got, want)
	}
}

// TestRun checks a successful review: what the container gets, and the findings and usage that come out.
func TestRun(t *testing.T) {
	runner := &replay{outputs: [][]byte{recorded(t, "review")}}

	result, err := newPi(t, runner, "low").Run(t.Context(), testTask())
	if err != nil {
		t.Fatal(err)
	}

	findings, err := agent.ParseFindings(result.Output)
	if err != nil {
		t.Fatal(err)
	}

	if len(findings) != 1 || findings[0].File != "shop.go" || findings[0].Severity != agent.SeverityCritical {
		t.Errorf("got findings %+v", findings)
	}

	checkUsage(t, result.Usage, agent.Usage{
		InputTokens: 2254, CacheReadTokens: 4608, OutputTokens: 524, CostUSD: new(0.001332648),
	})

	task := runner.tasks[0]
	command := strings.Join(task.Command, " ")

	for _, option := range []string{
		"pi --mode json ", " --no-session ", " --offline ", " --no-approve ", " --no-extensions ", " --no-mcp ",
		" --no-skills ", " --no-prompt-templates ", " --no-themes ", " --tools read,grep,find,ls ",
		" --model deepseek/deepseek-flash ", " --thinking low",
	} {
		if !strings.Contains(command, option) {
			t.Errorf("%q is missing in: %s", option, command)
		}
	}

	if !strings.HasPrefix(task.Stdin, "Review it.") || !strings.Contains(task.Stdin, string(agent.FindingsSchema())) ||
		strings.Contains(command, "Review it.") {
		t.Error("the prompt and the schema are not only on stdin")
	}

	if len(task.Secrets) != 1 || task.Secrets["DEEPSEEK_API_KEY"] != testCredential ||
		strings.Contains(command, testCredential) {
		t.Errorf("got secrets %v and command %s", task.Secrets, command)
	}

	if !slices.Equal(task.Hosts, []string{"api.deepseek.com"}) {
		t.Errorf("got hosts %q", task.Hosts)
	}

	if want := []container.Mount{
		{Source: "/host/checkout", Target: "/checkout"},
		{Source: "/host/inputs", Target: "/inputs"},
	}; task.Dir != "/checkout" || !slices.Equal(task.Mounts, want) {
		t.Errorf("got directory %s and mounts %+v", task.Dir, task.Mounts)
	}
}

// TestSecondAttempt checks that an answer in the wrong form gets one more run of the whole task, which is told what was
// wrong, and that the usage of both counts.
func TestSecondAttempt(t *testing.T) {
	const otherIncomplete = `{"findings": [{"file": "b.go"}]}`

	tests := []struct {
		name          string
		first, second string
		want          string // the output
		wantErr       string
	}{
		{"corrected", "No defects.", noFindings, noFindings, ""},
		{"incomplete findings twice", incomplete, otherIncomplete, otherIncomplete, ""},
		{"no object twice", "No defects.", "Still none.", "", "it said: Still none."},
		{"no object after an incomplete finding", incomplete, "Still none.", incomplete, "it said: Still none."},
		{"another object after an incomplete finding", incomplete, `{"result": "fine"}`, incomplete, "it said: "},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := &replay{outputs: [][]byte{
				finished(t, "stop", test.first, ""), finished(t, "stop", test.second, ""),
			}}

			result, err := newPi(t, runner, "").Run(t.Context(), testTask())
			if (err == nil) != (test.wantErr == "") || err != nil && !strings.Contains(err.Error(), test.wantErr) {
				t.Errorf("got %v, want %q", err, test.wantErr)
			}

			if string(result.Output) != test.want {
				t.Errorf("got output %s", result.Output)
			}

			checkUsage(t, result.Usage, agent.Usage{InputTokens: 20, OutputTokens: 40, CostUSD: new(1.0)})

			prompt := runner.tasks[1].Stdin
			if !strings.HasPrefix(prompt, runner.tasks[0].Stdin) || !strings.Contains(prompt, "Your earlier answer") {
				t.Errorf("got second prompt %s", prompt)
			}
		})
	}
}

// TestProgress checks that the usage only grows, also across a second attempt, which is announced, and ends with that of
// the result.
func TestProgress(t *testing.T) {
	var (
		last       agent.Usage
		askedAgain int
	)

	task := testTask()
	task.OnProgress = func(progress agent.Progress) {
		if progress.Usage.InputTokens < last.InputTokens || progress.Usage.OutputTokens < last.OutputTokens {
			t.Errorf("got %+v after %+v", progress.Usage, last)
		}

		last = progress.Usage

		if progress.AskedAgain {
			askedAgain++

			checkUsage(t, last, agent.Usage{InputTokens: 10, OutputTokens: 20, CostUSD: new(0.5)})
		}
	}

	runner := &replay{outputs: [][]byte{finished(t, "stop", "No defects.", ""), recorded(t, "review")}}

	result, err := newPi(t, runner, "").Run(t.Context(), task)
	if err != nil || askedAgain != 1 {
		t.Errorf("asked again %d times, and got %v", askedAgain, err)
	}

	checkUsage(t, last, result.Usage)
}

// TestSecondAttemptFails checks that the second run explains its own failure, and that the usage of the first one and its
// answer, if that is usable in part, still count.
func TestSecondAttemptFails(t *testing.T) {
	for first, want := range map[string]string{"No defects.": "", incomplete: incomplete} {
		runner := &replay{outputs: [][]byte{
			finished(t, "stop", first, ""), finished(t, "error", "", "429 slow down"),
		}}

		result, err := newPi(t, runner, "").Run(t.Context(), testTask())
		if err == nil || !strings.Contains(err.Error(), "too many requests") || string(result.Output) != want {
			t.Errorf("after %q: got %s, %v", first, result.Output, err)
		}

		checkUsage(t, result.Usage, agent.Usage{InputTokens: 20, OutputTokens: 40, CostUSD: new(1.0)})
	}
}

// TestOutOfTimeAfterAnswer checks that a complete answer counts when the time runs out while pi exits.
func TestOutOfTimeAfterAnswer(t *testing.T) {
	runner := &replay{outputs: [][]byte{finished(t, "stop", noFindings, "")}, err: context.DeadlineExceeded}

	result, err := newPi(t, runner, "").Run(t.Context(), testTask())
	if err != nil || string(result.Output) != noFindings {
		t.Errorf("got %s, %v", result.Output, err)
	}
}

// TestRunFailures checks the advice for each way a run can fail. The errors of the providers are from their
// documentation, or from the examples in the source of pi, where they are not recorded.
func TestRunFailures(t *testing.T) {
	failed := func(message string) []byte { return finished(t, "error", "", message) }

	tests := []struct {
		name   string
		output []byte
		err    error
		want   []string
	}{
		{
			"invalid key", recorded(t, "invalid-key"), nil,
			[]string{"deepseek did not accept the API key", "key_file, key_env or key_command", "Authentication Fails"},
		},
		{
			"invalid key at Google",
			failed(`{"error":{"code":400,"message":"API key not valid."}}`),
			nil,
			[]string{"did not accept"},
		},
		{
			"no credit",
			failed(`402: {"message":"Insufficient Balance"}`),
			nil,
			[]string{"no credit or quota left at deepseek"},
		},
		{
			"no credit at OpenAI", failed(`OpenAI API error (429): {"code":"insufficient_quota"}`), nil,
			[]string{"no credit or quota left"},
		},
		{
			"too many requests",
			failed("429: Rate limit reached"),
			nil,
			[]string{"too many requests", "in a few minutes"},
		},
		{
			"too large", failed("400: This model's maximum context length is 1000 tokens."), nil,
			[]string{`too large for model "deepseek/deepseek-flash"`},
		},
		{"too large without a reason", failed("OpenAI API error (413): no body"), nil, []string{"too large"}},
		{"unknown model at OpenRouter", failed("400: x is not a valid model ID"), nil, []string{"has no model"}},
		{"overloaded", failed("529 Overloaded"), nil, []string{"overloaded or has an outage"}},
		{
			"no connection",
			failed("Connection error.: getaddrinfo ENOTFOUND"),
			nil,
			[]string{"lost the connection to deepseek"},
		},
		{"another error", failed("strange\n\x1b[2J"), nil, []string{"pi failed: strange [2J"}},
		{"aborted", finished(t, "aborted", "", ""), nil, []string{"pi failed: aborted"}},
		{"cut off", finished(t, "length", noFindings, ""), nil, []string{"cut off", "limit for its output"}},
		{
			"no answer", []byte("not JSON\n"), &container.ExitError{Code: 1, Stderr: "boom\n"},
			[]string{"without an answer (exit code 1): boom"},
		},
		{"nothing at all", nil, nil, []string{"stopped without an answer; try again"}},
		{
			"ended before the last attempt",
			bytes.Replace(failed("503"), []byte("agent_settled"), []byte("agent_end"), 1), nil,
			[]string{"stopped without an answer"},
		},
		{"out of time", nil, context.DeadlineExceeded, []string{"did not finish in time", "reviewer_timeout"}},
		{"out of memory", nil, &container.ExitError{Code: 137, OutOfMemory: true}, []string{"ran out of memory"}},
		{"Docker fails", nil, errors.New("no Docker"), []string{"no Docker"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := &replay{outputs: [][]byte{test.output}, err: test.err}

			_, err := newPi(t, runner, "").Run(t.Context(), testTask())
			if err == nil {
				t.Fatal("no error")
			}

			for _, want := range test.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%q is missing in: %v", want, err)
				}
			}
		})
	}
}

// TestUnknownModel checks the error for a model that neither pi nor the provider knows.
func TestUnknownModel(t *testing.T) {
	p, err := New(&replay{outputs: [][]byte{recorded(t, "unknown-model")}},
		Options{Model: "deepseek/deepseek-nonsense", Credential: testCredential})
	if err != nil {
		t.Fatal(err)
	}

	_, err = p.Run(t.Context(), testTask())
	if err == nil || !strings.Contains(err.Error(), `deepseek has no model "deepseek/deepseek-nonsense"`) {
		t.Errorf("got %v", err)
	}
}

// TestOtherModelOrEffort checks that a run stops when pi uses something else than the configuration says.
func TestOtherModelOrEffort(t *testing.T) {
	for _, test := range []struct {
		options Options
		want    string
	}{
		{Options{Model: "deepseek/flash"}, `took model "deepseek/flash" for "deepseek/deepseek-flash"`},
		{Options{Model: testModel, Effort: "medium"}, `has no effort "medium" and pi used "low"`},
	} {
		test.options.Credential = testCredential

		p, err := New(&replay{outputs: [][]byte{recorded(t, "review")}}, test.options)
		if err != nil {
			t.Fatal(err)
		}

		if _, err := p.Run(t.Context(), testTask()); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("got %v, want %q", err, test.want)
		}
	}
}

// TestUsage checks that the usage includes failed attempts, summaries of long conversations and what is known about an
// interrupted message.
func TestUsage(t *testing.T) {
	output := slices.Concat(
		finished(t, "error", "", "503"),
		[]byte(
			`{"type":"compaction_end","result":{"summary":"x","usage":{"input":1,"output":2,"cost":{"total":0.25}}}}`+"\n"+
				`{"type":"message_update","usage":{"input":3,"output":4,"cacheRead":5,"cacheWrite":6,"cost":{"total":0.125}}}`+"\n",
		),
	)
	runner := &replay{outputs: [][]byte{output}, err: context.DeadlineExceeded}

	result, err := newPi(t, runner, "").Run(t.Context(), testTask())
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}

	checkUsage(t, result.Usage, agent.Usage{
		InputTokens: 14, CacheReadTokens: 5, CacheWriteTokens: 6, OutputTokens: 26, CostUSD: new(0.875),
	})

	result, _ = newPi(t, &replay{outputs: [][]byte{nil}}, "").Run(t.Context(), testTask())
	if result.Usage != (agent.Usage{}) {
		t.Errorf("without a message: got %+v", result.Usage)
	}
}

// TestModel checks that a run names the model that answered, by the name that the provider gave it if that is another, also
// when the run failed later. Without an answer there is none, although pi names the model that it asked for.
func TestModel(t *testing.T) {
	exact := func(output []byte) []byte {
		return bytes.Replace(output, []byte(`"model":`), []byte(`"responseModel":"deepseek-flash-1224","model":`), 1)
	}
	invalid := finished(t, "stop", "No defects.", "")
	failure := recorded(t, "invalid-key")

	for name, test := range map[string]struct {
		outputs [][]byte
		err     error
		want    string
	}{
		"same name":             {[][]byte{recorded(t, "review")}, nil, "deepseek/deepseek-flash"},
		"exact name":            {[][]byte{exact(finished(t, "stop", noFindings, ""))}, nil, "deepseek/deepseek-flash-1224"},
		"second attempt":        {[][]byte{invalid, exact(finished(t, "stop", noFindings, ""))}, nil, "deepseek/deepseek-flash-1224"},
		"second attempt failed": {[][]byte{exact(invalid), failure}, nil, "deepseek/deepseek-flash-1224"},
		"failed after an answer": {
			[][]byte{slices.Concat(exact(finished(t, "toolUse", "", "")), failure)}, nil, "deepseek/deepseek-flash-1224",
		},
		"answer broke off": {[][]byte{exact(finished(t, "error", "No def", "503"))}, nil, "deepseek/deepseek-flash-1224"},
		"second attempt of another model unusable": {
			[][]byte{exact(invalid), finished(t, "stop", "No defects.", "")}, nil, "deepseek/deepseek-flash-1224",
		},
		"out of time": {
			[][]byte{exact(finished(t, "toolUse", "", ""))}, context.DeadlineExceeded, "deepseek/deepseek-flash-1224",
		},
		"invalid key": {[][]byte{recorded(t, "invalid-key")}, nil, ""},
		"no output":   {[][]byte{nil}, nil, ""},
	} {
		result, _ := newPi(t, &replay{outputs: test.outputs, err: test.err}, "").Run(t.Context(), testTask())
		if result.Model != test.want {
			t.Errorf("%s: got the model %q, want %q", name, result.Model, test.want)
		}
	}
}

// TestNewChecksOptions checks the models, efforts and credentials that are refused before anything runs.
func TestNewChecksOptions(t *testing.T) {
	for _, test := range []struct {
		options Options
		want    string // in the error; empty when it works
	}{
		{Options{Model: "openrouter/deepseek/deepseek-v4.1-flash", Credential: testCredential}, ""},
		{Options{Model: testModel, Effort: "extreme", Credential: testCredential}, `no effort "extreme"; use off,`},
		{Options{Model: "azure/gpt-6.2-sol", Credential: testCredential}, "needs more than an API key"},
		{Options{Model: "openai-codex/gpt-6.2-sol", Credential: testCredential}, "begin the model with one of ant-ling,"},
		{Options{Model: testModel}, "needs an API key"},
	} {
		_, err := New(nil, test.options)
		if (err == nil) != (test.want == "") || err != nil && !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: got %v, want %q", test.options.Model, err, test.want)
		}
	}
}

// TestUnavailable checks which failures lie with the provider or the key, so that a later attempt can work.
func TestUnavailable(t *testing.T) {
	for message, rejected := range map[string]bool{
		"401: no such key":                         true,
		`402: {"message":"Insufficient Balance"}`:  true,
		"429: Rate limit reached":                  false,
		"529 Overloaded":                           false,
		"Connection error.: getaddrinfo ENOTFOUND": false,
	} {
		_, err := newPi(
			t,
			&replay{outputs: [][]byte{finished(t, "error", "", message)}},
			"",
		).Run(t.Context(), testTask())

		unavailable, ok := errors.AsType[*agent.UnavailableError](err)
		if !ok || unavailable.Rejected != rejected {
			t.Errorf("%s: got %#v", message, err)
		}
	}

	tooLarge := &replay{outputs: [][]byte{finished(t, "error", "", "OpenAI API error (413): no body")}}

	_, err := newPi(t, tooLarge, "").Run(t.Context(), testTask())
	if err == nil || errors.As(err, new(*agent.UnavailableError)) {
		t.Errorf("too large: got %#v", err)
	}
}

// TestSteps checks what the log gets from a real run: every use of a tool, but not the answer.
func TestSteps(t *testing.T) {
	out := &stream{model: "deepseek/deepseek-flash"}

	for line := range bytes.Lines(recorded(t, "review")) {
		if err := out.readLine(line); err != nil {
			t.Fatal(err)
		}
	}

	steps := out.takeSteps()

	want := []string{
		"read /inputs/change.patch limit=2000 offset=0",
		"ls . limit=100",
		"thinks: The patch introduces SQL injection",
		"read shop.go limit=20 offset=0",
	}
	if !slices.EqualFunc(steps, want, strings.HasPrefix) {
		t.Errorf("got\n%q\nwant\n%q", steps, want)
	}

	if again := out.takeSteps(); len(again) > 0 {
		t.Errorf("got %q again", again)
	}
}
