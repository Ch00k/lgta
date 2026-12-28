package gitlab

import (
	"strings"
	"testing"
)

func gitlabCom(t *testing.T) *Client {
	t.Helper()

	client, err := New("work", "https://gitlab.com", "x")
	if err != nil {
		t.Fatal(err)
	}

	return client
}

// TestSilence checks which texts change, and that a second time changes nothing more. A "^" in the wanted text stands for
// the invisible character. What GitLab makes of such texts is in TestSandboxPost.
func TestSilence(t *testing.T) {
	const (
		site = "https://gitlab.com/a/b/-/"
		port = "https://gitlab.com:443/a/b/-/"
	)

	client := gitlabCom(t)

	tests := map[string]string{
		"100% & a != b, $5 ~ [x] a@ #\n\n# Title\n\n- *x* **y**": "100% & a != b, $5 ~ [x] a@ #\n\n# Title\n\n- *x* **y**",

		"@ada, **@octo/tools** and @all":              "@^ada, **@^octo/tools** and @^all",
		"ada@example.com, a @ b":                      "ada@example.com, a @ b",
		"\\@ada &#64;ada &commat;&#97;da":             "\\@^ada &#x40;^ada &commat;^&#x61;da",
		"<b title=\"#1\">@ada</b>":                    "<^b title=\"#^1\">@^ada<^/b>",
		"<!--> @ada -->":                              "<^!--> @^ada -->",
		"<!-- a --> \\<b> a<b, <-":                    "<^!-- a --> \\<^b> a<^b, <-",
		"<https://a.b/c> <a@b.c> <a:b c>":             "<https://a.b/c> <a@b.c> <^a:b c>",
		"<aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa:![x](u)>": "<^aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa:!^[x](u)>",
		"<?\n```\n?>\n```\n@ada\n```":                 "<^?\n```\n?>\n```\n@^ada\n```",
		"- ```mermaid\n  a\n  ```\n\n~~~ `x\n~~~":     "- ```^mermaid\n  a\n  ```\n\n~~~^ `x\n~~~",

		"#1 octo/app!2 &3 GL-4 [issue:5]":                   "#^1 octo/app!^2 &^3 GL-^4 [issue:^5]",
		"\\#1 GL\\-4 GL&#45;4 \\[issue:5] &#91;epic&#58;6]": "\\#^1 GL\\-^4 GL&#x2D;^4 \\[issue:^5] &#x5B;epic&#x3A;^6]",

		"&#1 &#1; \\&#1; \\\\&#1;":                      "&#^1 &#x1; \\&#^1; \\\\&#x1;",
		"@GL-1 x@GL-1 [see:GL-1] !1\n/GL-1":             "@^GL-^1 x@GL-^1 [see:^GL-^1] !^1\n/^GL-^1",
		"@" + site + "issues/1 x@" + site + "issues/1":  "@^" + port + "issues/1 x@" + port + "issues/1",
		site + "issues/incident/1":                      port + "issues/incident/1",
		"@</b>ada #</b>1 G</b>L-1":                      "@<^/b>ada #<^/b>1 G<^/b>L-1",
		"https://x.example/|" + site + "issues/1|ABC-1": "https://x.example/|" + port + "issues/1|ABC-^1",
		"ABC-1 (A_B2-3) a-1 A-1 AB-c":                   "ABC-^1 (A_B2-^3) a-1 A-1 AB-c",
		"&lt@ada &copy@ada &#169@ada &amp1 \u00e9@ada":  "&lt@^ada &copy@^ada &#^169@ada &amp^1 \u00e9@^ada",

		"[x](@ada) [x](<!2>) ![x](a/b#3)":                    "[x](@^ada) [x](<^!^2>) !^[x](a/b#^3)",
		"[x](%40ada) [x](&#37;40ada) [x](#%31)":              "[x](%4^0ada) [x](&#x25;4^0ada) [x](#%3^1)",
		"[x][r]\n\n[r]: @ada":                                "[x][r]\n\n[r]: @^ada",
		"<a href=\"@ada\">x</a>":                             "<^a href=\"@^ada\">x<^/a>",
		"https://github.com/a/b/issues/1":                    "https://github.com/a/b/issues/1",
		"[x](https://a.b/?t=2&#12) &#1":                      "[x](https://a.b/?t=2&#%312) &#^1",
		"[x](a%20b.md)":                                      "[x](a%20b.md)",
		"https://x.example/@ada?a=1&2=3#4 @ada":              "https://x.example/%40ada?a=1&%32=3#%34 @^ada",
		"https://[issue:1] (www.x.example/a#b)":              "https://[issue:^1] (www.x.example/a#b)",
		site + "issues/12, #1":                               port + "issues/12, #^1",
		"[x](" + site + "merge_requests&#47;12)":             "[x](" + port + "merge_requests&#x2F;12)",
		"<" + site + "Work_Items/1#note_2>":                  "<" + port + "Work_Items/1#note_2>",
		"`a/b#1` [x](" + site + "issues/%31)":                "`a/b#^1` [x](" + site + "issues/%3^1)",
		site + "%69ssues/1 " + site + "%4D%45rge_requests/1": site + "%6^9ssues/1 " + site + "%4^D%4^5rge_requests/1",
		"[x](https:%2F%2fgitlab.com/a/b/-/issues/1)":         "[x](https:%2^F%2fgitlab.com/a/b/-/issues/1)",
		"[x](https:/%2fgitlab.com/a/b/-/issues/1)":           "[x](https:/%2^fgitlab.com/a/b/-/issues/1)",
		"https://%67itlab.com/@a/-/issues/&#37;31#2":         "https://%6^7itlab.com/%40a/-/issues/&#x25;3^1#%32",
		// GitLab decodes only once.
		site + "issues/%2531 https://x.example/issues/%31": site + "issues/%2531 https://x.example/issues/%31",
		site + "blob/main/x.go#L1":                         site + "blob/main/x.go#L1",

		"/close\ntext\n  /merge now\n\n- x\n": "/^close\ntext\n  /^merge now\n\n- x",
		"    /close":                          "/^close",
		"a\r/merge\r\n\r/close":               "a\n/^merge\n\n/^close",
		"See /etc/passwd":                     "See /etc/passwd",
		"a\x00b\xff":                          "ab\uFFFD",

		"`@ada` ``#1 ` !2``\n\n```go\n@ada\n/close\n```\n@ada":  "`@ada` ``#1 ` !2``\n\n```^go\n@ada\n/^close\n```\n@^ada",
		"- a\n\n  ~~~\n  /close\n  ~~~\n\n> ```\n> @ada\n> ```": "- a\n\n  ~~~\n  /^close\n  ~~~\n\n> ```\n> @^ada\n> ```",
		"a | b\n\n<details>\n\n`@ada`\n\n```\n$HOME\n```":       "a | b\n\n<^details>\n\n`@ada`\n\n```\n$HOME\n```",
		// GitLab sees the end of the first block in the empty description.
		"a\n~ \n  ```\n\n    b\n/title a\n```": "a\n~ \n  ```\n\n    b\n/^title a\n```",
		"```\n/usr/bin/env /title\n```":        "```\n/usr/bin/env /title\n```",
		"``a`b\n/merge``":                      "``a`b\n/^merge``",
		"`@ada":                                "`@^ada",
		"a\n\n    @ada\n\nb":                   "a\n\n    @^ada\n\nb",
	}

	for markdown, want := range tests {
		got := client.silence(markdown)
		if want = strings.ReplaceAll(want, "^", invisible); got != want {
			t.Errorf("%q:\ngot  %q\nwant %q", markdown, got, want)
		}

		if again := client.silence(got); again != got {
			t.Errorf("%q: a second time gives %q", markdown, again)
		}
	}
}

