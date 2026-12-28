package forge

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

var (
	// codeFence matches a line that starts a code block. With more indentation it could go on with a paragraph.
	codeFence = regexp.MustCompile("^( {0,3})(?:(`{3,})[^`]*|(~{3,}).*)$")
	backticks = regexp.MustCompile("`+")

	// hidesBlocks matches what can change where code blocks are, in the Markdown of one of the forges: metadata at the
	// start, quotes, formulas and directives of several lines, and a fence inside another block.
	hidesBlocks = regexp.MustCompile("\\A(?:.*coding:.*\\n)?\\s*(?:---|\\+\\+\\+|;;;)|>>>|\\$\\$|:::|~~~|```")
	// hidesSpans matches what can take a backtick that would otherwise start or end code: formulas, footnotes, wiki links,
	// links to a definition, links that are not simple, and addresses in angle brackets. See hasFormula for another one.
	hidesSpans = regexp.MustCompile("\\$|\\\\\\(|\\[\\^|\\^\\[|\\[\\[|\\]\\[|\\]\\(|<[^\\s>]*`")
	simpleLink = regexp.MustCompile(`\]\([\w./:#?=&%+~,;@!-]*\)`)
	// longRun matches marks of code that are longer than all forges read them.
	longRun = regexp.MustCompile(fmt.Sprintf("`{%d}|~{%d}", maxSpanFence+1, maxFence+1))
	// tableRow matches the line of dashes in a table, in whose cells a "|" ends code.
	tableRow = regexp.MustCompile(`(?m)^[\s\v>*+\d.):|\-]*[|:][\s\v:|\-]*$`)
)

// codePart is code in a text, without what marks it, up to but not including the end.
type codePart struct {
	start, end int
	isBlock    bool
}

// certainCode finds the code of a Markdown text that every forge sees as code. Their parsers differ from each other and
// from the ones for Go, and wherever a parser here is wrong, a mention or an image looks like code. So this knows only
// two simple forms: a block between two fences with the same indentation, and code within a line. When the text has
// something that could move a block, isSure is false and there is no code. When it has something that could take a single
// backtick, only the blocks are code.
//
// With an unclosed block at the end, closing is the line that closes it.
func certainCode(markdown string) (code []codePart, closing string, isSure bool) {
	var (
		outside strings.Builder // the text without its code, of which one backtick is left
		block   codeBlock
		odd     bool // whether a backtick is left over in a line
		at      int
	)

	if longRun.MatchString(markdown) {
		return nil, "", false
	}

	for line := range strings.Lines(markdown) {
		start := at
		at += len(line)
		line = strings.TrimSuffix(line, "\n")

		if block.fence != "" {
			switch isEnd, isUnclear := block.read(line); {
			case isUnclear:
				return nil, "", false
			case isEnd:
				code = append(code, codePart{start: block.start, end: start, isBlock: true})
				block = codeBlock{}
			}

			continue
		}

		if opened := codeFence.FindStringSubmatch(line); opened != nil {
			block = codeBlock{indentation: opened[1], fence: opened[2] + opened[3], start: at}

			outside.WriteString("`\n")

			continue
		}

		rest, isEven := lineCode(line, func(from, to int) {
			code = append(code, codePart{start: start + from, end: start + to})
		})
		odd = odd || !isEven

		outside.WriteString(rest + "\n")
	}

	if block.fence != "" {
		code = append(code, codePart{start: block.start, end: at, isBlock: true})
		closing = block.indentation + block.fence
	}

	text := outside.String()
	if hidesBlocks.MatchString(text) {
		return nil, "", false
	}

	// A formula in square brackets counts only with its end, because the severity of every finding starts like one.
	hasFormula := strings.Contains(text, `\[`) && strings.Contains(markdown, `\]`)

	isInLine := func(part codePart) bool { return !part.isBlock }
	hasPipe := slices.ContainsFunc(code, func(part codePart) bool {
		return isInLine(part) && strings.Contains(markdown[part.start:part.end], "|")
	})

	if odd || hasFormula || hasPipe && tableRow.MatchString(text) ||
		hidesSpans.MatchString(simpleLink.ReplaceAllString(text, "] ")) {
		code = slices.DeleteFunc(code, isInLine)
	}

	return code, closing, true
}

// lineCode calls found with the start and the end of each code in a line. It returns the line with a backtick in place of
// each, and whether every backtick belongs to one.
func lineCode(line string, found func(start, end int)) (rest string, isEven bool) {
	var (
		text strings.Builder
		done int
	)

	isEven = true
	ticks := backticks.FindAllStringIndex(line, -1)

	for len(ticks) > 0 {
		opening := ticks[0]
		ticks = ticks[1:]
		length := opening[1] - opening[0]

		end := slices.IndexFunc(ticks, func(tick []int) bool { return tick[1]-tick[0] == length })
		if end < 0 || strings.HasSuffix(line[:opening[0]], `\`) {
			isEven = false
			continue
		}

		found(opening[1], ticks[end][0])
		text.WriteString(line[done:opening[0]] + "`")

		done = ticks[end][1]
		ticks = ticks[end+1:]
	}

	return text.String() + line[done:], isEven
}

// codeBlock is a code block that is being read.
type codeBlock struct {
	indentation string // of the first fence
	fence       string // the first one without its language, or empty outside a block
	start       int
}

// read takes the next line of a block. It is unclear whether the block goes on after a line that is indented less, which
// ends a list with the block in it, and after one that only some parsers accept as a fence.
func (b codeBlock) read(line string) (isEnd, isUnclear bool) {
	text := strings.TrimSpace(line)
	if strings.HasPrefix(text, b.fence) && strings.Trim(text, b.fence[:1]) == "" {
		isEnd = strings.TrimRight(line, " \t") == b.indentation+text
		return isEnd, !isEnd
	}

	isIndented := strings.HasPrefix(line, b.indentation) || strings.HasPrefix(strings.TrimLeft(line, " "), "\t")

	return false, !isIndented && strings.Trim(line, " \t") != ""
}
