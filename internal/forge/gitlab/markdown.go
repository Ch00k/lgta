package gitlab

import (
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Ch00k/lgta/internal/forge"
)

// invisible breaks up what GitLab would react to. Unlike a backslash it works everywhere: in the address of a link, and
// without a trace in code.
const invisible = forge.Invisible

var (
	// calls finds what GitLab reacts to: mentions, the forms "#1", "!1", "&1", "GL-1" and "[issue:1]", and the keys of an
	// external issue tracker, such as "ABC-1". It also finds the start of HTML, of an image and of a wiki link, which can show an image too, and characters with a percent
	// sign, which can hide one of the others in the address of a link. Slashes can be hidden as well. All but a web address
	// end right after the character that makes it a call.
	calls = regexp.MustCompile(
		`(?i)(?:https?://|www\.)[^\s<>()\[\]|]+|@[\w.]|[#!&]\d|GL-\d|\[[a-z_]+:[\w/."]|<[a-z/!?]|!\[|\[\[|` +
			`(?-i:\b[A-Z][A-Z0-9_]+-\d)|%(?:2[136d]|[3-7][0-9a-f])|https?:/?%2f`,
	)
	callsInAddress = regexp.MustCompile(`(?i)@|[#!&]\d|GL-\d`)
	encoded        = regexp.MustCompile(`(?i)%[0-9a-f]{2}`)
	// callsOrEncoded finds both of these.
	callsOrEncoded = regexp.MustCompile(callsInAddress.String() + "|" + encoded.String())
	quickActions   = regexp.MustCompile(`(?im)^\s*/[a-z]`)
	// commandLines finds the lines that are a quick action wherever GitLab sees text.
	commandLines = regexp.MustCompile(`(?im)^(\s*/)([a-z_]+(?:\s|$))`)
	// webAddress matches an address in angle brackets, which is not HTML.
	webAddress = regexp.MustCompile("(?i)^<(?:[a-z][a-z0-9+.-]{1,31}:[^\\s<>`]*|[a-z0-9.+_-]+@[a-z0-9.-]+)>")
)

// issueAddress returns a pattern for the web addresses of issues and merge requests on this GitLab, and what to add at its
// group. With the port written in an unusual way, the address still works, but GitLab does not see that it is its own.
// GitLab decodes the address of a link once before it compares it, so what it finds can also be encoded.
func issueAddress(site *url.URL) (*regexp.Regexp, string) {
	const path = `/\S*(?:issues(?:/incident)?|work_items|merge_requests|epics)/\d`

	origin := regexp.QuoteMeta(site.Scheme + "://" + site.Hostname())

	if port := site.Port(); port != "" {
		return regexp.MustCompile(`(?i)^` + origin + ":()" + port + path), "0"
	}

	return regexp.MustCompile(`(?i)^` + origin + "()" + path), ":" + forge.DefaultPorts[site.Scheme]
}

// silence changes a Markdown text so that it reads the same but does nothing on GitLab: it runs no quick action such as
// "/merge", notifies nobody, leaves no trace on issues and merge requests, and loads nothing. HTML and images in it are
// shown as text. What certainly is code stays as it is, but for the lines in it that would be a quick action.
func (c *Client) silence(markdown string) string {
	return commandLines.ReplaceAllString(
		forge.ReplaceText(strings.TrimSpace(markdown), c.silencePart), "${1}"+invisible+"${2}")
}

// silenceWithCode silences a Markdown text with a code block after it, which can have a label in front. The code stays as
// it is, see forge.FitsBlock. If it is not certain where the text has code blocks or quotes, one of them could take in the
// code, so the code comes first.
func (c *Client) silenceWithCode(markdown, label, language, code string) string {
	markdown = c.silence(markdown)
	text := forge.Close(markdown)
	block := forge.Join(label, forge.CodeBlock(language, code))

	if forge.IsCertain(markdown) {
		return forge.Join(text, block)
	}

	return forge.Join(block, text)
}

func (c *Client) silencePart(part string) string {
	part = forge.BreakNumbers(part)
	plain, starts := forge.PlainText(part)

	var (
		result strings.Builder
		done   int // in part
	)

	// silenceLast changes the last character of the call that ends here in the plain text.
	silenceLast := func(end int, replace func(char byte, spelled string) string) {
		start, stop := starts[end-1], starts[end]
		result.WriteString(part[done:start] + replace(plain[end-1], part[start:stop]))
		done = stop
	}

	for _, call := range findCalls(plain) {
		found := strings.ToLower(plain[call[0]:call[1]])

		switch {
		case strings.Contains(found, "://"), strings.HasPrefix(found, "www."):
			inAddress := callsInAddress

			if own := c.ownIssue.FindStringSubmatchIndex(found); own != nil {
				at := starts[call[0]+own[2]]
				result.WriteString(part[done:at] + c.portDetour)
				done = at
			} else if c.ownIssue.MatchString(decode(found)) {
				inAddress = callsOrEncoded
			}

			for _, inside := range inAddress.FindAllStringIndex(found, -1) {
				silenceLast(call[0]+inside[1], func(char byte, spelled string) string {
					if found[inside[0]] == '%' {
						return invisible + spelled
					}

					// The address still works with one character written in another way.
					return fmt.Sprintf("%%%02X", char)
				})
			}
		case found[0] == '@' && isInEmail(part, starts[call[0]]):
			// GitLab takes this for an email address.
		case webAddress.MatchString(plain[call[0]:]):
		default:
			silenceLast(call[1], func(_ byte, spelled string) string { return invisible + spelled })
		}
	}

	return result.String() + part[done:]
}

// decode replaces the characters of an address that are written with a percent sign.
func decode(address string) string {
	return encoded.ReplaceAllStringFunc(address, func(found string) string {
		char, _ := strconv.ParseUint(found[1:], 16, 8)
		return string([]byte{byte(char)})
	})
}

// findCalls returns where the calls in a plain text are, in the order of their ends. The last character of one can be the
// first of the next.
func findCalls(plain string) [][]int {
	found := quickActions.FindAllStringIndex(plain, -1)

	for start := 0; ; {
		call := calls.FindStringIndex(plain[start:])
		if call == nil {
			break
		}

		found = append(found, []int{start + call[0], start + call[1]})
		start += call[1] - 1
	}

	slices.SortFunc(found, func(a, b []int) int { return a[1] - b[1] })

	return found
}

// isInEmail reports whether GitLab takes the "@" at a position for a part of an email address, because of a letter or a
// digit in front of it. Those can also be the name or the number of an entity.
func isInEmail(part string, at int) bool {
	before := strings.TrimRightFunc(part[:at], func(char rune) bool {
		return char < utf8.RuneSelf && (unicode.IsLetter(char) || unicode.IsDigit(char))
	})

	return part[at] == '@' && len(before) < at && !strings.HasSuffix(before, "&") && !strings.HasSuffix(before, "&#")
}
