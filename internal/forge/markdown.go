package forge

import (
	"fmt"
	"html"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/ast"
	"github.com/yuin/goldmark/text"
)

var (
	blockParser = goldmark.New().Parser()

	// htmlStart finds where HTML can start in text, a comment included. The only group is the place after its first
	// character. The other alternatives are what stays: addresses in angle brackets. A backslash in front does not help,
	// because it can be a part of a web address.
	htmlStart = regexp.MustCompile("(?i)<[a-z][a-z0-9+.-]+:[^\\s<>`]*>|<[a-z0-9.+_-]+@[a-z0-9.-]+>|<()[a-z/!?]")
	// joinedCode finds a web address that runs into a backtick, which a form feed does not prevent. The only group is the
	// place between them.
	joinedCode = regexp.MustCompile("(?i)(?:://|www\\.)[^ \\t\\n<`]*()`")
	// fenceLine finds a line that can start a code block, from its fence on.
	fenceLine = regexp.MustCompile("(?m)(?:`{3,}[^`\\n]*|~{3,}.*)$")

	// spelling matches one character as Markdown or HTML can write it, such as "@", "\@", "&#64;" or "&commat;". HTML also
	// takes some without the semicolon.
	spelling = regexp.MustCompile(`(?s)\\?(?:&#[0-9]+;?|&#[xX][0-9a-fA-F]+;?|&[A-Za-z][A-Za-z0-9]*;|&amp|&AMP)|` +
		`\\[!-/:-@\[-` + "`" + `{-~]|.`)
	// numbered matches "&#1" with what makes it an entity or not. The other alternative is an escaped backslash.
	numbered = regexp.MustCompile(`\\\\|\\?&#[0-9]+;?`)
	address  = regexp.MustCompile(`(?i)(?:https?://|www\.)[^\s<>()\[\]|]+`)
)

// Invisible is a space without a width. The forges take characters with this between them for plain text.
const Invisible = "\u200B"

// minFence is how many backticks or tildes a fence has at least.
const minFence = 3

// The forges take no more backticks than maxSpanFence for a mark of code within a line. A block that starts with more than
// maxFence ends at a line with that many.
const (
	maxSpanFence = 80
	maxFence     = 255
)

// maxEntityDigits is how many digits the number of a character can have in Markdown.
const maxEntityDigits = 7

// Unknown stands for each character outside ASCII in the result of PlainText. It is a control character that has no
// meaning to a forge.
const Unknown = '\x7F'

// ReplaceText applies replace to the parts of a Markdown text that are not certainly code, see certainCode. It also turns
// what else than text and code a Markdown text can have into text: HTML, which can hide what follows it or change where
// code is, and images, which tell their server who opens the page. A forge does not recognise the language of a code block
// any more. For some of them it draws a picture, which can load others, or offers to apply the code to the change. Every
// line gets the same kind of ending.
func ReplaceText(markdown string, replace func(text string) string) string {
	markdown = hideLanguages(Normalise(markdown))
	change := func(text string) string { return replace(showAsText(text)) }

	// After a change, other parts can be code. Texts that need more than a few rounds are not written by accident.
	for range 20 {
		var (
			result strings.Builder
			done   int
		)

		code, _, _ := certainCode(markdown)
		for _, part := range code {
			result.WriteString(change(markdown[done:part.start]) + markdown[part.start:part.end])
			done = part.end
		}

		result.WriteString(change(markdown[done:]))

		if result.String() == markdown {
			return markdown
		}

		markdown = result.String()
	}

	return change(markdown)
}

// showAsText changes a part of a Markdown text that has no code. It puts Invisible into HTML and images, because that
// does not show if a forge sees code there after all. A space goes between a web address and code: GitHub would take the
// backtick for a part of the address, and then text for code and code for text.
func showAsText(text string) string {
	text = insert(joinedCode, text, " ")
	text = insert(htmlStart, text, Invisible)

	return strings.ReplaceAll(text, "![", "!"+Invisible+"[")
}

// insert puts a text at the place that the first group of a pattern marks.
func insert(pattern *regexp.Regexp, text, inserted string) string {
	var (
		result strings.Builder
		done   int
	)

	for _, match := range pattern.FindAllStringSubmatchIndex(text, -1) {
		if match[2] >= 0 {
			result.WriteString(text[done:match[2]] + inserted)
			done = match[2]
		}
	}

	return result.String() + text[done:]
}

