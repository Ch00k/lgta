package codex

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/container"
)

const testKey = "made-up-key"

// replay stands in for a container: it passes on output of Codex and then returns err. Codex itself never ran for these
// tests, so the output is written after the source of the pinned version.
type replay struct {
	output    map[string][]byte // by the subcommand of codex
	err       error             // of "codex exec"
	limitsErr error             // of "codex app-server", when its output has no answer
	onRun     func(home string) // called during each run with the directory of the login, and can be nil
	tasks     []container.Task
	deadlines []time.Time
	removed   []string // marks
	removeErr error    // of RemoveMarked
	reports   []string
}

func (r *replay) Run(ctx context.Context, task container.Task) error {
	r.tasks = append(r.tasks, task)

	deadline, _ := ctx.Deadline()
	r.deadlines = append(r.deadlines, deadline)

	if r.onRun != nil {
		r.onRun(homeOf(task))
	}

	subcommand := task.Command[slices.Index(task.Command, "codex")+1]

	for line := range bytes.Lines(r.output[subcommand]) {
		if err := task.Output(bytes.TrimSuffix(line, []byte("\n"))); err != nil {
			return err
		}
	}

	if subcommand == "app-server" {
		return r.limitsErr
	}

	return r.err
}

// homeOf returns the directory on the host that a task has as Codex's own.
func homeOf(task container.Task) string {
	for _, mount := range task.Mounts {
		if mount.Target == homeDir {
			return mount.Source
		}
	}

	return ""
}

func (r *replay) RemoveMarked(_ context.Context, mark string) error {
	r.removed = append(r.removed, mark)
	return r.removeErr
}

func (r *replay) Report(format string, args ...any) {
	r.reports = append(r.reports, fmt.Sprintf(format, args...))
}

func testdata(t *testing.T, name string) []byte {
	t.Helper()

	content, err := os.ReadFile("testdata/" + name + ".jsonl") //nolint:gosec // the names are in this file
	if err != nil {
		t.Fatal(err)
	}

	return content
}

// newCodex returns an agent with an API key, or on a subscription with a login of its own.
func newCodex(t *testing.T, runner runner, auth agent.Auth) *Codex {
	t.Helper()

	options := Options{Model: "gpt-6.2-sol", Effort: "low", Auth: auth}

	if auth == agent.AuthAPIKey {
		options.APIKey = testKey
	} else {
		options.Login = newLogin(t)
	}

	c, err := New(runner, options)
	if err != nil {
		t.Fatal(err)
	}

	return c
}

func reviewTask() agent.Task {
	return agent.Task{
		Checkout: "/host/checkout",
		Inputs:   "/host/inputs",
		Prompt:   "Review it.",
		Schema:   agent.FindingsSchema(),
		Timeout:  time.Minute,
	}
}

// TestRun checks a successful review: what the container gets, and the findings and usage that come out.
func TestRun(t *testing.T) {
	runner := &replay{output: map[string][]byte{"exec": testdata(t, "review")}}

	result, err := newCodex(t, runner, agent.AuthSubscription).Run(t.Context(), reviewTask())
	if err != nil {
		t.Fatal(err)
	}

	findings, err := agent.ParseFindings(result.Output)
	if err != nil {
		t.Fatal(err)
	}

	if len(findings) != 1 || findings[0].File != "shop.go" || findings[0].StartLine != 7 {
		t.Errorf("got findings %+v", findings)
	}

	want := agent.Usage{InputTokens: 283, CacheReadTokens: 20480, CacheWriteTokens: 4000, OutputTokens: 1220}
	if result.Usage != want {
		t.Errorf("got usage %+v, want %+v", result.Usage, want)
	}

	if len(runner.tasks) != 1 {
		t.Fatalf("%d containers ran", len(runner.tasks))
	}

	task := runner.tasks[0]

	command := strings.Join(task.Command, " ")
	for _, option := range []string{
		"codex exec --json ", " --output-schema /tmp/answer.schema.json ", " --model gpt-6.2-sol ", " --effort low ",
		" --ephemeral ", " --ignore-user-config ", " --ignore-rules ", " --no-subagents ", " --web-search disabled ",
		` --config projects={"/checkout"={trust_level="untrusted"}} `, " --disable plugins ", " --disable hooks ",
	} {
		if !strings.Contains(command, option) {
			t.Errorf("%q is missing in: %s", option, command)
		}
	}

	if task.Stdin != "Review it." || strings.Contains(command, "Review it.") {
		t.Error("the prompt is not only on stdin")
	}

	if want := []container.Mount{
		{Source: "/host/checkout", Target: "/checkout"},
		{Source: "/host/inputs", Target: "/inputs"},
		{Source: homeOf(task), Target: "/codex", Writable: true},
	}; !slices.Equal(task.Mounts, want) {
		t.Errorf("got mounts %+v", task.Mounts)
	}

	if len(runner.reports) != 0 {
		t.Errorf("got reports %q", runner.reports)
	}
}

