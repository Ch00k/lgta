// Package control reads what the author of a change tells lgta in its description and comments, such as
// "lgta: skip".
package control

import (
	"bytes"
	"slices"
	"strings"
	"time"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"

	"github.com/Ch00k/lgta/internal/forge"
)

// Settings are what the description of a change asks for.
type Settings struct {
	Once      bool     // one review is enough
	Reviewers []string // the names of the reviewers to use, as they are written; empty for the default ones
	// Unknown are the lines for lgta that it does not understand.
	Unknown []string
}

// Rounds returns how many reviews the change can have, given the number in the profile.
func (s Settings) Rounds(configured int) int {
	if s.Once {
		return 1
	}

	return configured
}

// Request is a comment that asks for a review.
type Request struct {
	Full bool      // of everything, not only of what changed since the last review
	At   time.Time // when the newest comment that asks was written
}

// ReadDescription returns the settings in the description of a change. They count only when its author is login, the
// account of the token. Others who can write to the repository can edit the description too, and are trusted.
//
// A setting is alone on its line, outside of code, quotes and HTML, or alone in an HTML comment that is alone on its line.
// Capital letters and spaces do not matter.
func ReadDescription(change forge.Change, login string) Settings {
	var settings Settings

	if login == "" || !strings.EqualFold(change.Author, login) {
		return settings
	}

	for _, line := range plainLines(change.Description) {
		value, ok := cutName(line)
		if !ok {
			continue
		}

		name, list, _ := strings.Cut(value, "=")
		reviewers := splitList(list)

		switch {
		case strings.EqualFold(value, "skip"):
			// Coding agents heed it, as the skill tells them. Who runs lgta wants the review.
		case strings.EqualFold(value, "once"):
			settings.Once = true
		case strings.EqualFold(strings.TrimSpace(name), "reviewers") && len(reviewers) > 0:
			for _, reviewer := range reviewers {
				if !slices.Contains(settings.Reviewers, reviewer) {
					settings.Reviewers = append(settings.Reviewers, reviewer)
				}
			}
		default:
			settings.Unknown = append(settings.Unknown, strings.TrimSpace(line))
		}
	}

	return settings
}

// FindRequest returns what the comments ask for since a time, for which review.PastReview has Seen, and whether they ask
// for anything. Only the token's own account can ask, with a comment that has no other text.
func FindRequest(threads []forge.Thread, since time.Time) (Request, bool) {
	var request Request

	for _, thread := range threads {
		for _, comment := range thread.Comments {
			if !comment.Own || !comment.CreatedAt.After(since) {
				continue
			}

			value, _ := cutName(comment.Body)
			words := strings.Fields(strings.ToLower(value))
			isFull := slices.Equal(words, []string{"review", "full"})

			if !isFull && !slices.Equal(words, []string{"review"}) {
				continue
			}

			request.Full = request.Full || isFull

			if comment.CreatedAt.After(request.At) {
				request.At = comment.CreatedAt
			}
		}
	}

	return request, !request.At.IsZero()
}

// cutName returns what follows "lgta:" at the start of a text.
func cutName(text string) (string, bool) {
	name, value, ok := strings.Cut(text, ":")
	if !ok || !strings.EqualFold(strings.TrimSpace(name), "lgta") {
		return "", false
	}

	return strings.TrimSpace(value), true
}

func splitList(list string) []string {
	var items []string

	for item := range strings.SplitSeq(list, ",") {
		if item = strings.TrimSpace(item); item != "" {
			items = append(items, item)
		}
	}

	return items
}

var parser = goldmark.New().Parser()

// plainLines returns the lines of a Markdown text that belong to its paragraphs, as they are written, and the text of
// each HTML comment that is alone on its line.
func plainLines(markdown string) []string {
	source := []byte(strings.ReplaceAll(markdown, "\r\n", "\n"))

	document := parser.Parse(text.NewReader(source))
	quotes := longQuotes(source, document)

	var lines []string

	_ = ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		switch {
		case !entering:
			return ast.WalkContinue, nil
		case node.Kind() == ast.KindBlockquote:
			return ast.WalkSkipChildren, nil
		// A line of dashes makes a heading of the lines above it.
		case !slices.Contains([]ast.NodeKind{
			ast.KindParagraph, ast.KindTextBlock, ast.KindHeading, ast.KindHTMLBlock,
		}, node.Kind()):
			return ast.WalkContinue, nil
		}

		hidden := append(hiddenParts(node), quotes...)

		for i := range node.Lines().Len() {
			place := node.Lines().At(i).Start

			if !slices.ContainsFunc(hidden, func(part text.Segment) bool {
				return part.Start <= place && place < part.Stop
			}) {
				lines = append(lines, openComment(lineAt(source, place)))
			}
		}

		return ast.WalkSkipChildren, nil
	})

	return lines
}

// openComment returns the text of an HTML comment on one line. Any other line comes back as it is.
func openComment(line string) string {
	comment, isOpen := strings.CutPrefix(strings.TrimSpace(line), "<!--")
	comment, isClosed := strings.CutSuffix(comment, "-->")

	// With an end inside, there is more on the line than one comment.
	if !isOpen || !isClosed || strings.Contains(comment, "-->") {
		return line
	}

	return comment
}

// hiddenParts returns the parts of a block that are code or HTML. Both can go over several lines. HTML hides only the
// lines after its first one, which can be a comment with a setting.
func hiddenParts(block ast.Node) []text.Segment {
	var parts []text.Segment

	_ = ast.Walk(block, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if !entering {
			return ast.WalkContinue, nil
		}

		switch node := node.(type) {
		case *ast.HTMLBlock:
			parts = append(parts, node.Lines().Sliced(1, node.Lines().Len())...)
		case *ast.RawHTML:
			parts = append(parts, node.Segments.Sliced(1, node.Segments.Len())...)
		case *ast.Text:
			if node.Parent().Kind() == ast.KindCodeSpan {
				parts = append(parts, node.Segment)
			}
		}

		return ast.WalkContinue, nil
	})

	return parts
}

// longQuotes returns the parts between two lines with only ">>>", which are quotes on GitLab. In code such a line is
// something else, such as an empty prompt of Python.
func longQuotes(source []byte, document ast.Node) []text.Segment {
	isCode := map[int]bool{} // by the start of the line

	_ = ast.Walk(document, func(node ast.Node, entering bool) (ast.WalkStatus, error) {
		if entering && node.Type() == ast.TypeBlock && node.IsRaw() {
			for i := range node.Lines().Len() {
				isCode[lineStart(source, node.Lines().At(i).Start)] = true
			}
		}

		return ast.WalkContinue, nil
	})

	var (
		quotes []text.Segment
		start  = -1
		place  = 0
	)

	for line := range bytes.Lines(source) {
		if string(bytes.TrimSpace(line)) == ">>>" && !isCode[place] {
			if start < 0 {
				start = place
			} else {
				quotes = append(quotes, text.NewSegment(start, place))
				start = -1
			}
		}

		place += len(line)
	}

	return quotes
}

func lineStart(source []byte, place int) int {
	return bytes.LastIndexByte(source[:place], '\n') + 1
}

// lineAt returns the whole line around a place.
func lineAt(source []byte, place int) string {
	line, _, _ := bytes.Cut(source[lineStart(source, place):], []byte("\n"))

	return string(line)
}
