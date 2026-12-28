package pi

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"regexp"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/container"
)

// Every provider words its errors differently, and pi passes them on as text, mostly with the HTTP status.
var (
	httpStatus = regexp.MustCompile(`(?:^|error \(|"code":\s*)([45]\d\d)\b`)

	noCredit = regexp.MustCompile(`(?i)insufficient.?(balance|quota|credit|funds)|credit balance|available credits|` +
		`exceeded your current quota|spending limit`)
	rateLimited = regexp.MustCompile(`(?i)rate.?limit|too many requests`)
	tooLarge    = regexp.MustCompile(`(?i)context.?(length|window|size)|prompt.{0,10} too long|prompt length|` +
		`too many tokens|token limit|input token count|request_too_large|length of the messages|input length|` +
		`input is too long`)
	unknownModel = regexp.MustCompile(`(?i)model.{0,80}(not (found|exist|supported)|does not exist)|` +
		`supported api model names|(not a valid|invalid|unknown|no such) model|model_not_found`)
	invalidKey = regexp.MustCompile(
		`(?i)(invalid|incorrect).{0,10}api.?key|api key not valid|authentication|unauthorized`,
	)
	unavailable = regexp.MustCompile(`(?i)overloaded|unavailable|high demand|at capacity|busy|server.?error`)
	unreachable = regexp.MustCompile(`(?i)connection|fetch failed|network|socket|timed? ?out|ENOTFOUND|EAI_AGAIN|` +
		`ECONN|terminated`)
)

// explain turns the end of a run into an error that says what to do, or nil when it succeeded. The error of the
// container matters only without a complete answer.
func (p *Pi) explain(out *stream, err error) error {
	var exit *container.ExitError

	switch {
	case errors.Is(err, context.DeadlineExceeded) && out.finished && out.last.StopReason == "stop":
		return nil // the time ran out while pi was already exiting
	case err == nil || errors.As(err, &exit) && !exit.OutOfMemory:
		if out.finished && out.last.StopReason != "" {
			return p.explainAnswer(out.last)
		}

		if exit == nil {
			return errors.New("pi stopped without an answer; try again")
		}

		return fmt.Errorf("pi stopped without an answer (exit code %d): %s", exit.Code, agent.ExcerptEnd(exit.Stderr))
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("pi did not finish in time; raise review.reviewer_timeout, or use a faster model or a lower "+
			"effort: %w", err)
	default:
		return err
	}
}

func (p *Pi) explainAnswer(answer message) error {
	switch answer.StopReason {
	case "stop":
		return nil
	case "length":
		return fmt.Errorf(
			"the answer was cut off, because model %q reached the limit for its output; use a lower effort "+
				"or another model",
			p.options.Model,
		)
	default:
		return p.explainError(cmp.Or(answer.ErrorMessage, answer.StopReason))
	}
}

// explainError gives the advice for an error of the provider. The more specific errors come first: a key without credit
// can also give the status of a rate limit, and a rate limit can also name the number of tokens.
func (p *Pi) explainError(message string) error {
	status := ""
	if found := httpStatus.FindStringSubmatch(message); found != nil {
		status = found[1]
	}

	detail := agent.Excerpt(message)

	switch {
	case status == "402" || noCredit.MatchString(message):
		return agent.Rejected("the API key has no credit or quota left at %s; add some there: %s", p.provider, detail)
	case status == "429" || rateLimited.MatchString(message):
		return agent.Unavailable(
			"%s gets too many requests right now; try again in a few minutes: %s",
			p.provider,
			detail,
		)
	case status == "413" || tooLarge.MatchString(message):
		return fmt.Errorf("the task is too large for model %q: %s", p.options.Model, detail)
	case status == "404" || unknownModel.MatchString(message):
		return fmt.Errorf("%s has no model %q, or your account may not use it; change the reviewer's model: %s",
			p.provider, p.options.Model, detail)
	case status == "401" || status == "403" || invalidKey.MatchString(message):
		return agent.Rejected(
			"%s did not accept the API key; check the one that the reviewer's key_file, key_env or key_command gives: "+
				"%s",
			p.provider,
			detail,
		)
	case status >= "500" || unavailable.MatchString(message):
		return agent.Unavailable("%s is overloaded or has an outage; try again later: %s", p.provider, detail)
	case unreachable.MatchString(message):
		return agent.Unavailable(
			"pi lost the connection to %s; check the network and try again: %s",
			p.provider,
			detail,
		)
	default:
		return fmt.Errorf("pi failed: %s", detail)
	}
}