// TestSilenceUnsure checks that code does not stay as it is where GitLab reads the text in another way than the parser.
// Each of these texts hides a mention that way.
func TestSilenceUnsure(t *testing.T) {
	client := gitlabCom(t)

	for name, markdown := range map[string]string{
		"quote":              ">>>\n```\n>>>\n@ada\n```",
		"quote in a list":    "- >>>\n  ```\n  >>>\n  @ada",
		"quote in a quote":   "> >>>\n> ```\n> >>>\n> @ada",
		"directive":          ":::note\n```\n:::\n@ada\n```",
		"description list":   "Fruit\n\n: x\n\n  ```\n@ada\n  ```",
		"footnote":           "a[^1]\n\n[^1]: x\n\n    ```\n@ada\n```",
		"metadata":           "---\n```\n---\n@ada\n```",
		"metadata, encoding": "# coding: x\n+++\n```\n+++\n@ada\n```",
		"wiki link":          "[[a`b]] @ada `",
		"formula":            "$$ ` $$ @ada `",
		"table":              "a | b\n--|--\n`@ada | x`",
		"no table":           "a\n--|--\n`x | y` @ada `z`",
	} {
		if got := client.silence(markdown); !strings.Contains(got, "@"+invisible+"ada") {
			t.Errorf("%s: got %q", name, got)
		}
	}
}

// TestSilenceWithCode checks that the code never changes, and that it comes first when the text could take it in.
func TestSilenceWithCode(t *testing.T) {
	const code = "@ada\n```\n/merge\n"

	client := gitlabCom(t)
	block := "````go\n" + code + "````"

	for name, test := range map[string]struct{ text, want string }{
		"after":            {" @ada\n", "@^ada\n\n" + block},
		"after code":       {"```\n@ada\n```", "```\n@ada\n```\n\n" + block},
		"unclosed code":    {"```\n@ada", "```\n@ada\n```\n\n" + block},
		"quoted code":      {"> ```\n@ada", block + "\n\n> ```\n@^ada\n\n<!--\n```\n-->"},
		"unclosed comment": {"<!-- a", "<^!-- a\n\n" + block},
		"unclosed HTML":    {"<pre>\n@ada", "<^pre>\n@^ada\n\n" + block},
		"unclosed quote":   {">>>\n@ada", block + "\n\n>>>\n@^ada"},
	} {
		want := strings.ReplaceAll(test.want, "^", invisible)
		if got := client.silenceWithCode(test.text, "", "go", code); got != want {
			t.Errorf("%s:\ngot  %q\nwant %q", name, got, want)
		}
	}

	if got, want := client.silenceWithCode("a", "", "", "@ada\n"), "a\n\n```\n@ada\n```"; got != want {
		t.Errorf("without a language: got %q, want %q", got, want)
	}
}

// TestSilenceIssueAddress checks how the address of an issue is written for a GitLab with a port in its own address.
func TestSilenceIssueAddress(t *testing.T) {
	const path = "/a/b/-/issues/1"

	for site, want := range map[string]string{
		"https://git.example:8443/gitlab": "https://git.example:08443/gitlab" + path,
		"http://localhost":                "http://localhost:80" + path,
	} {
		client, err := New("work", site, "x")
		if err != nil {
			t.Fatal(err)
		}

		if got := client.silence(site + path); got != want {
			t.Errorf("got %s, want %s", got, want)
		}
	}

	client, err := New("work", "https://git.example:443", "x")
	if err != nil {
		t.Fatal(err)
	}

	if got := client.silence("https://git.example" + path); got != "https://git.example:443"+path {
		t.Errorf("with the default port in the profile, got %s", got)
	}
}
