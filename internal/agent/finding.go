package agent

import (
	"cmp"
	_ "embed"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"slices"
	"strings"
	"unicode/utf8"
)

// Severity is how bad a finding is.
type Severity string

// The severities, worst first.
const (
	SeverityCritical Severity = "critical"
	SeverityMajor    Severity = "major"
	SeverityMinor    Severity = "minor"
)

// Severities lists every severity, worst first.
var Severities = []Severity{SeverityCritical, SeverityMajor, SeverityMinor}

// AtLeast reports whether s is as bad as least, or worse.
func (s Severity) AtLeast(least Severity) bool {
	return slices.Index(Severities, s) <= slices.Index(Severities, least)
}

// Side is the version of a file that line numbers refer to.
type Side string

// The sides of a diff.
const (
	SideNew Side = "new"
	SideOld Side = "old"
)

// Finding is one defect that an agent reports.
type Finding struct {
	File      string   `json:"file"`       // relative to the root of the repository, with forward slashes
	StartLine int      `json:"start_line"` // 0 when the agent gave none, like EndLine
	EndLine   int      `json:"end_line"`   // the same as StartLine for a single line
	Side      Side     `json:"side"`
	Severity  Severity `json:"severity"`
	Title     string   `json:"title"`
	Body      string   `json:"body"` // Markdown
	// Suggestion replaces the lines of the finding. Nil means none, and an empty string deletes the lines.
	Suggestion *string `json:"suggestion"`
}

//go:embed findings.schema.json
var findingsSchema []byte

// FindingsSchema returns the JSON schema of the output that ParseFindings reads. It keeps to what both Claude Code and
// Codex enforce: every property is required, no others are allowed, and there are no limits on numbers or lengths.
func FindingsSchema() jsontext.Value {
	return slices.Clone(findingsSchema)
}

const (
	// maxOutput is the largest answer that is read. One of 400,000 tokens, which is more than models write, has about 2 MB.
	// But an agent with a shell can be made to print anything in place of an answer.
	maxOutput = 4 << 20
	// maxProblems is how many invalid entries of a list are described. The others are counted.
	maxProblems = 10
)

// rawList is a list before each of its entries is read.
type rawList []jsontext.Value

// UnmarshalJSON refuses a second list, which would otherwise replace the first without a trace.
func (l *rawList) UnmarshalJSON(data []byte) error {
	if *l != nil {
		return errors.New("the same list is there twice")
	}

	return json.Unmarshal(data, (*[]jsontext.Value)(l),
		jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
}

// parseLists reads an output whose properties are lists into parsed. The name says in the errors which schema it has.
func parseLists(name string, output []byte, parsed any) error {
	if len(output) > maxOutput {
		return fmt.Errorf("the output does not follow the %s schema: it has more than %d MB", name, maxOutput>>20)
	}

	// Duplicate names are let through here, so that they fail only the entry that has them.
	err := json.Unmarshal(output, parsed, json.RejectUnknownMembers(true),
		jsontext.AllowInvalidUTF8(true), jsontext.AllowDuplicateNames(true))
	if err != nil {
		return fmt.Errorf("the output does not follow the %s schema: %s", name, Excerpt(err.Error()))
	}

	return nil
}

// ParseFindings reads the output of a review. When some findings are invalid it returns the valid ones together with an
// error that describes the others, so that one bad line number does not cost a whole review.
func ParseFindings(output []byte) ([]Finding, error) {
	var parsed struct {
		Findings rawList `json:"findings"`
	}

	if err := parseLists("findings", output, &parsed); err != nil {
		return nil, err
	}

	if parsed.Findings == nil {
		return nil, errors.New("the output does not follow the findings schema: it has no list of findings")
	}

	findings, problems := parseEach("finding", parsed.Findings, (*Finding).check)

	return findings, errors.Join(problems...)
}

// parseEach reads the entries of a list one by one. It returns the ones that check accepts, and what is wrong with the
// others, briefly. The name says in the errors what an entry is.
func parseEach[T any](name string, list rawList, check func(*T) error) ([]T, []error) {
	var (
		entries  = []T{}
		problems []error
		more     int
	)

	for i, raw := range list {
		var entry T

		// Text quoted from the code under review can be invalid UTF-8, which becomes the replacement character.
		err := json.Unmarshal(raw, &entry, json.RejectUnknownMembers(true), jsontext.AllowInvalidUTF8(true))
		if err == nil {
			err = check(&entry)
		}

		switch {
		case err == nil:
			entries = append(entries, entry)
		case len(problems) < maxProblems:
			problems = append(problems,
				fmt.Errorf("%s %d of %d is invalid: %s", name, i+1, len(list), Excerpt(err.Error())))
		default:
			more++
		}
	}

	if more > 0 {
		problems = append(problems, fmt.Errorf("%d more of the %d %ss are invalid", more, len(list), name))
	}

	return entries, problems
}

// What a finding may have at most, in characters. A longer text is a mistake of the model, or somebody made it write that.
const (
	maxTitle      = 300
	maxBody       = 8000
	maxSuggestion = 8000
)

// shorten cuts a text to at most limit characters.
func shorten(text string, limit int) string {
	if characters := []rune(text); len(characters) > limit {
		return string(characters[:limit-3]) + "..."
	}

	return text
}

// check tidies the finding. When it stays invalid, the error has its title, so that the reader can still look for the
// defect.
func (f *Finding) check() error {
	f.tidy()

	if err := f.validate(); err != nil {
		return fmt.Errorf("%w; its title is %q", err, f.Title)
	}

	return nil
}

// tidy brings a finding into the form that the rest of the program expects.
func (f *Finding) tidy() {
	f.File = path.Clean(strings.TrimPrefix(f.File, CheckoutDir+"/"))
	f.Title = shorten(strings.Join(strings.Fields(f.Title), " "), maxTitle)
	f.Body = shorten(f.Body, maxBody)

	first, last := f.lines()
	areRight := first > 0 && first == f.StartLine && last == f.EndLine
	f.StartLine, f.EndLine = first, last

	// Deleted lines cannot be replaced, nobody knows which lines a suggestion with wrong numbers is for, and a cut one would
	// be wrong code. The finding itself still counts.
	if f.Side == SideOld || !areRight || f.Suggestion != nil && utf8.RuneCountInString(*f.Suggestion) > maxSuggestion {
		f.Suggestion = nil
	}
}

// lines returns the range that the numbers of the finding stand for. A number that is missing is the same as the other
// one. Both are 0 without any, as for a renamed or binary file, so that the finding does not end up on a line that it is
// not about.
func (f *Finding) lines() (first, last int) {
	start, end := max(f.StartLine, 0), max(f.EndLine, 0)
	start, end = cmp.Or(start, end), cmp.Or(end, start)

	return min(start, end), max(start, end)
}

// validate checks what the schema cannot express, and what a tool that does not enforce the schema can get wrong.
func (f Finding) validate() error {
	switch {
	case !fs.ValidPath(f.File) || f.File == ".":
		return fmt.Errorf("file %q is not a path relative to the root of the repository", f.File)
	case f.Side != SideNew && f.Side != SideOld:
		return fmt.Errorf("side %q is neither new nor old", f.Side)
	case !slices.Contains(Severities, f.Severity):
		return fmt.Errorf("severity %q is not critical, major or minor", f.Severity)
	case f.Title == "":
		return errors.New("the title is empty")
	case strings.TrimSpace(f.Body) == "":
		return errors.New("the body is empty")
	}

	return nil
}
