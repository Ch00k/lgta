package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/agents"
	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/container"
	"github.com/Ch00k/lgta/internal/coordinate"
	"github.com/Ch00k/lgta/internal/display"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gitrepo"
	"github.com/Ch00k/lgta/internal/logfile"
	"github.com/Ch00k/lgta/internal/review"
	"github.com/Ch00k/lgta/internal/store"
)

// reviewOptions are the flags of the review command.
type reviewOptions struct {
	full      bool
	dryRun    bool
	json      bool
	reviewers []string
	base      string
}

func reviewCommand(opts *options) *cobra.Command {
	var flags reviewOptions

	cmd := &cobra.Command{
		Use:   "review [url]",
		Short: "Review a pull request or a branch",
		Long: `Review a pull request or merge request, by default that of the current branch, and post the result.

Later reviews cover only what is new.`,
		Example: `  lgta review
  lgta review https://github.com/owner/name/pull/1
  lgta review --base origin/main`,
		Args: atMost(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("base") {
				if flags.base == "" {
					return misuseError{errors.New("--base needs a branch, such as origin/main")}
				}

				if len(args) > 0 {
					return misuseError{errors.New("use either a URL or --base")}
				}
			}

			if len(args) > 0 && args[0] == "" {
				return misuseError{errors.New("the URL is empty")}
			}

			if cmd.Flags().Changed("with") && len(flags.reviewers) == 0 {
				return misuseError{errors.New("--with needs reviewers, such as claude,codex")}
			}

			if slices.ContainsFunc(
				flags.reviewers,
				func(name string) bool { return name != strings.TrimSpace(name) || name == "" },
			) {
				return misuseError{errors.New("--with has an empty name or a space; write it like claude,codex")}
			}

			files, err := opts.loadFiles(cmd)
			if err != nil {
				return err
			}

			outliveReader()

			done, err := runReview(cmd, files, flags, strings.Join(args, ""))
			if done.Report == nil {
				return err
			}

			writing := done.write(cmd, flags, err)
			if isReaderGone(writing) {
				writing = nil
			}

			// A review that fails can give both, a report of what is known and an error.
			return errors.Join(err, writing)
		},
	}

	cmd.Flags().BoolVar(&flags.full, "full", false, "review everything again")
	cmd.Flags().BoolVar(&flags.dryRun, "dry-run", false, "post nothing")
	cmd.Flags().BoolVar(&flags.json, "json", false, "print JSON")
	cmd.Flags().StringSliceVar(&flags.reviewers, "with", nil, "use these `reviewers`, comma-separated")
	cmd.Flags().StringVar(&flags.base, "base", "", "review the current branch against this `branch`, and post nothing")

	return cmd
}

// finishedReview is what the review command has done.
type finishedReview struct {
	coordinate.Result
	found *foundChange // nil for a branch
}

// write prints the review, which ended with the problem or without one.
func (r finishedReview) write(cmd *cobra.Command, flags reviewOptions, problem error) error {
	switch {
	case !r.Report.HasNews():
		return r.writeLast(cmd, flags)
	case flags.json:
		return r.show(cmd, flags, problem).write(cmd.OutOrStdout(), true)
	case errors.As(problem, new(*review.LimitError)):
		// Nobody has looked at anything, and the error says all there is to know.
		return nil
	default:
		return r.Report.WriteText(cmd.OutOrStdout())
	}
}

// writeLast prints the last review of the change, because this one had nothing new to look at.
func (r finishedReview) writeLast(cmd *cobra.Command, flags reviewOptions) error {
	stderr := cmd.ErrOrStderr()

	switch {
	case r.Awaited: // the progress has said so
	case r.Report.Covers == review.CoversReviewed:
		_, _ = fmt.Fprintln(stderr, "Already reviewed. Use --full to review everything again.")
	default:
		_, _ = fmt.Fprintln(stderr, "Nothing new to review.")
	}

	shown, err := r.readBack(cmd, nil)
	if err == nil {
		return shown.write(cmd.OutOrStdout(), flags.json)
	}

	// In the JSON, a review without its findings would look like one that found nothing.
	if flags.json || cmd.Context().Err() != nil {
		return err
	}

	_, _ = fmt.Fprintln(stderr, "The findings cannot be shown:", review.Printable(err.Error()))

	return r.Report.WriteText(cmd.OutOrStdout())
}

