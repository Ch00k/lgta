package claude

import (
	"bytes"
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/container"
)

const testCredential = "made-up-credential"

// replay stands in for a container: it passes on the recorded output of Claude Code and then returns err.
type replay struct {
	output   []byte
	err      error
	task     container.Task
	deadline time.Time
}

func (r *replay) Run(ctx context.Context, task container.Task) error {
	r.task = task
	r.deadline, _ = ctx.Deadline()

	var refused error

	for line := range bytes.Lines(r.output) {
		if err := task.Output(bytes.TrimSuffix(line, []byte("\n"))); err != nil && refused == nil {
			refused = err
		}
	}

	if refused != nil {
		return refused
	}

	return r.err
}

// recorded reads a real run of the pinned Claude Code, without identifiers and with made-up plan limits.
func recorded(t *testing.T, name string) []byte {
	t.Helper()

	content, err := os.ReadFile("testdata/" + name + ".jsonl") //nolint:gosec // the names are in this file
	if err != nil {
		t.Fatal(err)
	}

	return content
}

func newClaude(t *testing.T, runner runner, auth agent.Auth) *Claude {
	t.Helper()

	c, err := New(runner, Options{Model: "haiku", Effort: "low", Auth: auth, Credential: testCredential})
	if err != nil {
		t.Fatal(err)
	}

	return c
}

// recordedLimits are the limits in the recordings.
var recordedLimits = []agent.Limit{
	{Window: 5 * time.Hour, UsedPercent: 42, ResetsAt: time.Unix(1798110600, 0)},
	{Window: 7 * 24 * time.Hour, UsedPercent: 7, ResetsAt: time.Unix(1798196400, 0)},
}

// TestRun checks a successful review: what the container gets, and the findings, usage and limits that come out.
func TestRun(t *testing.T) {
	runner := &replay{output: recorded(t, "review")}

	result, err := newClaude(t, runner, agent.AuthSubscription).Run(t.Context(), agent.Task{
		Checkout: "/host/checkout",
		Inputs:   "/host/inputs",
		Prompt:   "Review it.",
		Schema:   agent.FindingsSchema(),
	})
	if err != nil {
		t.Fatal(err)
	}

	findings, err := agent.ParseFindings(result.Output)
	if err != nil {
		t.Fatal(err)
	}

	if len(findings) == 0 || findings[0].File != "store/store.go" || findings[0].StartLine != 53 {
		t.Errorf("got findings %+v", findings)
	}

	usage := result.Usage
	if usage.CostUSD == nil || *usage.CostUSD < 0.003 || *usage.CostUSD > 0.0031 {
		t.Errorf("got cost %v", usage.CostUSD)
	}

	usage.CostUSD = nil

	want := agent.Usage{InputTokens: 6, CacheReadTokens: 13309, CacheWriteTokens: 8881, OutputTokens: 2227}
	if usage != want {
		t.Errorf("got usage %+v, want %+v", usage, want)
	}

	if !slices.Equal(result.Limits, recordedLimits) {
		t.Errorf("got limits %+v", result.Limits)
	}

	command := strings.Join(runner.task.Command, " ")
	for _, option := range []string{
		"claude --print ", " --restricted ", " --strict-mcp-config ", " --tools Read,Grep,Glob ", " --add-dir /inputs ",
		" --no-session-persistence ", " --model haiku ", " --effort low",
	} {
		if !strings.Contains(command, option) {
			t.Errorf("%q is missing in: %s", option, command)
		}
	}

	if runner.task.Env["FORCE_PROMPT_CACHING_5M"] != "1" {
		t.Error("the cache is not the cheaper one")
	}

	if runner.task.Stdin != "Review it." || strings.Contains(command, "Review it.") {
		t.Error("the prompt is not only on stdin")
	}

	if want := []container.Mount{
		{Source: "/host/checkout", Target: "/checkout"},
		{Source: "/host/inputs", Target: "/inputs"},
	}; !slices.Equal(runner.task.Mounts, want) {
		t.Errorf("got mounts %+v", runner.task.Mounts)
	}
}

