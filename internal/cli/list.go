package cli

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/review"
	"github.com/Ch00k/lgta/internal/store"
)

// listedChange is a change as list --json prints it.
type listedChange struct {
	URL           string        `json:"url"`
	Title         string        `json:"title"`
	State         forge.State   `json:"state"`
	Review        *listedReview `json:"last_review"` // nil without one on this machine
	RoundsUsed    int           `json:"rounds_used"`
	RoundsAllowed *int          `json:"rounds_allowed"` // by the profile of a review there; nil when it is not clear
}

// listedReview is the latest review of a change on this machine, whatever became of it.
type listedReview struct {
	HeadSHA   string        `json:"head_sha"`
	StartedAt time.Time     `json:"started_at"`
	DryRun    bool          `json:"dry_run"`
	Outcome   store.Outcome `json:"outcome"`
	Result    *string       `json:"result"` // in a few words, once it is done
	Error     *string       `json:"error"`
}

func listCommand(opts *options) *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List the reviewed changes",
		Long:  `List the changes reviewed on this machine, with the latest result and the last known state of each.`,
		Args:  atMost(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			files, err := opts.loadFiles(cmd)
			if err != nil {
				return err
			}

			history, err := openStore(cmd.Context())
			if err != nil {
				return err
			}

			known, err := history.Changes(cmd.Context())
			if err := errors.Join(err, history.Close()); err != nil {
				return err
			}

			changes := make([]listedChange, len(known))
			for i, change := range known {
				changes[i] = listChange(change, files)
			}

			if asJSON {
				return review.WriteJSON(cmd.OutOrStdout(), changes)
			}

			_, err = cmd.OutOrStdout().Write([]byte(review.Printable(formatChanges(changes))))

			return err
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")

	return cmd
}

func listChange(change store.KnownChange, files config.Files) listedChange {
	listed := listedChange{
		URL: change.URL, Title: change.Title, State: change.State, RoundsUsed: change.Rounds,
	}

	if place, err := files.ForChange(change.URL); err == nil {
		listed.RoundsAllowed = &place.File.Review.Rounds
	}

	if latest := change.Latest; latest != nil {
		listed.Review = &listedReview{
			HeadSHA: latest.Head, StartedAt: latest.Started, DryRun: latest.DryRun, Outcome: latest.Outcome,
			Error: orNull(latest.Error),
		}

		if latest.Outcome == store.OutcomeDone {
			listed.Review.Result = orNull(latest.Result)
		}
	}

	return listed
}

func formatChanges(changes []listedChange) string {
	if len(changes) == 0 {
		return "No reviews yet. Start one with \"lgta review\".\n"
	}

	var text strings.Builder

	table := tabwriter.NewWriter(&text, 0, 0, 2, ' ', 0)

	// Writing to a strings.Builder cannot fail.
	row := func(cells ...string) { _, _ = fmt.Fprintln(table, strings.Join(cells, "\t")) }
	row("CHANGE", "STATE", "REVISION", "RESULT", "ROUNDS", "TITLE")

	for _, change := range changes {
		revision, result := "", "none on this machine"
		if change.Review != nil {
			revision, result = fmt.Sprintf("%.8s", change.Review.HeadSHA), describeResult(*change.Review)
		}

		allowed := "unknown"
		if change.RoundsAllowed != nil {
			allowed = strconv.Itoa(*change.RoundsAllowed)
		}

		row(change.URL, string(change.State), revision, result, fmt.Sprintf("%d of %s", change.RoundsUsed, allowed),
			oneLine(change.Title))
	}

	_ = table.Flush()

	return text.String()
}

func describeResult(latest listedReview) string {
	result := string(latest.Outcome)
	if latest.Result != nil {
		result = *latest.Result
	}

	if latest.DryRun {
		result += " (dry run)"
	}

	return result
}

// oneLine puts a text on one line.
func oneLine(text string) string { return strings.Join(strings.Fields(text), " ") }
