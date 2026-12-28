package github

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/Ch00k/lgta/internal/forge"
)

// invisible stands between the characters of a mention or a reference, which GitHub then takes for plain text.
const invisible = forge.Invisible

var (
	// calls finds what GitHub reacts to. All but an address ends right after the character that makes it one.
	calls = regexp.MustCompile(
		`(?i)(?:https?://|www\.)[^\s<>)\]]+|@[a-z0-9]|#[0-9]|gh-[0-9]|/(?:pull|pulls|issues|discussions)/[0-9]`)
	callsInAddress = regexp.MustCompile(`(?i)@|#[0-9]|gh-[0-9]|/(?:pull|pulls|issues|discussions)/[0-9]`)

	inEmail = regexp.MustCompile(`^[A-Za-z0-9]@`)
)

// silence changes a Markdown text so that it reads the same but notifies nobody and leaves no trace on the pull requests
// and issues that it names. HTML and images in it become text. What certainly is code stays as it is.
func silence(markdown string) string {
	return forge.ReplaceText(markdown, silenceText)
}

func silenceText(text string) string {
	text = forge.BreakNumbers(text)
	plain, starts := forge.PlainText(text)

	var (
		result strings.Builder
		done   int // in text
	)

	// silenceLast changes the last character of the call that ends here in the plain text.
	silenceLast := func(end int, replace func(char byte, spelled string) string) {
		start, stop := starts[end-1], starts[end]
		result.WriteString(text[done:start] + replace(plain[end-1], text[start:stop]))
		done = stop
	}

	for next := 0; ; {
		call := calls.FindStringIndex(plain[next:])
		if call == nil {
			break
		}

		start, end := next+call[0], next+call[1]
		found := plain[start:end]
		// The last character can begin another call, as in "@GH-1".
		next = end - 1

		switch {
		case strings.HasPrefix(strings.ToLower(found), "http"), strings.HasPrefix(strings.ToLower(found), "www."):
			for _, part := range callsInAddress.FindAllStringIndex(found, -1) {
				silenceLast(start+part[1], func(char byte, _ string) string { return fmt.Sprintf("%%%02X", char) })
			}
		case start > 0 && inEmail.MatchString(text[starts[start-1]:]):
			// GitHub takes this for an email address.
		default:
			silenceLast(end, func(_ byte, spelled string) string { return invisible + spelled })
		}
	}

	return result.String() + text[done:]
}
