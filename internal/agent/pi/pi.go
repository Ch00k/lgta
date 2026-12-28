// Package pi runs pi as an agent, which gives access to models of many providers with an API key.
package pi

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

// efforts are the thinking levels of the pinned version. It warns about any other and uses its default.
var efforts = []string{"off", "minimal", "low", "medium", "high", "xhigh", "max"}

// providerAccess is what pi needs for the models of one provider.
type providerAccess struct {
	keyVariable string // the environment variable for the API key
	host        string // of the API, which is the same for all models that the pinned version knows
}

// providers are those that need nothing but an API key.
var providers = map[string]providerAccess{ //nolint:gosec // these are names, not keys
	"ant-ling":                      {"ANT_LING_API_KEY", "api.ant-ling.com"},
	"anthropic":                     {"ANTHROPIC_API_KEY", "api.anthropic.com"},
	"baseten":                       {"BASETEN_API_KEY", "inference.baseten.co"},
	"cerebras":                      {"CEREBRAS_API_KEY", "api.cerebras.ai"},
	"deepseek":                      {"DEEPSEEK_API_KEY", "api.deepseek.com"},
	"fireworks":                     {"FIREWORKS_API_KEY", "api.fireworks.ai"},
	"google":                        {"GEMINI_API_KEY", "generativelanguage.googleapis.com"},
	"groq":                          {"GROQ_API_KEY", "api.groq.com"},
	"huggingface":                   {"HF_TOKEN", "router.huggingface.co"},
	"kimi-coding":                   {"KIMI_API_KEY", "api.kimi.com"},
	"meta":                          {"META_API_KEY", "api.meta.ai"},
	"minimax":                       {"MINIMAX_API_KEY", "api.minimax.io"},
	"minimax-cn":                    {"MINIMAX_CN_API_KEY", "api.minimaxi.com"},
	"mistral":                       {"MISTRAL_API_KEY", "api.mistral.ai"},
	"moonshotai":                    {"MOONSHOT_API_KEY", "api.moonshot.ai"},
	"moonshotai-cn":                 {"MOONSHOT_API_KEY", "api.moonshot.cn"},
	"nvidia":                        {"NVIDIA_API_KEY", "integrate.api.nvidia.com"},
	"openai":                        {"OPENAI_API_KEY", "api.openai.com"},
	"opencode":                      {"OPENCODE_API_KEY", "opencode.ai"},
	"opencode-go":                   {"OPENCODE_API_KEY", "opencode.ai"},
	"openrouter":                    {"OPENROUTER_API_KEY", "openrouter.ai"},
	"qwen-token-plan":               {"QWEN_TOKEN_PLAN_TEAM_API_KEY", "token-plan.maas.qwencloudapi.com"},
	"qwen-token-plan-cn":            {"QWEN_TOKEN_PLAN_TEAM_CN_API_KEY", "token-plan.maas.qianwenaiapi.com"},
	"qwen-token-plan-individual":    {"QWEN_TOKEN_PLAN_INDIVIDUAL_API_KEY", "token-plan.maas.qwencloudapi.com"},
	"qwen-token-plan-individual-cn": {"QWEN_TOKEN_PLAN_INDIVIDUAL_CN_API_KEY", "token-plan.maas.qianwenaiapi.com"},
	"radius":                        {"RADIUS_API_KEY", "radius.pi.dev"},
	"together":                      {"TOGETHER_API_KEY", "api.together.ai"},
	"vercel-ai-gateway":             {"AI_GATEWAY_API_KEY", "ai-gateway.vercel.sh"},
	"xai":                           {"XAI_API_KEY", "api.x.ai"},
	"xiaomi":                        {"XIAOMI_API_KEY", "api.xiaomimimo.com"},
	"xiaomi-token-plan-ams":         {"XIAOMI_TOKEN_PLAN_AMS_API_KEY", "token-plan-ams.xiaomimimo.com"},
	"xiaomi-token-plan-cn":          {"XIAOMI_TOKEN_PLAN_CN_API_KEY", "token-plan-cn.xiaomimimo.com"},
	"xiaomi-token-plan-sgp":         {"XIAOMI_TOKEN_PLAN_SGP_API_KEY", "token-plan-sgp.xiaomimimo.com"},
	"zai":                           {"ZAI_API_KEY", "api.z.ai"},
	"zai-coding-cn":                 {"ZAI_CODING_CN_API_KEY", "open.bigmodel.cn"},
}

// needMoreThanKey are the providers that also need an address, an account or a region.
var needMoreThanKey = []string{
	"amazon-bedrock", "azure", "cloudflare-ai-gateway", "cloudflare-workers-ai", "google-vertex",
}

// Options are how pi runs.
type Options struct {
	Model      string // the provider and its model, such as "deepseek/deepseek-flash"
	Effort     string // empty leaves the choice to pi
	Credential string // the API key of the provider
}

// runner is the part of container.Runner that Pi needs.
type runner interface {
	Run(ctx context.Context, task container.Task) error
}

// Pi is an agent.Agent that runs pi.
type Pi struct {
	runner   runner
	options  Options
	provider string
}

