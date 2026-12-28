package cli

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/agents"
	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/container"
	"github.com/Ch00k/lgta/internal/display"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/gitrepo"
	"github.com/Ch00k/lgta/internal/review"
	"github.com/Ch00k/lgta/internal/skill"
)

// checkState says how a check of the doctor command ended.
type checkState string

const (
	checkOK         checkState = "ok"
	checkWarning    checkState = "warning" // lgta works, but not everything
	checkProblem    checkState = "problem"
	checkNotChecked checkState = "not_checked"
)

// check is one line of the doctor command.
type check struct {
	Profile *string    `json:"profile"` // the name of the profile that it is about; nil for the machine
	Name    string     `json:"name"`
	State   checkState `json:"state"`
	Message string     `json:"message"` // with what to do about a problem
}

const hiddenVariableAdvice = "Claude Code cannot use this reviewer, because it hides " + config.HiddenVariable +
	"; use another variable, such as LGTA_CLAUDE_TOKEN"

func doctorCommand(opts *options) *cobra.Command {
	var asJSON bool

	cmd := &cobra.Command{
		Use:   "doctor [url]",
		Short: "Check the setup",
		Long: `Check this machine, the profiles, tokens and logins.

With the URL of a repository, also check what the token can do there.`,
		Args: atMost(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) > 0 && args[0] == "" {
				return misuseError{errors.New("the URL is empty")}
			}

			path, err := opts.profilePath(cmd)
			if err != nil {
				return err
			}

			checks := []check{}
			problems := 0

			steps := newSteps(cmd.Context(), cmd.ErrOrStderr())
			defer steps.Close()

			d := &doctor{
				steps: steps,
				report: func(c check) {
					if c.State == checkProblem {
						problems++
					}

					checks = append(checks, c)

					if !asJSON {
						_, _ = fmt.Fprint(cmd.OutOrStdout(), review.Printable(c.format()))
					}
				},
			}

			if err := d.examine(cmd.Context(), path, strings.Join(args, "")); err != nil {
				return err
			}

			if asJSON {
				err = review.WriteJSON(cmd.OutOrStdout(), map[string]any{"ok": problems == 0, "checks": checks})
			}

			if problems > 0 {
				err = errors.Join(err, fmt.Errorf("problems found: %d", problems))
			}

			return err
		},
	}

	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")

	return cmd
}

func (c check) format() string {
	const indent = "             "

	name := c.Name
	if c.Profile != nil {
		name = *c.Profile + ": " + name
	}

	message := strings.ReplaceAll(strings.TrimSpace(c.Message), "\n", "\n"+indent)

	return strings.ReplaceAll(fmt.Sprintf("%-11s  %s: %s\n",
		strings.ReplaceAll(string(c.State), "_", " "), name, message), indent+"\n", "\n")
}

// doctor runs the checks of the doctor command one after the other. None of them stops the others.
type doctor struct {
	steps  *display.Display // paused, so that nothing gets in the way of the results and of commands that print tokens
	report func(check)

	profile  *string // the name of the profile that the checks are about; nil for the machine
	commands config.SecretCommands
	answers  map[string]answer // by the plan, which reviewers can share, also those of several profiles
}

func (d *doctor) add(name string, state checkState, format string, args ...any) {
	d.report(check{Profile: d.profile, Name: name, State: state, Message: fmt.Sprintf(format, args...)})
}

// examine runs all checks: those of the machine, and those of the profile at the path, or without one, of all. It
// fails only when the address is not that of a repository, or when the user stops it.
func (d *doctor) examine(ctx context.Context, path, address string) error {
	// After Ctrl-C the remaining checks fail only because of it.
	report := d.report
	d.report = func(c check) {
		if ctx.Err() == nil {
			report(c)
		}
	}
	d.answers = map[string]answer{}

	var (
		paths    = []string{path}
		others   []string
		missing  error
		files    = config.Files{IsNamed: path != ""}
		problems = map[string]error{} // by the path
	)

	if path == "" {
		paths, others, missing = config.Paths()
	}

	for _, path := range paths {
		if file, err := config.Load(path); err != nil {
			problems[path] = err
		} else {
			files.All = append(files.All, file)
		}
	}

	isComplete := missing == nil && len(problems) == 0

	here, several, err := findPlaces(ctx, files, address)
	if err != nil && isComplete {
		return misuseError{err}
	}

	d.checkGit()
	canRun := d.checkDocker(ctx)
	d.checkStore(ctx)
	d.checkCache()
	d.checkSkill()

	if missing != nil {
		d.add("profile", checkProblem, "%v", missing)
	}

	// Somebody can expect a file with another ending to count.
	if len(others) > 0 {
		state := checkOK
		if missing != nil {
			state = checkWarning
		}

		d.add("profile", state, "ignored, because the name does not end in .toml: %s",
			strings.Join(others, ", "))
	}

	if several != nil {
		d.add("profile", checkWarning, "%v", several)
	}

	for _, path := range paths {
		d.profile = new(config.Name(path))

		at := slices.IndexFunc(files.All, func(file *config.Config) bool { return file.Path == path })
		if at < 0 {
			d.add("profile", checkProblem, "%v", problems[path])
			d.add("forges and reviewers", checkNotChecked, "fix the profile first")

			continue
		}

		file := files.All[at]
		d.addProfile(file)
		d.checkForges(ctx, file, here[file])
		d.checkReviewers(ctx, file, canRun)
	}

	return ctx.Err()
}

