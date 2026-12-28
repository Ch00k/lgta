package agent

import (
	"cmp"
	"strings"
	"unicode"
)

// maxExcerpt keeps an error readable when a tool says a lot.
const maxExcerpt = 300

// Excerpt makes a text from a container safe and short enough for an error on one line. It keeps the beginning.
func Excerpt(text string) string {
	line := []rune(oneLine(text))
	if len(line) > maxExcerpt {
		return string(line[:maxExcerpt]) + "..."
	}

	return string(line)
}

// ExcerptEnd is like Excerpt and keeps the end, where a program that crashes says why.
func ExcerptEnd(text string) string {
	line := []rune(oneLine(text))
	if len(line) > maxExcerpt {
		return "..." + string(line[len(line)-maxExcerpt:])
	}

	return string(line)
}

// oneLine puts a text on one line without control characters.
func oneLine(text string) string {
	printable := strings.Map(func(r rune) rune {
		switch {
		case unicode.IsSpace(r):
			return ' '
		case unicode.IsPrint(r):
			return r
		default:
			return -1
		}
	}, text)

	return cmp.Or(strings.Join(strings.Fields(printable), " "), "(nothing)")
}