// TestCredential checks that a container gets only the credential for its kind, because an API key would replace the
// subscription, and that the credential is kept out of the command.
func TestCredential(t *testing.T) {
	runner := &replay{output: map[string][]byte{"exec": testdata(t, "review")}}

	for _, auth := range []agent.Auth{agent.AuthAPIKey, agent.AuthSubscription} {
		if _, err := newCodex(t, runner, auth).Run(t.Context(), reviewTask()); err != nil {
			t.Fatal(err)
		}
	}

	key, subscription := runner.tasks[0], runner.tasks[1]

	if len(key.Secrets) != 1 || key.Secrets["CODEX_API_KEY"] != testKey || homeOf(key) != "" ||
		key.Env["CODEX_HOME"] != "" {
		t.Errorf("with an API key: got %+v", key)
	}

	if len(subscription.Secrets) != 0 || subscription.Env["CODEX_HOME"] != "/codex" {
		t.Errorf("with a login: got %+v", subscription)
	}

	if !slices.Equal(key.Hosts, []string{"api.openai.com"}) ||
		!slices.Equal(subscription.Hosts, []string{"auth.openai.com", "chatgpt.com"}) {
		t.Errorf("got hosts %q with an API key and %q with a login", key.Hosts, subscription.Hosts)
	}

	// The tokens are in a file that the agent can read, so its output must not repeat them.
	if want := newCredentials(t, "1").secrets(); !slices.Equal(subscription.Hidden(), want) {
		t.Errorf("got hidden texts %q", subscription.Hidden())
	}

	for _, task := range runner.tasks {
		command := strings.Join(task.Command, " ")
		if strings.Contains(command, testKey) || strings.Contains(command, "refresh-1") {
			t.Errorf("a credential is in the command: %s", command)
		}
	}
}

// failed is the output of a run whose turn failed with this text.
func failed(message string) []byte {
	return []byte(`{"type":"turn.started"}` + "\n" + `{"type":"error","message":"` + message + `"}` + "\n" +
		`{"type":"turn.failed","error":{"message":"` + message + `"}}` + "\n")
}