// findPlaces returns the repository at the address, or without one, that of the current directory, in every profile
// that has a forge on its server. When a review there would not know which profile to use, several says why.
func findPlaces(
	ctx context.Context,
	files config.Files,
	address string,
) (found map[*config.Config]config.Place, several, err error) {
	remote := address
	if address == "" {
		remote = currentRemote(ctx)
	}

	places, err := files.Places(remote)
	if err != nil {
		if address == "" {
			err = nil // the user can run this anywhere
		}

		return nil, nil, err
	}

	found = map[*config.Config]config.Place{}
	covered := 0

	for _, place := range places {
		found[place.File] = place

		if place.IsCovered() {
			covered++
		}
	}

	if covered > 1 {
		_, several = files.ForRepository(remote)
	}

	return found, several, nil
}

// currentRemote returns the address of the remote of the current branch, or nothing if there is none.
func currentRemote(ctx context.Context) string {
	local, err := openLocal(ctx)
	if err != nil {
		return ""
	}

	branch, err := local.Branch(ctx)
	if err != nil {
		return ""
	}

	return branch.RemoteURL
}

// holderOf returns the name of the forge that a review of a change in the repository uses: the first whose token can read
// changes there. When none can, it is the first one, which fits best. It is empty without a repository.
func holderOf(ctx context.Context, place config.Place, clients map[string]forgeClient) string {
	if len(place.Sites) == 0 {
		return ""
	}

	// Without another one there is nothing to choose.
	if len(place.Sites) > 1 {
		for _, site := range place.Sites {
			if clients[site.Name].canReadChanges(ctx, place.Ref.Repo) {
				return site.Name
			}
		}
	}

	return place.Sites[0].Name
}

// forgeClient is the client of a forge, or why there is none. It is kept, because a password manager can ask the user
// each time it gives the token.
type forgeClient struct {
	client forge.Forge
	err    error
}

func (c forgeClient) canReadChanges(ctx context.Context, repo string) bool {
	if c.err != nil {
		return false
	}

	permissions, err := c.client.Permissions(ctx, repo)

	return err == nil && !slices.ContainsFunc(permissions, func(p forge.Permission) bool {
		return p.Action == forge.ActionReadChanges && len(p.Refusals) > 0
	})
}

func (d *doctor) addProfile(cfg *config.Config) {
	d.add(
		"profile",
		checkOK,
		"%s\nreviewers: %s; judge: %s\nlimits: %d rounds, %g USD a day, %g%% of 5 hours, %g%% of the week",
		cfg.Path,
		strings.Join(cfg.Review.Reviewers, ", "),
		cfg.Review.Judge,
		cfg.Review.Rounds,
		cfg.Review.MaxUSDPerDay,
		cfg.Review.Max5HourPercent,
		cfg.Review.MaxWeeklyPercent,
	)
}

func (d *doctor) checkGit() {
	version, err := gitrepo.Version()
	if err != nil {
		d.add("git", checkProblem, "%v", err)
		return
	}

	d.add("git", checkOK, "%s", version)
}

// checkDocker reports whether agents can run now.
func (d *doctor) checkDocker(ctx context.Context) bool {
	hasImage, err := container.Check(ctx)

	switch {
	case err != nil:
		d.add("Docker", checkProblem, "%v", err)
	case hasImage:
		d.add("Docker", checkOK, "works")
	default:
		d.add(
			"Docker",
			checkOK,
			"works; the first review takes a few minutes longer, to build an image",
		)
	}

	return err == nil && hasImage
}

