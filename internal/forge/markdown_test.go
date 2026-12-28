package forge

import (
	"slices"
	"strings"
	"testing"
	"unicode/utf8"
)

func withInvisible(text string) string { return strings.ReplaceAll(text, "%", Invisible) }

// showAll is ReplaceText without other changes than its own.
func showAll(markdown string) string {
	return ReplaceText(markdown, func(text string) string { return text })
}

// TestReplaceText marks everything that gets replaced: text of every kind, code that a forge could see as text, and no
// other code. HTML becomes text. A "%" in the wanted text stands for Invisible.
func TestReplaceText(t *testing.T) {
	tests := map[string]struct{ markdown, want string }{
		"nothing":            {"", ""},
		"plain":              {"x x", "X X"},
		"code span":          {"x `x` x ``x ` x`` x", "X `x` X ``x ` x`` X"},
		"code over lines":    {"x `x\nx` x", "X `X\nX` X"},
		"unclosed span":      {"x `x x\n\n`x`", "X `X X\n\n`X`"},
		"escaped backtick":   {"\\`x`", "\\`X`"},
		"fence":              {"x\n```x\nx\n\nx\n```\nx", "X\n```%X\nx\n\nx\n```\nX"},
		"longer fence":       {"````\n```\nx\n```\n````\nx", "````\n```\nx\n```\n````\nX"},
		"unclosed fence":     {"~~~\nx\n\nx", "~~~\nx\n\nx"},
		"indented code":      {"x\n\n    x\n\nx", "X\n\n    X\n\nX"},
		"code in a list":     {"- x\n\n  ```\n  x\n  ```\n- `x` x", "- X\n\n  ```\n  x\n  ```\n- `x` X"},
		"code in a quote":    {"> x\n> ```\n> x\n> ```\n> x", "> X\n> ```\n> X\n> ```\n> X"},
		"code in a table":    {"| x | `x` |\n|---|---|\n| `x` | x |", "| X | `x` |\n|---|---|\n| `x` | X |"},
		"comment":            {"<!-- x -->\nx", "<%!-- X -->\nX"},
		"comment, then text": {"  <!-- x --> x `x`\n\nx", "  <%!-- X --> X `x`\n\nX"},
		"comment over lines": {"<!-- x\n\nx --> x", "<%!-- X\n\nX --> X"},
		"unclosed comment":   {"x\n\n<!-- x\n\nx", "X\n\n<%!-- X\n\nX"},
		"comment in a table": {"| x |\n|---|\n| <!-- x | x --> |", "| X |\n|---|\n| <%!-- X | X --> |"},
		"comment in a line":  {"x <!-- x --> x", "X <%!-- X --> X"},
		"disputed comments": {
			"x <!-- x -- x --> <!--> x --> <!-- x --->",
			"X <%!-- X -- X --> <%!--> X --> <%!-- X --->",
		},
		"comment in a browser":   {"<!-- x --!> x -->", "<%!-- X --!> X -->"},
		"disputed comment, code": {"x <!-- -- ` --> `x` ` x", "X <%!-- -- ` --> `X` ` X"},
		"footnote":               {"x[^1]\n\n[^1]: x\n\n    x\n\n        x", "X[^1]\n\n[^1]: X\n\n    X\n\n        X"},
		"escaped comment":        {"\\<!-- x -->", "\\<%!-- X -->"},
		"HTML":                   {"<details>\nx\n\n`x`\n</details>", "<%details>\nX\n\n`x`\n<%/details>"},
	}

	for name, test := range tests {
		got := ReplaceText(test.markdown, func(text string) string { return strings.ReplaceAll(text, "x", "X") })
		if want := withInvisible(test.want); got != want {
			t.Errorf("%s: got %q, want %q", name, got, want)
		}
	}
}