// TestRunFailures checks the advice for each way a run can fail.
func TestRunFailures(t *testing.T) {
	exit := &container.ExitError{Code: 1, Stderr: "a warning"}
	refresh := "Your access token could not be refreshed because your refresh token was revoked. Please log out and " +
		"sign in again."

	tests := []struct {
		name   string
		auth   agent.Auth
		output []byte
		err    error
		want   []string
	}{
		{
			"login revoked", agent.AuthSubscription, failed(refresh), exit,
			[]string{"login does not work any more", `run "lgta login codex --profile work"`, "was revoked"},
		},
		{
			"not logged in", agent.AuthSubscription, nil,
			&container.ExitError{Code: 1, Stderr: "Error: Not logged in. Run `codex login` or set CODEX_API_KEY."},
			[]string{`run "lgta login codex --profile work"`},
		},
		{
			"invalid key",
			agent.AuthAPIKey,
			failed("unexpected status 401 Unauthorized: Incorrect API key provided"),
			exit,
			[]string{"did not accept the API key", "https://platform.openai.com/api-keys"},
		},
		{
			"unknown model",
			agent.AuthAPIKey,
			failed("The model `x` does not exist or you do not have access to it."),
			exit,
			[]string{`no model "gpt-6.2-sol"`},
		},
		{
			"model not for ChatGPT", agent.AuthSubscription,
			failed("The 'x' model is not supported when using Codex with a ChatGPT account."), exit,
			[]string{`no model "gpt-6.2-sol"`},
		},
		{
			"too large",
			agent.AuthSubscription,
			failed(
				"Codex ran out of room in the model's context window. Start a new thread or clear earlier history.",
			),
			exit,
			[]string{`too large for model "gpt-6.2-sol"`},
		},
		{
			"too many requests",
			agent.AuthAPIKey,
			failed("exceeded retry limit, last status: 429 Too Many Requests"),
			exit,
			[]string{"too many requests"},
		},
		{
			"overloaded",
			agent.AuthSubscription,
			failed("Selected model is at capacity. Please try a different model."),
			exit,
			[]string{"overloaded", "https://status.openai.com"},
		},
		{
			"no credit on a key",
			agent.AuthAPIKey,
			failed("Quota exceeded. Check your plan and billing details."),
			exit,
			[]string{"no credit or quota left at OpenAI", "Quota exceeded."},
		},
		{
			"another model",
			agent.AuthSubscription,
			[]byte(
				`{"type":"item.completed","item":{"type":"error","message":"model rerouted: a -> b (Policy)"}}`,
			),
			nil,
			[]string{`another model than "gpt-6.2-sol"`, "a -> b"},
		},
		{
			"out of time", agent.AuthSubscription, []byte(`{"type":"turn.started"}`), context.DeadlineExceeded,
			[]string{"did not finish in time", "reviewer_timeout"},
		},
		{
			"answer in another format", agent.AuthSubscription,
			[]byte(`{"type":"item.completed","item":{"type":"agent_message","text":"All good."}}` + "\n" +
				`{"type":"turn.completed","usage":{}}`), nil,
			[]string{"did not answer in the requested format; it said: All good."},
		},
		{
			"interrupted from outside", agent.AuthSubscription,
			[]byte(`{"type":"item.completed","item":{"type":"agent_message","text":"{}"}}`), nil,
			[]string{"stopped without an answer"},
		},
		{
			"only an error", agent.AuthSubscription, []byte(`{"type":"error","message":"it broke"}`), exit,
			[]string{"codex failed: it broke"},
		},
		{
			"no event", agent.AuthSubscription, []byte("not JSON\n"),
			&container.ExitError{Code: 2, Stderr: "boom\n\x1b[2J"},
			[]string{"without an answer (exit code 2): boom [2J"},
		},
		{
			"out of memory", agent.AuthSubscription, failed("x"), &container.ExitError{Code: 137, OutOfMemory: true},
			[]string{"ran out of memory"},
		},
		{"Docker fails", agent.AuthSubscription, nil, errors.New("no Docker"), []string{"no Docker"}},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := &replay{output: map[string][]byte{"exec": test.output}, err: test.err}

			_, err := newCodex(t, runner, test.auth).Run(t.Context(), reviewTask())
			if err == nil {
				t.Fatal("no error")
			}

			for _, want := range test.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("%q is missing in: %v", want, err)
				}
			}

			if len(runner.tasks) != 1 {
				t.Errorf("%d containers ran", len(runner.tasks))
			}
		})
	}
}