// New checks the options and returns the agent.
func New(runner runner, options Options) (*Pi, error) {
	if options.Effort != "" && !slices.Contains(efforts, options.Effort) {
		return nil, fmt.Errorf("pi has no effort %q; use %s", options.Effort, strings.Join(efforts, ", "))
	}

	if _, err := KeyVariable(options.Model); err != nil {
		return nil, err
	}

	if options.Credential == "" {
		return nil, errors.New("pi needs an API key")
	}

	provider := Provider(options.Model)

	return &Pi{runner: runner, options: options, provider: provider}, nil
}

// Provider returns the provider in the name of a model.
func Provider(model string) string {
	provider, _, _ := strings.Cut(model, "/")
	return provider
}

// KeyVariable returns the environment variable that pi itself reads the API key for the model from. It fails when a key
// is not enough for the model's provider.
func KeyVariable(model string) (string, error) {
	provider := Provider(model)

	if slices.Contains(needMoreThanKey, provider) {
		return "", fmt.Errorf(
			"pi needs more than an API key for the provider %q, which is not supported; use a model "+
				"of another provider, such as openrouter",
			provider,
		)
	}

	access, found := providers[provider]
	if !found {
		return "", fmt.Errorf("pi has no provider %q that takes an API key; begin the model with one of %s", provider,
			strings.Join(slices.Sorted(maps.Keys(providers)), ", "))
	}

	return access.keyVariable, nil
}

// Limits implements agent.Agent. An API key has none.
func (p *Pi) Limits(context.Context) ([]agent.Limit, error) {
	return nil, nil
}

// Run implements agent.Agent. pi cannot enforce a schema, so an answer that does not follow it gets one more run, which
// carries out the whole task again: a run that only corrects the form could turn an unfinished answer into an empty one.
// If only entries of a list are wrong in the second answer too, checking them is left to the caller. The same goes for
// such a first answer when the second run fails or its answer is wrong as a whole.
func (p *Pi) Run(ctx context.Context, task agent.Task) (agent.Result, error) {
	ctx, cancel := context.WithTimeout(ctx, task.Timeout)
	defer cancel()

	wanted, err := newAnswerForm(task.Schema)
	if err != nil {
		return agent.Result{}, err
	}

	task.Prompt += wanted.instructions()

	first, err := p.runOnce(ctx, task, agent.Usage{})
	if err != nil {
		return agent.Result{Model: first.usedModel, Usage: first.totalUsage()}, err
	}

	firstOutput, refusal := wanted.read(first.last.text())
	if refusal == nil {
		return agent.Result{Output: firstOutput, Model: first.usedModel, Usage: first.totalUsage()}, nil
	}

	task.Report(agent.Progress{Usage: first.totalUsage(), AskedAgain: true})

	task.Prompt += repairInstructions(first.last.text(), refusal)

	second, err := p.runOnce(ctx, task, first.totalUsage())
	if err != nil {
		return agent.Result{Output: firstOutput, Model: first.usedModel, Usage: second.totalUsage()}, err
	}

	model := second.usedModel

	output, refusal := wanted.read(second.last.text())
	if output == nil {
		output, model = firstOutput, first.usedModel
		err = fmt.Errorf(
			"pi did not answer in the requested format, also when asked again (%s); use a stronger model; "+
				"it said: %s",
			agent.Excerpt(refusal.Error()),
			agent.Excerpt(second.last.text()),
		)
	}

	return agent.Result{Output: output, Model: model, Usage: second.totalUsage()}, err
}

// runOnce runs pi until its last message. The usage so far is included in what the stream counts.
func (p *Pi) runOnce(ctx context.Context, task agent.Task, usage agent.Usage) (*stream, error) {
	out := &stream{model: p.options.Model, effort: p.options.Effort, usage: usage}

	err := p.runner.Run(ctx, container.Task{
		Command: p.command(),
		Stdin:   task.Prompt,
		Dir:     agent.CheckoutDir,
		Mounts: []container.Mount{
			{Source: task.Checkout, Target: agent.CheckoutDir},
			{Source: task.Inputs, Target: agent.InputsDir},
		},
		Secrets: map[string]string{providers[p.provider].keyVariable: p.options.Credential},
		Hosts:   []string{providers[p.provider].host},
		Output: func(line []byte) error {
			err := out.readLine(line)
			task.Report(agent.Progress{Usage: out.totalUsage(), Steps: out.takeSteps()})

			return err
		},
	})

	return out, p.explain(out, err)
}

// command returns the command line, which reads the prompt from stdin. Nothing in the checkout can configure pi: only
// AGENTS.md and CLAUDE.md count, which have the target branch's version there.
func (p *Pi) command() []string {
	args := []string{
		"pi", "--mode", "json", "--no-session", "--offline",
		"--no-approve", "--no-extensions", "--no-mcp", "--no-skills", "--no-prompt-templates", "--no-themes",
		"--tools", "read,grep,find,ls", "--model", p.options.Model,
	}

	if p.options.Effort != "" {
		args = append(args, "--thinking", p.options.Effort)
	}

	return args
}
