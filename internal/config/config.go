// Package config reads the profiles, finds the one for a repository, and reads the secrets they refer to.
package config

import (
	"bytes"
	_ "embed"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/pelletier/go-toml/v2"
	"github.com/pelletier/go-toml/v2/unstable"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
)

// Config is the content of a profile.
type Config struct {
	Name      string               `toml:"-"`         // see the function Name
	Path      string               `toml:"-"`         // of the file
	Forges    map[string]*Forge    `toml:"forges"`    // by name
	Reviewers map[string]*Reviewer `toml:"reviewers"` // by name
	Review    Review               `toml:"review"`
}

// Forge is one account on GitHub or GitLab.
type Forge struct {
	Name         string     `toml:"-"`
	File         string     `toml:"-"` // the path of the profile
	Kind         forge.Kind `toml:"type"`
	URL          string     `toml:"url"`
	TokenFile    string     `toml:"token_file"` // the name of a file in AuthDir
	TokenEnv     string     `toml:"token_env"`
	TokenCommand string     `toml:"token_command"`
	Repositories []string   `toml:"repositories"` // that lgta may review, see forge.Site
}

// Site returns the forge as the package forge needs it.
func (f *Forge) Site() forge.Site {
	return forge.Site{Name: f.Name, Kind: f.Kind, URL: f.URL, Repositories: f.Repositories}
}

// NamedRepositories returns the repositories that the profile names exactly, without a "*" or a "!".
func (f *Forge) NamedRepositories() []string {
	return slices.DeleteFunc(slices.Clone(f.Repositories), func(pattern string) bool {
		return strings.ContainsAny(pattern, "*!")
	})
}

// Reviewer is an agent with its model, effort and credential.
type Reviewer struct {
	Name         string     `toml:"-"`
	File         string     `toml:"-"` // the path of its profile
	Agent        agent.Kind `toml:"agent"`
	Auth         agent.Auth `toml:"auth"`
	TokenFile    string     `toml:"token_file"` // the name of a file in AuthDir, like KeyFile
	TokenEnv     string     `toml:"token_env"`
	TokenCommand string     `toml:"token_command"`
	KeyFile      string     `toml:"key_file"`
	KeyEnv       string     `toml:"key_env"`
	KeyCommand   string     `toml:"key_command"`
	Model        string     `toml:"model"`      // as the agent's own command line takes it
	Effort       string     `toml:"effort"`     // likewise; empty leaves the choice to the agent
	Focus        string     `toml:"focus"`      // what to look for; empty means everything
	UseFor       string     `toml:"use_for"`    // when to pick this reviewer, for the agents that do the picking
	LocalOnly    bool       `toml:"local_only"` // never reviews a change on a forge
}

// Review holds the settings of every review.
type Review struct {
	Reviewers        []string       `toml:"reviewers"`
	Judge            string         `toml:"judge"`
	Rounds           int            `toml:"rounds"`
	MinSeverity      agent.Severity `toml:"min_severity"`
	MaxUSDPerDay     float64        `toml:"max_usd_per_day"`    // for reviewers on API keys
	Max5HourPercent  float64        `toml:"max_5_hour_percent"` // for reviewers on a subscription
	MaxWeeklyPercent float64        `toml:"max_weekly_percent"` // likewise
	ReviewerTimeout  Duration       `toml:"reviewer_timeout"`
}

// Duration is a time span written like "20m".
type Duration struct {
	time.Duration
}

// UnmarshalText reads a duration in Go's notation.
func (d *Duration) UnmarshalText(text []byte) error {
	parsed, err := time.ParseDuration(string(text))
	if err != nil {
		// Only with the text can the decoder tell the line and the key of a value without quotes.
		return unstable.NewParserError(text, `a duration is a string with a unit, such as "20m" or "1h30m"`)
	}

	d.Duration = parsed

	return nil
}

func defaults() *Config {
	return &Config{
		Review: Review{
			Rounds:           3,
			MinSeverity:      agent.SeverityMinor,
			MaxUSDPerDay:     20,
			Max5HourPercent:  80,
			MaxWeeklyPercent: 80,
			ReviewerTimeout:  Duration{20 * time.Minute},
		},
	}
}

var defaultURLs = map[forge.Kind]string{
	forge.KindGitHub: "https://github.com",
	forge.KindGitLab: "https://gitlab.com",
}

// Error lists everything that is wrong with a profile.
type Error struct {
	Path     string
	Problems []string
	// Incomplete says that a part is missing which every profile needs.
	Incomplete bool
}

func (e *Error) Error() string {
	message := e.Path + ": " + e.Problems[0]
	if len(e.Problems) > 1 {
		message = fmt.Sprintf("%s has %d problems:\n  %s", e.Path, len(e.Problems), strings.Join(e.Problems, "\n  "))
	}

	if e.Incomplete {
		message += "\n\n" + Example()
	}

	return message
}

//go:embed example.toml
var example string

// Example returns a small complete profile with a line that introduces it.
func Example() string {
	return "Example (\"lgta doctor\" says how to save the tokens):\n\n" + strings.TrimSpace(
		example,
	)
}

