package config

import (
	"errors"
	"fmt"
	"maps"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
)

var (
	// sectionName keeps the names of reviewers usable in comma-separated lists, and all names in paths. The names of the
	// profiles follow it too.
	sectionName  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]*$`)
	variableName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	fileName     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*$`)

	forgeKinds = []forge.Kind{forge.KindGitHub, forge.KindGitLab}
	agentKinds = []agent.Kind{agent.KindClaude, agent.KindCodex, agent.KindPi}
	auths      = []agent.Auth{agent.AuthSubscription, agent.AuthAPIKey}
)

// problems collects what is wrong, each with the setting it is about.
type problems []string

func (p *problems) add(key, format string, args ...any) {
	*p = append(*p, key+": "+fmt.Sprintf(format, args...))
}

// first returns the first problem without the setting it is about, or nil.
func (p problems) first() error {
	if len(p) == 0 {
		return nil
	}

	_, problem, _ := strings.Cut(p[0], ": ")

	return errors.New(problem)
}

// Check returns the first problem of the forge as the profile would have it. It does not name the setting.
func (f *Forge) Check() error {
	var found problems

	f.validate(&found)

	return found.first()
}

// Check returns the first problem of the reviewer as the profile would have it. It does not name the setting.
func (r *Reviewer) Check() error {
	var found problems

	r.validate(&found)

	return found.first()
}

func (c *Config) validate() []string {
	var found problems

	if !sectionName.MatchString(c.Name) {
		found = append(found, "rename the file: the name of a profile "+namesHave)
	}

	for _, name := range slices.Sorted(maps.Keys(c.Forges)) {
		c.Forges[name].validate(&found)
	}

	for _, name := range c.reviewerNames(true) {
		c.Reviewers[name].validate(&found)
	}

	c.validateReview(&found)

	return found
}

func (f *Forge) validate(found *problems) {
	section := "forges." + f.Name

	checkSectionName(found, section, f.Name)

	if f.Kind == "" {
		found.add(section+".type", "missing; set it to %s", oneOf(forgeKinds))
	} else if !slices.Contains(forgeKinds, f.Kind) {
		found.add(section+".type", "unknown type %q; use %s", f.Kind, oneOf(forgeKinds))
	}

	if f.URL != "" {
		if advice := checkForgeURL(f.Kind, f.URL); advice != "" {
			found.add(section+".url", "%s", advice)
		}
	}

	checkSource(found, section, "token", f.token(), "")

	if f.Repositories != nil && len(f.Repositories) == 0 {
		found.add(section+".repositories",
			"empty; name at least one, or remove the line to allow all")
	}

	for i, pattern := range f.Repositories {
		if !forge.ValidPattern(f.Kind, pattern) {
			found.add(section+".repositories",
				`entry %d is wrong; write "owner/name", "owner/*", or "!owner/*" to exclude them`, i+1)
		}
	}
}