// show returns the review with the threads on the change. Without them, when it was not posted or the change cannot be
// read any more, it returns what this process knows.
func (r finishedReview) show(
	cmd *cobra.Command,
	flags reviewOptions,
	problem error,
) *shownReview {
	report := r.Report
	run := localReview{report: report, Review: store.Review{
		DryRun: r.found == nil || flags.dryRun, Finished: time.Now(),
		Ending: describeEnding(cmd.Context(), report, problem),
	}}

	// Without an address, it is not on the change: a dry run, or another lgta has posted its review first.
	if problem == nil && report.ReviewURL != "" {
		shown, err := r.readBack(cmd, &run)
		if err == nil && report.ReviewURL != shown.ReviewURL {
			err = r.notShownYet()
		}

		if err == nil {
			return shown
		}

		_, _ = fmt.Fprintf(
			cmd.ErrOrStderr(),
			"The threads are missing. Try \"lgta show %s\" later: %s\n",
			review.Printable(report.URL),
			review.Printable(err.Error()),
		)
	}

	if r.found == nil {
		return showRun(nil, run)
	}

	change := r.found.change
	change.Title, change.HeadSHA = report.Title, report.HeadSHA

	shown := showRun(&change, run)
	shown.roundsAllowed = allowedRounds(cmd.Context(), *r.found)

	return shown
}

// readBack reads the last review that is on the change, with the threads as they are now. The run is the review of this
// process, or nil. It fills in what the change does not show, in case this machine could not keep it.
func (r finishedReview) readBack(cmd *cobra.Command, run *localReview) (*shownReview, error) {
	ctx := cmd.Context()
	found := *r.found

	var err error

	found.change, err = found.client.Change(ctx, found.change.Repo, found.change.Number)
	if err != nil {
		return nil, err
	}

	known, err := readReviews(ctx, found, cmd.ErrOrStderr())
	if err != nil {
		return nil, err
	}

	if len(known.posted) == 0 {
		return nil, r.notShownYet()
	}

	// A dry run or a failure since then does not count.
	known.local.latest = nil

	if known.local.posted == nil && run != nil && run.ReviewURL == known.posted[len(known.posted)-1].Thread.URL {
		known.local.posted = run
	}

	return known.last(ctx, found)
}

func (r finishedReview) notShownYet() error {
	return fmt.Errorf("%s does not show it yet", r.found.change.Forge)
}

// newSteps returns a display for a command that also asks questions or prints results. It shows only the steps that it gets
// by During.
func newSteps(ctx context.Context, out io.Writer) *display.Display {
	steps := display.New(ctx, out)
	steps.Pause()

	return steps
}

// loggedProgress shows messages to the user and keeps them in the log.
type loggedProgress struct {
	log   *logfile.Log
	shown io.Writer
}

func (p *loggedProgress) Write(message []byte) (int, error) {
	_, _ = p.log.Write(message)
	return p.shown.Write(message)
}

// openLog opens the log. Without one, the review goes on.
func openLog(ctx context.Context, progress io.Writer) *logfile.Log {
	dir, err := config.StateDir()
	if err == nil {
		var log *logfile.Log

		if log, err = logfile.Open(ctx, dir); err == nil {
			return log
		}
	}

	_, _ = fmt.Fprintln(progress, "Cannot write the log:", review.Printable(err.Error()))

	return nil
}

// logOutcome logs how a review ended, with everything that the user gets to see on stdout or as an error.
func logOutcome(ctx context.Context, log *logfile.Log, report *review.Report, problem error, took time.Duration) {
	if report != nil {
		report.LogOutcome(log)
	}

	after := "after " + took.Round(time.Second).String()

	switch {
	case problem != nil && coordinate.IsInterrupted(ctx, problem):
		log.Info("Interrupted " + after)
	case problem != nil:
		log.Error("Failed " + after + ": " + problem.Error())
	case report.ReviewURL != "":
		log.Info("Done " + after + ": " + report.Outcome() + ", " + report.ReviewURL)
	default:
		log.Info("Done " + after + ": " + report.Outcome())
	}
}

