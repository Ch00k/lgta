package config

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/Ch00k/lgta/internal/forge"
)

// ending is that of the profiles. Others in Dir are not read.
const ending = ".toml"

// ErrNoFile says that there is no profile in Dir.
var ErrNoFile = errors.New("there is no profile")

// Name returns the name of the profile at the path. A file outside Dir can be called like one there, so its name
// ends with a hash of its path: logins, usage and limits belong to a name. It is not always a valid one.
func Name(path string) string {
	located, isInDir := locate(path)
	if isInDir {
		return nameInDir(located)
	}

	return fmt.Sprintf("%s-%.4x", nameInDir(located), sha256.Sum256([]byte(located)))
}

// locate returns the path of a profile without symbolic links, so that the file has one name however the user
// writes its path, and whether it is in Dir. A file there that is itself a link keeps its place, because lgta reads it
// by that name.
func locate(path string) (located string, isInDir bool) {
	// Without the current directory, the path itself has to do. An empty one must not get the name of that directory.
	absolute, err := filepath.Abs(path)
	if err != nil || path == "" {
		absolute = path
	}

	located = filepath.Join(resolve(filepath.Dir(absolute)), filepath.Base(absolute))
	if isRead(located) {
		return located, true
	}

	located = resolve(absolute)

	return located, isRead(located)
}

// isRead reports whether the path, whose directory has no symbolic links, is that of a profile in Dir.
func isRead(path string) bool {
	dir, err := Dir()
	name := nameInDir(path)

	return err == nil && path == filepath.Join(resolve(dir), name+ending) && !strings.HasPrefix(name, ".")
}

// resolve follows the symbolic links in a path. An end that does not exist yet stays as it is.
func resolve(path string) string {
	if target, err := filepath.EvalSymlinks(path); err == nil {
		return target
	}

	parent := filepath.Dir(path)
	if parent == path {
		return path
	}

	return filepath.Join(resolve(parent), filepath.Base(path))
}

// nameInDir returns the name that the file at the path has if it is in Dir.
func nameInDir(path string) string { return strings.TrimSuffix(filepath.Base(path), ending) }

// CheckName returns an error if this cannot be the name of a profile.
func CheckName(name string) error {
	if !sectionName.MatchString(name) {
		return errors.New("the name of a profile " + namesHave)
	}

	return nil
}

// PathOf returns the path of the profile that --profile names: by its name, if it is in Dir, or by its path.
func PathOf(named string) (string, error) {
	if !sectionName.MatchString(named) {
		return named, nil
	}

	dir, err := Dir()
	if err != nil {
		return "", err
	}

	return filepath.Join(dir, named+ending), nil
}

// IsInDir reports whether lgta reads the profile at the path without --profile.
func IsInDir(path string) bool {
	_, isInDir := locate(path)
	return isInDir
}

// Option returns the --profile option for the profile at the path, as the user writes it in any shell.
func Option(path string) string {
	if name := Name(path); IsInDir(path) && CheckName(name) == nil {
		return "--profile " + name
	}

	return "--profile " + quoteForShell(path)
}

// Paths returns the paths of all profiles in Dir, and the names of the other files there. Without a
// profile, it returns the others with ErrNoFile.
func Paths() (paths, others []string, err error) {
	dir, err := Dir()
	if err != nil {
		return nil, nil, err
	}

	entries, err := os.ReadDir(dir)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, nil, fmt.Errorf("looking for profiles: %w", err)
	}

	for _, entry := range entries {
		if name := entry.Name(); strings.HasSuffix(name, ending) && !strings.HasPrefix(name, ".") {
			paths = append(paths, filepath.Join(dir, name))
		} else {
			others = append(others, name)
		}
	}

	if len(paths) == 0 {
		return nil, others, fmt.Errorf(
			`%w in %s; create one with "lgta init"`,
			ErrNoFile,
			dir,
		)
	}

	return paths, others, nil
}

// Files are the profiles that a command uses. Each is a setup of its own: code of a repository that belongs to one of
// them must never get to the reviewers of another. So every command finds the profile for a repository or change with
// the methods here.
type Files struct {
	All []*Config
	// IsNamed says that the user chose the only one with --profile, so that it is used also where nothing tells that a
	// repository belongs to it.
	IsNamed bool
}

// LoadFiles reads the profile at the path, or without one, all in Dir. All of them have to be right, because
// a broken one can hide that a repository belongs to it.
func LoadFiles(path string) (Files, error) {
	paths := []string{path}

	if path == "" {
		var err error
		if paths, _, err = Paths(); err != nil {
			return Files{}, err
		}
	}

	var (
		files = Files{IsNamed: path != ""}
		errs  []error
	)

	for _, path := range paths {
		cfg, err := Load(path)
		files.All, errs = append(files.All, cfg), append(errs, err)
	}

	if err := errors.Join(errs...); err != nil {
		return Files{}, err
	}

	return files, nil
}

