package codex

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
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
	limitsRequest = `{"id":2,"method":"account/rateLimits/read"}` + "\n"
	// renewRequest renews the login. The answer comes once the new one is saved, and also when that failed.
	renewRequest = `{"id":3,"method":"account/read","params":{"refreshToken":true}}` + "\n"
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

	input, requests := io.Pipe()
	defer func() { _ = requests.Close() }()

	// Nothing reads a request any more once the server has ended, and Output may not wait for that.
	send := func(request string) {
		go func() { _, _ = io.WriteString(requests, request) }()
	}

	var (
		answer  serverAnswer
		renewed bool
	)

	err := c.runner.Run(ctx, access.task(container.Task{
		Command: append([]string{"codex", "app-server"}, settings...),
		Stdin:   startRequest + limitsRequest,
		Input:   input,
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
			case message.ID == limitsID && !renewed && isAboutLogin(withStatus(message.Error.Message)):
				renewed = true

				send(renewRequest)

				return nil
			// If the renewal failed, OpenAI rejects the login again.
			case message.ID == accountID:
				send(limitsRequest)
				return nil
			// The answer to the first request matters only when it is an error.
			case message.ID != limitsID && message.Error.Message == "":
				return nil
			}

			answer = message

			return errAnswered
		},
	}))

	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return nil, fmt.Errorf("codex did not answer in time; try again later: %w", err)
	case !errors.Is(err, errAnswered):
		return nil, c.explain(&stream{}, err)
	case answer.Error.Message != "":
		return nil, c.explainFailure(answer.Error.Message)
	}

	limits := answer.limits()
	if len(limits) == 0 {
		return nil, errors.New("codex did not report any")
	}

	return limits, nil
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
