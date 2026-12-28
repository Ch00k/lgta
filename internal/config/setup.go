package config

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/Ch00k/lgta/internal/agent"
)

// Setup is what the user chooses for a new profile. Everything else keeps its default.
type Setup struct {
	Forges           []*Forge
	Reviewers        []*Reviewer
	DefaultReviewers []string
	Judge            string
}

// Write creates the profile at path and returns what Load makes of it. It never replaces a file, and leaves
// none behind when it fails.
func (s Setup) Write(path string) (*Config, error) {
	content := []byte(s.text(path))

	cfg, err := parse(path, content)
	if err != nil {
		return nil, err
	}

	if err := create(path, content); err != nil {
		return nil, fmt.Errorf("writing the profile: %w", err)
	}

	return cfg, nil
}

// create writes a new file that only the user can read.
func create(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	//nolint:gosec // the user chooses the file
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("%s was created in the meantime", path)
	}

	if err != nil {
		return err
	}

	_, err = file.Write(content)
	if err = errors.Join(err, file.Close()); err != nil {
		return errors.Join(err, os.Remove(path))
	}

	return nil
}

// text returns the content of a file at the path.
func (s Setup) text(path string) string {
	var text strings.Builder

	for _, f := range s.Forges {
		f.write(&text)
	}

	for _, r := range s.Reviewers {
		r.write(&text, path)
	}

	text.WriteString(
		"# The reviewers of a change that does not name others. The judge checks their findings.\n[review]\n",
	)
	fmt.Fprintf(&text, "reviewers = %s\n", quoteList(s.DefaultReviewers))
	writeSetting(&text, "judge", s.Judge)

	return text.String()
}

func (f *Forge) write(text *strings.Builder) {
	if len(f.Repositories) == 0 {
		text.WriteString(`# lgta may review every repository that the token reaches. To limit that, add ` +
			"repositories = [\"owner/*\"].\n")
	} else {
		text.WriteString("# lgta may review what repositories allows.\n")
	}

	fmt.Fprintf(text, "[forges.%s]\n", f.Name)
	writeSetting(text, "type", string(f.Kind))

	if f.URL != defaultURLs[f.Kind] {
		writeSetting(text, "url", f.URL)
	}

	writeSetting(text, "token_file", f.TokenFile)
	writeSetting(text, "token_env", f.TokenEnv)
	writeSetting(text, "token_command", f.TokenCommand)

	if len(f.Repositories) > 0 {
		fmt.Fprintf(text, "repositories = %s\n", quoteList(f.Repositories))
	}

	text.WriteString("\n")
}

func (r *Reviewer) write(text *strings.Builder, path string) {
	switch {
	case r.Agent == agent.KindPi:
		text.WriteString("# The model is the provider and any of its models that \"pi --model\" takes.\n")
	case r.Agent == agent.KindClaude && r.Auth == agent.AuthSubscription:
		text.WriteString("# \"lgta login claude\" creates the token, which is valid for a year. " +
			"The model can be any that \"claude --model\" takes.\n")
	case r.Agent == agent.KindCodex && r.Auth == agent.AuthSubscription:
		// A path can have characters that a comment cannot.
		option := "--profile <path of this file>"
		if IsInDir(path) {
			option = Option(path)
		}

		fmt.Fprintf(text, "# \"lgta login codex %s\" signs in. The model can be any that \"codex --model\" takes.\n",
			option)
	default:
		fmt.Fprintf(text, "# The model can be any that \"%s --model\" takes.\n", r.Agent)
	}

	fmt.Fprintf(text, "[reviewers.%s]\n", r.Name)
	writeSetting(text, "agent", string(r.Agent))
	writeSetting(text, "auth", string(r.Auth))
	writeSetting(text, "token_file", r.TokenFile)
	writeSetting(text, "token_env", r.TokenEnv)
	writeSetting(text, "token_command", r.TokenCommand)
	writeSetting(text, "key_file", r.KeyFile)
	writeSetting(text, "key_env", r.KeyEnv)
	writeSetting(text, "key_command", r.KeyCommand)
	writeSetting(text, "model", r.Model)
	writeSetting(text, "effort", r.Effort)
	text.WriteString("\n")
}

// writeSetting leaves out an empty value. The values come from one line of input without control characters, for which
// Go and TOML have the same notation.
func writeSetting(text *strings.Builder, key, value string) {
	if value != "" {
		fmt.Fprintf(text, "%s = %s\n", key, strconv.Quote(value))
	}
}

func quoteList(values []string) string {
	quoted := make([]string, len(values))
	for i, value := range values {
		quoted[i] = strconv.Quote(value)
	}

	return "[" + strings.Join(quoted, ", ") + "]"
}
