package control

import (
	"reflect"
	"testing"
	"time"

	"github.com/Ch00k/lgta/internal/forge"
)

// TestRounds checks that a change with "lgta: once" gets one review, whatever the profile allows.
func TestRounds(t *testing.T) {
	if got := (Settings{}).Rounds(3); got != 3 {
		t.Errorf("got %d instead of the configured rounds", got)
	}

	if got := (Settings{Once: true}).Rounds(3); got != 1 {
		t.Errorf("with once: got %d", got)
	}
}

// TestReadDescription checks which lines of a description count, and what they say.
func TestReadDescription(t *testing.T) {
	once := Settings{Once: true}

	tests := map[string]struct {
		description string
		want        Settings
	}{
		"empty":           {"", Settings{}},
		"nothing":         {"Adds a parser.\n\nIt is not lgta.", Settings{}},
		"once":            {"lgta: once", once},
		"skip":            {"lgta: skip", Settings{}},
		"reviewers":       {"lgta: reviewers=claude,codex", Settings{Reviewers: []string{"claude", "codex"}}},
		"one reviewer":    {"lgta: reviewers=claude", Settings{Reviewers: []string{"claude"}}},
		"case and spaces": {"  Lgta :  ONCE  ", once},
		"space of a page": {"lgta:\u00a0once\u00a0", once},
		"case of names": {
			"LGTA:Reviewers = My-Claude , codex ,, ",
			Settings{Reviewers: []string{"My-Claude", "codex"}},
		},
		"line ends":      {"Adds a parser.\r\n\r\nlgta: once\r\n\r\nMore.\r\n", once},
		"in a paragraph": {"Adds a parser.\nlgta: once\nMore.", once},
		"after a list":   {"- one\n- two\nlgta: once", once},
		"in a list":      {"- one\n\n  lgta: once\n- two", once},
		"above a line":   {"lgta: once\n---\nMore.", once},
		"several":        {"lgta: once\nlgta: skip", Settings{Once: true}},
		"reviewers twice": {
			"lgta: reviewers=a,b\n\nlgta: reviewers=b,c",
			Settings{Reviewers: []string{"a", "b", "c"}},
		},
		"after a comment":  {"<!-- Describe it. -->\n\nlgta: once", once},
		"after a quote":    {"> Adds a parser.\n\nlgta: once", once},
		"after >>>":        {">>>\nIt broke.\n>>>\n\nlgta: once", once},
		"one >>>":          {">>>\n\nlgta: once", once},
		">>> in code":      {"```\n>>>\n```\n\nlgta: once\n\n- x\n  ```\n  >>>\n  ```", once},
		"in a sentence":    {"Use lgta: once to stop it.", Settings{}},
		"as a list item":   {"- lgta: once", Settings{}},
		"as a title":       {"# lgta: once", Settings{}},
		"in bold":          {"**lgta: once**", Settings{}},
		"code":             {"`lgta: once`", Settings{}},
		"code block":       {"```\nlgta: once\n```", Settings{}},
		"tilde block":      {"~~~yaml\nlgta: once\n~~~", Settings{}},
		"open code block":  {"```\nCode\n\nlgta: once", Settings{}},
		"indented code":    {"Such as\n\n    lgta: once", Settings{}},
		"block in a list":  {"- one\n  ```\n  lgta: once\n  ```", Settings{}},
		"long inline code": {"See `the line\nlgta: once\nthere`.", Settings{}},
		"quote":            {"> lgta: once", Settings{}},
		"open quote":       {"> Adds a parser.\nlgta: once", Settings{}},
		"list in a quote":  {"> - one\n>\n>   lgta: once", Settings{}},
		"long quote":       {">>>\nlgta: once\n\nlgta: skip\n>>>", Settings{}},
		"long comment":     {"<!--\nlgta: once\n\nlgta: skip\n-->", Settings{}},
		"inline comment":   {"Text <!--\nlgta: once\n--> and more", Settings{}},
		"HTML":             {"<pre>\nlgta: once\n</pre>", Settings{}},
		"details":          {"<details>\n\nlgta: once\n\n</details>", once},

		"comment":                   {"<!-- lgta: once -->", once},
		"comment without spaces":    {"<!--lgta:once-->", once},
		"case and spaces, comment":  {"  <!--   Lgta :  ONCE  -->  ", once},
		"comment with skip":         {"<!-- lgta: skip -->", Settings{}},
		"comment with reviewers":    {"<!-- lgta: reviewers=a, b -->", Settings{Reviewers: []string{"a", "b"}}},
		"comment and line ends":     {"Adds a parser.\r\n\r\n<!-- lgta: once -->\r\n\r\nMore.\r\n", once},
		"comment in a paragraph":    {"Adds a parser.\n<!-- lgta: once -->\nMore.", once},
		"indented comment there":    {"Adds a parser.\n    <!-- lgta: once -->\nMore.", once},
		"comment in a list":         {"- one\n  <!-- lgta: once -->\n- two", once},
		"comment after a list":      {"- one\n- two\n<!-- lgta: once -->", once},
		"comment above a line":      {"<!-- lgta: once -->\n---", once},
		"comment after a comment":   {"<!-- Describe it. -->\n<!-- lgta: once -->", once},
		"comment after a long one":  {"<!--\nDescribe it.\n-->\n<!-- lgta: once -->", once},
		"comment in details":        {"<details>\n\n<!-- lgta: once -->\n\n</details>", once},
		"comment after >>>":         {">>>\nIt broke.\n>>>\n<!-- lgta: once -->", once},
		"comment and a visible one": {"lgta: once\n<!-- lgta: skip -->", Settings{Once: true}},
		"several comments": {
			"<!-- lgta: once -->\n<!-- lgta: skip -->\n<!-- lgta: reviewers=a -->",
			Settings{Once: true, Reviewers: []string{"a"}},
		},
		// Unlike text, a comment ends the paragraph above it, and with that the quote or the code.
		"comment after a quote":       {"> Adds a parser.\n<!-- lgta: once -->", once},
		"comment after a backtick":    {"See `the line\n<!-- lgta: once -->\nthere`.", once},
		"comment after text":          {"Text <!-- lgta: once -->", Settings{}},
		"comment before text":         {"<!-- lgta: once --> Text", Settings{}},
		"comments on one line":        {"<!-- lgta: once --> <!-- lgta: skip -->", Settings{}},
		"indented comments there":     {"Text\n    <!-- lgta: once --> <!-- lgta: skip -->", Settings{}},
		"comment with text first":     {"<!-- Use lgta: once to stop it. -->", Settings{}},
		"comment as a list item":      {"- <!-- lgta: once -->", Settings{}},
		"comment over two lines":      {"<!-- lgta: once\n-->", Settings{}},
		"end on the second line":      {"<!--\nlgta: once -->", Settings{}},
		"indented over two lines":     {"Text\n    <!--\n    lgta: once -->", Settings{}},
		"open comment":                {"<!-- lgta: once", Settings{}},
		"comment in a comment":        {"<!--\n<!-- lgta: once -->", Settings{}},
		"empty comments":              {"<!---->\n<!-- -->\n<!-->\n<!--->", Settings{}},
		"comment in inline code":      {"`<!-- lgta: once -->`", Settings{}},
		"comment in long inline code": {"See `the line\n    <!-- lgta: once -->\n    there`.", Settings{}},
		"comment in a code block":     {"```\n<!-- lgta: once -->\n```", Settings{}},
		"comment in indented code":    {"Such as\n\n    <!-- lgta: once -->", Settings{}},
		"comment in a quote":          {"> <!-- lgta: once -->", Settings{}},
		"comment in a list in a quote": {
			"> - one\n>\n>   <!-- lgta: once -->", Settings{},
		},
		"comment in a long quote": {">>>\n<!-- lgta: once -->\n\nText\n<!-- lgta: skip -->\n>>>", Settings{}},
		"comment in HTML":         {"<pre>\n<!-- lgta: once -->\n</pre>", Settings{}},
		"comment in open details": {"<details>\n<!-- lgta: once -->\n</details>", Settings{}},
		"comment in a tag":        {"Text <a title=\"\n    <!-- lgta: once -->\n    \">", Settings{}},
		"marker of a review":      {"<!-- lgta review head=1 base=2 round=1 result=done findings=3 -->", Settings{}},
		"unknown in comments": {
			"<!-- lgta: skpi -->\n<!-- lgta: once this one -->\n<!-- lgta: review -->\n<!-- lgta: once -->",
			Settings{Once: true, Unknown: []string{"lgta: skpi", "lgta: once this one", "lgta: review"}},
		},

		"unknown": {
			"lgta: skpi\n\n Lgta: skip more\nlgta:\nlgta: once",
			Settings{Once: true, Unknown: []string{"lgta: skpi", "Lgta: skip more", "lgta:"}},
		},
		"unknown reviewers": {
			"lgta: reviewers=\nlgta: reviewers\nlgta: reviewers = , \nlgta: reviewers: a",
			Settings{Unknown: []string{
				"lgta: reviewers=", "lgta: reviewers", "lgta: reviewers = ,", "lgta: reviewers: a",
			}},
		},
		"request": {"lgta: review", Settings{Unknown: []string{"lgta: review"}}},
	}

	for name, test := range tests {
		change := forge.Change{Author: "Ada", Description: test.description}

		if got := ReadDescription(change, "ada"); !reflect.DeepEqual(got, test.want) {
			t.Errorf("%s: got %+v, want %+v", name, got, test.want)
		}
	}
}

