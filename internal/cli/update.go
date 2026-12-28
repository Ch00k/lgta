package cli

import (
	"fmt"

	"github.com/spf13/cobra"

	"github.com/Ch00k/lgta/internal/update"
)

func updateCommand(version string) *cobra.Command {
	return &cobra.Command{
		Use:   "update",
		Short: "Install the newest release",
		Long:  `Install the newest release, and update the skill for coding agents. Running reviews are not affected.`,
		Args:  atMost(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			updater, err := update.New(version)
			if err != nil {
				return err
			}

			steps := newSteps(cmd.Context(), cmd.ErrOrStderr())
			defer steps.Close()

			var release *update.Release

			steps.During(func() { release, err = updater.Newer(cmd.Context()) })

			if err != nil {
				return err
			}

			if release == nil {
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "lgta %s is up to date.\n", version)
				return err
			}

			var installed string

			steps.During(func() {
				installed, err = updater.Install(cmd.Context(), release, func(line string) {
					_, _ = fmt.Fprintln(steps, line)
				})
			})

			if err != nil {
				return err
			}

			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Updated lgta from %s to %s: %s\n",
				version, installed, updater.Path()); err != nil {
				return err
			}

			updatedSkills, err := updater.RefreshSkill(cmd.Context())
			_, _ = fmt.Fprint(cmd.OutOrStdout(), updatedSkills)

			return err
		},
	}
}