// TestPlanLimit checks that a used-up plan gives the time when it can be used again, which only a second question
// answers, and that the time in the text, which is of another time zone, is left out.
func TestPlanLimit(t *testing.T) {
	usedUp := failed("You\u2019ve hit your usage limit. Visit https://chatgpt.com/settings/usage to purchase more " +
		"credits or try again at Dec 28th, 2026 3:10 PM.")
	limits := bytes.Replace(testdata(t, "limits"), []byte(`"usedPercent":7`), []byte(`"usedPercent":100`), 1)

	for name, test := range map[string]struct {
		limits   []byte
		resetsAt time.Time
		count    int
	}{
		"known":   {limits, time.Unix(1798196400, 0), 2},
		"unknown": {nil, time.Time{}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			runner := &replay{
				output: map[string][]byte{"exec": usedUp, "app-server": test.limits},
				err:    &container.ExitError{Code: 1},
			}

			result, err := newCodex(t, runner, agent.AuthSubscription).Run(t.Context(), reviewTask())

			var limit *agent.PlanLimitError
			if !errors.As(err, &limit) {
				t.Fatalf("got %v", err)
			}

			if !limit.ResetsAt.Equal(test.resetsAt) || !strings.HasSuffix(limit.Detail, "purchase more credits") {
				t.Errorf("got %+v", limit)
			}

			if len(result.Limits) != test.count {
				t.Errorf("got limits %+v", result.Limits)
			}
		})
	}
}

// TestLimits checks the limits of a subscription, and that an API key has none and starts nothing.
func TestLimits(t *testing.T) {
	runner := &replay{output: map[string][]byte{"app-server": testdata(t, "limits")}}

	limits, err := newCodex(t, runner, agent.AuthSubscription).Limits(t.Context())
	if want := []agent.Limit{
		{Window: 5 * time.Hour, UsedPercent: 42, ResetsAt: time.Unix(1798110600, 0)},
		{Window: 7 * 24 * time.Hour, UsedPercent: 7, ResetsAt: time.Unix(1798196400, 0)},
	}; err != nil || !slices.Equal(limits, want) {
		t.Errorf("got %+v, %v", limits, err)
	}

	task := runner.tasks[0]
	if !task.HoldStdin || strings.Count(task.Stdin, "\n") != 4 || homeOf(task) == "" {
		t.Errorf("got task %+v", task)
	}

	unused := &replay{}

	limits, err = newCodex(t, unused, agent.AuthAPIKey).Limits(t.Context())
	if limits != nil || err != nil || len(unused.tasks) != 0 {
		t.Errorf("with an API key: got %+v, %v", limits, err)
	}
}

// TestLimitsRenewLogin checks that a login that OpenAI rejects is renewed, once, before the limits are asked for again. The
// server may only be stopped once it has told the account, because until then it can be renewing the login itself.
func TestLimitsRenewLogin(t *testing.T) {
	const (
		rejected = `{"id":2,"error":{"message":"failed to fetch codex rate limits: GET https://x failed: 401 Unauthorized; "}}`
		account  = `{"id":3,"result":{}}`
	)

	limits := string(testdata(t, "limits"))

	for name, test := range map[string]struct {
		answers  []string // of each server
		requests []string
		want     string // in the error; empty when the limits come
	}{
		"renewed": {
			[]string{rejected + "\n" + account, account, limits},
			[]string{limitsRequest, renewRequest, limitsRequest},
			"",
		},
		"account first": {
			[]string{account + "\n" + rejected, account, limits},
			[]string{limitsRequest, renewRequest, limitsRequest},
			"",
		},
		"still rejected": {
			[]string{rejected + "\n" + account, account, rejected + "\n" + account},
			[]string{limitsRequest, renewRequest, limitsRequest},
			`run "lgta login codex --profile work"`,
		},
		"not renewed": {
			[]string{rejected + "\n" + account, ""},
			[]string{limitsRequest, renewRequest},
			`run "lgta login codex --profile work"`,
		},
	} {
		t.Run(name, func(t *testing.T) {
			runner := &replay{output: map[string][]byte{}}
			runner.onRun = func(string) {
				runner.output["app-server"] = []byte(test.answers[len(runner.tasks)-1])
			}

			got, err := newCodex(t, runner, agent.AuthSubscription).Limits(t.Context())
			if (err != nil) != (test.want != "") || err != nil && !strings.Contains(err.Error(), test.want) {
				t.Errorf("got %v", err)
			}

			if err == nil && len(got) != 2 {
				t.Errorf("got limits %+v", got)
			}

			var requests []string
			for _, task := range runner.tasks {
				requests = append(requests, task.Stdin)
			}

			if !slices.Equal(requests, test.requests) {
				t.Errorf("sent %q", requests)
			}
		})
	}

	runner := &stopped{}
	if _, err := newCodex(t, runner, agent.AuthSubscription).Limits(t.Context()); err == nil {
		t.Error("got no error")
	}

	if runner.early {
		t.Error("the server was stopped before it told the account")
	}
}

