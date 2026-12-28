package review

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode"
	"unicode/utf16"

	"github.com/Ch00k/lgta/internal/agent"
)

// WriteText prints the report for a person.
func (r *Report) WriteText(w io.Writer) error {
	var text strings.Builder

	if r.URL != "" {
		fmt.Fprintf(&text, "%s\n%s\n", oneLine(r.Title), oneLine(r.URL))
	}

	switch r.Covers {
	case CoversNothingNew, CoversReviewed:
		fmt.Fprintf(&text, "Revision %.8s, compared with %s\n\n", r.HeadSHA, oneLine(r.Base))
	case CoversNew:
		fmt.Fprintf(&text, "%s to review since %.8s, at %.8s, compared with %s\n\n", count(len(r.Files), "file"),
			r.LastReview.HeadSHA, r.HeadSHA, oneLine(r.Base))
	default:
		fmt.Fprintf(&text, "%s changed at %.8s, compared with %s\n\n", count(len(r.Files), "file"), r.HeadSHA,
			oneLine(r.Base))
	}

	for i, finding := range r.Findings {
		finding.WriteText(&text, i+1)
	}

	// Without a change, nothing can show them later.
	if r.URL == "" {
		WriteDropped(&text, r.Dropped)
	}

	r.writeSummary(&text)

	if r.ReviewURL != "" {
		fmt.Fprintf(&text, "Posted: %s\n", oneLine(r.ReviewURL))

		if r.maxRounds > 0 && !r.isEmpty() {
			fmt.Fprintf(&text, "Round %d of %d.\n", r.round, r.maxRounds)
		}
	}

	_, err := io.WriteString(w, Printable(text.String()))

	return err
}

// WriteText prints the finding for a person. The text goes through Printable afterwards. All lines of the finding but the
// first are indented, so that none of them can pass for one of lgta's own.
func (f Finding) WriteText(text *strings.Builder, number int, notes ...string) {
	f.WriteHead(text, number, notes...)
	fmt.Fprintf(text, "\n%s\n\n", Indent(strings.TrimSpace(f.Body)))

	switch {
	case f.Suggestion == nil:
	case *f.Suggestion == "":
		text.WriteString(Indent("Suggestion: delete these lines.") + "\n\n")
	default:
		code := strings.ReplaceAll(strings.TrimSuffix(*f.Suggestion, "\n"), "\n", "\n    ")
		text.WriteString(Indent("Suggestion:\n\n    "+code) + "\n\n")
	}
}

// Indent moves every line of a text below the number of a finding.
func Indent(text string) string { return "   " + IndentRest(text) }

// IndentRest indents every line but the first, for a text that begins after something else.
func IndentRest(text string) string {
	lines := strings.Split(text, "\n")
	for i, line := range lines {
		if i > 0 && line != "" {
			lines[i] = "   " + line
		}
	}

	return strings.Join(lines, "\n")
}

// WriteDropped prints the findings that the judge dropped, with the reasons.
func WriteDropped(text *strings.Builder, dropped []Dropped) {
	if len(dropped) == 0 {
		return
	}

	text.WriteString("Dropped by the judge:\n\n")

	for i, finding := range dropped {
		finding.WriteHead(text, i+1, "dropped: "+finding.Reason, finding.Thread)
		text.WriteString("\n")
	}
}

// WriteHead prints what the finding is and where, with each note on a line of its own. A finding that was read from the
// forge can lack some of that.
func (f Finding) WriteHead(text *strings.Builder, number int, notes ...string) {
	place := f.File
	if f.StartLine != 0 {
		place += fmt.Sprintf(":%d", f.StartLine)
	}

	if f.EndLine != f.StartLine {
		place += fmt.Sprintf("-%d", f.EndLine)
	}

	switch {
	case !f.Placed && f.File != "":
		place += " (not in the diff)"
	case f.Side == agent.SideOld:
		place += " (before the change)"
	}

	origin := ""
	if len(f.Reviewers) > 0 {
		origin = "found by " + strings.Join(f.Reviewers, ", ")
	}

	if f.Unchecked {
		origin += ", unchecked"
	}

	name := f.Title
	if f.Severity != "" {
		name = string(f.Severity) + ": " + name
	}

	fmt.Fprintf(text, "%d. %s\n", number, oneLine(name))

	for _, line := range append([]string{place, origin}, notes...) {
		if line != "" {
			fmt.Fprintf(text, "   %s\n", oneLine(line))
		}
	}
}

func (r *Report) writeSummary(text *strings.Builder) {
	switch {
	case r.Covers == CoversReviewed:
		fmt.Fprintf(text, "Already reviewed: %s\nTo review all of it again, add --full.\n", oneLine(r.LastReview.URL))
	case r.Covers == CoversNothingNew:
		fmt.Fprintf(text, "Nothing new to review since %.8s: %s\n", r.LastReview.HeadSHA, oneLine(r.LastReview.URL))
	case r.isEmpty():
		text.WriteString("Nothing to review.\n")
	case len(r.Findings) > 0:
		text.WriteString(count(len(r.Findings), "finding") + ".\n")
	case !r.incomplete:
		text.WriteString(r.nothingFound() + ".\n")
	}

	if r.incomplete {
		text.WriteString("The review is not complete.\n")
	}

	if len(r.Dropped) > 0 && r.URL != "" {
		fmt.Fprintf(text, "Dropped by the judge: %s. \"lgta show %s\" says why.\n",
			count(len(r.Dropped), "finding"), oneLine(r.URL))
	}

	writeThreads(text, r.openHeading(), r.StillOpen)
	writeThreads(text, settledHeading, r.settled())
	writeThreads(text, againHeading, r.foundAgain())

	if r.BelowMinimum > 0 {
		fmt.Fprintf(text, "Not shown: %s below the minimum severity.\n", count(r.BelowMinimum, "finding"))
	}

	r.WriteProblems(text)
}

