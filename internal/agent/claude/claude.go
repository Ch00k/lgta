// Package claude runs Claude Code as an agent.
package claude

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/container"
)

// efforts are the levels that the pinned version accepts. It ignores any other and uses its default.
var efforts = []string{"low", "medium", "high", "xhigh", "max"}

// environment configures Claude Code beyond what its options can.
var environment = map[string]string{
	// Telemetry, error reports, updates and everything else that a review does not need.
	"CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1",
	"DISABLE_UPDATES":                          "1",
	// An unknown model is an error and does not silently become another one.
	"CLAUDE_CODE_DISABLE_MODEL_ACCESS_FALLBACK": "1",
	// A prompt quotes text by strangers, where @path would otherwise pull a file into it.
	"CLAUDE_CODE_DISABLE_FILE_MENTIONS": "1",
	"CLAUDE_CODE_DISABLE_AUTO_MEMORY":   "1",
	// With a subscription, Claude Code keeps its cache for an hour, and writing that costs 2 times the price of input instead
	// of 1.25 times. The turns of a run are seconds apart.
	"FORCE_PROMPT_CACHING_5M": "1",
	// Reports a failed start in the output, like every other failure.
	"CLAUDE_CODE_STARTUP_FAILURE_RESULTS": "1",
}

// credentialVariables are the environment variables that Claude Code reads its credential from.
var credentialVariables = map[agent.Auth]string{
	agent.AuthSubscription: "CLAUDE_CODE_OAUTH_TOKEN",
	agent.AuthAPIKey:       "ANTHROPIC_API_KEY",
}

// hosts are the servers that Claude Code needs, with both kinds of credential. A token from "claude setup-token" is
// never renewed, so the servers for signing in are not among them.
var hosts = []string{"api.anthropic.com"}

const (
	// probeModel is the cheapest model. It answers the request that is needed to learn the plan's limits.
	probeModel  = "haiku"
	probePrompt = "Reply with OK."
)

// Options are how Claude Code runs.
type Options struct {
	Model      string
	Effort     string // empty leaves the choice to Claude Code
	Auth       agent.Auth
	Credential string // the token from "claude setup-token" or an API key, depending on Auth
}

// runner is the part of container.Runner that Claude needs.
type runner interface {
	Run(ctx context.Context, task container.Task) error
}

// Claude is an agent.Agent that runs Claude Code.
type Claude struct {
	runner  runner
	options Options
}

// New checks the options and returns the agent.
func New(runner runner, options Options) (*Claude, error) {
	if options.Effort != "" && !slices.Contains(efforts, options.Effort) {
		return nil, fmt.Errorf("claude has no effort %q; use %s", options.Effort, strings.Join(efforts, ", "))
	}

	if credentialVariables[options.Auth] == "" || options.Credential == "" {
		return nil, fmt.Errorf("claude needs a token or an API key")
	}

	return &Claude{runner: runner, options: options}, nil
}

// Run implements agent.Agent. On a subscription it stops as soon as Claude Code reports that it uses paid credits,
// which Claude Code has no option to prevent.
func (c *Claude) Run(ctx context.Context, task agent.Task) (agent.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, task.Timeout)
	defer cancel()

	out := &stream{refuseCredits: c.options.Auth == agent.AuthSubscription}

	err := c.runner.Run(ctx, container.Task{
		Command: c.reviewCommand(task),
		Stdin:   task.Prompt,
		Dir:     agent.CheckoutDir,
		Mounts: []container.Mount{
			{Source: task.Checkout, Target: agent.CheckoutDir},
			{Source: task.Inputs, Target: agent.InputsDir},
		},
		Env:     environment,
		Secrets: c.secrets(),
		Hosts:   hosts,
		Output: func(line []byte) error {
			err := out.readLine(line)
			task.Report(agent.Progress{Usage: out.totalUsage(), Steps: out.takeSteps()})

			return err
		},
	})
	if err = c.explain(out, err); err == nil && len(out.result.StructuredOutput) == 0 {
		err = fmt.Errorf("claude did not answer in the requested format; it said: %s", agent.Excerpt(out.result.Text))
	}

	return out.agentResult(), err
}

// Limits implements agent.Agent. Claude Code reports the limits only with the answer of a model.
func (c *Claude) Limits(ctx context.Context) ([]agent.Limit, error) {
	if c.options.Auth != agent.AuthSubscription {
		return nil, nil
	}

	ctx, cancel := context.WithTimeout(ctx, agent.LimitsTimeout)
	defer cancel()

	out := &stream{}

	err := c.runner.Run(ctx, container.Task{
		Command: command(probeModel, "--tools", "", "--system-prompt", probePrompt),
		Stdin:   probePrompt,
		Env:     environment,
		Secrets: c.secrets(),
		Hosts:   hosts,
		Output:  out.readLine,
	})

	// A plan that is used up refuses the request and still reports its limits.
	limits := out.agentResult().Limits
	if len(limits) > 0 {
		return limits, nil
	}

	if err := c.explain(out, err); err != nil {
		return nil, fmt.Errorf("asking for the plan's limits: %w", err)
	}

	return nil, fmt.Errorf("asking for the plan's limits: claude did not report any")
}

func (c *Claude) secrets() map[string]string {
	return map[string]string{credentialVariables[c.options.Auth]: c.options.Credential}
}

func (c *Claude) reviewCommand(task agent.Task) []string {
	args := command(c.options.Model,
		"--tools", "Read,Grep,Glob", "--add-dir", agent.InputsDir, "--json-schema", string(task.Schema))

	if c.options.Effort != "" {
		args = append(args, "--effort", c.options.Effort)
	}

	return args
}

// command returns the command line that all runs share: the prompt comes from stdin, and nothing in the checkout can
// configure Claude Code.
func command(model string, args ...string) []string {
	shared := []string{
		"claude", "--print", "--restricted", "--strict-mcp-config", "--no-session-persistence",
		"--output-format", "stream-json", "--verbose", "--model", model,
	}

	return append(shared, args...)
}