// stopped is a server that refuses the limits and notes whether it is stopped right then.
type stopped struct {
	replay

	early bool
}

func (s *stopped) Run(_ context.Context, task container.Task) error {
	if task.Stdin == limitsRequest {
		s.early = s.early || task.Output([]byte(`{"id":2,"error":{"message":"status 401"}}`)) != nil
	}

	return task.Output([]byte(`{"id":3,"result":{}}`))
}

// TestLimitsUnavailable checks which failures lie with OpenAI or the login when it is asked for the limits. The answer of
// the server, which follows the status, does not matter.
func TestLimitsUnavailable(t *testing.T) {
	const usage = "failed to fetch codex rate limits: GET https://chatgpt.com/backend-api/wham/usage failed: "

	for message, want := range map[string]string{
		usage + "401 Unauthorized; content-type=text/plain; body=status 503":              `run "lgta login codex --profile work"`,
		usage + "503 Service Unavailable; content-type=text/html; body=not logged in":     "overloaded or has an outage",
		usage + "429 Too Many Requests; content-type=text/plain; body=\nquota exceeded\n": "too many requests",
		"workspace routing discovery unauthorized (401)":                                  `run "lgta login codex --profile work"`,
		"failed to fetch codex rate limits: error sending request for url (https://x)":    "lost the connection",
	} {
		output, err := json.Marshal(map[string]any{"id": 2, "error": map[string]any{"message": message}})
		if err != nil {
			t.Fatal(err)
		}

		runner := &replay{output: map[string][]byte{"app-server": output}}
		_, err = newCodex(t, runner, agent.AuthSubscription).Limits(t.Context())

		unavailable, ok := errors.AsType[*agent.UnavailableError](err)
		if !ok || unavailable.Rejected != strings.Contains(want, "login") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", message, err)
		}
	}
}

// TestLimitsTimeout checks that the advice is not about the time limit of a review, which does not count here.
func TestLimitsTimeout(t *testing.T) {
	c := newCodex(t, &replay{limitsErr: context.DeadlineExceeded}, agent.AuthSubscription)

	_, err := c.Limits(t.Context())
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "did not answer in time") {
		t.Errorf("got %v", err)
	}
}

// TestLimitsIncomplete checks answers in which Codex leaves out what it may leave out, and errors.
func TestLimitsIncomplete(t *testing.T) {
	const only = `{"id":2,"result":{"rateLimits":{"primary":null,"secondary":{"usedPercent":130,"resetsAt":null}}}}`

	tests := []struct {
		name   string
		output string
		limits []agent.Limit
		want   string // in the error
	}{
		{"one window without its times", only, []agent.Limit{{Window: 7 * 24 * time.Hour, UsedPercent: 100}}, ""},
		{"no window", `{"id":2,"result":{"rateLimits":{"primary":null,"secondary":null}}}`, nil, "did not report any"},
		{
			"not signed in",
			`{"id":2,"error":{"code":-32600,"message":"codex account authentication required to read rate limits"}}`,
			nil, `run "lgta login codex --profile work"`,
		},
		{
			"refused at the start",
			`{"id":1,"error":{"code":-32600,"message":"bad client"}}`,
			nil,
			"codex failed: bad client",
		},
		{"no answer", `{"id":1,"result":{}}`, nil, "stopped without an answer"},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			runner := &replay{output: map[string][]byte{"app-server": []byte(test.output)}}

			limits, err := newCodex(t, runner, agent.AuthSubscription).Limits(t.Context())
			if !slices.Equal(limits, test.limits) {
				t.Errorf("got %+v", limits)
			}

			if (err != nil) != (test.want != "") || err != nil && !strings.Contains(err.Error(), test.want) {
				t.Errorf("got %v", err)
			}
		})
	}
}

