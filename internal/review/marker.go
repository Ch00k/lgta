package review

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Ch00k/lgta/internal/agent"
	"github.com/Ch00k/lgta/internal/forge"
)

var findingPattern = regexp.MustCompile(`^<!-- lgta finding (\d{1,9}) -->$`)

// findingMarker returns the first line of a posted finding, so that it can be recognised later in its thread or in the
// summary. The number is that in the review, from 1.
func findingMarker(number int) string { return fmt.Sprintf("<!-- lgta finding %d -->", number) }

// The results in a marker.
const (
	resultDone = "done"
	// resultNothingNew is that of a summary which only says that nothing was new since the review before.
	resultNothingNew = "nothing_new"
	// resultNothing is that of a review for which every file of the change was left out, or nothing was left of the change.
	resultNothing = "nothing"
)

// Marker is what the summary of a posted review says about it, for later reviews and other programs. The forges do not
// show it.
type Marker struct {
	Head string // the reviewed revision
	Base string // the commit that it was compared with
	// Round is which review of the change this is, from 1. A review that had nothing to review does not count: it repeats the
	// round of the one before, or has 0 when none counts.
	Round  int
	Result string
	// Findings counts those that were posted.
	Findings int
	// Open counts the findings of earlier reviews that were still open. The marker has it only when there are some. A summary
	// that says that nothing is new repeats the round of the review before and counts its findings here too.
	Open int
	Seen time.Time // Request.Seen, or zero
}

var markerPattern = regexp.MustCompile(
	`^<!-- lgta review head=([0-9a-f]{40,64}) base=([0-9a-f]{40,64}) round=(\d{1,9}) result=([a-z_]+) ` +
		`findings=(\d{1,9})(?: open=(\d{1,9}))?(?: seen=([0-9TZ:.-]{20,30}))? -->$`)

// String returns the marker as it is in the summary.
func (m Marker) String() string {
	open, seen := "", ""
	if m.Open > 0 {
		open = fmt.Sprintf(" open=%d", m.Open)
	}

	if !m.Seen.IsZero() {
		seen = " seen=" + m.Seen.UTC().Format(time.RFC3339Nano)
	}

	return fmt.Sprintf("<!-- lgta review head=%s base=%s round=%d result=%s findings=%d%s%s -->",
		m.Head, m.Base, m.Round, m.Result, m.Findings, open, seen)
}

// Outcome returns the result in one line.
func (m Marker) Outcome() string {
	switch {
	case m.Result == resultNothingNew:
		return withOpen(nothingNew, m.Open)
	case m.Result == resultNothing:
		return nothingToReview
	case m.Findings > 0:
		return withOpen(count(m.Findings, "finding"), m.Open)
	case m.Open > 0 || m.Round > 1:
		// The marker does not tell whether the review left something out that a thread already raised.
		return withOpen("No new findings", m.Open)
	default:
		return "No findings"
	}
}

// withOpen adds to a result how many findings of earlier reviews are still open.
func withOpen(result string, open int) string {
	if open == 0 {
		return result
	}

	return result + "; " + count(open, "earlier finding") + " still open"
}

// ReadMarker returns the marker of the review whose summary starts the thread. It reports false for any other thread,
// also when somebody else copied a marker there.
func ReadMarker(thread forge.Thread) (Marker, bool) {
	parts := markerPattern.FindStringSubmatch(ownFirstLine(thread))
	if parts == nil || thread.File != "" {
		return Marker{}, false
	}

	// The pattern allows only numbers that fit.
	round, _ := strconv.Atoi(parts[3])
	findings, _ := strconv.Atoi(parts[5])
	open, _ := strconv.Atoi(parts[6]) // zero without one, like the time

	seen, _ := time.Parse(time.RFC3339Nano, parts[7])

	return Marker{
		Head: parts[1], Base: parts[2], Round: round, Result: parts[4], Findings: findings, Open: open, Seen: seen,
	}, true
}

