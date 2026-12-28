package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Ch00k/lgta/internal/skill"
)

func skillCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "skill",
		Short: "Teach your coding agents to use lgta",
		Args:  atMost(0),
		RunE:  func(cmd *cobra.Command, _ []string) error { return cmd.Help() },
	}

	var onlyUpdate bool

	install := &cobra.Command{
		Use:   "install",
		Short: "Install or update the skill for your coding agents",
		Long:  `Install or update the skill for Claude Code, Codex and pi, with which they have their changes reviewed.`,
		Args:  atMost(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			places, err := skill.Places()
			if err != nil {
				return err
			}

			if onlyUpdate {
				return updateSkills(cmd, places)
			}

			if len(places) == 0 {
				return errors.New("no Claude Code, Codex or pi found")
			}

			var failed []error

			for _, place := range places {
				if err := installSkill(cmd, place); err != nil {
					failed = append(failed, fmt.Errorf("not installed for %s: %w", nameAgents(place), err))
				}
			}

			return errors.Join(failed...)
		},
	}

	install.Flags().BoolVar(&onlyUpdate, "only-update", false,
		"update only where it is already installed")
	cmd.AddCommand(install)

	return cmd
}

// updateSkills replaces the skills that another version of lgta installed. It says nothing about the other places.
func updateSkills(cmd *cobra.Command, places []skill.Place) error {
	var failed []error

	for _, place := range places {
		state, err := place.State()
		if errors.As(err, new(*skill.ForeignError)) || err == nil && state != skill.StateOutdated {
			continue
		}

		if err == nil {
			err = updateSkill(cmd, place)
		}

		if err != nil {
			failed = append(failed, fmt.Errorf("not updated for %s: %w", nameAgents(place), err))
		}
	}

	return errors.Join(failed...)
}

func updateSkill(cmd *cobra.Command, place skill.Place) error {
	if _, err := place.Install(); err != nil {
		return err
	}

	where, err := describePlace(place)
	if err != nil {
		return err
	}

	_, err = fmt.Fprintf(cmd.OutOrStdout(), "Updated the skill for %s: %s\n", nameAgents(place), where)

	return err
}

func installSkill(cmd *cobra.Command, place skill.Place) error {
	before, err := place.Install()
	if err != nil {
		return err
	}

	where, err := describePlace(place)
	if err != nil {
		return err
	}

	done := map[skill.State]string{
		skill.StateMissing:  "Installed",
		skill.StateOutdated: "Updated",
		skill.StateCurrent:  "Already up to date",
	}[before]

	_, err = fmt.Fprintf(cmd.OutOrStdout(), "%s for %s: %s\n", done, nameAgents(place), where)

	return err
}

func nameAgents(place skill.Place) string { return strings.Join(place.Agents, " and ") }

// describePlace returns the path of the skill, and where it really is when a symbolic link leads there.
func describePlace(place skill.Place) (string, error) {
	isElsewhere, err := place.IsElsewhere()
	if err != nil || !isElsewhere {
		return place.Path(), err
	}

	target, err := place.Target()

	return fmt.Sprintf("%s (links to %s)", place.Path(), target), err
}
