package forge

import (
	"slices"
	"strings"
	"testing"
)

var sites = []Site{
	{Name: "gh", Kind: KindGitHub, URL: "https://github.com"},
	{Name: "gh-org", Kind: KindGitHub, URL: "https://github.com/", Repositories: []string{"Oar-cd/*"}},
	{Name: "gh-other", Kind: KindGitHub, URL: "https://github.com", Repositories: []string{"other/*"}},
	{Name: "gl", Kind: KindGitLab, URL: "https://gitlab.com"},
	{Name: "subpath", Kind: KindGitLab, URL: "https://Example.com:8443/gitlab"},
	{Name: "ghe", Kind: KindGitHub, URL: "https://git.example.org"},
}

// TestParseSiteURL checks that all ways to write the address of a site give the same.
func TestParseSiteURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://github.com/":             "https://github.com",
		"https://www.GitHub.com:443":      "https://github.com",
		"https://www.gitlab.com":          "https://gitlab.com",
		"https://Git.example:443/GitLab/": "https://git.example/GitLab",
		"https://git.example:8443":        "https://git.example:8443",
		"https://www.git.example:":        "https://www.git.example",
		"http://localhost:80":             "http://localhost",
		"http://localhost:443":            "http://localhost:443",
		"https://[2001:DB8::443]:443/a":   "https://[2001:db8::443]/a",
	} {
		site, err := ParseSiteURL(raw)
		if err != nil || site.String() != want {
			t.Errorf("%s: got %s, %v; want %s", raw, site, err, want)
		}

		found, matching, err := ParseRepoURL(want+"/a/b", []Site{{Kind: KindGitLab, URL: raw}})
		if err != nil || found != "a/b" || len(matching) != 1 {
			t.Errorf("%s: got %s, %v", raw, found, err)
		}
	}
}

func names(sites []Site) string {
	var names []string
	for _, s := range sites {
		names = append(names, s.Name)
	}

	return strings.Join(names, " ")
}

// TestParseChangeURL checks which repository, number and sites a browser address gives, and that anything else is
// refused with an error that says what is wrong.
func TestParseChangeURL(t *testing.T) {
	tests := []struct {
		url   string
		repo  string
		num   int
		sites string
		err   string
	}{
		{
			url:   "https://github.com/Ch00k/lgta/pull/7",
			repo:  "Ch00k/lgta",
			num:   7,
			sites: "gh gh-org gh-other",
		},
		{url: "https://GitHub.com:443/a/b.c/pull/7/files?w=1#diff", repo: "a/b.c", num: 7, sites: "gh gh-org gh-other"},
		{url: "https://github.com/oar-cd/oar/pull/12/", repo: "oar-cd/oar", num: 12, sites: "gh-org gh gh-other"},
		{url: "https://git.example.org/a/b/pull/1", repo: "a/b", num: 1, sites: "ghe"},
		{url: "http://git.example.org/a/b/pull/1", repo: "a/b", num: 1, sites: "ghe"},
		{url: "http://www.github.com/a/b/pull/1", repo: "a/b", num: 1, sites: "gh gh-org gh-other"},
		{url: "https://gitlab.com/g/p/-/merge_requests/3/diffs", repo: "g/p", num: 3, sites: "gl"},
		{url: "https://gitlab.com/g/sub/deep/p/-/merge_requests/3", repo: "g/sub/deep/p", num: 3, sites: "gl"},
		{url: "https://example.com:8443/gitlab/g/p/-/merge_requests/3", repo: "g/p", num: 3, sites: "subpath"},

		{url: "https://example.com:8443/gitlabs/g/p/-/merge_requests/3", err: "no profile has a forge with the host"},
		{url: "https://example.com/gitlab/g/p/-/merge_requests/3", err: "has a forge with the host example.com"},
		{url: "http://git.example.org:8080/a/b/pull/1", err: "has a forge with the host git.example.org:8080"},
		{url: "https://www.git.example.org/a/b/pull/1", err: "has a forge with the host www.git.example.org"},
		{url: "https://bitbucket.org/a/b/pull/1", err: "has a forge with the host bitbucket.org"},
		{url: "github.com/a/b/pull/1", err: "not the URL of a change"},
		{url: "42", err: "not the URL of a change"},
		{url: "https://github.com/a/b/issues/1", err: "https://github.com/a/b/issues/1 is not the address of"},
		{url: "https://github.com/a/b/pull/0", err: "is not the address of"},
		{url: "https://github.com/a/b/pull/99999999999999999999", err: "is not the address of"},
		{url: "https://github.com/a/b/pull/1x", err: "is not the address of"},
		{url: "https://github.com/a/b/c/pull/1", err: "is not the address of"},
		{url: "https://github.com/%2e%2e/b/pull/1", err: "is not the address of"},
		{url: "https://gitlab.com/g/../../p/-/merge_requests/3", err: "is not the address of"},
		{url: "https://gitlab.com/p/-/merge_requests/3", err: "is not the address of"},
	}

	for _, test := range tests {
		t.Run(test.url, func(t *testing.T) {
			ref, matching, err := ParseChangeURL(test.url, sites)
			checkError(t, err, test.err)

			if want := (Ref{Repo: test.repo, Number: test.num}); ref != want || names(matching) != test.sites {
				t.Errorf("got %v on %q, want %v on %q", ref, names(matching), want, test.sites)
			}
		})
	}
}