func (d *doctor) checkStore(ctx context.Context) {
	history, err := openStore(ctx)
	if err == nil {
		err = history.Close()
	}

	if err != nil {
		d.add("database", checkProblem, "%v", err)
		return
	}

	d.add("database", checkOK, "works")
}

func (d *doctor) checkCache() {
	const name = "cache"

	if dir, err := config.CacheDir(); err != nil {
		d.add(name, checkProblem, "%v", err)
	} else if err := tryCache(dir); err != nil {
		d.add(name, checkProblem, "cannot write to %s: %v; make all of it yours, or set XDG_CACHE_HOME", dir, err)
	} else {
		d.add(name, checkOK, "works")
	}
}

// tryCache also tries what is in the cache: the clones, the directory for running reviews, and the lock files. After a run
// with sudo, some of them can belong to root.
func tryCache(dir string) error {
	if err := tryWriting(dir); err != nil {
		return err
	}

	for _, pattern := range []string{"*", "*/*"} {
		names, err := fs.Glob(os.DirFS(dir), pattern)
		if err != nil {
			return err
		}

		for _, name := range names {
			const forWriting = 2 // W_OK in C

			path := filepath.Join(dir, name)

			// Another review can remove its files at any time.
			if err := syscall.Access(path, forWriting); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return &fs.PathError{Op: "open", Path: path, Err: err}
			}
		}
	}

	return nil
}

// tryWriting creates the directory if it does not exist, and for a moment a file in it.
func tryWriting(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}

	file, err := os.CreateTemp(dir, "doctor-*")
	if err != nil {
		return err
	}

	return errors.Join(file.Close(), os.Remove(file.Name()))
}

func (d *doctor) checkForges(ctx context.Context, cfg *config.Config, here config.Place) {
	if len(cfg.Forges) == 0 {
		d.add("forges", checkOK, `none; only "lgta review --base" works`)
	}

	clients := map[string]forgeClient{}

	for _, name := range slices.Sorted(maps.Keys(cfg.Forges)) {
		client, _, err := connect(ctx, cfg.Forges[name])
		clients[name] = forgeClient{client: client, err: err}
	}

	holder := holderOf(ctx, here, clients)

	hereRepo := here.Ref.Repo

	for _, name := range slices.Sorted(maps.Keys(cfg.Forges)) {
		repos := cfg.Forges[name].NamedRepositories()

		isNamed := slices.ContainsFunc(repos, func(repo string) bool { return strings.EqualFold(repo, hereRepo) })
		if holder == name && !isNamed {
			repos = append(repos, hereRepo)
		}

		var covered []string

		for _, repo := range repos {
			if cfg.Forges[name].Site().Covers(repo) {
				covered = append(covered, repo)
				continue
			}

			d.add("forges."+name+", "+repo, checkNotChecked, "the profile does not allow this repository")
		}

		d.checkForge(ctx, cfg.Forges[name], clients[name], covered)
	}
}

func (d *doctor) checkForge(ctx context.Context, cfg *config.Forge, connected forgeClient, repos []string) {
	name := "forges." + cfg.Name

	if connected.err != nil {
		d.add(name, checkProblem, "%v", connected.err)
		return
	}

	var (
		login string
		err   error
	)

	d.steps.During(func() { login, err = connected.client.Login(ctx) })

	if err != nil {
		d.add(name, checkProblem, "%v", err)
		return
	}

	d.add(name, checkOK, "token works (%s)", login)

	if len(repos) == 0 {
		d.add(
			name,
			checkNotChecked,
			"token permissions; to check them: lgta doctor %s/owner/name",
			strings.TrimSuffix(cfg.URL, "/"),
		)
	}

	for _, repo := range repos {
		d.checkPermissions(ctx, name+", "+repo, connected.client, repo)
	}
}

