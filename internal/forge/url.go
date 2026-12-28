package forge

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Site is a configured forge as far as recognising its URLs needs it.
type Site struct {
	Name string // the name in the profile
	Kind Kind
	URL  string // the address of the web interface, which on GitLab can include a path
	// Repositories are the patterns of those that lgta may review with its token, such as "owner/*", or with
	// a "!" in front, of those that it may not. Without patterns of the first kind, it may review all others.
	Repositories []string
}

// DefaultPorts are the ports that a scheme implies.
var DefaultPorts = map[string]string{"http": "80", "https": "443"}

// Ref names a change within its forge.
type Ref struct {
	Repo   string
	Number int
}

// UnknownServerError says that no site is on the server of an address, or that a git remote has none.
type UnknownServerError struct{ message string }

func (e *UnknownServerError) Error() string { return e.message }

// sshHosts are other names of a host for SSH: those for networks that block its usual port, and those with "www".
var sshHosts = map[string]string{
	"ssh.github.com": "github.com", "www.github.com": "github.com",
	"altssh.gitlab.com": "gitlab.com", "www.gitlab.com": "gitlab.com",
}

var (
	gitHubChangePath = regexp.MustCompile(`^([^/]+/[^/]+)/pull/([0-9]+)(?:/.*)?$`)
	gitLabChangePath = regexp.MustCompile(`^(.+?)/-/merge_requests/([0-9]+)(?:/.*)?$`)
	repoSegment      = regexp.MustCompile(`^[A-Za-z0-9_.-]+$`)
	// scpRemote is git's short form for SSH, "user@host:path".
	scpRemote = regexp.MustCompile(`^(?:[^@/:]+@)?([^@/:]+):(.+)$`)
)

// ParseChangeURL finds the change that a URL from the browser points to, and the sites that can hold it.
//
// Several sites can share a host, each with a token for another owner. The ones whose patterns name the repository come
// first, then the ones without patterns.
func ParseChangeURL(raw string, sites []Site) (Ref, []Site, error) {
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
		return Ref{}, nil, errors.New("not the URL of a change; copy the whole address of the pull request or merge " +
			"request from the browser, starting with https://")
	}

	var (
		ref      Ref
		matching []Site
		sameHost bool
	)

	for _, site := range sites {
		rest, ok := site.pathOf(u)
		if !ok {
			continue
		}

		sameHost = true

		found, ok := parseChangePath(site.Kind, rest)
		if !ok || (len(matching) > 0 && found != ref) {
			continue
		}

		ref = found
		matching = append(matching, site)
	}

	if !sameHost {
		return Ref{}, nil, &UnknownServerError{fmt.Sprintf(
			"no profile has a forge with the host %s; add one with its url, or check the address", u.Host)}
	}

	if len(matching) == 0 {
		return Ref{}, nil, fmt.Errorf("%s://%s%s is not the address of a pull request (.../owner/name/pull/1) or a "+
			"merge request (.../group/name/-/merge_requests/1)", u.Scheme, u.Host, u.EscapedPath())
	}

	return ref, sortByRepo(matching, ref.Repo), nil
}

// ParseRemoteURL finds the repository that the URL of a git remote points to, and the sites that can hold it, in the
// same order as ParseChangeURL.
func ParseRemoteURL(raw string, sites []Site) (string, []Site, error) {
	u, err := parseRemote(raw)
	if err != nil {
		return "", nil, err
	}

	var (
		repo     string
		matching []Site
		sameHost bool
	)

	for _, site := range sites {
		rest, ok := site.remotePathOf(u)
		if !ok {
			continue
		}

		sameHost = true

		found := strings.TrimSuffix(strings.Trim(rest, "/"), ".git")
		if !validRepo(site.Kind, found) || (len(matching) > 0 && found != repo) {
			continue
		}

		repo = found
		matching = append(matching, site)
	}

	if !sameHost {
		return "", nil, &UnknownServerError{fmt.Sprintf(
			"no profile has a forge with the host %s of the git remote; pass the URL of the change", u.Host)}
	}

	if len(matching) == 0 {
		return "", nil, fmt.Errorf(
			"the git remote on %s does not name a repository; correct its address, or pass the URL of the change",
			u.Host,
		)
	}

	return repo, sortByRepo(matching, repo), nil
}

// ParseRepoURL finds the repository that a URL from the browser is about, that of the repository itself or of a change
// in it, and the sites that can hold it, in the same order as ParseChangeURL.
func ParseRepoURL(raw string, sites []Site) (string, []Site, error) {
	if ref, matching, err := ParseChangeURL(raw, sites); err == nil {
		return ref.Repo, matching, nil
	}

	// GitLab has this between the name of a project and its pages.
	address, _, _ := strings.Cut(raw, "/-/")

	repo, matching, err := ParseRemoteURL(address, sites)
	if err != nil {
		return "", nil, errors.New("this is not the address of a repository or a change on a forge in a " +
			"profile; write it like https://github.com/owner/name")
	}

	return repo, matching, nil
}

// parseRemote reads the forms of remote URL that git accepts for a server. Its errors leave the URL out, because it can
// contain a password.
func parseRemote(raw string) (*url.URL, error) {
	if !strings.Contains(raw, "://") {
		if parts := scpRemote.FindStringSubmatch(raw); parts != nil {
			return &url.URL{Scheme: "ssh", Host: parts[1], Path: "/" + strings.TrimPrefix(parts[2], "/")}, nil
		}
	} else if u, err := url.Parse(raw); err == nil && u.Host != "" &&
		slices.Contains([]string{"https", "http", "ssh"}, u.Scheme) {
		return u, nil
	}

	return nil, &UnknownServerError{"the git remote is not an HTTPS or SSH address; pass the URL of the change"}
}

