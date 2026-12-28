package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/agent/pi"
	"github.com/Ch00k/lgta/internal/agents"
	"github.com/Ch00k/lgta/internal/config"
	"github.com/Ch00k/lgta/internal/container"
	"github.com/Ch00k/lgta/internal/forge"
	"github.com/Ch00k/lgta/internal/review"
	"github.com/Ch00k/lgta/internal/skill"
)

const (
	examplesURL = "https://github.com/Ch00k/lgta/blob/main/docs/configuration.md#several-reviewers"

	// loginCheckTimeout limits the request that shows whether a token works.
	loginCheckTimeout = 20 * time.Second
)

// assignment matches a line of an .env file, but not the = at the end of a secret in Base64.
var assignment = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*=[^=]`)

// notInFileName matches what a web address can have and the name of a file for a token does not.
var notInFileName = regexp.MustCompile(`[^a-z0-9]+`)

// plainHost matches a host that stays unique when its dots become dashes, also with a number after it.
var plainHost = regexp.MustCompile(`^([a-z0-9]+\.)+[a-z][a-z0-9]*$`)

// shellVariable matches $NAME and ${NAME}.
var shellVariable = regexp.MustCompile(`^\$(\w+|\{\w+\})$`)

func initCommand(opts *options) *cobra.Command {
	return &cobra.Command{
		Use:   "init",
		Short: "Create a profile",
		Long:  `Create a profile. Run it again to add another one, for example for work.`,
		Args:  atMost(0),
		RunE: func(cmd *cobra.Command, _ []string) error {
			path, err := opts.profilePath(cmd)
			if err != nil {
				return err
			}

			if path != "" {
				if path, err = newProfilePath(path); err != nil {
					return err
				}
			}

			// The questions go to stderr, so that one has to be a terminal too.
			if !isTerminal(cmd.InOrStdin()) || !isTerminal(cmd.ErrOrStderr()) {
				return withoutTerminal(path)
			}

			s := &setup{questions: newQuestions(cmd.InOrStdin(), cmd.ErrOrStderr()), path: path}
			s.signIn = s.signInTo

			return s.run(cmd.Context())
		},
	}
}

// withoutTerminal says how to get a profile without the questions. The path is empty without --profile.
func withoutTerminal(path string) error {
	if path == "" {
		dir, err := config.Dir()
		if err != nil {
			return err
		}

		path = filepath.Join(dir, "NAME.toml")
	}

	return misuseError{fmt.Errorf("\"lgta init\" needs a terminal; run it there yourself, or write %s by hand. "+
		"%s\n\nMore examples: %s", path, config.Example(), examplesURL)}
}

// newProfilePath returns the full path of a new profile. Nothing may be there yet, and its name has to be right.
func newProfilePath(path string) (string, error) {
	if err := config.CheckName(config.Name(path)); err != nil {
		return "", misuseError{err}
	}

	path, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("looking for a profile: %w", err)
	}

	switch _, err := os.Lstat(path); {
	case err == nil:
		return "", misuseError{
			fmt.Errorf("the profile %q already exists: %s", config.Name(path), path),
		}
	case errors.Is(err, fs.ErrNotExist):
		return path, nil
	default:
		return "", fmt.Errorf("looking for a profile: %w", err)
	}
}

// setup is a run of the init command.
type setup struct {
	*questions

	path   string // of the new profile; empty until the user has named it, unless --profile did
	signIn func(ctx context.Context, kind agent.Kind) error
	others config.Files // that are there already

	overlaps      []string // with the repositories of the others, each with what to do
	secrets       []pastedSecret
	missing       []*secret // that the user adds later
	signIns       []signIn  // that are left to do
	hasUnverified bool      // the user keeps a token that did not work
}

// signIn is a subscription for which the user has to sign in.
type signIn struct {
	kind    agent.Kind
	name    string
	command string // that does it later
}

// pastedSecret is a secret that lgta saves after the last answer.
type pastedSecret struct {
	file  config.SecretFile
	value string
}

func (s *setup) run(ctx context.Context) error {
	var err error

	s.others, err = config.LoadFiles("")
	if err != nil && !errors.Is(err, config.ErrNoFile) {
		// It could hide that the new profile has the same repositories or tokens.
		return misuseError{err}
	}

	if s.path == "" {
		if err := s.askName(ctx); err != nil {
			return err
		}
	}

	f, err := s.askForge(ctx)
	if err != nil {
		return err
	}

	chosen := config.Setup{Forges: []*config.Forge{f}}

	if chosen.Reviewers, err = s.askReviewers(ctx); err != nil {
		return err
	}

	for _, reviewer := range chosen.Reviewers {
		chosen.DefaultReviewers = append(chosen.DefaultReviewers, reviewer.Name)
	}

	chosen.Judge = chosen.DefaultReviewers[0]

	// The secrets come first: with a profile, the user could not start again after an error.
	for _, secret := range s.secrets {
		if err := secret.file.Save(secret.value); err != nil {
			return err
		}
	}

	cfg, err := chosen.Write(s.path)
	if err != nil {
		return err
	}

	s.say("\nCreated %s", s.path)

	s.saySpendingLimit(chosen.Reviewers, cfg.Review.MaxUSDPerDay)

	if err := s.signInToAll(ctx); err != nil {
		// The profile is there, so the user cannot start again.
		s.sayNextSteps()
		return err
	}

	if len(s.overlaps)+len(s.missing)+len(s.signIns) > 0 || s.hasUnverified {
		s.sayNextSteps()
		return nil
	}

	return s.examine(ctx)
}

// signInToAll does the sign-ins. Those that fail and that the user does not try again are left. It returns an error only
// when the user stops it.
func (s *setup) signInToAll(ctx context.Context) error {
	left := s.signIns
	s.signIns = nil

	for len(left) > 0 {
		s.say("")

		err := s.signIn(ctx, left[0].kind)
		if err == nil {
			left = left[1:]
			continue
		}

		again := false

		if ctx.Err() == nil {
			s.say("Error: %v", err)
			again, err = s.confirm(ctx, "Try again?")
		}

		if err != nil {
			s.signIns = append(s.signIns, left...)
			return err
		}

		if !again {
			s.signIns = append(s.signIns, left[0])
			left = left[1:]
		}
	}

	return nil
}

// askName asks for the name of the new profile.
func (s *setup) askName(ctx context.Context) error {
	var (
		names    []string
		fallback string
	)

	for _, file := range s.others.All {
		names = append(names, file.Name)
	}

	for _, name := range []string{"work", "personal"} {
		if !slices.Contains(names, name) {
			fallback = name
		}
	}

	if len(names) > 0 {
		s.say("Existing profiles: %s", strings.Join(names, ", "))
	}

	return s.ask(ctx, "Profile name", fallback, func(answer string) error {
		if err := config.CheckName(answer); err != nil {
			return err
		}

		path, err := config.PathOf(answer)
		if err != nil {
			return err
		}

		s.path, err = newProfilePath(path)

		return err
	})
}

// saySpendingLimit says how much the reviewers on API keys may cost. Codex reports no cost, so the limit does not stop it.
func (s *setup) saySpendingLimit(reviewers []*config.Reviewer, maxUSDPerDay float64) {
	isLimited, exception := false, ""

	for _, reviewer := range reviewers {
		switch {
		case reviewer.Auth != agent.AuthAPIKey:
		case reviewer.Agent == agent.KindCodex:
			exception = ", not counting Codex"
		default:
			isLimited = true
		}
	}

	if isLimited {
		s.say("API key spending limit: %g USD a day%s", maxUSDPerDay, exception)
	}
}

func isInstalled(command string) bool {
	_, err := exec.LookPath(command)
	return err == nil
}

// forgeChoice is a place for repositories that the user can pick.
type forgeChoice struct {
	label string
	name  string // in the profile
	kind  forge.Kind
	url   string // empty when the user has to name it
}

var forgeChoices = []forgeChoice{
	{"GitHub", "github", forge.KindGitHub, "https://github.com"},
	{"GitLab", "gitlab", forge.KindGitLab, "https://gitlab.com"},
	{"GitHub Enterprise Server", "github-enterprise", forge.KindGitHub, ""},
	{"Self-hosted GitLab", "gitlab-server", forge.KindGitLab, ""},
}

func (s *setup) askForge(ctx context.Context) (*config.Forge, error) {
	labels := make([]string, len(forgeChoices))
	for i, choice := range forgeChoices {
		labels[i] = choice.label
	}

	picked, err := s.choose(ctx, "Which Git forge do you use?", labels, 0)
	if err != nil {
		return nil, err
	}

	choice := forgeChoices[picked]
	fileName := choice.name

	// Check wants a file for the token. askSecret sets the right one.
	f := &config.Forge{
		Name: choice.name, File: s.path, Kind: choice.kind, URL: choice.url, TokenFile: choice.name,
	}

	if f.URL == "" {
		err := s.ask(ctx, "URL, such as https://git.example.com", "", func(answer string) error {
			if answer == "" {
				return errors.New("a URL is needed")
			}

			f.URL = answer

			return f.Check()
		})
		if err != nil {
			return nil, err
		}

		fileName = serverName(f.URL)
	}

	login := ""

	err = s.askSecret(ctx, &secret{
		label:    "token",
		fileName: fileName,
		fileKind: "token",
		inFile:   &f.TokenFile,
		create:   "Create a token: " + tokenURL(f),
		get:      f.Token,
		try: func(ctx context.Context, token string) (result string, err error) {
			login, result, err = tryForge(ctx, f, token)
			return result, err
		},
	})
	if err != nil {
		return nil, err
	}

	return f, s.separate(ctx, f, cmp.Or(login, "owner"))
}

// separate asks which repositories belong to the new profile, if others have some in common with it.
func (s *setup) separate(ctx context.Context, f *config.Forge, owner string) error {
	if !config.IsInDir(s.path) || len(s.others.Overlaps(s.path, f)) == 0 {
		return nil
	}

	s.say("Another profile also uses %s.", f.URL)

	question := fmt.Sprintf("Repositories for %q, such as %s/*", config.Name(s.path), owner)

	err := s.ask(ctx, question, "", func(answer string) error {
		f.Repositories = splitList(answer)
		if len(f.Repositories) == 0 {
			return errors.New("name at least one")
		}

		return f.Check()
	})

	s.overlaps = s.others.Overlaps(s.path, f)

	return err
}

// serverName returns what the file for the token of a server of the user's own is named after. No two servers share a
// name, so that init never offers the token of one for another: an address that is more than a plain host gets a hash.
func serverName(address string) string {
	host := "server" // when nothing else is left of it

	if site, err := forge.ParseSiteURL(strings.TrimRight(address, "/")); err == nil {
		address = site.String()

		slug := strings.Trim(notInFileName.ReplaceAllString(site.Host, "-"), "-")
		if address == "https://"+site.Host && plainHost.MatchString(site.Host) && len(site.Host) <= 40 {
			return slug
		}

		host = cmp.Or(slug, host)
	}

	return fmt.Sprintf("%.40s-%.4x", host, sha256.Sum256([]byte(address)))
}

// tryForge returns the account that the token belongs to, and what to tell the user about that.
func tryForge(ctx context.Context, f *config.Forge, token string) (login, result string, err error) {
	client, err := newClient(f, token)
	if err != nil {
		return "", "", err
	}

	login, err = askLogin(ctx, client)

	return login, "Token works (" + login + ").", err
}

func askLogin(ctx context.Context, client forge.Forge) (string, error) {
	limited, cancel := context.WithTimeout(ctx, loginCheckTimeout)
	defer cancel()

	login, err := client.Login(limited)
	if err != nil && ctx.Err() == nil && limited.Err() != nil {
		return "", fmt.Errorf("there was no answer within %s", loginCheckTimeout)
	}

	return login, err
}

// tokenURL returns the page that creates a token for the forge, with the permissions filled in.
func tokenURL(f *config.Forge) string {
	address := strings.TrimSuffix(f.URL, "/")

	if f.Kind == forge.KindGitLab {
		return address + "/-/user_settings/personal_access_tokens?" +
			url.Values{"name": {"lgta"}, "scopes": {"api"}}.Encode()
	}

	return address + "/settings/personal-access-tokens/new?" + url.Values{
		"name": {"lgta"}, "contents": {"read"}, "issues": {"read"}, "pull_requests": {"write"},
		"statuses": {"write"},
	}.Encode()
}

// secret is a token or an API key that the user pastes, or that a sign-in to Claude has saved.
type secret struct {
	label string // for the texts
	// fileName and fileKind make up the name of the file that lgta keeps it in, after the name of the profile.
	fileName, fileKind string
	file               config.SecretFile // which askSecret sets
	inFile             *string           // the setting that names the file
	create             string            // says how to create one; can be empty
	isClaude           bool              // a token of a Claude subscription, for which the user signs in
	// get returns the secret from its file.
	get func(ctx context.Context) (string, error)
	// try says for the user how well the secret works, and fails when it does not. It is nil when trying it needs the image
	// for the agents or costs money.
	try func(ctx context.Context, value string) (string, error)
}

// askSecret asks for a secret until it works or the user wants to see to it later.
func (s *setup) askSecret(ctx context.Context, wanted *secret) error {
	s.say("")

	if done, err := s.takeSaved(ctx, wanted); done || err != nil {
		return err
	}

	if wanted.create != "" {
		s.say("%s", wanted.create)
	}

	for {
		if done, err := s.askPasted(ctx, wanted); done || err != nil {
			return err
		}
	}
}

// takeSaved offers the secrets that an earlier profile of this name has left behind, and reports whether the user takes one.
// Otherwise it chooses a file for a new one.
func (s *setup) takeSaved(ctx context.Context, wanted *secret) (bool, error) {
	saved, free, err := s.others.SecretFiles(wanted.fileName, wanted.fileKind, config.Name(s.path))
	if err != nil {
		return false, err
	}

	for _, wanted.file = range saved {
		*wanted.inFile = wanted.file.Name

		takes, err := s.confirm(ctx, fmt.Sprintf("Use the saved %s?", wanted.file.Name))
		if err != nil {
			return false, err
		}

		if !takes {
			continue
		}

		if done, err := s.trySaved(ctx, wanted); done || err != nil {
			return done, err
		}
	}

	wanted.file = free
	*wanted.inFile = free.Name

	return false, nil
}

// askPasted reports whether the user pasted a secret, which lgta saves after the last answer, or adds it later.
func (s *setup) askPasted(ctx context.Context, wanted *secret) (bool, error) {
	value, err := s.askHidden(ctx, fmt.Sprintf("Paste the %s (hidden)", wanted.label))
	if err != nil {
		return false, err
	}

	if value == "" {
		return s.postpone(ctx, wanted)
	}

	done, err := s.takePasted(ctx, wanted, value)
	if done {
		s.secrets = append(s.secrets, pastedSecret{wanted.file, value})
	}

	return done, err
}

// takePasted reports whether what the user pasted can be the secret, and works or stays anyway.
func (s *setup) takePasted(ctx context.Context, wanted *secret, value string) (bool, error) {
	isVariable := config.IsVariable(value) || shellVariable.MatchString(value) || os.Getenv(value) != ""
	if isVariable || !config.IsOneWord(value) || review.Printable(value) != value || assignment.MatchString(value) {
		s.say("Paste only the %s itself.", wanted.label)
		return false, nil
	}

	return s.try(ctx, wanted, value)
}

// postpone reports whether the user adds the secret later.
func (s *setup) postpone(ctx context.Context, wanted *secret) (bool, error) {
	later, err := s.confirm(ctx, "Add it later?")
	if later {
		s.missing = append(s.missing, wanted)
	}

	return later, err
}

// trySaved reports whether the secret in the file can stay as it is.
func (s *setup) trySaved(ctx context.Context, wanted *secret) (bool, error) {
	value, err := wanted.get(ctx)
	if err != nil {
		return s.keepBroken(ctx, wanted, err)
	}

	return s.try(ctx, wanted, value)
}

// try reports whether the secret works, or the user keeps it anyway.
func (s *setup) try(ctx context.Context, wanted *secret, value string) (bool, error) {
	if wanted.try == nil {
		return true, nil
	}

	var (
		result string
		err    error
	)

	steps := newSteps(ctx, s.out)
	steps.During(func() { result, err = wanted.try(ctx, value) })
	steps.Close()

	if err != nil {
		return s.keepBroken(ctx, wanted, err)
	}

	s.say("%s", result)

	return true, nil
}

func (s *setup) keepBroken(ctx context.Context, wanted *secret, problem error) (bool, error) {
	if ctx.Err() != nil {
		return false, ctx.Err()
	}

	s.say("The %s does not work: %v", wanted.label, problem)

	keeps, err := s.confirmOr(ctx, "Keep it anyway?", "n")
	s.hasUnverified = s.hasUnverified || keeps

	return keeps, err
}

func (s *setup) askReviewers(ctx context.Context) ([]*config.Reviewer, error) {
	labels := []string{"Claude Code", "Codex", "pi (other providers, with an API key)"}
	asks := []func(context.Context) (*config.Reviewer, error){s.askClaude, s.askCodex, s.askPi}

	var fallback []int

	if isInstalled("claude") {
		fallback = append(fallback, 0)
	}

	if isInstalled("codex") || s.hasCodexLogin(ctx) {
		fallback = append(fallback, 1)
	}

	if len(fallback) == 0 {
		fallback = []int{0}
	}

	picked, err := s.chooseSeveral(ctx, "Which agents should review?", labels, fallback)
	if err != nil {
		return nil, err
	}

	var reviewers []*config.Reviewer

	for _, index := range picked {
		reviewer, err := asks[index](ctx)
		if err != nil {
			return nil, err
		}

		reviewers = append(reviewers, reviewer)
	}

	return reviewers, nil
}

func (s *setup) askAuth(ctx context.Context, name string) (agent.Auth, error) {
	picked, err := s.choose(ctx, "How should "+name+" sign in?", []string{
		"Subscription",
		"API key (recommended for public repositories)",
	}, 0)

	return []agent.Auth{agent.AuthSubscription, agent.AuthAPIKey}[picked], err
}

func (s *setup) askClaude(ctx context.Context) (*config.Reviewer, error) {
	reviewer := &config.Reviewer{Name: "claude", File: s.path, Agent: agent.KindClaude}

	auth, err := s.askAuth(ctx, "Claude Code")
	if err != nil {
		return nil, err
	}

	reviewer.Auth = auth

	if auth == agent.AuthAPIKey {
		reviewer.Model, reviewer.Effort = "sonnet", "medium"

		return reviewer, s.askKey(ctx, reviewer, "Create an API key: https://platform.claude.com/settings/keys")
	}

	reviewer.Model, reviewer.Effort = "opus", "high"

	hasToken, err := s.takeSaved(ctx, &secret{
		label:    "token",
		fileName: reviewer.Name,
		fileKind: "token",
		inFile:   &reviewer.TokenFile,
		get:      credentialOf(reviewer),
	})
	if err == nil && !hasToken {
		s.signIns = append(s.signIns, signIn{agent.KindClaude, "Claude", config.ClaudeSignIn(s.path)})
	}

	return reviewer, err
}

func (s *setup) askCodex(ctx context.Context) (*config.Reviewer, error) {
	reviewer := &config.Reviewer{
		Name: "codex", File: s.path, Agent: agent.KindCodex, Model: "gpt-6.2-sol", Effort: "medium",
	}

	auth, err := s.askAuth(ctx, "Codex")
	if err != nil {
		return nil, err
	}

	reviewer.Auth = auth

	if auth == agent.AuthAPIKey {
		return reviewer, s.askKey(ctx, reviewer, "Create an API key: https://platform.openai.com/api-keys")
	}

	if !s.hasCodexLogin(ctx) {
		s.signIns = append(s.signIns, signIn{agent.KindCodex, "Codex", agents.CodexSignIn(s.path)})
	}

	return reviewer, nil
}

// hasCodexLogin reports whether lgta keeps a login to Codex for the new profile. It does not look at the login of the
// user's own Codex.
func (s *setup) hasCodexLogin(ctx context.Context) bool {
	_, err := agents.New(ctx, container.New("", io.Discard), &config.SecretCommands{},
		&config.Reviewer{Name: "codex", File: s.path, Agent: agent.KindCodex, Auth: agent.AuthSubscription})

	return err == nil
}

func (s *setup) askPi(ctx context.Context) (*config.Reviewer, error) {
	const (
		suggestion = "deepseek/deepseek-flash"
		effort     = "high" // the suggested model has it, many others do not
	)

	// Check wants a file for the key. askSecret sets the right one.
	reviewer := &config.Reviewer{
		Name: "pi", File: s.path, Agent: agent.KindPi, Auth: agent.AuthAPIKey, KeyFile: "pi",
	}

	s.say("")

	err := s.ask(ctx, "Model for pi (provider/model)", suggestion, func(answer string) error {
		reviewer.Model = answer

		if err := reviewer.Check(); err != nil {
			return err
		}

		_, err := pi.KeyVariable(answer)

		return err
	})
	if err != nil {
		return nil, err
	}

	reviewer.Name = pi.Provider(reviewer.Model)

	if reviewer.Model == suggestion {
		reviewer.Effort = effort
	}

	return reviewer, s.askKey(ctx, reviewer, "")
}

func (s *setup) askKey(ctx context.Context, reviewer *config.Reviewer, create string) error {
	return s.askSecret(ctx, &secret{
		label:    reviewer.Name + " API key",
		fileName: reviewer.Name,
		fileKind: "key",
		inFile:   &reviewer.KeyFile,
		create:   create,
		get:      credentialOf(reviewer),
	})
}

func credentialOf(reviewer *config.Reviewer) func(context.Context) (string, error) {
	return func(ctx context.Context) (string, error) { return reviewer.Credential(ctx, &config.SecretCommands{}) }
}

// examine runs the checks of the doctor command on the profile, and says how to start.
func (s *setup) examine(ctx context.Context) error {
	hasProblems := false

	s.say("")

	steps := newSteps(ctx, s.out)
	defer steps.Close()

	d := &doctor{
		steps: steps,
		report: func(c check) {
			hasProblems = hasProblems || c.State == checkProblem
			_, _ = fmt.Fprint(s.out, review.Printable(c.format()))
		},
	}

	if err := d.examine(ctx, s.path, ""); err != nil {
		return err
	}

	if hasProblems {
		s.say("\nFix the problems, then run: %s", s.command("doctor"))
		return nil
	}

	s.say("\nReady. Review the pull request of the current branch: %s", s.command("review"))

	return nil
}

// sayNextSteps lists what the user still has to do.
func (s *setup) sayNextSteps() {
	var steps []string

	for _, wanted := range s.missing {
		step := "Save the " + wanted.label + ": " + config.TokenCommandLine(wanted.file.Name, s.path)
		if wanted.create != "" {
			step = wanted.create + "\n     " + step
		}

		steps = append(steps, step)
	}

	for _, wanted := range s.signIns {
		steps = append(steps, "Sign in to "+wanted.name+": "+wanted.command)
	}

	if isSkillMissing() {
		steps = append(steps, "Install the skill for your coding agents: lgta skill install")
	}

	steps = append(steps, s.overlaps...)
	steps = append(steps, "Check the setup: "+s.command("doctor"))

	s.say("\nNext:")

	for i, step := range steps {
		s.say("  %d. %s", i+1, step)
	}
}

// command returns a command line that uses the new profile.
func (s *setup) command(args string) string {
	if config.IsInDir(s.path) {
		return "lgta " + args
	}

	return "lgta " + args + " " + config.Option(s.path)
}

// isSkillMissing reports whether a coding agent on this machine lacks the skill.
func isSkillMissing() bool {
	places, err := skill.Places()
	if err != nil {
		return false
	}

	return slices.ContainsFunc(places, func(place skill.Place) bool {
		state, err := place.State()
		return err == nil && state != skill.StateCurrent
	})
}