// TestParseRemoteURL checks the forms of remote URL that git accepts, for the sites that share a host, use a port or
// live below a path.
func TestParseRemoteURL(t *testing.T) {
	tests := []struct {
		url   string
		repo  string
		sites string
		err   string
	}{
		{url: "git@github.com:Ch00k/lgta.git", repo: "Ch00k/lgta", sites: "gh gh-org gh-other"},
		{url: "github.com:other/repo", repo: "other/repo", sites: "gh-other gh gh-org"},
		{url: "https://github.com/a/b.git", repo: "a/b", sites: "gh gh-org gh-other"},
		{url: "https://user:secret@github.com/a/b/", repo: "a/b", sites: "gh gh-org gh-other"},
		{url: "ssh://git@gitlab.com:2222/g/sub/p.git", repo: "g/sub/p", sites: "gl"},
		{url: "ssh://git@SSH.github.com:443/a/b.git", repo: "a/b", sites: "gh gh-org gh-other"},
		{url: "git@www.github.com:a/b.git", repo: "a/b", sites: "gh gh-org gh-other"},
		{url: "ssh://git@altssh.gitlab.com:443/g/p.git", repo: "g/p", sites: "gl"},
		{url: "ssh://git@example.com:2222/g/p.git", repo: "g/p", sites: "subpath"},
		{url: "https://example.com:8443/gitlab/g/p.git", repo: "g/p", sites: "subpath"},

		{url: "https://user:secret@bitbucket.org/a/b", err: "has a forge with the host bitbucket.org"},
		{url: "https://ssh.github.com/a/b", err: "has a forge with the host ssh.github.com"},
		{url: "git@github-work:a/b.git", err: "has a forge with the host github-work of the git remote; pass the URL"},
		{url: "https://user:secret@github.com/a", err: "does not name a repository"},
		{url: "https://user:secret@git hub.com/a/b", err: "not an HTTPS or SSH address"},
		{url: "/srv/git/repo.git", err: "not an HTTPS or SSH address"},
		{url: "../repo", err: "not an HTTPS or SSH address"},
		{url: "file:///srv/git/repo.git", err: "not an HTTPS or SSH address"},
	}

	for _, test := range tests {
		t.Run(test.url, func(t *testing.T) {
			repo, matching, err := ParseRemoteURL(test.url, sites)
			checkError(t, err, test.err)

			if repo != test.repo || names(matching) != test.sites {
				t.Errorf("got %q on %q, want %q on %q", repo, names(matching), test.repo, test.sites)
			}
		})
	}
}