// pathOf returns the path of a web address below the site's own, without the leading slash. The scheme does not matter,
// because nothing is ever sent to the address itself.
func (s Site) pathOf(u *url.URL) (string, bool) {
	base, err := ParseSiteURL(s.URL)
	if err != nil || base.Host != normalHost(u, base.Scheme) {
		return "", false
	}

	return strings.CutPrefix(u.Path, base.Path+"/")
}

// remotePathOf returns the path of a git remote below the site's own. SSH has its own port and leaves out the path of
// the web interface, so there only the name of the host counts.
func (s Site) remotePathOf(u *url.URL) (string, bool) {
	if u.Scheme != "ssh" {
		return s.pathOf(u)
	}

	host := strings.ToLower(u.Hostname())
	host = cmp.Or(sshHosts[host], host)

	base, err := ParseSiteURL(s.URL)
	if err != nil || base.Hostname() != host {
		return "", false
	}

	return u.Path, true
}

// ParseSiteURL reads the address of a forge's web interface. All ways to write the same host give the same result, without
// a slash at the end.
func ParseSiteURL(raw string) (*url.URL, error) {
	site, err := url.Parse(strings.TrimSuffix(raw, "/"))
	if err != nil {
		return nil, err
	}

	site.Host = normalHost(site, site.Scheme)

	return site, nil
}

// normalHost returns the host in lower case, with its port unless the scheme implies that one.
func normalHost(u *url.URL, scheme string) string {
	host := strings.TrimSuffix(strings.ToLower(u.Host), ":"+DefaultPorts[scheme])
	host = strings.TrimSuffix(host, ":")

	if host == "www.github.com" || host == "www.gitlab.com" {
		host = strings.TrimPrefix(host, "www.")
	}

	return host
}

func parseChangePath(kind Kind, rest string) (Ref, bool) {
	pattern := gitHubChangePath
	if kind == KindGitLab {
		pattern = gitLabChangePath
	}

	parts := pattern.FindStringSubmatch(rest)
	if parts == nil || !validRepo(kind, parts[1]) {
		return Ref{}, false
	}

	number, err := strconv.Atoi(parts[2])
	if err != nil || number < 1 {
		return Ref{}, false
	}

	return Ref{Repo: parts[1], Number: number}, true
}

// validRepo reports whether repo is a full path on this kind of forge. A valid one is also safe as a relative path on
// disk.
func validRepo(kind Kind, repo string) bool {
	segments := strings.Split(repo, "/")
	if len(segments) < 2 || (kind == KindGitHub && len(segments) != 2) {
		return false
	}

	return !slices.ContainsFunc(segments, func(segment string) bool {
		return segment == "." || segment == ".." || !repoSegment.MatchString(segment)
	})
}

// ValidPattern reports whether the pattern can match repositories on this kind of forge. A "*" stands for any text within
// one segment of the path, and a "!" in front leaves out what the rest matches.
func ValidPattern(kind Kind, pattern string) bool {
	pattern, _ = strings.CutPrefix(pattern, exclusion)

	return validRepo(kind, strings.ReplaceAll(pattern, "*", "x"))
}

// exclusion starts a pattern of repositories that lgta may not review.
const exclusion = "!"

func sortByRepo(sites []Site, repo string) []Site {
	rank := func(s Site) int {
		switch {
		case !s.Covers(repo):
			return 2
		case s.names(repo):
			return 0
		default:
			return 1
		}
	}

	slices.SortStableFunc(sites, func(a, b Site) int { return cmp.Compare(rank(a), rank(b)) })

	return sites
}

// Address returns the address of repo on the site, for ParseRepoURL.
func (s Site) Address(repo string) string { return strings.TrimSuffix(s.URL, "/") + "/" + repo }

// Covers reports whether lgta may review repo with the token of the site. The order of the patterns does not matter.
func (s Site) Covers(repo string) bool {
	return !s.Excludes(repo) && (s.names(repo) || !slices.ContainsFunc(s.Repositories, isInclusion))
}

func isInclusion(pattern string) bool { return !strings.HasPrefix(pattern, exclusion) }

// names reports whether one of the site's patterns matches repo.
func (s Site) names(repo string) bool {
	return slices.ContainsFunc(s.Repositories, func(pattern string) bool {
		return isInclusion(pattern) && matches(pattern, repo)
	})
}

// Excludes reports whether one of the site's patterns leaves out repo or a group that it is in. So "!group/*" goes for the
// subgroups too, although "group/*" does not: whoever leaves out a group expects nothing in it to be reviewed.
func (s Site) Excludes(repo string) bool {
	return slices.ContainsFunc(s.Repositories, func(pattern string) bool {
		excluded, isExclusion := strings.CutPrefix(pattern, exclusion)
		if !isExclusion {
			return false
		}

		for end := len(repo); end > 0; end = strings.LastIndex(repo[:end], "/") {
			if matches(excluded, repo[:end]) {
				return true
			}
		}

		return false
	})
}

// matches reports whether the pattern matches repo. Case does not matter, as on the forges themselves.
func matches(pattern, repo string) bool {
	matched, err := path.Match(strings.ToLower(pattern), strings.ToLower(repo))
	return err == nil && matched
}
