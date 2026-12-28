// Package cli is lgta's command line: commands, output and exit codes.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/signal"
	"runtime/debug"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/coordinate"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/review"
)

// The exit codes. The help of the root command documents them.
const (
	exitOK          = 0
	exitFailed      = 1
	exitMisuse      = 2
	exitNoReview    = 3
	exitInterrupted = 130 // what shells report for a program that Ctrl-C ended
)

const longHelp = `lgta reviews pull requests with multiple AI agents, judges their findings, and gives you a combined result.

Exit codes:
  0    done, with or without findings
  1    failed
  2    wrong command line or configuration
  3    no review rounds left
  130  interrupted`

// misuseError is an error in the command line or the configuration, which the user fixes there.
type misuseError struct {
	err error
}

func (e misuseError) Error() string { return e.err.Error() }
func (e misuseError) Unwrap() error { return e.err }

// noReviewError says why a change gets no review although nothing went wrong.
type noReviewError struct {
	err error
}

func (e noReviewError) Error() string { return e.err.Error() }
func (e noReviewError) Unwrap() error { return e.err }

// Main runs the command line of the process and returns its exit code.
func Main(version string) int {
	ctx, stop := untilSignal()
	defer stop()

	return run(ctx, version, os.Args[1:], os.Stdout, os.Stderr)
}

// untilSignal returns a context that Ctrl-C, SIGTERM or the end of the terminal cancels. The function gives these signals
// their default effect again.
func untilSignal() (ctx context.Context, stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)

	// It is ignored under nohup, which Notify would undo.
	if !signal.Ignored(syscall.SIGHUP) {
		signal.Notify(signals, syscall.SIGHUP)
	}

	go func() {
		defer cancel()

		select {
		case <-signals:
		case <-ctx.Done():
			return
		}

		// In "lgta doctor 2>&1 | tee log", Ctrl-C ends tee as well, and lgta still has to clean up.
		outliveReader()

		// When a terminal closes, SIGHUP often comes twice: from the shell, and from the system once the shell has ended.
		signal.Notify(make(chan os.Signal, 1), syscall.SIGHUP)

		// From here on a signal has its default effect, so a second Ctrl-C ends a cleanup that hangs.
		signal.Stop(signals)
	}()

	return ctx, func() {
		signal.Stop(signals)
		cancel()
	}
}

// outliveReader keeps this process running when nobody reads its output any more, as after "lgta review 2>&1 | head".
// The next line would otherwise end it, without a cleanup. Ignoring the signal instead would also reach the programs that
// it starts.
func outliveReader() { signal.Notify(make(chan os.Signal, 1), syscall.SIGPIPE) }

// isReaderGone reports whether writing the output failed because nobody reads it any more.
func isReaderGone(err error) bool {
	problem, ok := errors.AsType[*fs.PathError](err) // not one of a network connection
	return ok && errors.Is(problem, syscall.EPIPE)
}

func run(ctx context.Context, version string, args []string, stdout, stderr io.Writer) int {
	root := rootCommand(version)
	root.SetArgs(args)
	root.SetOut(stdout)
	root.SetErr(stderr)

	return conclude(ctx, root.ExecuteContext(ctx), stderr)
}

// conclude prints how a command failed, if it did, and returns the exit code.
func conclude(ctx context.Context, err error, stderr io.Writer) int {
	if err == nil {
		return exitOK
	}

	if coordinate.IsInterrupted(ctx, err) {
		_, _ = fmt.Fprintln(stderr, "Interrupted.")

		var leftover *forge.LeftoverError
		if errors.As(err, &leftover) {
			_, _ = fmt.Fprintln(stderr, "Error:", review.Printable(leftover.Error()))
		}

		return exitInterrupted
	}

	_, _ = fmt.Fprintln(stderr, "Error:", review.Printable(err.Error()))

	if errors.As(err, new(misuseError)) {
		return exitMisuse
	}

	if errors.As(err, new(noReviewError)) {
		return exitNoReview
	}

	return exitFailed
}

// options are the settings that every command shares.
type options struct {
	profile string // its name or its path
}

// profilePath returns the path of the profile that the user named, or nothing without --profile.
func (o *options) profilePath(cmd *cobra.Command) (string, error) {
	if o.profile != "" {
		return config.PathOf(o.profile)
	}

	if cmd.Flags().Changed("profile") {
		return "", misuseError{errors.New("--profile is empty")}
	}

	return "", nil
}

// loadFiles reads the profile that the user named, or all.
func (o *options) loadFiles(cmd *cobra.Command) (config.Files, error) {
	path, err := o.profilePath(cmd)
	if err != nil {
		return config.Files{}, err
	}

	files, err := config.LoadFiles(path)
	if err != nil {
		return config.Files{}, misuseError{err}
	}

	return files, nil
}

func rootCommand(version string) *cobra.Command {
	opts := &options{}

	root := &cobra.Command{
		Use:           "lgta",
		Short:         "Review pull requests with multiple AI agents",
		Long:          longHelp,
		Version:       versionOrBuildInfo(version),
		SilenceErrors: true,
		SilenceUsage:  true,
		// Cobra applies its default only in its own handling of unknown commands.
		SuggestionsMinimumDistance: 2,
		Args: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return nil
			}

			advice := `see "lgta --help"`
			if similar := cmd.SuggestionsFor(args[0]); len(similar) > 0 {
				advice = "did you mean " + strings.Join(similar, " or ") + "?"
			}

			return misuseError{fmt.Errorf("unknown command %q; %s", args[0], advice)}
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			return cmd.Help()
		},
	}

	root.SetVersionTemplate(versionLine(version))
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		return misuseError{fmt.Errorf(`%w; see "%s --help"`, err, cmd.CommandPath())}
	})
	root.PersistentFlags().StringVar(&opts.profile, "profile", "",
		"use the profile with this `name` or path")

	root.AddCommand(
		initCommand(opts),
		reviewCommand(opts),
		reviewersCommand(opts),
		listCommand(opts),
		showCommand(opts),
		usageCommand(opts),
		doctorCommand(opts),
		loginCommand(opts),
		tokenCommand(opts),
		skillCommand(),
		updateCommand(version),
		versionCommand(version),
	)

	return root
}

// atMost is cobra.MaximumNArgs with an error that says how to get help.
func atMost(count int) cobra.PositionalArgs {
	return func(cmd *cobra.Command, args []string) error {
		if len(args) > count {
			return misuseError{fmt.Errorf(`unexpected argument %q; see "%s --help"`,
				args[count], cmd.CommandPath())}
		}

		return nil
	}
}

func versionCommand(version string) *cobra.Command {
	return &cobra.Command{
		Use:   "version",
		Short: "Print the version",
		Args:  atMost(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			_, err := fmt.Fprint(cmd.OutOrStdout(), versionLine(version))
			return err
		},
	}
}

func versionLine(version string) string { return "lgta " + versionOrBuildInfo(version) + "\n" }

// versionOrBuildInfo falls back to the version that Go itself records, for builds without the Makefile.
func versionOrBuildInfo(version string) string {
	if version != "" {
		return version
	}

	if info, ok := debug.ReadBuildInfo(); ok && info.Main.Version != "" {
		return info.Main.Version
	}

	return "unknown"
}