// checkForgeURL returns what to do about an unusable address, or nothing. It does not repeat the address, which can
// contain a password.
func checkForgeURL(kind forge.Kind, raw string) string {
	u, err := url.Parse(raw)

	switch {
	case err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http"):
		return "not a URL; write it like https://gitlab.example.com"
	case u.User != nil || u.RawQuery != "" || u.Fragment != "":
		return "write only the address, like https://gitlab.example.com"
	case kind == forge.KindGitHub && strings.Trim(u.Path, "/") != "":
		return "write only the address, like https://github.com; owners go in repositories"
	case u.Scheme == "http" && !isLoopback(u.Hostname()):
		return "use https, because http is not encrypted"
	default:
		return ""
	}
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

func (r *Reviewer) validate(found *problems) {
	section := "reviewers." + r.Name

	checkSectionName(found, section, r.Name)

	switch {
	case r.Agent == "":
		found.add(section+".agent", "missing; set it to %s", oneOf(agentKinds))
	case r.Agent == "antigravity":
		found.add(section+".agent", "antigravity is not supported yet; use %s", oneOf(agentKinds))
	case !slices.Contains(agentKinds, r.Agent):
		found.add(section+".agent", "unknown agent %q; use %s", r.Agent, oneOf(agentKinds))
	default:
		r.validateCredential(found, section)
		r.validateModel(found, section)
	}
}

func (r *Reviewer) validateCredential(found *problems, section string) {
	hasToken, hasKey := r.token() != source{}, r.key() != source{}

	switch {
	case r.Auth == "":
		found.add(section+".auth", "missing; set it to %s", oneOf(auths))
	case !slices.Contains(auths, r.Auth):
		found.add(section+".auth", "unknown value; use %s", oneOf(auths))
	case r.Auth == agent.AuthSubscription && r.Agent == agent.KindPi:
		found.add(
			section+".auth",
			`pi has no subscription; use "api-key" with key_file, key_env or key_command`,
		)
	case r.Auth == agent.AuthAPIKey:
		if hasToken {
			found.add(
				section,
				"an API key needs key_file, key_env or key_command, not token_file, token_env or token_command",
			)
			return
		}

		checkSource(found, section, "key", r.key(), "")
	case hasKey:
		found.add(section, `key_file, key_env and key_command need auth = "api-key"`)
	case r.Agent == agent.KindCodex:
		if hasToken {
			found.add(
				section,
				"a Codex subscription needs no token; remove token_file, token_env and token_command",
			)
		}
	default:
		checkSource(found, section, "token", r.token(), `; "lgta login claude" creates one for token_file`)
	}
}

func (r *Reviewer) validateModel(found *problems, section string) {
	if r.Model == "" {
		found.add(section+".model", "missing; set it to a model that %s accepts", r.Agent)
		return
	}

	provider, model, _ := strings.Cut(r.Model, "/")
	if r.Agent == agent.KindPi && (provider == "" || model == "") {
		found.add(section+".model", `pi needs the provider too; write it like "deepseek/<model>"`)
	}
}

func (c *Config) validateReview(found *problems) {
	if len(c.Reviewers) == 0 {
		found.add("reviewers", "none configured; add a [reviewers.<name>] section")
		return
	}

	names := c.reviewerNames(false)
	if len(names) == 0 {
		found.add("reviewers", "all have local_only; add one without it, for pull requests and as the judge")
		return
	}

	c.validateDefaultReviewers(found, names)

	if c.Review.Judge == "" {
		found.add("review.judge", "missing; name the reviewer that checks the findings: %s", oneOf(names))
	} else if c.Reviewers[c.Review.Judge] == nil {
		found.add("review.judge", "there is no reviewer %q; use %s", c.Review.Judge, oneOf(names))
	} else if c.Reviewers[c.Review.Judge].LocalOnly {
		found.add("review.judge", localOnlyProblem, c.Review.Judge, oneOf(names))
	}

	if c.Review.Rounds < 1 {
		found.add("review.rounds", "must be 1 or more")
	}

	if !slices.Contains(agent.Severities, c.Review.MinSeverity) {
		found.add("review.min_severity", "unknown severity %q; use %s", c.Review.MinSeverity, oneOf(agent.Severities))
	}

	// Written so that a NaN fails too.
	if !(c.Review.MaxUSDPerDay > 0) {
		found.add("review.max_usd_per_day", "must be more than 0")
	}

	if !(c.Review.Max5HourPercent > 0 && c.Review.Max5HourPercent <= 100) {
		found.add("review.max_5_hour_percent", "must be more than 0 and at most 100")
	}

	if !(c.Review.MaxWeeklyPercent > 0 && c.Review.MaxWeeklyPercent <= 100) {
		found.add("review.max_weekly_percent", "must be more than 0 and at most 100")
	}

	if c.Review.ReviewerTimeout.Duration <= 0 {
		found.add("review.reviewer_timeout", `must be longer than 0, such as "20m"`)
	}
}

const localOnlyProblem = "%q has local_only, but would run on pull requests too; use %s"

func (c *Config) validateDefaultReviewers(found *problems, names []string) {
	const key = "review.reviewers"

	if len(c.Review.Reviewers) == 0 {
		found.add(key, "missing; list the reviewers to use by default, such as [%q]", names[0])
		return
	}

	general, needed := false, "without a focus"

	for i, name := range c.Review.Reviewers {
		r := c.Reviewers[name]

		switch {
		case r == nil:
			found.add(key, "there is no reviewer %q; use %s", name, oneOf(names))
			return
		case slices.Contains(c.Review.Reviewers[:i], name):
			found.add(key, "%q is there twice", name)
		case r.LocalOnly:
			found.add(key, localOnlyProblem, name, oneOf(names))

			needed = "without a focus and without local_only"
		}

		general = general || (r.Focus == "" && !r.LocalOnly)
	}

	if !general {
		found.add(key, "add one %s, because the others miss everything else", needed)
	}
}

const namesHave = "can have only letters, digits, - and _, and starts with a letter or digit"

func checkSectionName(found *problems, section, name string) {
	if !sectionName.MatchString(name) {
		found.add(section, "a name "+namesHave)
	}
}

// checkSource checks that a secret has exactly one source. The hint tells how to get the secret.
func checkSource(found *problems, section, secret string, from source, hint string) {
	var set []string

	for _, setting := range []struct{ suffix, value string }{
		{"_file", from.file}, {"_env", from.variable}, {"_command", from.command},
	} {
		if setting.value != "" {
			set = append(set, secret+setting.suffix)
		}
	}

	switch {
	case len(set) == 0:
		found.add(section, "no %[1]s; set %[1]s_file, %[1]s_env or %[1]s_command%[2]s", secret, hint)
	case len(set) > 1:
		found.add(section, "%s are set; keep only one", strings.Join(set, " and "))
	case from.file != "" && !fileName.MatchString(from.file):
		found.add(
			section+"."+secret+"_file",
			"must be a file name without a path; it can have only letters, digits, -, _ and dots, and starts with a "+
				"letter or digit",
		)
	case strings.EqualFold(from.file, "codex"): // which is the same file on a Mac
		found.add(section+"."+secret+"_file", "use another name; the Codex login has this one")
	case from.variable != "" && !variableName.MatchString(from.variable):
		found.add(section+"."+secret+"_env", "must be the name of an environment variable, not the %s itself", secret)
	}
}

// oneOf lists the allowed values for a sentence, as they are written in the file.
func oneOf[T ~string](values []T) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = fmt.Sprintf("%q", string(value))
	}

	if len(quoted) == 1 {
		return quoted[0]
	}

	return strings.Join(quoted[:len(quoted)-1], ", ") + " or " + quoted[len(quoted)-1]
}