// describeChange returns the short name of a change that its forge uses, such as "owner/name#1".
func describeChange(change forge.Change, file *config.Config) string {
	mark := "#"
	if file.Forges[change.Forge].Kind == forge.KindGitLab {
		mark = "!"
	}

	return fmt.Sprintf("%s%s%d", change.Repo, mark, change.Number)
}

// runReview reviews the current branch against the base in the flags, or without one, the change at the address, or
// without that, the open change of the current branch. It posts the review of a change, unless the flags say otherwise.
func runReview(
	cmd *cobra.Command,
	files config.Files,
	flags reviewOptions,
	address string,
) (done finishedReview, err error) {
	ctx := cmd.Context()

	shown := display.New(ctx, cmd.ErrOrStderr())
	defer shown.Close()

	// The commands that print tokens can ask the user something.
	shown.Pause()

	log := openLog(ctx, shown)
	started := time.Now()

	defer func() {
		logOutcome(ctx, log, done.Report, err, time.Since(started))
		log.Close()
	}()

	progress := &loggedProgress{log: log, shown: shown}

	chosen, err := chooseTarget(ctx, files, flags.base != "", address)
	if err != nil {
		return finishedReview{}, err
	}

	if _, err := chosen.file.PickReviewers(flags.reviewers, flags.base != ""); err != nil {
		return finishedReview{}, misuseError{err}
	}

	_, _ = fmt.Fprintln(progress, "Profile:", review.Printable(chosen.file.Path))

	version := cmd.Root().Version
	history := newRecorder(ctx, version, chosen.file, progress)
	defer history.close()

	history.display, history.log = shown, log

	if flags.base != "" {
		report, err := reviewBranch(ctx, chosen, history, flags, version)

		return finishedReview{Result: coordinate.Result{Report: report}}, err
	}

	found, err := findPushedChange(ctx, files, chosen, maxPushDelay, progress, func(change forge.Change) {
		log.SetSubject(describeChange(change, chosen.file))
	})

	switch {
	case address != "" || !errors.Is(err, forge.ErrNotFound):
	case chosen.place.IsCovered():
		err = withoutChange(err, "--base")
	default:
		err = misuseError{
			fmt.Errorf(`%w; the profile does not allow %s, so if the change is in another repository, pass its `+
				"URL", err, chosen.place.Ref.Repo),
		}
	}

	if err != nil {
		return finishedReview{}, err
	}

	if !flags.dryRun && found.change.State != forge.StateOpen {
		return finishedReview{}, misuseError{
			fmt.Errorf(
				"%s is %s; use --dry-run to review it without posting",
				found.change.URL,
				found.change.State,
			),
		}
	}

	log.Info(fmt.Sprintf("lgta %s reviews %s with the profile %s: %s", version, found.change.URL,
		chosen.file.Name, found.change.Title))

	dataDir, err := config.DataDir()
	if err != nil {
		return finishedReview{}, err
	}

	operation := newOperation(history, found, dataDir)

	shown.Resume()

	result, err := operation.Review(ctx, found.change, coordinate.Request{
		Full: flags.full, DryRun: flags.dryRun, Reviewers: flags.reviewers,
	})
	if errors.As(err, new(*review.RoundsError)) {
		return finishedReview{}, noReviewError{err}
	}

	return finishedReview{Result: result, found: &found}, err
}

// target is what the user wants reviewed, with the profile for that.
type target struct {
	file   *config.Config
	place  config.Place   // of the change; empty for a branch without a pull request
	local  *gitrepo.Local // the repository that the user is in; nil for a change by its address
	branch string         // with the change, as the remote knows it, unless its address or --base is there
}

// chooseTarget finds the profile for the change at the address, or without one, for that of the current branch, or
// with isBase, for the current branch itself. It reads no token.
func chooseTarget(ctx context.Context, files config.Files, isBase bool, address string) (target, error) {
	if address != "" {
		place, err := files.ForChange(address)
		if err != nil {
			return target{}, misuseError{err}
		}

		return target{file: place.File, place: place}, nil
	}

	local, err := openLocal(ctx)
	if err != nil {
		return target{}, err
	}

	if isBase {
		remotes, err := local.RemoteURLs(ctx)
		if err != nil {
			return target{}, err
		}

		file, err := files.ForClone(remotes)
		if err != nil {
			return target{}, misuseError{err}
		}

		return target{file: file, local: local}, nil
	}

	branch, err := local.Branch(ctx)
	if errors.Is(err, gitrepo.ErrNoRemote) {
		options := "--base"
		if !files.IsNamed {
			options += " and --profile"
		}

		err = withoutChange(err, options)
	}

	if err != nil {
		return target{}, err
	}

	place, err := files.ForBranch(branch.RemoteURL)
	if err != nil {
		return target{}, misuseError{err}
	}

	return target{file: place.File, place: place, local: local, branch: branch.Name}, nil
}