func (d *doctor) checkPermissions(ctx context.Context, name string, client forge.Forge, repo string) {
	var (
		permissions []forge.Permission
		err         error
	)

	d.steps.During(func() { permissions, err = client.Permissions(ctx, repo) })

	if err != nil {
		d.add(name, checkProblem, "%v", err)
		return
	}

	verbs := map[forge.Action]string{
		forge.ActionReadChanges:    "read changes",
		forge.ActionReadCode:       "read the code",
		forge.ActionPostReviews:    "post reviews",
		forge.ActionSetStatuses:    "write commit statuses",
		forge.ActionResolveThreads: "resolve threads",
	}

	var allowed []string

	for _, permission := range permissions {
		if len(permission.Refusals) == 0 {
			allowed = append(allowed, verbs[permission.Action])
		}
	}

	if len(allowed) > 0 {
		d.add(name, checkOK, "token can %s", strings.Join(allowed, ", "))
	}

	for _, permission := range permissions {
		if len(permission.Refusals) == 0 {
			continue
		}

		state, effect := checkProblem, ""

		switch permission.Action {
		case forge.ActionPostReviews:
			effect = "; only --dry-run works"
		case forge.ActionSetStatuses:
			state = checkWarning
			effect = "; running reviews are not shown, and two machines can review the same change"
		case forge.ActionResolveThreads:
			state = checkWarning
			effect = "; threads of settled findings stay open"
		}

		d.add(name, state, "token cannot %s: %s%s", verbs[permission.Action],
			strings.Join(permission.Refusals, "; "), effect)
	}
}

// answer is what a subscription says about its limits.
type answer struct {
	limits []agent.Limit
	err    error
}

func (d *doctor) checkReviewers(ctx context.Context, cfg *config.Config, canRun bool) {
	cacheDir, err := config.CacheDir()
	if err != nil {
		d.add("reviewers", checkProblem, "%v", err)
		return
	}

	runner := container.New(cacheDir, d.steps)

	for _, name := range slices.Sorted(maps.Keys(cfg.Reviewers)) {
		reviewer := cfg.Reviewers[name]
		name = "reviewers." + name

		created, err := agents.New(ctx, runner, &d.commands, reviewer)

		switch {
		case err != nil:
			d.add(name, checkProblem, "%s", strings.TrimPrefix(err.Error(), name+": "))
		case reviewer.Auth == agent.AuthAPIKey:
			d.add(name, checkOK, "API key saved (not tried, because that costs money)")
		case reviewer.Agent == agent.KindCodex:
			d.add(name, checkOK, "signed in (not tried)")
		case !canRun:
			d.add(name, checkNotChecked, "token saved; the first review tries it")
		default:
			plan := reviewer.Plan()

			asked, ok := d.answers[plan]
			if !ok {
				d.steps.During(func() { asked.limits, asked.err = review.PlanLimits(ctx, created) })
				d.answers[plan] = asked
			}

			d.addPlan(name, reviewer.Model, asked, maxPlanPercent(cfg))
		}

		// When Claude Code runs doctor and the token is there, something passes it on, such as a wrapper.
		if err == nil && reviewer.TokenEnv == config.HiddenVariable && os.Getenv("CLAUDECODE") == "" {
			d.add(name, checkWarning, hiddenVariableAdvice)
		}
	}
}

func (d *doctor) addPlan(name, model string, plan answer, maxPercent review.PlanPercent) {
	if plan.err != nil {
		d.add(name, checkProblem, "%v", plan.err)
		return
	}

	var used []string

	state, effect := checkOK, ""

	for _, limit := range plan.limits {
		text := fmt.Sprintf("%.0f%% of the %s used", limit.UsedPercent, limit.Name())

		if percent, setting := maxPercent.Of(limit); limit.UsedPercent >= percent {
			state, effect = checkWarning, "; reviews skip this reviewer"

			if !limit.ResetsAt.IsZero() {
				text += ", resets " + formatTime(limit.ResetsAt)
			}

			if setting != "" {
				text += fmt.Sprintf(" (%s is %g)", setting, percent)
			}
		}

		used = append(used, text)
	}

	d.add(name, state, "token works; %s%s; model %s not tried", strings.Join(used, ", "), effect, model)
}

func (d *doctor) checkSkill() {
	const name = "skill"

	places, err := skill.Places()
	if err != nil {
		d.add(name, checkWarning, "%v", err)
		return
	}

	if len(places) == 0 {
		d.add(name, checkNotChecked, "no Claude Code, Codex or pi found")
		return
	}

	for _, place := range places {
		state, err := place.State()

		switch {
		case err != nil:
			d.add(name, checkWarning, "for %s: %v", nameAgents(place), err)
		case state == skill.StateCurrent:
			d.add(name, checkOK, "installed for %s", nameAgents(place))
		default:
			d.add(name, checkWarning, `%s for %s; run "lgta skill install"`, state, nameAgents(place))
		}
	}

	if _, err := exec.LookPath("lgta"); err != nil {
		d.add(name, checkWarning, "lgta is not in your PATH, so coding agents cannot start it")
	}
}