// Place is a repository, or a change in it, on the forges of one profile.
type Place struct {
	File *Config
	Ref  forge.Ref // without a number for a repository
	// Sites are the forges that can hold it, the likeliest first. If lgta may review it on some of them, these are only
	// those.
	Sites []forge.Site
}

// IsCovered reports whether lgta may review the repository with this profile.
func (p Place) IsCovered() bool { return len(p.Sites) > 0 && p.Sites[0].Covers(p.Ref.Repo) }

// isOn reports whether the forge of this name can hold it.
func (p Place) isOn(name string) bool {
	return slices.ContainsFunc(p.Sites, func(site forge.Site) bool { return site.Name == name })
}

// parser is one of the functions of forge that read addresses.
type parser func(address string, sites []forge.Site) (forge.Ref, []forge.Site, error)

func parseRemote(address string, sites []forge.Site) (forge.Ref, []forge.Site, error) {
	repo, matching, err := forge.ParseRemoteURL(address, sites)
	return forge.Ref{Repo: repo}, matching, err
}

func parseRepo(address string, sites []forge.Site) (forge.Ref, []forge.Site, error) {
	repo, matching, err := forge.ParseRepoURL(address, sites)
	return forge.Ref{Repo: repo}, matching, err
}

// ForChange returns the change at the address in the profile that a review of it uses.
func (f Files) ForChange(address string) (Place, error) {
	return f.choose(address, forge.ParseChangeURL)
}

// ForRepository returns the repository at the address, which can also be that of a change, in the profile that a review
// there uses.
func (f Files) ForRepository(address string) (Place, error) { return f.choose(address, parseRepo) }

// ForRemote returns the repository of a git remote in the profile that a review there uses.
func (f Files) ForRemote(address string) (Place, error) { return f.choose(address, parseRemote) }

// ForBranch returns the repository of the git remote of a branch in the profile with which to look for its change. If
// only one profile has the server, that can be a repository that lgta may not review: the change of a fork is often in
// the repository that it comes from, and CheckChange decides on that one.
func (f Files) ForBranch(address string) (Place, error) {
	places, err := f.find(address, parseRemote)

	switch {
	case err != nil:
		return Place{}, err
	case len(places) == 1:
		return places[0], nil
	case len(onlyCovered(places)) == 0:
		return Place{}, fmt.Errorf("%w; if the change of this branch is in another repository, pass its URL",
			leftOutError(places))
	default:
		return chooseFrom(places)
	}
}

// ForReading returns the change at the address for a command that sends no code to a reviewer. So the change can also be in
// a repository that lgta may not review.
func (f Files) ForReading(address string) (Place, error) {
	places, err := f.find(address, forge.ParseChangeURL)
	if err != nil {
		return Place{}, err
	}

	switch covered := onlyCovered(places); {
	case len(covered) > 0:
		return chooseFrom(covered)
	case len(places) > 1:
		return Place{}, fmt.Errorf(
			"no profile allows %s; choose one with --profile: %s",
			places[0].Ref.Repo,
			joinNames(filesOf(places)),
		)
	default:
		return places[0], nil
	}
}

// Places returns the repository at the address in every profile that has a forge on its server.
func (f Files) Places(address string) ([]Place, error) { return f.find(address, parseRepo) }

// ForClone returns the profile for a review of a clone with these remotes, which have their addresses by their names.
// All of them count, because a fork has the code of the repository that it comes from.
func (f Files) ForClone(remotes map[string][]string) (*Config, error) {
	const unclear = "; choose whose reviewers may see the code with --profile"

	var found []*Config

	for _, name := range slices.Sorted(maps.Keys(remotes)) {
		for _, address := range remotes[name] {
			place, err := f.ForRemote(address)

			switch {
			case errors.As(err, new(*forge.UnknownServerError)), errors.As(err, new(*NoForgeError)):
				// Such an address can stand for the server of an employer, for example as an alias in ~/.ssh/config. The
				// error leaves it out, because it can contain a password.
				if !f.IsNamed {
					return nil, fmt.Errorf("the remote %q is not on a forge in any profile%s", name, unclear)
				}
			case err != nil:
				return nil, err
			case !slices.Contains(found, place.File):
				found = append(found, place.File)
			}
		}
	}

	switch {
	case f.IsNamed:
		return f.All[0], nil
	case len(found) == 0:
		return nil, errors.New("this clone has no remote" + unclear)
	case len(found) > 1:
		return nil, fmt.Errorf(
			"the remotes of this clone belong to several profiles, %s"+unclear,
			joinNames(found),
		)
	default:
		return found[0], nil
	}
}