func withoutChange(err error, options string) error {
	return fmt.Errorf("%w; to review the branch alone, add %s", err, options)
}

// newOperation returns what reviews the change. It writes its progress where the history does.
func newOperation(history *recorder, found foundChange, dataDir string) *coordinate.Operation {
	return &coordinate.Operation{
		Client: found.client, Token: found.token, Rounds: found.file.Review.Rounds, DataDir: dataDir,
		Store: history.store, Progress: history.progress, Record: history.record,
		SetUp: func(ctx context.Context, names []string) (*review.Pipeline, error) {
			return newPipeline(ctx, found.file, history, names, false)
		},
	}
}

func reviewBranch(
	ctx context.Context,
	chosen target,
	history *recorder,
	flags reviewOptions,
	version string,
) (*review.Report, error) {
	local := chosen.local
	dir, name := local.Describe(ctx)
	history.log.SetSubject(name)

	pipeline, err := newPipeline(ctx, chosen.file, history, flags.reviewers, true)
	if err != nil {
		return nil, err
	}

	history.log.Info(fmt.Sprintf("lgta %s reviews %s against %s with the profile %s", version, dir, flags.base,
		chosen.file.Name))

	// This is only a hint, so an error does not stop the review.
	if hasUncommitted, err := local.HasUncommitted(ctx); err == nil && hasUncommitted {
		_, _ = fmt.Fprintln(history.progress, "Uncommitted changes are not reviewed.")
	}

	return history.record(ctx, pipeline, nil, true, func() (*review.Report, error) {
		report, err := pipeline.ReviewBranch(ctx, local, flags.base)
		if errors.As(err, new(*gitrepo.UnknownRevisionError)) {
			return nil, misuseError{err}
		}

		return report, err
	})
}

// newPipeline returns a pipeline with the reviewers of these names, or the default ones without names, for a local branch
// or for a change on a forge. It writes its progress where the history does.
func newPipeline(
	ctx context.Context,
	cfg *config.Config,
	history *recorder,
	names []string,
	isLocal bool,
) (*review.Pipeline, error) {
	reviewers, err := cfg.PickReviewers(names, isLocal)
	if err != nil {
		return nil, err
	}

	cacheDir, err := config.CacheDir()
	if err != nil {
		return nil, err
	}

	progress := history.progress
	runner := container.New(cacheDir, progress)
	pipeline := &review.Pipeline{
		CacheDir:       cacheDir,
		Timeout:        cfg.Review.ReviewerTimeout.Duration,
		Slots:          review.NewSlots(),
		MaxPlanPercent: maxPlanPercent(cfg),
		MaxUSDPerDay:   cfg.Review.MaxUSDPerDay,
		Spent:          history.spent,
		MinSeverity:    cfg.Review.MinSeverity,
		Progress:       progress,
		Log:            history.log,
		Prepare:        runner.Prepare,
	}

	pipeline.OnActivity = history.display.Update
	pipeline.ShowsActivity = history.display.IsLive()

	history.display.Pause()
	defer history.display.Resume()

	judge := cfg.Reviewers[cfg.Review.Judge]
	if err := setUpAgents(ctx, pipeline, runner, reviewers, judge); err != nil {
		return nil, misuseError{err}
	}

	warnUncounted(progress, append(slices.Clone(reviewers), judge))

	return pipeline, nil
}

// warnUncounted names the reviewers whose costs review.max_usd_per_day cannot limit.
func warnUncounted(progress io.Writer, reviewers []*config.Reviewer) {
	var names []string

	for _, reviewer := range reviewers {
		if reviewer.Auth == agent.AuthAPIKey && !reviewer.Agent.ReportsPrice() &&
			!slices.Contains(names, reviewer.Name) {
			names = append(names, reviewer.Name)
		}
	}

	if len(names) > 0 {
		_, _ = fmt.Fprintf(
			progress,
			"Not counted in max_usd_per_day, because Codex reports no cost: %s\n",
			strings.Join(names, ", "),
		)
	}
}

