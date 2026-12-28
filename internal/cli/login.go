package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/agent/claude"
	"github.com/Ch00k/lgta/internal/agents"
	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/container"
)

func loginCommand(opts *options) *cobra.Command {
	return &cobra.Command{
		Use:   "login <agent>",
		Short: "Sign in to a subscription",
		Long: `Sign in to Claude or Codex with a subscription. Each profile has its own login. Your own Claude Code and Codex are not
affected.`,
		Example: `  lgta login claude
  lgta login codex --profile work`,
		ValidArgs: []string{string(agent.KindClaude), string(agent.KindCodex)},
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return misuseError{errors.New(`name the agent: claude or codex`)}
			}

			return atMost(1)(cmd, args)
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			switch agent.Kind(args[0]) {
			case agent.KindCodex:
				file, err := opts.fileToSignIn(cmd)
				if err != nil {
					return misuseError{err}
				}

				return loginCodex(cmd.Context(), file, cmd.ErrOrStderr())
			case agent.KindClaude:
				path, err := opts.fileToSignIn(cmd)
				if err != nil {
					return misuseError{err}
				}

				file, err := claudeTokenFile(path)
				if err != nil {
					return misuseError{err}
				}

				if err := needsTerminal(cmd); err != nil {
					return err
				}

				s := &setup{questions: newQuestions(cmd.InOrStdin(), cmd.ErrOrStderr())}

				return s.signInToClaude(cmd.Context(), file)
			case agent.KindPi:
				return misuseError{errors.New(`pi uses an API key; "lgta doctor" says how to save it`)}
			default:
				return misuseError{fmt.Errorf(`cannot sign in to %q, only to claude or codex`, args[0])}
			}
		},
	}
}

// fileToSignIn returns the path of the profile that the user signs in for: the one that --profile names, or the
// only one. It has to exist, because nothing would use the login of a misspelled name. Its content does not matter yet.
func (o *options) fileToSignIn(cmd *cobra.Command) (string, error) {
	path, err := o.profilePath(cmd)
	if err != nil {
		return "", err
	}

	if path == "" {
		paths, _, err := config.Paths()
		if err != nil {
			return "", err
		}

		if len(paths) > 1 {
			names := make([]string, len(paths))
			for i, path := range paths {
				names[i] = config.Name(path)
			}

			return "", fmt.Errorf(
				"choose a profile with --profile: %s",
				strings.Join(names, " or "),
			)
		}

		path = paths[0]
	}

	if _, err := config.Load(path); err != nil && !errors.As(err, new(*config.Error)) {
		return "", err
	}

	return path, nil
}

func loginCodex(ctx context.Context, file string, out io.Writer) error {
	login, err := agents.CodexLogin(file)
	if err != nil {
		return misuseError{err}
	}

	cacheDir, err := config.CacheDir()
	if err != nil {
		return err
	}

	steps := newSteps(ctx, out)
	defer steps.Close()

	show := func(line string) { _, _ = fmt.Fprintln(steps, line) }
	runner := container.New(cacheDir, steps)

	steps.During(func() { err = runner.Prepare(ctx) })

	if err != nil {
		return err
	}

	show(fmt.Sprintf("Signing in to Codex for profile %q.", config.Name(file)))

	if err := login.SignIn(ctx, runner, show); err != nil {
		return err
	}

	show("Signed in.")

	return nil
}

// claudeTokenFile returns the file in which the Claude reviewers of the profile at the path have their token.
func claudeTokenFile(path string) (config.SecretFile, error) {
	profile, err := config.Load(path)
	if err != nil {
		return config.SecretFile{}, err
	}

	var names []string

	for _, reviewer := range profile.Reviewers {
		// Only a Claude subscription has one.
		if reviewer.TokenFile != "" && !slices.Contains(names, reviewer.TokenFile) {
			names = append(names, reviewer.TokenFile)
		}
	}

	slices.Sort(names)

	switch len(names) {
	case 0:
		return config.SecretFile{}, fmt.Errorf("no reviewer in %s has a Claude subscription with a token_file", path)
	case 1:
		return config.OpenSecretFile(names[0])
	default:
		return config.SecretFile{}, fmt.Errorf("choose a subscription: %s",
			strings.Join(commandLines(names, path), " or "))
	}
}

func commandLines(names []string, path string) []string {
	lines := make([]string, len(names))
	for i, name := range names {
		lines[i] = config.TokenCommandLine(name, path)
	}

	return lines
}

// signInTo signs in to an agent for the profile that is there now.
func (s *setup) signInTo(ctx context.Context, kind agent.Kind) error {
	if kind == agent.KindCodex {
		return loginCodex(ctx, s.path, s.out)
	}

	file, err := claudeTokenFile(s.path)
	if err != nil {
		return err
	}

	return s.signInToClaude(ctx, file)
}

// signInToClaude lets the user sign in and saves the token in the file, in place of an earlier one.
func (s *setup) signInToClaude(ctx context.Context, file config.SecretFile) error {
	cacheDir, err := config.CacheDir()
	if err != nil {
		return err
	}

	steps := newSteps(ctx, s.out)
	defer steps.Close()

	runner := container.New(cacheDir, steps)

	steps.During(func() { err = runner.Prepare(ctx) })

	if err != nil {
		return err
	}

	token := ""

	steps.During(func() {
		token, err = claude.SignIn(ctx, runner, func(ctx context.Context, link string) (code string, err error) {
			steps.Pause()
			defer steps.Begin()

			s.say("Open this link to sign in to Claude:\n%s", link)

			for code == "" && err == nil {
				code, err = s.askHidden(ctx, "Paste the code from the browser (hidden)")
			}

			return code, err
		})
	})

	if err != nil {
		return err
	}

	if err := file.Replace(token); err != nil {
		return err
	}

	s.say("Signed in.")

	return nil
}
