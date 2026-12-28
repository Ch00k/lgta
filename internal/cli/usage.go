package cli

import (
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/review"
	"github.com/Ch00k/lgta/internal/store"
)

// usedBy is what a reviewer used in one role, as --json prints it.
type usedBy struct {
	Profile  *string    `json:"profile"` // the name of the profile; nil when it is not known
	Reviewer string     `json:"reviewer"`
	Role     agent.Role `json:"role"`
	Agent    agent.Kind `json:"agent"`
	Model    string     `json:"model"`
	Auth     agent.Auth `json:"auth"`
	Runs     int        `json:"runs"`
	Seconds  float64    `json:"seconds"`
	agent.Usage
	Unpriced int `json:"runs_without_cost"`
}

// usedInAll is what all reviewers used together. What a subscription covers is not money that was spent, so the two
// costs stay apart.
type usedInAll struct {
	Runs             int     `json:"runs"`
	Seconds          float64 `json:"seconds"`
	InputTokens      int64   `json:"input_tokens"`
	CacheReadTokens  int64   `json:"cache_read_tokens"`
	CacheWriteTokens int64   `json:"cache_write_tokens"`
	OutputTokens     int64   `json:"output_tokens"`
	KeysUSD          float64 `json:"api_key_cost_usd"`
	PlansUSD         float64 `json:"subscription_cost_usd"` // at API prices
	Unpriced         int     `json:"runs_without_cost"`
}

func usageCommand(opts *options) *cobra.Command {
	var (
		since  string
		asJSON bool
	)

	cmd := &cobra.Command{
		Use:   "usage",
		Short: "Show tokens and cost",
		Long:  `Show the tokens and cost of the reviews on this machine, by profile and reviewer.`,
		Args:  atMost(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			start, err := parseSince(since, time.Now())
			if err != nil {
				return misuseError{err}
			}

			file, err := opts.profilePath(cmd)
			if err != nil {
				return err
			}

			history, err := openStore(cmd.Context())
			if err != nil {
				return err
			}

			usages, err := history.UsageSince(cmd.Context(), start)
			if err := errors.Join(err, history.Close()); err != nil {
				return err
			}

			period := "since " + start.Format("2 January 2006 at 15:04")

			if file != "" {
				if usages, err = usageOf(file, usages, period); err != nil {
					return err
				}
			}

			if asJSON {
				return review.WriteJSON(cmd.OutOrStdout(), struct {
					Since     time.Time `json:"since"`
					Reviewers []usedBy  `json:"reviewers"`
					Total     usedInAll `json:"total"`
				}{start, listUsage(usages), addUsage(usages)})
			}

			var text strings.Builder

			if len(usages) == 0 {
				text.WriteString("Nothing was used " + period + ".\n")
			} else {
				text.WriteString("Used " + period + "\n\n")
				writeUsage(&text, usages)
			}

			_, err = cmd.OutOrStdout().Write([]byte(review.Printable(text.String())))

			return err
		},
	}

	cmd.Flags().StringVar(&since, "since", "30d", "count from a `date`, such as 2026-12-24, or a number of days ago")
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")

	return cmd
}

// usageOf returns the usages of the profile at the path. The file may be gone or broken, but if it is not there
// and has no usage either, its name is probably misspelled.
func usageOf(path string, usages []store.Usage, period string) ([]store.Usage, error) {
	name := config.Name(path)
	usages = slices.DeleteFunc(usages, func(u store.Usage) bool { return u.Profile != name })

	if _, err := os.Lstat(path); len(usages) == 0 && errors.Is(err, fs.ErrNotExist) {
		return nil, misuseError{fmt.Errorf(
			"there is no profile at %s, and no usage %s", path, period)}
	}

	return usages, nil
}

var daysPattern = regexp.MustCompile(`^(\d{1,5})d$`)

// parseSince reads a number of days before now, such as "7d", or a date.
func parseSince(text string, now time.Time) (time.Time, error) {
	if parts := daysPattern.FindStringSubmatch(text); parts != nil {
		days, _ := strconv.Atoi(parts[1]) // the pattern allows only numbers that fit

		return now.AddDate(0, 0, -days), nil
	}

	date, err := time.ParseInLocation(time.DateOnly, text, time.Local)
	if err != nil {
		return time.Time{}, fmt.Errorf(`--since %q must be like "7d" or "%s"`,
			text, now.Format(time.DateOnly))
	}

	if date.After(now) {
		return time.Time{}, fmt.Errorf("--since %s is in the future", text)
	}

	return date, nil
}