// TestReplaceTextInDoubt checks texts in which some parsers see the "x" as code, and at least one forge does not. All
// of them could hide a mention or an image.
func TestReplaceTextInDoubt(t *testing.T) {
	for name, markdown := range map[string]string{
		"no table, too few cells":   "a\n--|--\n`b\n`x`",
		"cell that ends in code":    "a | b\n--|--\n`c | x`",
		"one column":                "a\n-:\n`c | x`",
		"name of a footnote":        "[^`]: a x `",
		"no footnote":               "[^`x`]",
		"footnote in a line":        "^[`] x `",
		"link to a definition":      "[a][`] x `b`\n\n[`]: /u",
		"address of a link":         "[a](b`c) x `d`",
		"title of a link":           "[a](b \"`\") x `c`",
		"wiki link":                 "[[a`b]] x `",
		"formula":                   "$`$ x `",
		"formula from no link":      "](a$b) `c$ x`",
		"address of an email":       "<1`@b.c> x `",
		"too long for a line":       strings.Repeat("`", 81) + "x" + strings.Repeat("`", 81),
		"too long for a fence":      strings.Repeat("~", 257) + "\n" + strings.Repeat("~", 256) + "\nx",
		"formula in brackets":       "\\(`\\) x `",
		"formula in square ones":    "\\[`\\] x `",
		"escaped backtick":          "\\`` x `",
		"address with a backslash":  "https://a.example/\\`x`",
		"end of a list":             "- ```\nx\n  ```",
		"end of a list, later":      "- a\n\n  ```\nx\n  ```",
		"list without a first line": "- \n   ```\n\nx",
		"end of a quote":            "> ```\nx\n```",
		"end of a footnote":         "[^1]: a\n\n    ```\nx\n```",
		"description without lines": "a\n~ \n  ```\n\nx",
		"fence in a paragraph":      "a\n    ```\nx\n```",
		"other indentation":         "  ```\n  a\n   ```\n  x",
		"tildes in a quote":         "> ~~~\nx\n~~~",
		"quote of several lines":    ">>>\n```\n>>>\nx\n```",
		"directive":                 ":::note\n```\n:::\nx\n```",
		"formula of several lines":  "$$\n```\n$$\nx\n```",
		"metadata":                  "---\n```\n---\nx\n```",
		"metadata with an encoding": "# coding: a\n+++\n```\n+++\nx\n```",
	} {
		got := ReplaceText(markdown, func(text string) string { return strings.ReplaceAll(text, "x", "X") })
		if strings.Contains(got, "x") {
			t.Errorf("%s: got %q", name, got)
		}
	}
}

// TestCertainCode checks that ordinary texts keep their code.
func TestCertainCode(t *testing.T) {
	for name, markdown := range map[string]string{
		"links":             "[A](https://a.example/a) and [`x`](b#c), `x`",
		"code with symbols": "`$x` `[^x]` `a[x][x]` `x\\` `[[x]]` `>>> x` ``x ` x``",
		"pipe, no table":    "Run `x | x`.\n\n- `x || x`",
		"table":             "| A | B |\n|---|:-:|\n| `x` | `x` |",
		"block with quotes": "```\n>>> x\n$$\n---\n~~~\n[^`]: x\n```\n\n`x`",
		"block in a list":   "1. A\n   ```\n   x\n\n     x\n   \tx\n   ```\n2. `x`",
		"longer end":        "~~~\nx\n~~\n~~~~  \n`x`",
		"escaped bracket":   "**\\[MAJOR] A `x`** [A] `x`",
		"block in doubt":    "A $ B `X`\n\n```\nx\n```",
	} {
		got := ReplaceText(markdown, func(text string) string { return strings.ReplaceAll(text, "x", "X") })
		if strings.ReplaceAll(got, "X", "x") != strings.ReplaceAll(markdown, "X", "x") ||
			strings.Count(got, "x") != strings.Count(strings.ReplaceAll(markdown, "example", ""), "x") {
			t.Errorf("%s: got %q", name, got)
		}
	}
}

// TestCodeBlock checks code that is empty, that has no line end, and that has fences itself.
func TestCodeBlock(t *testing.T) {
	tests := map[string]string{
		"":              "```go\n```",
		"\n":            "```go\n\n```",
		"a":             "```go\na\n```",
		"a\n":           "```go\na\n```",
		"```\na\n```\n": "````go\n```\na\n```\n````",
		"a `````b":      "``````go\na `````b\n``````",
	}

	// A forge would end a block with a longer fence at the first line with 255 backticks.
	ticks := strings.Repeat("`", 254)
	tests[ticks] = "`" + ticks + "go\n" + ticks + "\n`" + ticks
	tests["`"+ticks] = "```go\n" + strings.Repeat(withInvisible("`%`%"), 127) + "`\n```"

	for code, want := range tests {
		if got := CodeBlock("go", code); got != want {
			t.Errorf("%q: got %q, want %q", code, got, want)
		}
	}
}