// writeThreads prints findings of other reviews under a heading, with the place and the address of each.
func writeThreads(text *strings.Builder, heading string, threads []OpenThread) {
	if len(threads) == 0 {
		return
	}

	text.WriteString(heading + "\n")

	for _, thread := range threads[:min(len(threads), maxListed)] {
		entry := cmp.Or(thread.Title, "a comment")

		switch {
		case thread.File != "" && thread.Line != 0:
			entry += fmt.Sprintf(" (%s:%d)", thread.File, thread.Line)
		case thread.File != "":
			entry += fmt.Sprintf(" (%s)", thread.File)
		}

		fmt.Fprintf(text, "   - %s\n     %s\n", oneLine(entry), oneLine(thread.URL))
	}

	if more := len(threads) - maxListed; more > 0 {
		fmt.Fprintf(text, "   and %d more\n", more)
	}
}

// WriteProblems prints what was not reviewed and which reviewers did not do their part.
func (r *Report) WriteProblems(text *strings.Builder) {
	for _, file := range r.LeftOut[:min(len(r.LeftOut), maxListed)] {
		fmt.Fprintf(text, "Not reviewed: %s (%s).\n", oneLine(file.File), oneLine(file.Reason))
	}

	if more := len(r.LeftOut) - maxListed; more > 0 {
		fmt.Fprintf(text, "Not reviewed: %d more files.\n", more)
	}

	for _, skipped := range r.Skipped {
		// How it ran says it too.
		if r.hasRun(skipped.Name) {
			continue
		}

		fmt.Fprintf(text, "The reviewer %s was skipped: %s\n", skipped.Name, IndentRest(skipped.Reason))
	}

	for _, reviewer := range r.Reviewers {
		switch {
		case reviewer.FailedParts > 0 && reviewer.Parts > 1:
			fmt.Fprintf(text, "The reviewer %s failed on %d of %d parts: %s\n", reviewer.Name, reviewer.FailedParts,
				reviewer.Parts, IndentRest(reviewer.Error))
		case reviewer.FailedParts > 0:
			fmt.Fprintf(text, "The reviewer %s failed: %s\n", reviewer.Name, IndentRest(reviewer.Error))
		case reviewer.Error != "":
			fmt.Fprintf(text, "Some findings of %s may be missing: %s\n", reviewer.Name, IndentRest(reviewer.Error))
		}
	}

	switch {
	case r.Judge == nil || r.Judge.Error == "":
	case slices.ContainsFunc(r.Findings, func(finding Finding) bool { return finding.Unchecked }):
		fmt.Fprintf(text, "Findings marked as unchecked were not checked by the judge %s: %s\n", r.Judge.Name,
			IndentRest(r.Judge.Error))
	default:
		fmt.Fprintf(text, "Problem with the judge %s: %s\n", r.Judge.Name, IndentRest(r.Judge.Error))
	}
}

// hasRun reports whether a reviewer or the judge with this name ran.
func (r *Report) hasRun(name string) bool {
	return r.Judge != nil && r.Judge.Name == name ||
		slices.ContainsFunc(r.Reviewers, func(reviewer ReviewerReport) bool { return reviewer.Name == name })
}

// WriteJSON prints a value for a program, with characters that a terminal could obey escaped.
func WriteJSON(w io.Writer, value any) error {
	encoded, err := json.Marshal(value, jsontext.WithIndent("  "), jsontext.AllowInvalidUTF8(true))
	if err != nil {
		return err
	}

	// JSON itself escapes only some of the characters that a terminal obeys. Outside strings there are none of them.
	var text strings.Builder

	for _, char := range string(encoded) {
		if char == '\n' || !isInvisible(char) {
			text.WriteRune(char)
			continue
		}

		for _, unit := range utf16.Encode([]rune{char}) {
			fmt.Fprintf(&text, `\u%04x`, unit)
		}
	}

	text.WriteString("\n")

	_, err = io.WriteString(w, text.String())

	return err
}

// Printable removes what a terminal could obey, and what would make a text look different from what it is.
func Printable(text string) string {
	return strings.Map(func(char rune) rune {
		if char != '\n' && char != '\t' && isInvisible(char) {
			return -1
		}

		return char
	}, strings.ToValidUTF8(text, "\uFFFD"))
}

// isInvisible reports whether a character is a control character, or one that changes how others are shown, such as the
// direction of the text.
func isInvisible(char rune) bool {
	return unicode.In(char, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
}

// oneLine puts a text on one line.
func oneLine(text string) string {
	return strings.Join(strings.Fields(text), " ")
}