// PlainText returns the characters that a part of a Markdown text stands for, and where in the text each byte of them
// comes from. The last entry is the end of the text. See Unknown.
func PlainText(part string) (plain string, starts []int) {
	var chars []byte

	for _, match := range spelling.FindAllStringIndex(part, -1) {
		spelled := part[match[0]:match[1]]

		if len(spelled) > 1 {
			spelled = html.UnescapeString(strings.TrimPrefix(spelled, `\`))
		}

		char := byte(Unknown)
		if len(spelled) == 1 {
			char = spelled[0]
		}

		chars = append(chars, char)
		starts = append(starts, match[0])
	}

	return string(chars), append(starts, len(part))
}

// BreakNumbers changes every "&#1" of a text, because a forge can take the "#1" in it for a reference. One that is an
// entity, such as "&#64;", gets its number in the hexadecimal form: there is Markdown in which a forge reads no entities.
// The others get Invisible in front of the number or, in a web address, which has to keep working, a digit written in
// another way.
func BreakNumbers(part string) string {
	var (
		result   strings.Builder
		done     int
		separate = func(digit byte) string { return Invisible + string(digit) }
		encode   = func(digit byte) string { return fmt.Sprintf("%%%02X", digit) }
	)

	for _, at := range address.FindAllStringIndex(part, -1) {
		result.WriteString(replaceNumbers(part[done:at[0]], separate) + replaceNumbers(part[at[0]:at[1]], encode))
		done = at[1]
	}

	return result.String() + replaceNumbers(part[done:], separate)
}

// replaceNumbers writes the entities among the "&#1" in the hexadecimal form, and replaces the first digit of the others.
func replaceNumbers(text string, replace func(digit byte) string) string {
	return numbered.ReplaceAllStringFunc(text, func(found string) string {
		if found == `\\` {
			return found
		}

		start, number, _ := strings.Cut(found, "#")

		digits, isEnded := strings.CutSuffix(number, ";")
		if code, err := strconv.Atoi(digits); err == nil && start == "&" && isEnded && len(digits) <= maxEntityDigits {
			return fmt.Sprintf("&#x%X;", code)
		}

		return start + "#" + replace(number[0]) + number[1:]
	})
}

// hideLanguages puts Invisible in front of the language of every code block.
func hideLanguages(markdown string) string {
	return fenceLine.ReplaceAllStringFunc(markdown, func(line string) string {
		language := strings.TrimLeft(line, line[:1])

		// A line without one can be the end of a block, and compilers point at code with lines such as "~~~~^~~~".
		if strings.Trim(language, "~^ \t") == "" || strings.HasPrefix(language, Invisible) {
			return line
		}

		return strings.TrimSuffix(line, language) + Invisible + language
	})
}

// SplitText splits a Markdown text in front of each line after the first that is a separator, unless it is in a block of
// code. Every part but the first starts with its separator. Every line gets the same kind of ending.
func SplitText(markdown string, isSeparator func(line string) bool) []string {
	markdown = Normalise(markdown)

	var code []text.Segment

	_ = ast.Walk(blockParser.Parse(text.NewReader([]byte(markdown))), func(
		node ast.Node, entering bool,
	) (ast.WalkStatus, error) {
		if block, ok := node.(*ast.FencedCodeBlock); ok && entering {
			code = append(code, block.Lines().Sliced(0, block.Lines().Len())...)
		}

		return ast.WalkContinue, nil
	})

	var (
		parts    []string
		done, at int
	)

	for line := range strings.Lines(markdown) {
		isCode := slices.ContainsFunc(code, func(c text.Segment) bool { return c.Start <= at && at < c.Stop })
		if at > 0 && !isCode && isSeparator(strings.TrimSuffix(line, "\n")) {
			parts = append(parts, markdown[done:at-1])
			done = at
		}

		at += len(line)
	}

	return append(parts, markdown[done:])
}

// Normalise leaves only what the forges store as it is. GitLab does not accept a NUL character, and both read a carriage
// return on its own as the end of a line.
func Normalise(text string) string {
	return strings.NewReplacer("\r\n", "\n", "\r", "\n", "\x00", "").Replace(strings.ToValidUTF8(text, "\uFFFD"))
}

// Join puts parts of a text into paragraphs of their own. It leaves out empty ones.
func Join(parts ...string) string {
	return strings.Join(slices.DeleteFunc(parts, func(part string) bool { return part == "" }), "\n\n")
}

// CodeBlock returns a fenced code block. Nothing in the code can end it early. See FitsBlock for when the code changes.
func CodeBlock(language, code string) string {
	code, fence := fenceFor(code, minFence, maxFence)

	if code != "" && !strings.HasSuffix(code, "\n") {
		code += "\n"
	}

	return fence + language + "\n" + code + fence
}

// FitsBlock reports whether CodeBlock leaves the code as it is. It cannot when the code has so many backticks in a row that
// no fence is longer. Such code must not become a suggestion, because applying it would write Invisible into the file.
func FitsBlock(code string) bool { return longestRun(code, '`') < maxFence }

// CodeSpan returns a text as code within a line.
func CodeSpan(code string) string {
	code, fence := fenceFor(strings.Join(strings.Fields(code), " "), 1, maxSpanFence)

	if strings.HasPrefix(code, "`") || strings.HasSuffix(code, "`") {
		code = " " + code + " "
	}

	return fence + code + fence
}

// fenceFor returns a fence with more backticks than the code has in a row. When that takes more than the longest fence,
// Invisible goes between the backticks of the code.
func fenceFor(code string, shortest, longest int) (changed, fence string) {
	run := longestRun(code, '`')
	if run >= longest {
		code, run = strings.ReplaceAll(code, "``", "`"+Invisible+"`"+Invisible), 1
	}

	return code, strings.Repeat("`", max(shortest, run+1))
}

// Location names lines of a file, such as "`a.go`, line 12", or only the file when they are 0. The lines can be those
// before the change.
func Location(path string, first, last int, beforeChange bool) string {
	if last == 0 {
		return CodeSpan(path)
	}

	location := fmt.Sprintf("%s, line %d", CodeSpan(path), last)
	if first != last {
		location = fmt.Sprintf("%s, lines %d to %d", CodeSpan(path), first, last)
	}

	if beforeChange {
		location += " before the change"
	}

	return location
}

func longestRun(s string, char rune) int {
	longest, current := 0, 0

	for _, c := range s {
		if c != char {
			current = 0
			continue
		}

		current++
		longest = max(longest, current)
	}

	return longest
}

// IsCertain reports whether every forge sees the blocks of a Markdown text in the same places.
func IsCertain(markdown string) bool {
	_, _, isSure := certainCode(markdown)
	return isSure
}

// Close closes the code block that a Markdown text leaves open, so that the text does not take in what follows it. The
// text has to come from ReplaceText.
func Close(markdown string) string {
	_, closing, isSure := certainCode(markdown)
	if closing != "" {
		return strings.TrimSuffix(markdown, "\n") + "\n" + closing
	}

	if isSure {
		return markdown
	}

	// Either a fence closes the block, or no block is open and the fence is in an HTML comment.
	for _, char := range "`~" {
		if length := longestRun(markdown, char); length >= minFence {
			markdown += "\n\n<!--\n" + strings.Repeat(string(char), length) + "\n-->"
		}
	}

	return markdown
}

// Cut returns a Markdown text after finish, in at most limit characters. A longer one gets shorter first, and ends with
// the note.
func Cut(markdown string, limit int, note string, finish func(markdown string) string) string {
	if result := finish(markdown); utf8.RuneCountInString(result) <= limit {
		return result
	}

	note = "\n\n" + note
	runes := []rune(markdown)

	for length := min(limit-utf8.RuneCountInString(note), len(runes)); length > 0; {
		kept := string(runes[:length])

		for _, boundary := range []string{"\n", " "} {
			if end := strings.LastIndex(kept, boundary); end > len(kept)/2 {
				kept = kept[:end]
				break
			}
		}

		result := finish(kept) + note

		excess := utf8.RuneCountInString(result) - limit
		if excess <= 0 {
			return result
		}

		length = utf8.RuneCountInString(kept) - excess
	}

	return strings.TrimSpace(note)
}