// TestParseRepoURL finds repositories by their own address and by that of something in them.
func TestParseRepoURL(t *testing.T) {
	const refused = "not the address of a repository or a change"

	tests := []struct{ url, repo, sites, err string }{
		{url: "https://github.com/Ch00k/lgta", repo: "Ch00k/lgta", sites: "gh gh-org gh-other"},
		{url: "https://github.com/a/b/pull/7/files", repo: "a/b", sites: "gh gh-org gh-other"},
		{url: "https://gitlab.com/g/sub/p", repo: "g/sub/p", sites: "gl"},
		{url: "https://gitlab.com/g/sub/p/-/tree/main", repo: "g/sub/p", sites: "gl"},
		{url: "https://gitlab.com/g/p/-/merge_requests/1", repo: "g/p", sites: "gl"},

		{url: "https://github.com/a", err: refused},
		{url: "https://github.com/a/b/issues", err: refused},
		{url: "https://bitbucket.org/a/b", err: refused},
		{url: "a/b", err: refused},
	}

	for _, test := range tests {
		t.Run(test.url, func(t *testing.T) {
			repo, matching, err := ParseRepoURL(test.url, sites)
			checkError(t, err, test.err)

			if repo != test.repo || names(matching) != test.sites {
				t.Errorf("got %q on %q, want %q on %q", repo, names(matching), test.repo, test.sites)
			}
		})
	}
}

// TestParsersKeepSites checks that putting the best site first does not reorder the caller's own list.
func TestParsersKeepSites(t *testing.T) {
	before := slices.Clone(sites)

	if _, _, err := ParseChangeURL("https://github.com/oar-cd/oar/pull/12", sites); err != nil {
		t.Fatal(err)
	}

	if names(sites) != names(before) {
		t.Errorf("the sites are now in the order %q", names(sites))
	}
}

// TestValidPattern checks that patterns which can never match a repository are refused.
func TestValidPattern(t *testing.T) {
	tests := []struct {
		pattern        string
		gitHub, gitLab bool
	}{
		{"owner/name", true, true},
		{"owner/*", true, true},
		{"owner/api-*", true, true},
		{"*/*", true, true},
		{"group/sub/*", false, true},
		{"*", false, false},
		{"owner/", false, false},
		{"/owner/name", false, false},
		{"https://github.com/owner/*", false, false},
		{"owner/[ab]", false, false},
		{"!owner/*", true, true},
		{"!group/sub/*", false, true},
		{"!owner", false, false},
		{"!!owner/*", false, false},
		{"!", false, false},
	}

	for _, test := range tests {
		gitHub, gitLab := ValidPattern(KindGitHub, test.pattern), ValidPattern(KindGitLab, test.pattern)
		if gitHub != test.gitHub || gitLab != test.gitLab {
			t.Errorf("%q: got %t on GitHub and %t on GitLab", test.pattern, gitHub, gitLab)
		}
	}
}

func checkError(t *testing.T, err error, want string) {
	t.Helper()

	if want == "" {
		if err != nil {
			t.Fatal(err)
		}

		return
	}

	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("got error %v, want one with %q", err, want)
	}

	if strings.Contains(err.Error(), "secret") {
		t.Errorf("the error shows the password: %v", err)
	}
}

