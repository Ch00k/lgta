package cli

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/spf13/cobra"

	"github.com/Ch00k/lgta/internal/config"
)

func tokenCommand(opts *options) *cobra.Command {
	return &cobra.Command{
		Use:     "token <file>",
		Short:   "Save a token or an API key",
		Long:    `Ask for a token or an API key, and save it in the file that a profile names. For Claude, sign in and save the token.`,
		Example: `  lgta token personal-github-token`,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 || args[0] == "" {
				return misuseError{errors.New(`name the file, such as "lgta token personal-github-token"`)}
			}

			return atMost(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			files, err := opts.loadFiles(cmd)
			if err != nil {
				return err
			}

			wanted, err := findSecret(files, args[0])
			if err != nil {
				return misuseError{err}
			}

			// Checked last, so that a coding agent learns what else is wrong.
			if err := needsTerminal(cmd); err != nil {
				return err
			}

			s := &setup{questions: newQuestions(cmd.InOrStdin(), cmd.ErrOrStderr())}
			if wanted.isClaude {
				return s.signInToClaude(cmd.Context(), wanted.file)
			}

			return s.replaceSecret(cmd.Context(), wanted)
		},
	}
}

// needsTerminal returns an error without a terminal for the questions, which go to stderr. Only the user may answer them.
func needsTerminal(cmd *cobra.Command) error {
	if isTerminal(cmd.InOrStdin()) && isTerminal(cmd.ErrOrStderr()) {
		return nil
	}

	return misuseError{fmt.Errorf("%q needs a terminal; run it there yourself", cmd.CommandPath())}
}

// findSecret returns the secret that a profile has in the file of this name. The errors do not repeat the name, which can
// be the secret itself.
func findSecret(files config.Files, name string) (*secret, error) {
	file, err := config.OpenSecretFile(name)
	if err != nil {
		return nil, err
	}

	var found *secret

	for _, profile := range files.All {
		for _, reviewer := range profile.Reviewers {
			if reviewer.TokenFile == name {
				return &secret{isClaude: true, file: file}, nil
			}

			if reviewer.KeyFile == name {
				found = &secret{label: "API key", file: file}
			}
		}

		for _, key := range slices.Sorted(maps.Keys(profile.Forges)) {
			if f := profile.Forges[key]; f.TokenFile == name {
				found = &secret{
					label:  "token",
					file:   file,
					create: "Create a token: " + tokenURL(f),
					try: func(ctx context.Context, token string) (string, error) {
						_, result, err := tryForge(ctx, f, token)
						return result, err
					},
				}
			}
		}
	}

	if found == nil {
		return nil, errors.New("no profile has a token_file or key_file with this name; check its spelling")
	}

	return found, nil
}

// replaceSecret asks for the secret and saves it, also in place of another one.
func (s *setup) replaceSecret(ctx context.Context, wanted *secret) error {
	if wanted.file.Exists() {
		replaces, err := s.confirm(ctx, fmt.Sprintf("Replace the saved %s?", wanted.file.Name))
		if err != nil || !replaces {
			return err
		}
	}

	if wanted.create != "" {
		s.say("%s", wanted.create)
	}

	for {
		value, err := s.askHidden(ctx, fmt.Sprintf("Paste the %s (hidden)", wanted.label))
		if err != nil {
			return err
		}

		if value == "" {
			return errors.New("nothing was saved")
		}

		done, err := s.takePasted(ctx, wanted, value)
		if err != nil {
			return err
		}

		if !done {
			continue
		}

		if err := wanted.file.Replace(value); err != nil {
			return err
		}

		s.say("Saved %s", wanted.file.Name)

		return nil
	}
}