// CheckChange returns an error unless the repository that has the change belongs to the profile, and to no other. The
// change can be elsewhere than the address or the remote by which the profile was found: in the repository that a fork
// comes from, or under a new name.
//
// The forge that gave the change has to cover the repository too. Another one of the profile has another token for it,
// see ForOtherForge.
func (f Files) CheckChange(file *Config, change forge.Change) error {
	place, err := f.ForFound(file, change)
	if err != nil {
		return err
	}

	switch {
	case place.File != file:
		return fmt.Errorf(
			"the change is in %s, which belongs to profile %q, not %q; run: lgta review %s",
			change.Repo,
			place.File.Name,
			file.Name,
			change.URL,
		)
	case !place.isOn(change.Forge):
		return fmt.Errorf(
			"the change is in %s, for which profile %q uses forge %q, not %q; try again",
			change.Repo,
			file.Name,
			place.Sites[0].Name,
			change.Forge,
		)
	default:
		return nil
	}
}

// ForOtherForge returns the place of a change that a forge of the profile has given, if only other forges of the
// profile cover its repository. The change has to come from one of these then.
func (f Files) ForOtherForge(file *Config, change forge.Change) (place Place, isOnOther bool) {
	place, err := f.ForFound(file, change)
	place.Ref.Number = change.Number

	return place, err == nil && place.File == file && !place.isOn(change.Forge)
}

// ForFound returns the repository of a change that a forge of the profile has given, in the profile that a review there
// uses.
func (f Files) ForFound(file *Config, change forge.Change) (Place, error) {
	return f.ForRepository(file.Forges[change.Forge].Site().Address(change.Repo))
}

// choose returns the place at the address in the one profile with which lgta may review it.
func (f Files) choose(address string, parse parser) (Place, error) {
	places, err := f.find(address, parse)
	if err != nil {
		return Place{}, err
	}

	return chooseFrom(places)
}

// chooseFrom returns the only one of the places that lgta may review.
func chooseFrom(places []Place) (Place, error) {
	switch covered := onlyCovered(places); len(covered) {
	case 0:
		return Place{}, leftOutError(places)
	case 1:
		return covered[0], nil
	default:
		return Place{}, severalError(covered)
	}
}

// find returns the place at the address in every profile that has a forge on its server. Without any, it fails with a
// *NoForgeError, with a *forge.UnknownServerError, or with an error about an address that is not right.
func (f Files) find(address string, parse parser) ([]Place, error) {
	if !slices.ContainsFunc(f.All, func(file *Config) bool { return len(file.Forges) > 0 }) {
		return nil, &NoForgeError{}
	}

	var (
		places  []Place
		problem error
	)

	for _, file := range f.All {
		ref, sites, err := parse(address, file.Sites())

		switch {
		case err == nil:
			places = append(places, Place{File: file, Ref: ref, Sites: onlyCovering(sites, ref.Repo)})
		// The error of a profile that has the server says more.
		case problem == nil, errors.As(problem, new(*forge.UnknownServerError)):
			problem = err
		}
	}

	if len(places) == 0 {
		return nil, problem
	}

	return places, nil
}

// Overlaps says how the forge, which is for a new profile at the path, and those of the profiles get no repository in
// common, so that lgta can tell which profile to use. This tries only examples of what "repositories" allows, so it can
// miss an overlap of patterns such as "a*/app" and "*b/app". A review in such a repository stops.
func (f Files) Overlaps(path string, added *Forge) []string {
	var (
		advice []string
		// left is what remains for the new profile without the repositories of the profiles in narrowing.
		left      = added.Repositories
		narrowing []*Config
	)

	separate := func(files []*Config, how string) {
		advice = append(advice, fmt.Sprintf(
			"Profile %q has repositories on %s in common with %s. To separate them, %s.",
			Name(path),
			added.URL,
			joinNames(files),
			how,
		))
	}

	for _, place := range f.overlapping(added) {
		files, other := []*Config{place.File}, place.File.Forges[place.Sites[0].Name]

		// With several forges on the server, a change of one is not enough.
		_, sites, _ := parseRepo(added.Site().Address(place.Ref.Repo), place.File.Sites())
		isOnly := len(sites) == 1

		if patterns := without(other.Repositories, added.Repositories); isOnly && patterns != nil {
			separate(files, setRepositories(patterns, other, place.File.Path))
		} else if patterns := without(left, other.Repositories); isOnly && patterns != nil {
			left, narrowing = patterns, append(narrowing, place.File)
		} else {
			separate(
				files,
				`set different "repositories" in each, or exclude some, such as "!owner/*"`,
			)
		}
	}

	// One line for all: each would replace the one before.
	if len(narrowing) > 0 {
		separate(narrowing, setRepositories(left, added, path))
	}

	return advice
}