// TestCovers checks which repositories lgta may review, above all with patterns that leave some out.
func TestCovers(t *testing.T) {
	tests := map[string]struct {
		patterns []string
		repo     string
		want     bool
	}{
		"no patterns":                    {nil, "ada/app", true},
		"named":                          {[]string{"ada/*"}, "ada/app", true},
		"not named":                      {[]string{"ada/*"}, "octo/app", false},
		"left out":                       {[]string{"!work/*"}, "work/app", false},
		"left out in another case":       {[]string{"!Work/*"}, "work/APP", false},
		"all others":                     {[]string{"!work/*"}, "ada/app", true},
		"owner that starts the same":     {[]string{"!work/*"}, "workshop/app", true},
		"named and left out":             {[]string{"ada/*", "!ada/secret"}, "ada/secret", false},
		"left out first":                 {[]string{"!ada/secret", "ada/*"}, "ada/secret", false},
		"named beside one left out":      {[]string{"ada/*", "!ada/secret"}, "ada/app", true},
		"neither named nor left out":     {[]string{"ada/*", "!ada/secret"}, "octo/app", false},
		"second one left out":            {[]string{"!work/*", "!octo/app"}, "octo/app", false},
		"in a subgroup of one left out":  {[]string{"!group/*"}, "group/sub/deep/app", false},
		"beside a subgroup left out":     {[]string{"!group/sub/*"}, "group/app", true},
		"named in a group left out":      {[]string{"group/sub/*", "!group/*"}, "group/sub/app", false},
		"other repositories of an owner": {[]string{"!work/app"}, "work/web", true},
	}

	for name, test := range tests {
		if got := (Site{Repositories: test.patterns}).Covers(test.repo); got != test.want {
			t.Errorf("%s: got %t, want %t", name, got, test.want)
		}
	}
}

// TestSitesOrder checks that the token for the repository comes first, and the one that may not be used for it last.
func TestSitesOrder(t *testing.T) {
	order := []Site{
		{Name: "excluding", URL: "https://github.com", Kind: KindGitHub, Repositories: []string{"!octo/*"}},
		{Name: "all", URL: "https://github.com", Kind: KindGitHub},
		{Name: "others", URL: "https://github.com", Kind: KindGitHub, Repositories: []string{"!ada/*"}},
		{Name: "named", URL: "https://github.com", Kind: KindGitHub, Repositories: []string{"octo/*", "!octo/lib"}},
	}

	for repo, want := range map[string]string{
		"octo/app": names([]Site{order[3], order[1], order[2], order[0]}),
		"octo/lib": names([]Site{order[1], order[2], order[0], order[3]}),
	} {
		_, matching, err := ParseRepoURL("https://github.com/"+repo, order)
		if err != nil || names(matching) != want {
			t.Errorf("%s: got %q, %v; want %q", repo, names(matching), err, want)
		}
	}
}

// TestNames checks which repositories the patterns of a forge name.
func TestNames(t *testing.T) {
	tests := map[string]struct {
		patterns []string
		repo     string
		want     bool
	}{
		"empty patterns":                  {[]string{}, "octo/app", false},
		"named":                           {[]string{"ada/app"}, "ada/app", true},
		"named in another case":           {[]string{"Ada/App"}, "ada/app", true},
		"not named":                       {[]string{"ada/app"}, "ada/web", false},
		"part of a name":                  {[]string{"ada/app"}, "ada/app-two", false},
		"end of a name":                   {[]string{"ada/app"}, "not-ada/app", false},
		"by owner":                        {[]string{"ada/*"}, "ada/web", true},
		"another owner":                   {[]string{"ada/*"}, "octo/web", false},
		"owner that starts the same":      {[]string{"ada/*"}, "ada-lovelace/web", false},
		"second pattern":                  {[]string{"ada/*", "octo/app"}, "octo/app", true},
		"subgroup":                        {[]string{"group/*"}, "group/sub/app", false},
		"pattern with a subgroup":         {[]string{"group/*/*"}, "group/sub/app", true},
		"repository in the parent group":  {[]string{"group/sub/*"}, "group/app", false},
		"no repository, only a wildcard":  {[]string{"*/*"}, "", false},
		"broken pattern matches nothing":  {[]string{"ada/["}, "ada/[", false},
		"pattern with a part of the name": {[]string{"ada/app-*"}, "ada/app-two", true},
		"no patterns":                     {nil, "ada/app", false},
	}

	for name, test := range tests {
		if got := (Site{Repositories: test.patterns}).names(test.repo); got != test.want {
			t.Errorf("%s: got %t, want %t", name, got, test.want)
		}
	}
}