// TestCredential checks that the container gets the credential only under the name for its kind, because an API key
// would replace the subscription.
func TestCredential(t *testing.T) {
	for auth, variable := range map[agent.Auth]string{
		agent.AuthSubscription: "CLAUDE_CODE_OAUTH_TOKEN",
		agent.AuthAPIKey:       "ANTHROPIC_API_KEY",
	} {
		runner := &replay{output: recorded(t, "review")}

		if _, err := newClaude(t, runner, auth).Run(t.Context(), agent.Task{}); err != nil {
			t.Fatal(err)
		}

		if len(runner.task.Secrets) != 1 || runner.task.Secrets[variable] != testCredential {
			t.Errorf("%s: got variables %v", auth, runner.task.Secrets)
		}

		if !slices.Equal(runner.task.Hosts, []string{"api.anthropic.com"}) {
			t.Errorf("%s: got hosts %q", auth, runner.task.Hosts)
		}

		if strings.Contains(strings.Join(runner.task.Command, " "), testCredential) {
			t.Errorf("%s: the credential is in the command", auth)
		}
	}
}

// failure is the end of the output of a failed run, written after the documentation of Claude Code, for failures that
// cannot be recorded at will.
func failure(kind, text, result string) string {
	return `{"type":"assistant","message":{"content":[{"type":"text","text":"` + text + `"}]},"error":"` + kind + `"}` +
		"\n" + `{"type":"result","is_error":true,"total_cost_usd":0.5,"result":"` + text + `",` + result + `}` + "\n"
}

const (
	usedUp = `{"type":"rate_limit_event","rate_limit_info":{"status":"rejected","resetsAt":1798110600,` +
		`"rateLimitType":"five_hour","isUsingOverage":false,"unifiedWindows":{` +
		`"five_hour":{"utilization":1.02,"resetsAt":1798110600,"status":"rejected"},` +
		`"seven_day":{"utilization":0.5,"resetsAt":1798196400,"status":"allowed"}}}}` + "\n"
	usedUpOnCredits = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","resetsAt":1798196400,` +
		`"rateLimitType":"seven_day","isUsingOverage":true,"unifiedWindows":{` +
		`"five_hour":{"utilization":0.3,"resetsAt":1798110600,"status":"allowed"},` +
		`"seven_day":{"utilization":1,"resetsAt":1798196400,"status":"rejected"}}}}` + "\n"
	otherModelUsedUp = `"seven_day_other":{"utilization":1,"resetsAt":1798900000,"status":"rejected"},`
	modelOnCredits   = `{"type":"rate_limit_event","rate_limit_info":{"status":"allowed","isUsingOverage":true,` +
		`"unifiedWindows":{` + otherModelUsedUp + `"five_hour":{"utilization":0.3,"resetsAt":1798110600,"status":"allowed"}}}}` + "\n"
)

