package codex

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/container"
)

const (
	limitsID  = 2
	accountID = 3

	// These requests go to "codex app-server", one message per line.
	startRequest = `{"id":1,"method":"initialize","params":{"clientInfo":{"name":"lgta","version":"1"}}}` + "\n" +
		`{"method":"initialized"}` + "\n"
	// limitsRequest asks for the limits, and for the account to know when the server is done with the login: it can renew
	// it on its own when OpenAI rejects it.
	limitsRequest = startRequest +
		`{"id":2,"method":"account/rateLimits/read"}` + "\n" +
		`{"id":3,"method":"account/read","params":{"refreshToken":false}}` + "\n"
	// renewRequest renews the login. The answer comes once the new one is saved, and also when that failed.
	renewRequest = startRequest +
		`{"id":3,"method":"account/read","params":{"refreshToken":true}}` + "\n"
)

// errAnswered ends the server once it has answered.
var errAnswered = errors.New("codex has answered")

// serverAnswer is a message of the server, with the limits when it answers the request for them.
type serverAnswer struct {
	ID     int64   `json:"id"`
	Method string  `json:"method"` // only on the server's own requests and notifications
	Error  failure `json:"error"`
	Result struct {
		RateLimits struct {
			Primary   *limitWindow `json:"primary"`
			Secondary *limitWindow `json:"secondary"`
		} `json:"rateLimits"`
	} `json:"result"`
}

type limitWindow struct {
	UsedPercent float64 `json:"usedPercent"`
	Minutes     int64   `json:"windowDurationMins"` // 0 when unknown
	ResetsAt    int64   `json:"resetsAt"`           // Unix time in seconds, or 0 when unknown
}

// Limits implements agent.Agent. Asking costs nothing. While another run uses the login, it waits.
func (c *Codex) Limits(ctx context.Context) ([]agent.Limit, error) {
	if c.options.Auth != agent.AuthSubscription {
		return nil, nil
	}

	var limits []agent.Limit

	err := c.withAccess(ctx, func(access access) error {
		var err error

		limits, err = c.askLimits(ctx, access)

		return err
	})
	if err != nil {
		return nil, fmt.Errorf("asking for the plan's limits: %w", err)
	}

	return limits, nil
}

// askLimits asks for the limits. For them Codex does not renew a login that OpenAI rejects, as it does during a review, so
// lgta has it renewed and asks once more. OpenAI can end a login early, for example when the plan changes.
func (c *Codex) askLimits(ctx context.Context, access access) ([]agent.Limit, error) {
	ctx, cancel := context.WithTimeout(ctx, agent.LimitsTimeout)
	defer cancel()

	limits, err := c.requestLimits(ctx, access)

	if unavailable, ok := errors.AsType[*agent.UnavailableError](err); !ok || !unavailable.Rejected {
		return limits, err
	}

	if c.askServer(ctx, access, renewRequest, func(answer serverAnswer) bool { return answer.ID == accountID }) != nil {
		return nil, err // which says to sign in again
	}

	return c.requestLimits(ctx, access)
}

func (c *Codex) requestLimits(ctx context.Context, access access) ([]agent.Limit, error) {
	var (
		answer     serverAnswer
		hasAccount bool
	)

	err := c.askServer(ctx, access, limitsRequest, func(message serverAnswer) bool {
		if message.ID == accountID {
			hasAccount = true
		} else {
			answer = message
		}

		// A login that OpenAI rejects may be renewed right now. Stopping the server then would lose the new one, and the
		// old one works only once.
		return answer.ID == limitsID && (answer.Error.Message == "" || hasAccount)
	})

	switch {
	case answer.Error.Message != "":
		return nil, c.explainFailure(answer.Error.Message)
	case err != nil:
		return nil, err
	}

	limits := answer.limits()
	if len(limits) == 0 {
		return nil, errors.New("codex did not report any")
	}

	return limits, nil
}

// askServer sends the request to a server of its own and passes on the answers until one is the last.
func (c *Codex) askServer(ctx context.Context, access access, request string, isLast func(serverAnswer) bool) error {
	var refused string

	err := c.runner.Run(ctx, access.task(container.Task{
		Command: append([]string{"codex", "app-server"}, settings...),
		Stdin:   request,
		// The server drops a request that is still open when its input ends.
		HoldStdin: true,
		Output: func(line []byte) error {
			var message serverAnswer
			if err := json.Unmarshal(line, &message, jsontext.AllowInvalidUTF8(true)); err != nil {
				return nil //nolint:nilerr // not a message; without the answer the run fails
			}

			switch {
			case message.Method != "":
				return nil
			case message.ID == limitsID, message.ID == accountID:
				if !isLast(message) {
					return nil
				}
			// The answer to the first request matters only when it is an error.
			case message.Error.Message == "":
				return nil
			default:
				refused = message.Error.Message
			}

			return errAnswered
		},
	}))

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return fmt.Errorf("codex did not answer in time; try again later: %w", err)
	case !errors.Is(err, errAnswered):
		return c.explain(&stream{}, err)
	case refused != "":
		return c.explainFailure(refused)
	}

	return nil
}

func (a *serverAnswer) limits() []agent.Limit {
	var limits []agent.Limit

	add := func(window *limitWindow, usual time.Duration) {
		if window == nil {
			return
		}

		limit := agent.Limit{Window: usual, UsedPercent: min(max(window.UsedPercent, 0), 100)}

		if window.Minutes > 0 {
			limit.Window = time.Duration(window.Minutes) * time.Minute
		}

		if window.ResetsAt > 0 {
			limit.ResetsAt = time.Unix(window.ResetsAt, 0)
		}

		limits = append(limits, limit)
	}

	add(a.Result.RateLimits.Primary, 5*time.Hour)
	add(a.Result.RateLimits.Secondary, 7*24*time.Hour)

	return limits
}

// resetsAt returns when the plan can be used again, or the zero time when no limit is reached.
func resetsAt(limits []agent.Limit) time.Time {
	var latest time.Time

	for _, limit := range limits {
		if limit.UsedPercent >= 100 && limit.ResetsAt.After(latest) {
			latest = limit.ResetsAt
		}
	}

	return latest
}