// TestNewChecksOptions checks that an unknown effort and a missing credential are refused before anything runs.
func TestNewChecksOptions(t *testing.T) {
	tests := []struct {
		name    string
		options Options
		want    string // in the error; empty when it works
	}{
		{"no effort", Options{Auth: agent.AuthAPIKey, APIKey: testKey}, ""},
		{
			"unknown effort",
			Options{Auth: agent.AuthAPIKey, APIKey: testKey, Effort: "huge"},
			`no effort "huge"; use none,`,
		},
		{"no key", Options{Auth: agent.AuthAPIKey, Login: newLogin(t)}, "needs a login or an API key"},
		{"no login", Options{Auth: agent.AuthSubscription, APIKey: testKey}, "needs a login or an API key"},
		{
			"not signed in",
			Options{Auth: agent.AuthSubscription, Login: NewLogin(t.TempDir(), signInCommand)},
			`there is no Codex login; run "lgta login codex --profile work"`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := New(nil, test.options)
			if (err != nil) != (test.want != "") || err != nil && !strings.Contains(err.Error(), test.want) {
				t.Errorf("got %v, want %q", err, test.want)
			}
		})
	}
}

// TestUnavailable checks which failures lie with OpenAI or the login, so that a later attempt can work.
func TestUnavailable(t *testing.T) {
	run := func(message string) error {
		runner := &replay{output: map[string][]byte{"exec": failed(message)}, err: &container.ExitError{Code: 1}}
		_, err := newCodex(t, runner, agent.AuthSubscription).Run(t.Context(), reviewTask())

		return err
	}

	for message, rejected := range map[string]bool{
		"unexpected status 401 Unauthorized":                                          true,
		"Quota exceeded. Check your plan and billing details.":                        true,
		"Your workspace is out of credits. Add credits to continue.":                  true,
		"You hit your spend cap set by the owner of your workspace.":                  true,
		"Your API key has reached its spend limit.":                                   true,
		"Your API project has reached its spend limit.":                               true,
		"Your API organization has reached its spend limit.":                          true,
		"You've reached your spend limit. Contact your administrator.":                true,
		"workspace routing discovery unauthorized (401)":                              true,
		"workspace routing discovery failed":                                          false,
		"workspace routing discovery timed out":                                       false,
		"exceeded retry limit, last status: 429 Too Many Requests":                    false,
		"exceeded retry limit, last status: 503 Service Unavailable":                  false,
		"Selected model is at capacity.":                                              false,
		"We're currently experiencing high demand, which may cause temporary errors.": false,
		"stream disconnected before completion: error sending request":                false,
		"Connection failed: error sending request":                                    false,
	} {
		err := run(message)

		unavailable, ok := errors.AsType[*agent.UnavailableError](err)
		if !ok || unavailable.Rejected != rejected {
			t.Errorf("%s: got %#v", message, err)
		}
	}

	for _, message := range []string{
		"Codex ran out of room in the model's context window.",
		"stream disconnected before completion: Incomplete response returned, reason: content_filter",
		`invalid input: "Your workspace is out of credits. workspace routing discovery unauthorized (401)"`,
		`invalid input: "failed to fetch codex rate limits: GET https://x failed: 401 Unauthorized; "`,
	} {
		if err := run(message); err == nil || errors.As(err, new(*agent.UnavailableError)) {
			t.Errorf("%s: got %#v", message, err)
		}
	}
}

// TestSteps checks what the log gets from a real run: every use of a tool, but not the answer.
func TestSteps(t *testing.T) {
	out := &stream{}

	for line := range bytes.Lines(testdata(t, "review")) {
		if err := out.readLine(line); err != nil {
			t.Fatal(err)
		}
	}

	steps := out.takeSteps()

	want := []string{
		"warning: A setting is deprecated",
		"thinks: Look at the patch first.",
		"says: I read the patch now.",
		"$ cat /inputs/files.md",
		"error: Reconnecting... 1/5 (stream disconnected before completion: error sending request)",
	}
	if !slices.Equal(steps, want) {
		t.Errorf("got\n%q\nwant\n%q", steps, want)
	}

	if again := out.takeSteps(); len(again) > 0 {
		t.Errorf("got %q again", again)
	}
}