// TestCodeSpan checks names of files that contain what would end the code or the line.
func TestCodeSpan(t *testing.T) {
	tests := map[string]string{"a b.go": "`a b.go`", "a``b": "```a``b```", "`a": "`` `a ``", "a\n\nb": "`a b`"}

	// More than 80 backticks do not start code.
	ticks := strings.Repeat("`", 79)
	tests[ticks+"a"] = "`" + ticks + " " + ticks + "a `" + ticks
	tests["`"+ticks+"a"] = "`` " + strings.Repeat(withInvisible("`%`%"), 40) + "a ``"

	for code, want := range tests {
		if got := CodeSpan(code); got != want {
			t.Errorf("%q: got %q, want %q", code, got, want)
		}
	}
}

// TestLocation checks how the lines of a file are named.
func TestLocation(t *testing.T) {
	tests := []struct {
		first, last  int
		beforeChange bool
		want         string
	}{
		{12, 12, false, "`a.go`, line 12"},
		{12, 14, true, "`a.go`, lines 12 to 14 before the change"},
		{0, 0, false, "`a.go`"},
	}

	for _, test := range tests {
		if got := Location("a.go", test.first, test.last, test.beforeChange); got != test.want {
			t.Errorf("got %q, want %q", got, test.want)
		}
	}
}

// TestClose checks that text after a closed one is never part of it, and that a complete text stays as it is.
func TestClose(t *testing.T) {
	tests := map[string]string{
		"":                 "",
		"a\n```\nb\n```":   "a\n```\nb\n```",
		"- a\n  ```\n  b":  "- a\n  ```\n  b\n  ```",
		"a\n```go\nb":      "a\n```%go\nb\n```",
		"a\n````\n```\nb":  "a\n````\n```\nb\n````",
		"~~~~\n```\nb\n":   "~~~~\n```\nb\n~~~~",
		"> a `":            "> a `",
		"> ````\n> a\n```": "> ````\n> a\n```\n\n<!--\n````\n-->",
		"- ```\n~~~":       "- ```\n~~~\n\n<!--\n```\n-->\n\n<!--\n~~~\n-->",
	}

	for markdown, want := range tests {
		if got, want := Close(showAll(markdown)), withInvisible(want); got != want {
			t.Errorf("%q: got %q, want %q", markdown, got, want)
		}
	}
}

// TestHTML checks that only code and addresses keep their "<".
func TestHTML(t *testing.T) {
	tests := map[string]string{
		"<details title=\"></details>\">\na": "<%details title=\"><%/details>\">\na",
		"a <B>b</B><br/>":                    "a <%B>b<%/B><%br/>",
		"<source x='\na":                     "<%source x='\na",
		"<div\tx='\na":                       "<%div\tx='\na",
		"<?a\n<!DOCTYPE\n<![CDATA[":          "<%?a\n<%!DOCTYPE\n<%!%[CDATA[",
		"\\<b> https://a.b/\\<b>":            "\\<%b> https://a.b/\\<%b>",
		"[x](a<!--b)<details>-->":            "[x](a<%!--b)<%details>-->",
		"`<!--` <b x=' -->":                  "`<!--` <%b x=' -->",
		"a < b, a<=b, <-":                    "a < b, a<=b, <-",
		"<https://a.b/c> <a@b.c>":            "<https://a.b/c> <a@b.c>",
		"<https://a.b/`c> d `":               "<%https://a.b/ `c> d `",
		"`List<a>`\n```\n<div>\n```":         "`List<a>`\n```\n<div>\n```",
		"<?\n```\n?>\n```\n<a>\n```":         "<%?\n```\n?>\n```\n<%a>\n```",
	}

	for markdown, want := range tests {
		if got, want := showAll(markdown), withInvisible(want); got != want {
			t.Errorf("%q: got %q, want %q", markdown, got, want)
		}
	}
}