// TestReadDescriptionOfOthers checks that nobody else can decide what a review costs or whether there is one.
func TestReadDescriptionOfOthers(t *testing.T) {
	for author, login := range map[string]string{"eve": "ada", "": "ada", "ada": "", "ada[bot]": "ada"} {
		change := forge.Change{Author: author, Description: "lgta: once\nlgta: reviewers=a\nlgta: x"}

		if got := ReadDescription(change, login); !reflect.DeepEqual(got, Settings{}) {
			t.Errorf("a description by %q for %q: got %+v", author, login, got)
		}
	}

	change := forge.Change{Description: "lgta: once"}
	if got := ReadDescription(change, ""); got.Once {
		t.Error("an unknown account can limit the reviews of a change without an author")
	}
}

// TestFindRequest checks which comments ask for a review.
func TestFindRequest(t *testing.T) {
	at := func(minute int) time.Time { return time.Date(2026, 12, 1, 10, minute, 0, 0, time.UTC) }
	thread := func(comments ...forge.Comment) forge.Thread { return forge.Thread{Comments: comments} }
	own := func(minute int, body string) forge.Comment {
		return forge.Comment{Own: true, CreatedAt: at(minute), Body: body}
	}

	last := at(10)

	tests := map[string]struct {
		threads []forge.Thread
		want    Request
	}{
		"nothing":     {nil, Request{}},
		"review":      {[]forge.Thread{thread(own(11, "lgta: review"))}, Request{At: at(11)}},
		"full review": {[]forge.Thread{thread(own(11, "lgta: review full"))}, Request{Full: true, At: at(11)}},
		"spaces": {
			[]forge.Thread{thread(own(11, "\r\n Lgta:REVIEW   Full \r\n"))},
			Request{Full: true, At: at(11)},
		},
		"in a thread": {
			[]forge.Thread{thread(own(5, "Why?"), own(12, "lgta: review"))},
			Request{At: at(12)},
		},
		"several": {
			[]forge.Thread{
				thread(own(11, "lgta: review full")), thread(own(13, "lgta: review")),
				thread(own(12, "Thanks")),
			},
			Request{Full: true, At: at(13)},
		},
		"answered": {
			[]forge.Thread{thread(own(9, "lgta: review"), own(10, "lgta: review"))},
			Request{},
		},
		"of somebody else": {
			[]forge.Thread{thread(forge.Comment{Member: true, CreatedAt: at(11), Body: "lgta: review"})},
			Request{},
		},
		"in a longer text": {[]forge.Thread{thread(own(11, "Fixed.\n\nlgta: review"))}, Request{}},
		"before more text": {[]forge.Thread{thread(own(11, "lgta: review\n\nIt is fixed."))}, Request{}},
		"after a marker": {
			[]forge.Thread{thread(own(11, "<!-- lgta finding -->\nlgta: review"))},
			Request{},
		},
		"in a comment of HTML": {[]forge.Thread{thread(own(11, "<!-- lgta: review -->"))}, Request{}},
		"quoted":               {[]forge.Thread{thread(own(11, "> lgta: review"))}, Request{}},
		"code":                 {[]forge.Thread{thread(own(11, "`lgta: review`"))}, Request{}},
		"something else": {
			[]forge.Thread{thread(own(11, "lgta: reviewers=a")), thread(own(12, "lgta: skip"))},
			Request{},
		},
		"only the name": {[]forge.Thread{thread(own(11, "lgta:"))}, Request{}},
	}

	for name, test := range tests {
		got, ok := FindRequest(test.threads, last)
		if got != test.want || ok != !test.want.At.IsZero() {
			t.Errorf("%s: got %+v, %t; want %+v", name, got, ok, test.want)
		}
	}

	if _, ok := FindRequest([]forge.Thread{thread(own(1, "lgta: review"))}, time.Time{}); !ok {
		t.Error("a request before the first review does not count")
	}
}
