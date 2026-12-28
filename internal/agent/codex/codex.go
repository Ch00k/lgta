// Package codex runs OpenAI's Codex as an agent.
package codex

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/container"
)

// efforts are the levels that the pinned version knows. It sends any other to the model as it is.
var efforts = []string{"none", "minimal", "low", "medium", "high", "xhigh", "max", "ultra", "persistent"}

// settings are options that all runs share. They switch off what a review does not need, and most of all what reaches
// other servers or starts programs.
var settings = []string{
	"--disable", "apps",
	"--disable", "plugins",
	"--disable", "hooks",
	"--disable", "skill_mcp_dependency_install",
	"--disable", "image_generation",
	"--disable", "browser_use",
	"--disable", "in_app_browser",
	"--disable", "computer_use",
	"--disable", "goals",
	"--config", "analytics.enabled=false",
	"--config", "feedback.enabled=false",
	"--config", "check_for_update_on_startup=false",
}

const (
	// schemaPath is where Codex reads the schema of the answer. It takes only a file.
	schemaPath = "/tmp/answer.schema.json"
	// withSchema is a shell script that writes its first argument to the schema's file and runs the others.
	withSchema = `printf %s "$1" >` + schemaPath + ` && shift && exec "$@"`
	// untrusted keeps Codex from loading settings, hooks and MCP servers from the checkout. Without its own sandbox it
	// would otherwise trust its working directory.
	untrusted = `projects={"` + agent.CheckoutDir + `"={trust_level="untrusted"}}`

	keyVariable = "CODEX_API_KEY"

	// signInHost signs the user in and renews the login.
	signInHost = "auth.openai.com"
	// planHost has the models and the limits of a ChatGPT plan.
	planHost = "chatgpt.com"
	// keyHost has the models for an API key.
	keyHost = "api.openai.com"
)

// Options are how Codex runs.
type Options struct {
	Model  string
	Effort string // empty leaves the choice to Codex
	Auth   agent.Auth
	APIKey string // for agent.AuthAPIKey
	Login  *Login // for agent.AuthSubscription
}

// runner is the part of container.Runner that Codex needs.
type runner interface {
	Run(ctx context.Context, task container.Task) error
	RemoveMarked(ctx context.Context, mark string) error
	Report(format string, args ...any)
}

// Codex is an agent.Agent that runs Codex.
type Codex struct {
	runner  runner
	options Options
}

// New checks the options and returns the agent.
func New(runner runner, options Options) (*Codex, error) {
	if options.Effort != "" && !slices.Contains(efforts, options.Effort) {
		return nil, fmt.Errorf("codex has no effort %q; use %s", options.Effort, strings.Join(efforts, ", "))
	}

	switch {
	case options.Auth == agent.AuthAPIKey && options.APIKey != "":
	case options.Auth == agent.AuthSubscription && options.Login != nil:
		if _, err := options.Login.read(); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("codex needs a login or an API key")
	}

	return &Codex{runner: runner, options: options}, nil
}

// Run implements agent.Agent. On a subscription it first waits until no other run uses the login. The Result has limits
// only when the plan is used up, because Codex does not report them with a run.
func (c *Codex) Run(ctx context.Context, task agent.Task) (agent.Result, error) {
	var result agent.Result

	err := c.withAccess(ctx, func(access access) error {
		var err error

		result, err = c.review(ctx, access, task)

		var used *agent.PlanLimitError
		if errors.As(err, &used) && ctx.Err() == nil {
			// Codex names the time only in the time zone of the container. The error is just less exact without.
			result.Limits, _ = c.askLimits(ctx, access)
			used.ResetsAt = resetsAt(result.Limits)
		}

		return err
	})

	return result, err
}

func (c *Codex) review(ctx context.Context, access access, task agent.Task) (agent.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, task.Timeout)
	defer cancel()

	out := &stream{}

	err := c.runner.Run(ctx, access.task(container.Task{
		Command: c.reviewCommand(task),
		Stdin:   task.Prompt,
		Dir:     agent.CheckoutDir,
		Mounts: []container.Mount{
			{Source: task.Checkout, Target: agent.CheckoutDir},
			{Source: task.Inputs, Target: agent.InputsDir},
		},
		Output: func(line []byte) error {
			err := out.readLine(line)
			task.Report(agent.Progress{Usage: out.agentResult().Usage, Steps: out.takeSteps()})

			return err
		},
	}))
	if err := c.explain(out, err); err != nil {
		return out.agentResult(), err
	}

	result := out.agentResult()
	if result.Output == nil {
		return result, fmt.Errorf(
			"codex did not answer in the requested format; it said: %s",
			agent.Excerpt(out.answer),
		)
	}

	return result, nil
}

func (c *Codex) reviewCommand(task agent.Task) []string {
	command := []string{
		"sh", "-c", withSchema, "sh", string(task.Schema),
		"codex", "exec", "--json", "--output-schema", schemaPath, "--model", c.options.Model,
		// The container is the sandbox. Codex's own does not work in one without privileges.
		"--dangerously-bypass-approvals-and-sandbox",
		"--ephemeral", "--ignore-user-config", "--ignore-rules", "--skip-git-repo-check", "--no-subagents",
		"--web-search", "disabled", "--config", untrusted,
	}

	if c.options.Effort != "" {
		command = append(command, "--effort", c.options.Effort)
	}

	return append(command, settings...)
}

// access is how a run signs in to OpenAI.
type access struct {
	mark    string            // of the container
	hosts   []string          // that it can reach
	mounts  []container.Mount // with the login
	env     map[string]string
	secrets map[string]string
	hidden  func() []string // the credentials in the login, or nil without one
}

// withAccess calls use with the credential of the reviewer, and on a subscription only while no other run has it.
func (c *Codex) withAccess(ctx context.Context, use func(access) error) error {
	if c.options.Auth == agent.AuthAPIKey {
		return use(access{hosts: []string{keyHost}, secrets: map[string]string{keyVariable: c.options.APIKey}})
	}

	return c.options.Login.lend(ctx, c.runner, use)
}

// task adds the access to a task.
func (a access) task(task container.Task) container.Task {
	task.Mark = a.mark
	task.Hosts = a.hosts
	task.Mounts = append(task.Mounts, a.mounts...)
	task.Secrets = a.secrets
	task.Hidden = a.hidden

	// Its databases are of no use after the run.
	task.Env = map[string]string{"CODEX_SQLITE_HOME": "/tmp"}
	maps.Copy(task.Env, a.env)

	return task
}