func TestSplitText(t *testing.T) {
	tests := map[string][]string{
		"a":                               {"a"},
		"a\n<!-- x -->\nb":                {"a", "<!-- x -->\nb"},
		"a\r\n<!-- x -->\r\n<!-- x -->\n": {"a", "<!-- x -->", "<!-- x -->\n"},
		"<!-- x -->\na <!-- x -->\n":      {"<!-- x -->\na <!-- x -->\n"},
		"a\n\n```\n<!-- x -->\n```\n\n<!-- x -->\n\nb": {"a\n\n```\n<!-- x -->\n```\n", "<!-- x -->\n\nb"},
	}

	isSeparator := func(line string) bool { return line == "<!-- x -->" }

	for markdown, want := range tests {
		if got := SplitText(markdown, isSeparator); !slices.Equal(got, want) {
			t.Errorf("%q: got %q, want %q", markdown, got, want)
		}
	}
}

// TestImages checks images in every form, and the languages of code blocks. What the forges make of them is in the
// integration tests.
func TestImages(t *testing.T) {
	tests := map[string]string{
		"![x](https://a.b/c) ![x][r] ![r]": "!%[x](https://a.b/c) !%[x][r] !%[r]",
		"\\![x](a) \\\\![x](a) !\\[x](a)":  "\\!%[x](a) \\\\!%[x](a) !\\[x](a)",
		"[![x](a)](b) `![x](a)`":           "[!%[x](a)](b) `![x](a)`",
		"<https://a.b/![x](c)>":            "<https://a.b/!%[x](c)>",

		"https://a.b/`<i>` irc://a`![x](c)`":  "https://a.b/ `<i>` irc://a `![x](c)`",
		"http://a\f`b` www.\v`b`":             "http://a\f `b` www.\v `b`",
		"(WWW.a.b/\\` ![x](c) `":              "(WWW.a.b/\\ ` !%[x](c) `",
		"`https://a.b/` <https://a.b/> `![x`": "`https://a.b/` <https://a.b/> `![x`",

		"```mermaid\na\n```":            "```%mermaid\na\n```",
		"> - ``` \tsuggestion\n> - ```": "> - ```% \tsuggestion\n> - ```",
		"~~~~&#109;ermaid `x`\r\na":     "~~~~%&#109;ermaid `x`\na",
		"```\na\n``` \t\n~~~\nb\n~~~  ": "```\na\n``` \t\n~~~\nb\n~~~  ",
		"```\na.b()\n~~~~^~~ \n```":     "```\na.b()\n~~~~^~~ \n```",
		"a ```b``` c":                   "a ```b```% c",
	}

	for markdown, want := range tests {
		got, want := showAll(markdown), withInvisible(want)
		if got != want {
			t.Errorf("%q: got %q, want %q", markdown, got, want)
		}

		if again := showAll(got); again != got {
			t.Errorf("%q: a second time gives %q", markdown, again)
		}
	}
}

// TestCut checks that the result is never longer than the limit, ends with the note, and closes the code it cuts.
func TestCut(t *testing.T) {
	const note = "(cut)"

	tests := map[string]struct {
		markdown string
		limit    int
		want     string
	}{
		"fits":              {"12345", 5, "12345"},
		"counts characters": {"\u00e4\u00f6\u00fc\u00df\U0001F600", 5, "\u00e4\u00f6\u00fc\u00df\U0001F600"},
		"at a line":         {"one\ntwo three", 12, "one\n\n(cut)"},
		"at a word":         {"one\n" + strings.Repeat("two ", 20), 25, "one\ntwo two two\n\n(cut)"},
		"inside a line":     {strings.Repeat("a", 20), 10, "aaa\n\n(cut)"},
		"code":              {"a\n```\nb\nc\nd\ne\nf\ng\nh\ni\nj", 21, "a\n```\nb\nc\n```\n\n(cut)"},
		"no room":           {strings.Repeat("`", 50), 7, "(cut)"},
	}

	for name, test := range tests {
		got := Cut(test.markdown, test.limit, note, func(markdown string) string { return Close(showAll(markdown)) })
		if got != test.want {
			t.Errorf("%s: got %q, want %q", name, got, test.want)
		}

		if length := utf8.RuneCountInString(got); length > test.limit {
			t.Errorf("%s: the result has %d characters, the limit is %d", name, length, test.limit)
		}
	}
}