// TestRunFailures checks the advice for each way a run can fail.
func TestRunFailures(t *testing.T) {
	failed := &container.ExitError{Code: 1, Stderr: "a warning"}

	tests := []struct {
		name   string
		auth   agent.Auth
		output []byte
		err    error
		want   []string
	}{
		{
			"invalid token", agent.AuthSubscription, recorded(t, "invalid-token"), failed,
			[]string{"did not accept the token", "lgta login claude", "401 OAuth access token is invalid"},
		},
		{
			"invalid key", agent.AuthAPIKey, recorded(t, "invalid-key"), failed,
			[]string{"did not accept the API key", "https://platform.claude.com/settings/keys"},
		},
		{
			"unknown model", agent.AuthSubscription, recorded(t, "unknown-model"), failed,
			[]string{`no model "haiku"`},
		},
		{
			"out of time", agent.AuthSubscription, recorded(t, "interrupted"), context.DeadlineExceeded,
			[]string{"did not finish in time", "reviewer_timeout"},
		},
		{
			"out of time, but a success without an answer", agent.AuthSubscription, recorded(t, "limits"),
			context.DeadlineExceeded,
			[]string{"did not finish in time", "reviewer_timeout"},
		},
		{
			"no structured output", agent.AuthSubscription, recorded(t, "limits"), nil,
			[]string{"did not answer in the requested format; it said: OK"},
		},
		{
			"output never valid",
			agent.AuthSubscription,
			[]byte(
				`{"type":"result","is_error":true,"subtype":"error_max_structured_output_retries","errors":["x"]}`,
			),
			failed,
			[]string{"did not have the requested format after several attempts"},
		},
		{
			"overloaded",
			agent.AuthSubscription,
			[]byte(
				failure("server_error", "API Error: Repeated 529 Overloaded errors.", `"api_error_status":529`),
			),
			failed,
			[]string{"overloaded", "https://status.claude.com", "529"},
		},
		{
			"too many requests on a key", agent.AuthAPIKey,
			[]byte(failure("rate_limit", "API Error: Request rejected (429)", `"api_error_status":429`)), failed,
			[]string{"too many requests", "429"},
		},
		{
			"no credit on a key", agent.AuthAPIKey,
			[]byte(failure("billing_error", "Credit balance is too low", `"api_error_status":400`)), failed,
			[]string{"no credit left at Anthropic", "Credit balance is too low"},
		},
		{
			"too large", agent.AuthSubscription,
			[]byte(failure("invalid_request", "Prompt is too long", `"terminal_reason":"prompt_too_long"`)), failed,
			[]string{`too large for model "haiku"`},
		},
		{
			"model only on credits", agent.AuthSubscription, []byte(modelOnCredits), nil,
			[]string{`does not include model "haiku"`, "paid credits"},
		},
		{
			"no result",
			agent.AuthSubscription,
			[]byte("not JSON\n"),
			&container.ExitError{Code: 1, Stderr: "boom\n\x1b[2J"},
			[]string{"without a result (exit code 1): boom [2J"},
		},
		{
			"no result after many warnings", agent.AuthSubscription, nil,
			&container.ExitError{Code: 1, Stderr: strings.Repeat("a warning\n", 100) + "the reason"},
			[]string{"without a result (exit code 1): ...", "a warning the reason"},
		},
		{
			"nothing at all", agent.AuthSubscription, nil, nil,
			[]string{"stopped without a result"},
		},
		{
			"out of memory", agent.AuthSubscription, nil, &container.ExitError{Code: 137, OutOfMemory: true},
			[]string{"ran out of memory"},
		},
		{
			"Docker fails", agent.AuthSubscription, nil, errors.New("no Docker"),
			[]string{"no Docker"},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := newClaude(
				t,
				&replay{output: test.output, err: test.err},
				test.auth,
			).Run(t.Context(), agent.Task{})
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

// TestPlanLimit checks that a used-up plan gives the time when it can be used again, also when Claude Code would go on
// with paid credits, and that the cost so far is still reported.
func TestPlanLimit(t *testing.T) {
	refused := failure("rate_limit", "You've hit your session limit", `"api_error_status":429`)

	tests := []struct {
		name     string
		output   string
		resetsAt time.Time
	}{
		{"five hours used up", usedUp + refused, time.Unix(1798110600, 0)},
		{
			"five hours used up, and another model's week",
			strings.Replace(usedUp, `"unifiedWindows":{`, `"unifiedWindows":{`+otherModelUsedUp, 1) + refused,
			time.Unix(1798110600, 0),
		},
		{
			"this model's week used up, on credits",
			strings.NewReplacer(`"seven_day"`, `"seven_day_this"`).Replace(usedUpOnCredits) + refused,
			time.Unix(1798196400, 0),
		},
		{"week used up, on credits", usedUpOnCredits + refused, time.Unix(1798196400, 0)},
		{"time unknown", refused, time.Time{}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := &replay{output: []byte(test.output), err: &container.ExitError{Code: 1}}

			result, err := newClaude(t, runner, agent.AuthSubscription).Run(t.Context(), agent.Task{})

			var limit *agent.PlanLimitError
			if !errors.As(err, &limit) {
				t.Fatalf("got %v", err)
			}

			if !limit.ResetsAt.Equal(test.resetsAt) {
				t.Errorf("got %v, want %v", limit.ResetsAt, test.resetsAt)
			}

			if result.Usage.CostUSD == nil || *result.Usage.CostUSD != 0.5 {
				t.Errorf("got cost %v", result.Usage.CostUSD)
			}
		})
	}
}

// TestProgress checks that the tokens that are read grow with each message to the number at the end, and that those that
// are written, which Claude Code does not report before, are left out until then.
func TestProgress(t *testing.T) {
	var got []agent.Usage

	result, err := newClaude(t, &replay{output: recorded(t, "review")}, agent.AuthSubscription).Run(
		t.Context(), agent.Task{OnProgress: func(progress agent.Progress) {
			if len(got) == 0 || got[len(got)-1] != progress.Usage {
				got = append(got, progress.Usage)
			}
		}})
	if err != nil {
		t.Fatal(err)
	}

	atEnd := result.Usage
	atEnd.CostUSD, atEnd.OutputTokens = nil, 0

	want := []agent.Usage{
		{},
		{InputTokens: 2, CacheWriteTokens: 6165},
		{InputTokens: 4, CacheWriteTokens: 7144, CacheReadTokens: 6165},
		atEnd,
	}
	if len(got) != 5 || !slices.Equal(got[:4], want) || got[4].OutputTokens != result.Usage.OutputTokens {
		t.Errorf("got %+v, want %+v and the result", got, want)
	}
}

// TestUsageWithoutResult checks that a run that ends without a result still reports what it is known to have used.
func TestUsageWithoutResult(t *testing.T) {
	lines := bytes.SplitAfter(recorded(t, "review"), []byte("\n"))
	runner := &replay{output: bytes.Join(lines[:4], nil), err: context.DeadlineExceeded}

	result, err := newClaude(t, runner, agent.AuthSubscription).Run(t.Context(), agent.Task{})
	if want := (agent.Usage{InputTokens: 2, CacheWriteTokens: 6165}); err == nil || result.Usage != want {
		t.Errorf("got %+v and %v", result.Usage, err)
	}
}

// TestInterruptedUsage checks that a run that is out of time still reports what it used.
func TestInterruptedUsage(t *testing.T) {
	runner := &replay{output: recorded(t, "interrupted"), err: context.DeadlineExceeded}

	result, err := newClaude(t, runner, agent.AuthSubscription).Run(t.Context(), agent.Task{})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("got %v", err)
	}

	if result.Usage.OutputTokens != 721 || result.Usage.CostUSD == nil {
		t.Errorf("got usage %+v", result.Usage)
	}
}

// TestModel checks that a run names the model that answered: not the alias of the profile, not a model that only helped,
// and none when no model answered.
func TestModel(t *testing.T) {
	failed := &container.ExitError{Code: 1}
	withHelper := bytes.Replace(recorded(t, "review"), []byte(`"modelUsage":{`),
		[]byte(`"modelUsage":{"claude-helper-1":{"inputTokens":9000000,"outputTokens":9000000},`), 1)

	for name, test := range map[string]struct {
		output []byte
		err    error
		want   string
	}{
		"success":       {recorded(t, "review"), nil, "claude-haiku-5-5"},
		"with a helper": {withHelper, nil, "claude-haiku-5-5"},
		"interrupted":   {recorded(t, "interrupted"), context.DeadlineExceeded, "claude-sonnet-5-6"},
		"without a result": {
			bytes.Join(bytes.SplitAfter(recorded(t, "review"), []byte("\n"))[:4], nil), context.DeadlineExceeded,
			"claude-haiku-5-5",
		},
		"failed after an answer": {
			slices.Concat(
				[]byte(`{"type":"assistant","message":{"id":"1","model":"claude-haiku-5-5"}}`+"\n"),
				[]byte(`{"type":"assistant","message":{"id":"2","model":"<synthetic>"},"error":"server_error"}`+"\n"),
			),
			failed, "claude-haiku-5-5",
		},
		"invalid token": {recorded(t, "invalid-token"), failed, ""},
		"unknown model": {recorded(t, "unknown-model"), failed, ""},
		"no output":     {nil, failed, ""},
	} {
		result, err := newClaude(t, &replay{output: test.output, err: test.err}, agent.AuthSubscription).Run(
			t.Context(), agent.Task{})
		if result.Model != test.want || (err == nil) != (test.err == nil) {
			t.Errorf("%s: got the model %q and %v, want %q", name, result.Model, err, test.want)
		}
	}

	if !bytes.Contains(withHelper, []byte("claude-helper-1")) {
		t.Error("the helper is not in the output")
	}
}

// TestLimits checks the limits from a normal answer and from a refusal, and that an API key has none and sends nothing.
func TestLimits(t *testing.T) {
	runner := &replay{output: recorded(t, "limits")}

	limits, err := newClaude(t, runner, agent.AuthSubscription).Limits(t.Context())
	if err != nil || !slices.Equal(limits, recordedLimits) {
		t.Errorf("got %+v, %v", limits, err)
	}

	if command := strings.Join(runner.task.Command, " "); !strings.Contains(command, " --model haiku ") {
		t.Errorf("got command %s", command)
	}

	if left := time.Until(runner.deadline); left <= 0 || left > agent.LimitsTimeout {
		t.Errorf("it has to answer within %s", left)
	}

	for name, output := range map[string]string{
		"refused":    usedUp + failure("rate_limit", "You've hit your session limit", `"api_error_status":429`),
		"on credits": usedUpOnCredits,
	} {
		limits, err := newClaude(t, &replay{output: []byte(output), err: &container.ExitError{Code: 1}},
			agent.AuthSubscription).Limits(t.Context())
		if err != nil || !slices.ContainsFunc(limits, func(l agent.Limit) bool { return l.UsedPercent == 100 }) {
			t.Errorf("%s: got %+v, %v", name, limits, err)
		}
	}

	_, err = newClaude(t, &replay{output: recorded(t, "invalid-token")}, agent.AuthSubscription).Limits(t.Context())
	if err == nil || !strings.Contains(err.Error(), "did not accept the token") {
		t.Errorf("got %v", err)
	}

	unused := &replay{}

	limits, err = newClaude(t, unused, agent.AuthAPIKey).Limits(t.Context())
	if limits != nil || err != nil || unused.task.Command != nil {
		t.Errorf("with an API key: got %+v, %v", limits, err)
	}
}

// TestNewChecksOptions checks that an effort that Claude Code would silently ignore is refused, and a missing
// credential too.
func TestNewChecksOptions(t *testing.T) {
	valid := Options{Model: "opus", Auth: agent.AuthSubscription, Credential: testCredential}
	if _, err := New(nil, valid); err != nil {
		t.Errorf("without an effort: %v", err)
	}

	unknownEffort := valid
	unknownEffort.Effort = "extreme"

	if _, err := New(
		nil,
		unknownEffort,
	); err == nil ||
		!strings.Contains(err.Error(), `no effort "extreme"; use low,`) {
		t.Errorf("got %v", err)
	}

	noCredential := valid
	noCredential.Credential = ""

	if _, err := New(nil, noCredential); err == nil {
		t.Error("a missing credential is accepted")
	}
}

// TestUnavailable checks which failures lie with Anthropic or the login, so that a later attempt can work.
func TestUnavailable(t *testing.T) {
	for kind, rejected := range map[string]bool{
		"authentication_failed": true, "billing_error": true, "rate_limit": false, "overloaded": false, "server_error": false,
	} {
		runner := &replay{
			output: []byte(failure(kind, "x", `"api_error_status":400`)),
			err:    &container.ExitError{Code: 1},
		}

		_, err := newClaude(t, runner, agent.AuthSubscription).Run(t.Context(), agent.Task{})

		unavailable, ok := errors.AsType[*agent.UnavailableError](err)
		if !ok || unavailable.Rejected != rejected {
			t.Errorf("%s: got %#v", kind, err)
		}
	}

	tooLarge := failure("invalid_request", "Prompt is too long", `"terminal_reason":"prompt_too_long"`)

	_, err := newClaude(t, &replay{output: []byte(tooLarge)}, agent.AuthSubscription).Run(t.Context(), agent.Task{})
	if err == nil || errors.As(err, new(*agent.UnavailableError)) {
		t.Errorf("too large: got %#v", err)
	}
}

// TestSteps checks what the log gets from a real run: every use of a tool, but not the answer.
func TestSteps(t *testing.T) {
	out := &stream{}

	for line := range bytes.Lines(recorded(t, "review")) {
		if err := out.readLine(line); err != nil {
			t.Fatal(err)
		}
	}

	steps := out.takeSteps()

	want := []string{
		"Read /inputs/change.patch",
		"Read store/store.go",
		"Read api/api.go",
	}
	if !slices.Equal(steps, want) {
		t.Errorf("got\n%q\nwant\n%q", steps, want)
	}

	if again := out.takeSteps(); len(again) > 0 {
		t.Errorf("got %q again", again)
	}
}