func maxPlanPercent(cfg *config.Config) review.PlanPercent {
	return review.PlanPercent{FiveHour: cfg.Review.Max5HourPercent, Weekly: cfg.Review.MaxWeeklyPercent}
}

// setUpAgents gives the pipeline its reviewers and its judge, which can be one of them.
func setUpAgents(
	ctx context.Context,
	pipeline *review.Pipeline,
	runner *container.Runner,
	reviewers []*config.Reviewer,
	judge *config.Reviewer,
) error {
	commands := &config.SecretCommands{}

	setUp := func(reviewer *config.Reviewer) (review.Reviewer, error) {
		created, err := agents.New(ctx, runner, commands, reviewer)

		return review.Reviewer{
			Name: reviewer.Name, Model: reviewer.Model, Focus: reviewer.Focus, Plan: reviewer.Plan(), Agent: created,
			SharesLogin: reviewer.Auth == agent.AuthSubscription && reviewer.Agent.SharesLogin(),
		}, err
	}

	for _, reviewer := range reviewers {
		created, err := setUp(reviewer)
		if err != nil {
			return err
		}

		pipeline.Reviewers = append(pipeline.Reviewers, created)

		if reviewer == judge {
			pipeline.Judge = created
		}
	}

	if slices.Contains(reviewers, judge) {
		return nil
	}

	var err error

	pipeline.Judge, err = setUp(judge)

	return err
}

// openLocal opens the repository that the user is in.
func openLocal(ctx context.Context) (*gitrepo.Local, error) {
	dir, err := os.Getwd()
	if err != nil {
		return nil, fmt.Errorf("finding the current directory: %w", err)
	}

	return gitrepo.OpenLocal(ctx, dir)
}

// foundChange is a change with the forge that has it, and the profile of that.
type foundChange struct {
	file   *config.Config // nil when a review would not use one
	client forge.Forge
	token  string
	change forge.Change
}

// findChange looks up the change at the place.
func findChange(ctx context.Context, place config.Place) (foundChange, error) {
	return firstWithChange(ctx, place, func(client forge.Forge) (forge.Change, error) {
		return client.Change(ctx, place.Ref.Repo, place.Ref.Number)
	})
}

// findPushedChange looks up the change that the user chose. It waits for the last push as awaitPush does, and says when the
// current branch is at another commit than its change. It calls onFound before it waits. A change whose repository does not
// belong to the chosen profile is an error.
func findPushedChange(
	ctx context.Context,
	files config.Files,
	chosen target,
	maxDelay time.Duration,
	progress io.Writer,
	onFound func(forge.Change),
) (foundChange, error) {
	var (
		found foundChange
		local = chosen.local
		err   error
	)

	if local != nil {
		found, err = firstWithChange(ctx, chosen.place, func(client forge.Forge) (forge.Change, error) {
			return client.OpenChange(ctx, chosen.place.Ref.Repo, chosen.branch)
		})
	} else if found, err = findChange(ctx, chosen.place); err == nil {
		local = checkedOut(ctx, found)
	}

	if err != nil {
		return foundChange{}, err
	}

	if place, isOnOther := files.ForOtherForge(found.file, found.change); isOnOther {
		if found, err = findChange(ctx, place); err != nil {
			return foundChange{}, err
		}
	}

	onFound(found.change)

	if err := files.CheckChange(found.file, found.change); err != nil {
		return foundChange{}, misuseError{err}
	}

	if err := awaitPush(ctx, &found, maxDelay, progress); err != nil {
		return foundChange{}, err
	}

	if local == nil {
		return found, ctx.Err()
	}

	head, err := local.Head(ctx)
	if err != nil {
		return foundChange{}, err
	}

	if head != found.change.HeadSHA {
		_, _ = fmt.Fprintf(progress, "Your branch is at %.8s, but this reviews %.8s from %s\n",
			head, found.change.HeadSHA, review.Printable(found.change.URL))
	}

	return found, nil
}

