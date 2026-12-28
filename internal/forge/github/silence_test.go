package github

import (
	"strings"
	"testing"
)

// TestSilence checks which texts change, and that a second time changes nothing more. What GitHub makes of the results is
// in TestSandboxPost. A "^" in the wanted text stands for the invisible character.
func TestSilence(t *testing.T) {
	const site = "https://github.com/octo/app"

	tests := map[string]string{
		"@ada, (@ada) _@ada_ .@ada \u00e9@ada": "@^ada, (@^ada) _@^ada_ .@^ada \u00e9@^ada",
		"@octo/team and @types/node":           "@^octo/team and @^types/node",
		"\\@ada &#64;ada &commat;&#97;da":      "\\@^ada &#x40;^ada &commat;^&#x61;da",
		"@GH-1 @https://a.b/@ada":              "@^GH-^1 @^https://a.b/%40ada",
		"ada@example.com, a @ b, @":            "ada@example.com, a @ b, @",
		"&#641@ada &#641;@ada":                 "&#^641@ada &#x281;@^ada",

		"Fixes #12, octo/app#3 and GH-4.":               "Fixes #^12, octo/app#^3 and GH-^4.",
		"&#35;1 &num;1 #&#49; \\#1":                     "&#x23;^1 &num;^1 #^&#x31; \\#^1",
		"GH\\-1 gh&#45;2 pull\\/3 a/pull\\/4 &#x23&#53": "GH\\-^1 gh&#x2D;^2 pull\\/3 a/pull\\/^4 &#x23&#^53",
		"a\\\\@ada a\\@ada a&#64;ada \\&#64;ada":        "a\\\\@^ada a\\@^ada a&#x40;^ada \\&#^64;ada",
		"&#1 &#1; \\&#1; \\\\&#1;":                      "&#^1 &#x1; \\&#^1; \\\\&#x1;",
		"&#49;. a\n\n    @ada\n\n&#49;. @ada":           "&#x31;. a\n\n    @^ada\n\n&#x31;. @^ada",
		"octo/app/pull/5, octo/app/issues/6":            "octo/app/pull/^5, octo/app/issues/^6",
		"# 1\n\n&#35; 1 &#39;a&#39; &amp; #a":           "# 1\n\n&#x23; 1 &#x27;a&#x27; &amp; #a",

		site + "/pull/12/files#1":                 site + "/pull/%312/files#%31",
		"[x](" + site + "/issues/12), #1":         "[x](" + site + "/issues/%312), #^1",
		"www.GitHub.com/octo/app/Issues/1":        "www.GitHub.com/octo/app/Issues/%31",
		"[x](" + site + "/issues\\/12)":           "[x](" + site + "/issues\\/%312)",
		"https://example.com/@ada/x#a http":       "https://example.com/%40ada/x#a http",
		"http://(GH-12":                           "http://(GH-%312",
		"`a\r\r@ada`":                             "`a\n\n@^ada`",
		"a <!-- a --- @ada ---> a <!--> @ada -->": "a <^!-- a --- @^ada ---> a <^!--> @^ada -->",
		"a <!-- -- ` --> `@ada` ` b":              "a <^!-- -- ` --> `@^ada` ` b",
		"<?x\n```\n?>\n```\n@ada\n```":            "<^?x\n```\n?>\n```\n@^ada\n```",
		"https://a.b/` @ada `":                    "https://a.b/ ` @ada `",
		"[x](https://a.b/?t=2&#12) &#1":           "[x](https://a.b/?t=2&#%312) &#^1",
		"http://@ada":                             "http://%40ada",

		// GitHub reads no entities in the first one, and cannot find the footnote in the second one.
		"ftp://a&#64;ada #1":  "ftp://a&#x40;^ada #^1",
		"[^`a` &#64;3 `@ada`": "[\\^`a` &#x40;^3 `@^ada`",

		"a\n--|--\n`a\n`@ada ![a](b) #1`": "a\n--|--\n`a\n`@^ada !^[a](b) #^1`",

		"`@ada #1`\n\n```\n@ada #1\n```\n\n@ada": "`@ada #1`\n\n```\n@ada #1\n```\n\n@^ada",
		"[~]: a\n\n    @ada":                     "[~]: a\n\n    @^ada",
		"<!-- @ada #1 --> @ada":                  "<^!-- @^ada #^1 --> @^ada",
	}

	for markdown, want := range tests {
		got := silence(markdown)
		want = strings.NewReplacer(`\^`, "^", "^", invisible).Replace(want)
		if got != want {
			t.Errorf("%q:\ngot  %q\nwant %q", markdown, got, want)
		}

		if again := silence(got); again != got {
			t.Errorf("%q: a second time gives %q", markdown, again)
		}
	}
}