func listUsage(usages []store.Usage) []usedBy {
	list := make([]usedBy, len(usages))
	for i, u := range usages {
		list[i] = usedBy{
			Profile: orNull(
				u.Profile,
			),
			Reviewer: u.Reviewer,
			Role:     u.Role,
			Agent:    u.Agent,
			Model:    u.Model,
			Auth:     u.Auth,
			Runs:     u.Runs,
			Seconds:  u.Took.Round(time.Millisecond).Seconds(),
			Usage:    u.Usage,
			Unpriced: u.Unpriced,
		}
	}

	return list
}

func addUsage(usages []store.Usage) usedInAll {
	var (
		total usedInAll
		took  time.Duration
	)

	for _, u := range usages {
		total.Runs += u.Runs
		took += u.Took
		total.InputTokens += u.Usage.InputTokens
		total.CacheReadTokens += u.Usage.CacheReadTokens
		total.CacheWriteTokens += u.Usage.CacheWriteTokens
		total.OutputTokens += u.Usage.OutputTokens
		total.Unpriced += u.Unpriced

		cost := *cmp.Or(u.Usage.CostUSD, new(0.0))
		if u.Auth == agent.AuthSubscription {
			total.PlansUSD += cost
		} else {
			total.KeysUSD += cost
		}
	}

	total.Seconds = took.Round(time.Millisecond).Seconds()

	return total
}

// writeUsage prints a table of what the reviewers used, with a total.
func writeUsage(text *strings.Builder, usages []store.Usage) {
	total := addUsage(usages)
	table := tabwriter.NewWriter(text, 0, 0, 2, ' ', 0)

	// Writing to a strings.Builder cannot fail.
	row := func(cells ...string) { _, _ = fmt.Fprintln(table, strings.Join(cells, "\t")) }
	row("PROFILE", "REVIEWER", "MODEL", "PAID BY", "RUNS", "TIME", "TOKENS IN", "TOKENS OUT", "COST")

	for _, u := range usages {
		name := u.Reviewer
		if u.Role == agent.RoleJudge {
			name += " (judge)"
		}

		paidBy, cost := "API key", "unknown"
		if u.Usage.CostUSD != nil {
			cost = dollars(*u.Usage.CostUSD)
		}

		if u.Auth == agent.AuthSubscription {
			paidBy = "subscription"

			if u.Usage.CostUSD != nil {
				cost += " *"
			}
		}

		row(
			cmp.Or(u.Profile, "unknown"),
			name,
			u.Model,
			paidBy,
			strconv.Itoa(u.Runs),
			u.Took.Round(time.Second).String(),
			strconv.FormatInt(u.Usage.InputTokens+u.Usage.CacheReadTokens+u.Usage.CacheWriteTokens, 10),
			strconv.FormatInt(u.Usage.OutputTokens, 10),
			cost,
		)
	}

	cost := dollars(total.KeysUSD)

	switch {
	case total.PlansUSD > 0 && total.KeysUSD > 0:
		cost += " and " + dollars(total.PlansUSD) + " *"
	case total.PlansUSD > 0:
		cost = dollars(total.PlansUSD) + " *"
	}

	row("Total", "", "", "", strconv.Itoa(total.Runs),
		time.Duration(total.Seconds*float64(time.Second)).Round(time.Second).String(),
		strconv.FormatInt(total.InputTokens+total.CacheReadTokens+total.CacheWriteTokens, 10),
		strconv.FormatInt(total.OutputTokens, 10), cost)

	_ = table.Flush()

	if total.PlansUSD > 0 {
		text.WriteString("\n* Covered by the subscription. This is the API price.\n")
	}

	if total.Unpriced > 0 {
		fmt.Fprintf(text, "\nRuns that reported no cost: %d\n", total.Unpriced)
	}
}

func dollars(amount float64) string { return fmt.Sprintf("$%.3f", amount) }