// overlapping returns a repository that the forge covers too for each profile that has one.
func (f Files) overlapping(added *Forge) []Place {
	repos := examples(added.Repositories)

	for _, file := range f.All {
		for _, other := range file.Sites() {
			repos = append(repos, examples(other.Repositories)...)
		}
	}

	var (
		found []Place
		site  = added.Site()
	)

	for _, repo := range repos {
		if !site.Covers(repo) {
			continue
		}

		// An error says that no profile has the server, or that the repository cannot be there.
		places, _ := f.Places(site.Address(repo))
		for _, place := range onlyCovered(places) {
			if !slices.ContainsFunc(found, func(known Place) bool { return known.File == place.File }) {
				found = append(found, place)
			}
		}
	}

	return found
}

func setRepositories(patterns []string, f *Forge, path string) string {
	return fmt.Sprintf("set repositories = %s under [forges.%s] in %s", quoteList(patterns), f.Name, path)
}

// without returns patterns of repositories that leave out those that the others name, or nil if that leaves nothing, or if
// the others name none.
func without(patterns, others []string) []string {
	left, namesAny := slices.Clone(patterns), false

	for _, other := range others {
		if strings.HasPrefix(other, "!") {
			continue
		}

		namesAny = true

		if exclusion := "!" + other; !slices.Contains(left, exclusion) {
			left = append(left, exclusion)
		}
	}

	covers := forge.Site{Repositories: left}.Covers
	if !namesAny || !slices.ContainsFunc(examples(patterns), covers) {
		return nil
	}

	return left
}

// examples returns a repository for each of the patterns, and one that probably none of them names.
func examples(patterns []string) []string {
	const word = "example"

	repos := []string{word + "/" + word}
	for _, pattern := range patterns {
		repos = append(repos, strings.NewReplacer("*", word, "!", "").Replace(pattern))
	}

	return repos
}

// hasSecretIn reports whether a forge or a reviewer of one of the profiles has its secret in the file.
func (f Files) hasSecretIn(name string) bool {
	for _, file := range f.All {
		for _, forge := range file.Forges {
			if forge.TokenFile == name {
				return true
			}
		}

		for _, reviewer := range file.Reviewers {
			if reviewer.TokenFile == name || reviewer.KeyFile == name {
				return true
			}
		}
	}

	return false
}

// onlyCovering returns the sites with which lgta may review the repository, or all if there are none.
func onlyCovering(sites []forge.Site, repo string) []forge.Site {
	covering := slices.DeleteFunc(slices.Clone(sites), func(site forge.Site) bool { return !site.Covers(repo) })
	if len(covering) == 0 {
		return sites
	}

	return covering
}

func onlyCovered(places []Place) []Place {
	return slices.DeleteFunc(slices.Clone(places), func(place Place) bool { return !place.IsCovered() })
}

// NoForgeError says that no profile has a forge.
type NoForgeError struct{}

func (*NoForgeError) Error() string {
	return "no profile has a forge; add one, or review a branch with \"lgta review --base\" and --profile. " + Example()
}

// leftOutError says how to allow a repository that no profile covers. An entry with a "!" wins over every other, so one
// that names the repository does not help where one leaves it out.
func leftOutError(places []Place) error {
	extensible := slices.DeleteFunc(slices.Clone(places), func(place Place) bool {
		return !slices.ContainsFunc(place.Sites, func(site forge.Site) bool { return !site.Excludes(place.Ref.Repo) })
	})

	advice := `add it to "repositories" there`

	switch len(extensible) {
	case 0:
		advice = `remove or narrow the "!" entry that matches it`
	case len(places):
	default:
		advice = `add it to "repositories" in ` + joinNames(filesOf(extensible))
	}

	noun, verb := "profile", "does"
	if len(places) > 1 {
		noun, verb = "profiles", "do"
	}

	return fmt.Errorf(
		`lgta may not review %s, because %s %s %s not allow it; %s`,
		places[0].Ref.Repo,
		noun,
		joinNames(filesOf(places)),
		verb,
		advice,
	)
}

func severalError(places []Place) error {
	return fmt.Errorf(
		`several profiles cover %s: %s; limit "repositories" in them, or choose one with --profile`,
		places[0].Ref.Repo,
		joinNames(filesOf(places)),
	)
}

func filesOf(places []Place) []*Config {
	files := make([]*Config, len(places))
	for i, place := range places {
		files[i] = place.File
	}

	return files
}

func joinNames(files []*Config) string {
	names := make([]string, len(files))
	for i, file := range files {
		names[i] = fmt.Sprintf("%q", file.Name)
	}

	return strings.Join(names, " and ")
}
