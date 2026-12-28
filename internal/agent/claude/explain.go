package claude

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/container"
)

// explain turns the end of a run into an error that says what to do, or nil when it succeeded. The error of the
// container matters only without a complete result.
func (c *Claude) explain(out *stream, err error) error {
	var exit *container.ExitError

	isOutOfTime := errors.Is(err, context.DeadlineExceeded)

	switch {
	case errors.Is(err, errPaidCredits):
		return c.explainCredits(out)
	case isOutOfTime && len(out.result.StructuredOutput) == 0:
		// An interrupted run can call itself a success.
		return agent.OutOfTime("claude", err)
	case out.finished && !out.result.IsError && out.result.Subtype == "success":
		return nil
	case isOutOfTime:
		return agent.OutOfTime("claude", err)
	case errors.As(err, &exit) && !exit.OutOfMemory:
		if out.finished {
			return c.explainResult(out)
		}

		return fmt.Errorf(
			"claude stopped without a result (exit code %d): %s",
			exit.Code,
			agent.ExcerptEnd(exit.Stderr),
		)
	case err != nil:
		return err
	case out.finished:
		return c.explainResult(out)
	default:
		return errors.New("claude stopped without a result; try again")
	}
}

// explainCredits is for a run that the plan does not cover, although Claude Code would go on.
func (c *Claude) explainCredits(out *stream) error {
	if resetsAt, reached := out.planResetsAt(); reached {
		return &agent.PlanLimitError{
			ResetsAt: resetsAt,
			Detail:   "stopped, because claude started to use paid credits",
		}
	}

	return fmt.Errorf("stopped, because the plan does not include model %q and claude started to use paid credits for "+
		"it; choose another model, or use an API key", c.options.Model)
}

func (c *Claude) explainResult(out *stream) error {
	detail := agent.Excerpt(cmp.Or(out.result.Text, strings.Join(out.result.Errors, "; "), out.result.Subtype))

	switch {
	case out.result.Subtype == "error_max_structured_output_retries":
		return errors.New(
			"claude's answer did not have the requested format after several attempts; try again, or use " +
				"a stronger model",
		)
	case out.result.EndedBy == "prompt_too_long":
		return fmt.Errorf("the task is too large for model %q: %s", c.options.Model, detail)
	case out.errorKind == "authentication_failed":
		return c.explainLogin(detail)
	case out.errorKind == "billing_error":
		return agent.Rejected("the account has no credit left at Anthropic; add some there: %s", detail)
	case out.errorKind == "model_not_found":
		return fmt.Errorf("claude has no model %q, or your account may not use it; change the reviewer's model",
			c.options.Model)
	case out.errorKind == "rate_limit":
		return c.explainRateLimit(out, detail)
	case out.errorKind == "overloaded", out.errorKind == "server_error", out.result.APIStatus >= 500:
		return agent.Unavailable(
			"claude is overloaded or has an outage; try again later and see https://status.claude.com: %s",
			detail,
		)
	default:
		return fmt.Errorf("claude failed: %s", detail)
	}
}

func (c *Claude) explainLogin(detail string) error {
	if c.options.Auth == agent.AuthAPIKey {
		return agent.Rejected(
			"claude did not accept the API key; check it on https://platform.claude.com/settings/keys: %s",
			detail,
		)
	}

	return agent.Rejected(
		`claude did not accept the token; run "lgta login claude", or without a token_file, create one with `+
			`"claude setup-token": %s`,
		detail,
	)
}

func (c *Claude) explainRateLimit(out *stream, detail string) error {
	resetsAt, reached := out.planResetsAt()
	if c.options.Auth == agent.AuthSubscription && (reached || strings.Contains(detail, "You've hit your")) {
		return &agent.PlanLimitError{ResetsAt: resetsAt, Detail: detail}
	}

	return agent.Unavailable("claude gets too many requests right now; try again in a few minutes: %s", detail)
}
