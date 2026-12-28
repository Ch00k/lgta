package codex

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/container"
)

// retryTime is the end of Codex's message about a used-up plan. The time is that of the container's zone, so it would
// contradict the real one.
var retryTime = regexp.MustCompile(`(?i),?( or)? try again at .*$`)

// limitsFailure matches Codex's message when ChatGPT does not tell the limits. Behind the status is the whole answer, which
// can have any text.
var limitsFailure = regexp.MustCompile(`(?s)^failed to fetch codex rate limits: [A-Z]+ \S+ failed: (\d{3}) .*$`)

// explain turns the end of a run into an error that says what to do, or nil when the model has answered. The error of
// the container matters only without an answer.
func (c *Codex) explain(out *stream, err error) error {
	var exit *container.ExitError

	switch {
	case errors.Is(err, errOtherModel):
		return fmt.Errorf("stopped, because OpenAI answers with another model than %q; choose another model for the "+
			"reviewer, or try again later: %s", c.options.Model, agent.Excerpt(out.otherwise))
	case out.finished:
		return nil
	case errors.Is(err, context.DeadlineExceeded):
		return agent.OutOfTime("codex", err)
	case err != nil && !errors.As(err, &exit), exit != nil && exit.OutOfMemory:
		return err
	case out.failure != "":
		return c.explainFailure(out.failure)
	case exit != nil && isAboutLogin(exit.Stderr):
		return c.explainLogin(agent.ExcerptEnd(exit.Stderr))
	case exit != nil:
		return fmt.Errorf(
			"codex stopped without an answer (exit code %d): %s",
			exit.Code,
			agent.ExcerptEnd(exit.Stderr),
		)
	default:
		return errors.New("codex stopped without an answer; try again")
	}
}

// explainFailure recognises Codex's own texts, because it reports no kind of error with them.
func (c *Codex) explainFailure(message string) error {
	detail := agent.Excerpt(message)
	message = withStatus(message)

	switch {
	case contains(message, "hit your usage limit"):
		return &agent.PlanLimitError{Detail: retryTime.ReplaceAllString(detail, "")}
	case contains(message, "quota exceeded"),
		startsWith(message, "your workspace is out of credits", "you hit your spend cap set",
			"your api key has reached its spend limit", "your api project has reached its spend limit",
			"your api organization has reached its spend limit", "you've reached your spend limit"):
		return agent.Rejected("the account has no credit or quota left at OpenAI; add some there: %s", detail)
	case isAboutLogin(message):
		return c.explainLogin(detail)
	case contains(message, "context window"):
		return fmt.Errorf("the task is too large for model %q: %s", c.options.Model, detail)
	case contains(message, "model_not_found", "does not exist", "is not supported when using codex"):
		return fmt.Errorf("codex has no model %q, or your account may not use it; change the reviewer's model: %s",
			c.options.Model, detail)
	case contains(message, "status 429", "status: 429", "rate limit exceeded"):
		return agent.Unavailable("codex gets too many requests right now; try again in a few minutes: %s", detail)
	case contains(message, "at capacity", "high demand", "status 5", "status: 5"),
		startsWith(message, "workspace routing discovery failed", "workspace routing discovery timed out"):
		return agent.Unavailable(
			"OpenAI is overloaded or has an outage; try again later and see https://status.openai.com: %s",
			detail,
		)
	// After an answer that was refused or cut off, Codex speaks of a disconnected stream too. That can be due to the task.
	case contains(message, "stream disconnected", "connection failed", "error sending request") &&
		!contains(message, "incomplete response"):
		return agent.Unavailable("codex lost the connection to OpenAI; check the network and try again: %s", detail)
	default:
		return fmt.Errorf("codex failed: %s", detail)
	}
}

// withStatus leaves only the status of a failure to tell the limits.
func withStatus(message string) string { return limitsFailure.ReplaceAllString(message, "status $1") }

func isAboutLogin(message string) bool {
	return contains(message, "not logged in", "token could not be refreshed", "status 401", "status: 401",
		"authentication required") || startsWith(message, "workspace routing discovery unauthorized")
}

func (c *Codex) explainLogin(detail string) error {
	if c.options.Auth == agent.AuthAPIKey {
		return agent.Rejected(
			"codex did not accept the API key; check it on https://platform.openai.com/api-keys: %s",
			detail,
		)
	}

	return agent.Rejected("the Codex login does not work any more; %s: %s", c.options.Login.advice(), detail)
}

// startsWith reports whether the text starts with one of these beginnings, which are in lower case. Unlike contains, it
// does not find what a message quotes.
func startsWith(text string, beginnings ...string) bool {
	text = strings.ToLower(text)

	return slices.ContainsFunc(beginnings, func(beginning string) bool { return strings.HasPrefix(text, beginning) })
}

// contains reports whether the text has one of the parts, which are in lower case.
func contains(text string, parts ...string) bool {
	text = strings.ToLower(text)

	for _, part := range parts {
		if strings.Contains(text, part) {
			return true
		}
	}

	return false
}