// IsFinding reports whether a finding that lgta posted starts the thread.
func IsFinding(thread forge.Thread) bool { return findingNumber(thread) != 0 }

// findingNumber returns the number that a posted finding has in its review, or 0 for any other thread.
func findingNumber(thread forge.Thread) int { return markedNumber(ownFirstLine(thread)) }

// markedNumber returns the number in the marker of a finding, or 0 when the line is not one.
func markedNumber(line string) int {
	parts := findingPattern.FindStringSubmatch(line)
	if parts == nil {
		return 0
	}

	number, _ := strconv.Atoi(parts[1]) // the pattern allows only numbers that fit

	return number
}

// headlinePattern matches what headline returns. Its groups are the name, the severity and the title.
var headlinePattern = regexp.MustCompile(`(?m)^\*\*\\(\[(CRITICAL|MAJOR|MINOR)\] (.+))\*\*\r?$`)

// headline returns the first line of a posted finding.
func (f Finding) headline() string { return "**" + escapeName(f.name()) + "**" }

// name returns the severity and the title.
func (f Finding) name() string { return findingName(f.Severity, f.Title) }

func findingName(severity agent.Severity, title string) string {
	return fmt.Sprintf("[%s] %s", strings.ToUpper(string(severity)), title)
}

// escapeName returns the name of a finding for a Markdown text. The backslash keeps its severity from being a link: a model
// can define the address of "[MAJOR]" anywhere in the same comment, or close the bracket again in the title.
func escapeName(name string) string { return `\` + name }

// postedName returns the name of the finding in a posted text, or nothing when it has none.
func postedName(text string) string {
	parts := headlinePattern.FindStringSubmatch(text)
	if parts == nil {
		return ""
	}

	return parts[1]
}

// ownFirstLine returns the first line of a thread that the account of the token started, and nothing for another.
func ownFirstLine(thread forge.Thread) string {
	if len(thread.Comments) == 0 || !thread.Comments[0].Own {
		return ""
	}

	line, _, _ := strings.Cut(thread.Comments[0].Body, "\n")

	return strings.TrimSuffix(line, "\r")
}

// LastReview returns the latest review whose summary is among the threads, or nil without one.
func LastReview(threads []forge.Thread) *PastReview {
	for _, thread := range slices.Backward(threads) {
		if marker, ok := ReadMarker(thread); ok {
			return &PastReview{HeadSHA: marker.Head, URL: thread.URL, marker: marker}
		}
	}

	return nil
}

// numberedFinding is the text of a finding without its marker.
type numberedFinding struct {
	number int // in its review, from 1
	text   string
}

// splitSummary returns the text of a posted summary before the findings in it, and these findings. They are there because
// the forge took them nowhere else.
func splitSummary(summary forge.Thread) (string, []numberedFinding) {
	var findings []numberedFinding

	parts := forge.SplitText(summary.Comments[0].Body, func(line string) bool { return markedNumber(line) != 0 })

	for i, part := range parts {
		// The forge puts a line between them.
		parts[i] = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(part), "\n---"))
	}

	for _, part := range parts[1:] {
		marker, text, _ := strings.Cut(part, "\n")
		findings = append(findings, numberedFinding{number: markedNumber(marker), text: strings.TrimSpace(text)})
	}

	return parts[0], findings
}

// openFindings returns the IDs of the threads with findings of earlier reviews that nobody resolved. A summary counts
// when it has findings.
func openFindings(threads []forge.Thread) []string {
	var ids []string

	for _, thread := range threads {
		hasFinding := IsFinding(thread)

		if _, isSummary := ReadMarker(thread); isSummary {
			_, inside := splitSummary(thread)
			hasFinding = len(inside) > 0
		}

		if hasFinding && !thread.Resolved {
			ids = append(ids, thread.ID)
		}
	}

	return ids
}
