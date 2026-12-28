package cli

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/review"
)

// listedReviewer is a reviewer as reviewers --json prints it.
type listedReviewer struct {
	Profile string     `json:"profile"` // the name of the one that has it
	Name    string     `json:"name"`
	Default bool       `json:"default"` // runs when a change names no reviewers
	Agent   agent.Kind `json:"agent"`
	Model   string     `json:"model"`
	Effort  *string    `json:"effort"` // null leaves the choice to the agent
	UseFor  *string    `json:"use_for"`
	Focus   *string    `json:"focus"` // null means that it looks for everything
	// LocalOnly says that it cannot be picked for a change on a forge.
	LocalOnly bool `json:"local_only"`
}

func reviewersCommand(opts *options) *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "reviewers [url]",
		Short: "List the reviewers",
		Long:  `List the reviewers of all profiles, or with a URL, those for that repository. Pick them with "lgta review --with".`,
		Args:  atMost(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && args[0] == "" {
				return misuseError{errors.New("the URL is empty")}
			}

			files, err := opts.loadFiles(cmd)
			if err != nil {
				return err
			}

			if len(args) > 0 {
				place, err := files.ForRepository(args[0])
				if err != nil {
					return misuseError{err}
				}

				files.All = []*config.Config{place.File}
			}

			reviewers := []listedReviewer{}
			for _, file := range files.All {
				reviewers = append(reviewers, listReviewers(file)...)
			}

			if asJSON {
				return review.WriteJSON(cmd.OutOrStdout(), reviewers)
			}

			_, err = cmd.OutOrStdout().Write([]byte(review.Printable(formatReviewers(reviewers))))

			return err
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")

	return cmd
}

// listReviewers returns the reviewers of the profile that can be picked.
func listReviewers(file *config.Config) []listedReviewer {
	var listed []listedReviewer

	for _, name := range slices.Sorted(maps.Keys(file.Reviewers)) {
		r := file.Reviewers[name]

		isDefault := slices.Contains(file.Review.Reviewers, name)
		if name == file.Review.Judge && !isDefault && r.UseFor == "" {
			continue
		}

		listed = append(listed, listedReviewer{
			Profile:   file.Name,
			Name:      name,
			Default:   isDefault,
			Agent:     r.Agent,
			Model:     r.Model,
			Effort:    orNull(r.Effort),
			UseFor:    orNull(r.UseFor),
			Focus:     orNull(r.Focus),
			LocalOnly: r.LocalOnly,
		})
	}

	return listed
}

func formatReviewers(reviewers []listedReviewer) string {
	var text strings.Builder

	for i, r := range reviewers {
		if i == 0 || reviewers[i-1].Profile != r.Profile {
			fmt.Fprintf(&text, "%s:\n", r.Profile)
		}

		fmt.Fprintf(&text, "  %s: %s, %s", r.Name, r.Agent, r.Model)

		if r.Effort != nil {
			fmt.Fprintf(&text, ", %s", *r.Effort)
		}

		if r.Default {
			text.WriteString(" (default)")
		}

		if r.LocalOnly {
			text.WriteString(" (local branches only)")
		}

		text.WriteString("\n")

		if r.UseFor != nil {
			fmt.Fprintf(&text, "    use for: %s\n", oneLine(*r.UseFor))
		}

		if r.Focus != nil {
			fmt.Fprintf(&text, "    focus: %s\n", oneLine(*r.Focus))
		}
	}

	return text.String()
}
