package display

import (
	"strings"
	"unicode"

	"golang.org/x/text/width"

	"github.com/Ch00k/lgta/internal/review"
)

const (
	gap      = "  "
	ellipsis = "..."
)

// table returns a line for each agent, with what belongs together in columns.
func table(agents []review.Activity) []string {
	var (
		rows   = make([][3]string, len(agents))
		widths [2]int
	)

	for i, agent := range agents {
		rows[i] = [3]string{oneLine(agent.Label()), oneLine(agent.State()), agent.Spent()}

		widths[0] = max(widths[0], textWidth(rows[i][0]))

		// The reason why an agent was skipped is long, and nothing follows it.
		if rows[i][2] != "" {
			widths[1] = max(widths[1], textWidth(rows[i][1]))
		}
	}

	lines := make([]string, len(rows))
	for i, row := range rows {
		lines[i] = strings.TrimRight(pad(row[0], widths[0])+gap+pad(row[1], widths[1])+gap+row[2], " ")
	}

	return lines
}

// oneLine puts a text on one line and removes what a terminal could obey.
func oneLine(text string) string { return strings.Join(strings.Fields(review.Printable(text)), " ") }

func pad(text string, columns int) string {
	return text + strings.Repeat(" ", max(columns-textWidth(text), 0))
}

// fit cuts a text that needs more columns.
func fit(text string, columns int) string {
	if textWidth(text) <= columns {
		return text
	}

	var cut strings.Builder

	end := ellipsis[:min(max(columns, 0), len(ellipsis))]
	left := columns - len(end)

	for _, char := range text {
		if left -= charWidth(char); left < 0 {
			break
		}

		cut.WriteRune(char)
	}

	return cut.String() + end
}

// textWidth returns how many columns a text takes in a terminal.
func textWidth(text string) int {
	total := 0
	for _, char := range text {
		total += charWidth(char)
	}

	return total
}

func charWidth(char rune) int {
	if unicode.In(char, unicode.Mn, unicode.Me) {
		return 0
	}

	switch width.LookupRune(char).Kind() {
	case width.EastAsianWide, width.EastAsianFullwidth:
		return 2
	default:
		return 1
	}
}