// checkedOut returns the repository that the user is in if the change is the open one of its current branch, and otherwise
// nil. Whatever is wrong with the repository does not matter, because the change is known without it.
func checkedOut(ctx context.Context, found foundChange) *gitrepo.Local {
	local, err := openLocal(ctx)
	if err != nil {
		return nil
	}

	branch, err := local.Branch(ctx)
	if err != nil || branch.Name != found.change.HeadBranch {
		return nil
	}

	repo, sites, err := forge.ParseRemoteURL(branch.RemoteURL, found.file.Sites())
	if err != nil ||
		!slices.ContainsFunc(sites, func(site forge.Site) bool { return site.Name == found.change.Forge }) {
		return nil
	}

	// A fork can have a branch of the same name.
	own, err := found.client.OpenChange(ctx, repo, branch.Name)
	if err != nil || own.Repo != found.change.Repo || own.Number != found.change.Number {
		return nil
	}

	return local
}

const (
	// maxPushDelay is how long a forge gets to show a push, which takes GitHub some seconds.
	maxPushDelay = time.Minute
	pushPoll     = 3 * time.Second
)

// latePushError says that the forge does not show the last push.
type latePushError struct {
	host   string // the name of the forge
	change forge.Change
	pushed string
}

func (e *latePushError) Error() string {
	return fmt.Sprintf(
		"%s still shows %.8s at the head of %s, but %.8s was pushed last; try again",
		e.host,
		e.change.HeadSHA,
		e.change.URL,
		e.pushed,
	)
}

// awaitPush waits until the change shows the last push to its branch, and after the delay fails with a *latePushError.
// It goes by the branch on the forge, which has a push at once. The user's repository does not always know of its own
// pushes: git notes them only for branches that it also fetches, which leaves them out in a shallow clone.
func awaitPush(ctx context.Context, found *foundChange, maxDelay time.Duration, progress io.Writer) error {
	host := review.Printable(found.change.Forge)
	begun := time.Now()

	tellUnknown := func(reason string) {
		_, _ = fmt.Fprintf(progress, "Cannot tell whether %s shows the last push: %s\n", host, review.Printable(reason))
	}

	// The head of a closed change stays, whatever is pushed.
	for isFirst := true; found.change.State == forge.StateOpen; isFirst = false {
		pushed, problem := "", forge.ErrNotFound
		if found.change.HeadRepo != "" {
			pushed, problem = found.client.Tip(ctx, found.change.HeadRepo, found.change.HeadBranch)
		}

		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case errors.Is(problem, forge.ErrNotFound):
			tellUnknown("the branch is gone, or the token cannot read the repository that has it")
			return nil
		case errors.As(problem, new(*forge.PermissionError)):
			tellUnknown(problem.Error())
			return nil
		case problem == nil && pushed == found.change.HeadSHA:
			return nil
		case problem != nil && isFirst:
			return problem
		}

		left := maxDelay - time.Since(begun)
		if left <= 0 {
			if problem != nil {
				return problem
			}

			return &latePushError{host: host, change: found.change, pushed: pushed}
		}

		if isFirst {
			_, _ = fmt.Fprintf(progress, "Waiting until %s shows the last push, %.8s\n", host, pushed)
		}

		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(min(pushPoll, left)):
		}

		current, err := found.client.Change(ctx, found.change.Repo, found.change.Number)

		switch {
		case err == nil:
			found.change = current
		case ctx.Err() != nil, errors.Is(err, forge.ErrNotFound), errors.As(err, new(*forge.PermissionError)),
			time.Since(begun) >= maxDelay:
			return err
		}
	}

	return nil
}

// firstWithChange asks the forges of the place in order until one has the change. When none has it, the error is that of the first
// one, which fits best.
func firstWithChange(
	ctx context.Context,
	place config.Place,
	find func(forge.Forge) (forge.Change, error),
) (foundChange, error) {
	var first error

	for _, site := range place.Sites {
		client, token, err := connect(ctx, place.File.Forges[site.Name])
		if err == nil {
			var change forge.Change
			if change, err = find(client); err == nil {
				return foundChange{file: place.File, client: client, token: token, change: change}, nil
			}
		}

		if ctx.Err() != nil {
			return foundChange{}, ctx.Err()
		}

		first = cmp.Or(first, err)
	}

	return foundChange{}, first
}