// Load reads and checks the profile at path. Content that is wrong gives an *Error.
func Load(path string) (*Config, error) {
	content, err := os.ReadFile(path) //nolint:gosec // the user chooses the file
	if errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf(
			`there is no profile at %s; create it with "lgta init"`,
			path,
		)
	}

	if err != nil {
		return nil, fmt.Errorf("reading the profile: %w", err)
	}

	return parse(path, content)
}

// parse checks the content of the profile at path.
func parse(path string, content []byte) (*Config, error) {
	cfg := defaults()
	cfg.Name, cfg.Path = Name(path), path

	if err := toml.NewDecoder(bytes.NewReader(content)).DisallowUnknownFields().Decode(cfg); err != nil {
		return nil, &Error{Path: path, Problems: decodeProblems(err)}
	}

	for name, f := range cfg.Forges {
		f.Name, f.File = name, path

		if f.URL == "" {
			f.URL = defaultURLs[f.Kind]
		}
	}

	for name, r := range cfg.Reviewers {
		r.Name, r.File = name, path
	}

	if problems := cfg.validate(); len(problems) > 0 {
		return nil, &Error{Path: path, Problems: problems, Incomplete: cfg.isIncomplete()}
	}

	return cfg, nil
}

func (c *Config) isIncomplete() bool {
	return len(c.Reviewers) == 0 || len(c.Review.Reviewers) == 0 || c.Review.Judge == ""
}

var wrongType = regexp.MustCompile(`cannot decode TOML (\w+) into`)

// decodeProblems describes what the TOML decoder rejected. It leaves out the lines of the file themselves, because
// somebody can put a secret there by mistake.
func decodeProblems(err error) []string {
	var (
		unknown *toml.StrictMissingError
		invalid *toml.DecodeError
	)

	switch {
	case errors.As(err, &unknown):
		problems := make([]string, 0, len(unknown.Errors))

		for _, field := range unknown.Errors {
			line, _ := field.Position()
			problems = append(problems, fmt.Sprintf("line %d: unknown key %s; %s",
				line, strings.Join(field.Key(), "."), unknownKeyAdvice(field.Key())))
		}

		return problems
	case errors.As(err, &invalid):
		line, _ := invalid.Position()
		message := strings.TrimPrefix(invalid.Error(), "toml: ")
		// The errors of strconv repeat the value.
		message, _, _ = strings.Cut(message, ": strconv.")

		if parts := wrongType.FindStringSubmatch(message); parts != nil {
			message = "this cannot be a " + parts[1]
		}

		if key := strings.Join(invalid.Key(), "."); key != "" {
			message = key + ": " + message
		}

		return []string{fmt.Sprintf("line %d: %s", line, message)}
	default:
		return []string{strings.TrimPrefix(err.Error(), "toml: ")}
	}
}

func unknownKeyAdvice(key toml.Key) string {
	switch key[len(key)-1] {
	case "token":
		return "use token_file, token_env or token_command, because the file holds no secrets"
	case "key":
		return "use key_file, key_env or key_command, because the file holds no secrets"
	default:
		return "check its spelling or remove it"
	}
}

// Sites returns the forges as the URL parsers need them, sorted by name.
func (c *Config) Sites() []forge.Site {
	sites := make([]forge.Site, 0, len(c.Forges))

	for _, name := range slices.Sorted(maps.Keys(c.Forges)) {
		sites = append(sites, c.Forges[name].Site())
	}

	return sites
}

// PickError says why a reviewer cannot be picked.
type PickError struct {
	Message string
}

func (e *PickError) Error() string { return e.Message }

// PickReviewers returns the reviewers with these names, or the default ones when names is empty. If all of them have a
// focus, the default ones are added, so that other problems are not missed. Only for a local branch can they be local_only.
func (c *Config) PickReviewers(names []string, isLocal bool) ([]*Reviewer, error) {
	if len(names) == 0 {
		names = c.Review.Reviewers
	}

	var picked []*Reviewer

	add := func(names []string) error {
		for _, name := range names {
			r, ok := c.Reviewers[name]
			if !ok {
				return &PickError{fmt.Sprintf("there is no reviewer %q; use %s", name, oneOf(c.reviewerNames(isLocal)))}
			}

			if r.LocalOnly && !isLocal {
				return &PickError{
					fmt.Sprintf("reviewer %q is only for local branches (--base); pick another one", name),
				}
			}

			if !slices.Contains(picked, r) {
				picked = append(picked, r)
			}
		}

		return nil
	}

	if err := add(names); err != nil {
		return nil, err
	}

	if !slices.ContainsFunc(picked, func(r *Reviewer) bool { return r.Focus == "" }) {
		if err := add(c.Review.Reviewers); err != nil {
			return nil, err
		}
	}

	return picked, nil
}

// reviewerNames returns the names of the reviewers for a local branch or for a change on a forge.
func (c *Config) reviewerNames(isLocal bool) []string {
	return slices.DeleteFunc(slices.Sorted(maps.Keys(c.Reviewers)), func(name string) bool {
		return c.Reviewers[name].LocalOnly && !isLocal
	})
}
