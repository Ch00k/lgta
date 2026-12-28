// Package update replaces the file of the running lgta with the newest release.
//
// Whoever controls the download server can hold a release back, but cannot offer another program or an older release:
// a list of the files with their checksums is signed, and the names in it carry the version.
package update

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"
	"syscall"
	"time"

	"golang.org/x/mod/semver"

	"github.com/Ch00k/lgta/internal/filelock"
)

// Only the linker can set these two. Neither the environment nor the configuration can, because they decide whose
// programs get installed.
var (
	// releasesURL is where the releases are.
	releasesURL = "https://github.com/Ch00k/lgta/releases"

	// publicKey checks the signature of a release: the 32 bytes of an Ed25519 key in base64.
	publicKey = "g6mZ08jNpbviNyra2VpP5r9U+3omA0HfVypXDmyEjAw="
)

// The limits for what the server sends.
const (
	maxSumsBytes    = 64 << 10
	maxProgramBytes = 256 << 20

	sumsTime    = 30 * time.Second
	programTime = 10 * time.Minute

	maxRedirects = 5
)

const (
	// startTime limits how long an lgta may take to print its version or update the skill. macOS checks a program when
	// it first starts.
	startTime = 30 * time.Second
)

// Updater installs releases in place of the running lgta.
type Updater struct {
	version string // of the running lgta
	path    string // of its file, without symbolic links
	system  string // as in the names of the files of a release, such as linux_amd64

	address string
	key     ed25519.PublicKey
	client  *http.Client
}

// New finds out whether this lgta can update itself. If not, the error says what to do instead. The version is the
// one from the linker.
func New(version string) (*Updater, error) {
	info, ok := debug.ReadBuildInfo()

	// Go knows a checksum of the main module only when it has downloaded it.
	if version == "" && ok && info.Main.Sum != "" {
		return nil, errors.New("this lgta was installed with go install; to update it, run: " +
			"go install github.com/Ch00k/lgta@latest")
	}

	path, err := os.Executable()
	if err == nil {
		path, err = filepath.EvalSymlinks(path)
	}

	if err != nil {
		return nil, fmt.Errorf("finding the file of the running lgta: %w", err)
	}

	return newUpdater(version, path)
}

func newUpdater(version, path string) (*Updater, error) {
	if command := packageManager(path); command != "" {
		return nil, fmt.Errorf("%s belongs to a package manager; to update it, %s", path, command)
	}

	if !isRelease(version) {
		return nil, developmentBuildError(path, version)
	}

	key, err := base64.StdEncoding.DecodeString(publicKey)
	if err != nil || len(key) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("this lgta was built with a broken key, so it cannot check a download; get the "+
			"newest release from %s", releasesURL)
	}

	return &Updater{
		version: version,
		path:    path,
		system:  runtime.GOOS + "_" + runtime.GOARCH,
		address: releasesURL,
		key:     key,
		client:  newClient(),
	}, nil
}

func developmentBuildError(path, version string) error {
	if version == "" {
		version = "without a version"
	}

	return fmt.Errorf(
		"%s is a development build (%s) and no release; build it again from its repository, or replace it "+
			"with a release from %s",
		path,
		version,
		releasesURL,
	)
}

// packageManager returns how to update a file that belongs to a package manager, and nothing for any other.
func packageManager(path string) string {
	for _, manager := range []struct{ dir, command string }{
		{"/Cellar/", "run: brew upgrade lgta"},
		{"/Caskroom/", "run: brew upgrade lgta"},
		{"/node_modules/", "run: npm install -g lgta@latest"},
	} {
		if strings.Contains(path, manager.dir) {
			return manager.command
		}
	}

	for _, dir := range []string{"/usr/bin/", "/usr/sbin/", "/bin/", "/sbin/", "/opt/local/", "/nix/store/"} {
		if strings.HasPrefix(path, dir) {
			return "use the package manager that installed it, such as apt, dnf or nix"
		}
	}

	return ""
}

// Path returns the file that Install replaces.
func (u *Updater) Path() string { return u.path }

// Newer returns the newest release if it is newer than the running lgta, and otherwise nil.
func (u *Updater) Newer(ctx context.Context) (*Release, error) {
	// GitHub leads this address to the newest release that is neither a draft nor a prerelease.
	latest := u.address + "/latest/download/"

	var sums, signature bytes.Buffer
	if err := u.fetch(ctx, latest+sumsFile, &sums, maxSumsBytes, sumsTime); err != nil {
		return nil, err
	}

	if err := u.fetch(ctx, latest+signatureFile, &signature, ed25519.SignatureSize, sumsTime); err != nil {
		return nil, err
	}

	release, err := openRelease(sums.Bytes(), signature.Bytes(), u.key, u.system)
	if err != nil {
		return nil, err
	}

	if semver.Compare(release.Version, u.version) <= 0 {
		return nil, nil
	}

	if release.sum == "" {
		return nil, fmt.Errorf("lgta %s is out, but not for this system (%s); nothing was changed; %s lists what "+
			"there is", release.Version, u.system, u.address)
	}

	return release, nil
}

// Install puts the release in place of the running lgta's file, unless that one has been replaced since by a release
// that is not older. It returns the version that is there afterwards. The running lgta goes on as it is. Install
// calls progress with a line for the user before each step that takes time.
func (u *Updater) Install(ctx context.Context, release *Release, progress func(string)) (string, error) {
	dir := filepath.Dir(u.path)

	unlock, err := filelock.Lock(ctx, dir, func() { progress("Waiting for another update to finish.") })
	if err != nil {
		return "", err
	}
	defer unlock()

	installed, err := versionOf(ctx, u.path)
	if err != nil {
		return "", fmt.Errorf("%w; nothing was changed; get the newest release from %s", err, u.address)
	}

	if !isRelease(installed) {
		return "", developmentBuildError(u.path, installed)
	}

	if semver.Compare(installed, release.Version) >= 0 {
		return installed, nil
	}

	// Only one update at a time runs here, so the name can stay the same. Then what an update that was killed has left
	// behind goes away.
	path := filepath.Join(dir, ".lgta-update")
	_ = os.Remove(path) // if that fails, so does the next step

	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600) //nolint:gosec // next to lgta
	if errors.Is(err, fs.ErrPermission) {
		return "", fmt.Errorf("you may not write to %s; to update lgta, run: sudo %s update", dir, u.path)
	}

	if err != nil {
		return "", fmt.Errorf("creating a file next to lgta: %w", err)
	}

	defer func() { _ = os.Remove(file.Name()) }() // after the renaming there is nothing to remove

	if err := u.copyAccess(file); err != nil {
		return "", errors.Join(err, file.Close())
	}

	progress("Downloading lgta " + release.Version + ".")

	if err := errors.Join(u.download(ctx, release, file), file.Close()); err != nil {
		return "", err
	}

	if err := u.replace(ctx, file.Name(), release); err != nil {
		return "", err
	}

	return release.Version, nil
}

// copyAccess gives the file the owner, the group and the permissions of the installed program, so that whoever may run
// that one can run the new one too.
func (u *Updater) copyAccess(file *os.File) error {
	info, err := os.Stat(u.path)
	if err != nil {
		return fmt.Errorf("reading the permissions of lgta: %w", err)
	}

	if owner, ok := info.Sys().(*syscall.Stat_t); ok {
		err = file.Chown(int(owner.Uid), int(owner.Gid))
	}

	if errors.Is(err, fs.ErrPermission) {
		return fmt.Errorf(
			"%s belongs to another user or group; to update lgta, run: sudo %s update",
			u.path,
			u.path,
		)
	}

	// After the owner, because changing that can take permissions away.
	if err == nil {
		err = file.Chmod(info.Mode().Perm())
	}

	if err != nil {
		return fmt.Errorf("copying the permissions of lgta: %w", err)
	}

	return nil
}

// download writes the program of the release to the file and checks that it is the right one.
func (u *Updater) download(ctx context.Context, release *Release, file *os.File) error {
	address := u.address + "/download/" + release.Version + "/" + release.program
	hash := sha256.New()

	if err := u.fetch(ctx, address, io.MultiWriter(file, hash), maxProgramBytes, programTime); err != nil {
		return err
	}

	if hex.EncodeToString(hash.Sum(nil)) != release.sum {
		return fmt.Errorf(
			"the download from %s is not the file that belongs to lgta %s; nothing was changed; try "+
				"again later, and report it if it happens again",
			address,
			release.Version,
		)
	}

	if err := file.Sync(); err != nil {
		return fmt.Errorf("saving the download: %w", err)
	}

	return nil
}

// replace tries the downloaded program and renames it to the installed one.
func (u *Updater) replace(ctx context.Context, downloaded string, release *Release) error {
	version, err := versionOf(ctx, downloaded)
	if err != nil {
		return fmt.Errorf("lgta %s was not installed, because trying it failed: %w", release.Version, err)
	}

	if version != release.Version {
		return fmt.Errorf("the program in the release %s says that it is %q; nothing was changed; report this",
			release.Version, version)
	}

	if err := os.Rename(downloaded, u.path); err != nil {
		return fmt.Errorf("replacing lgta: %w", err)
	}

	return nil
}

// RefreshSkill has the installed lgta update its skill for coding agents where it is installed. It returns what that
// prints.
func (u *Updater) RefreshSkill(ctx context.Context) (string, error) {
	out, err := output(ctx, startTime, u.path, "skill", "install", "--only-update")
	if err != nil {
		return out, fmt.Errorf(`the skill for coding agents was not updated: %w; run "lgta skill install"`, err)
	}

	return out, nil
}

// versionOf asks an lgta for its version.
func versionOf(ctx context.Context, path string) (string, error) {
	out, err := output(ctx, startTime, path, "version")
	if err != nil {
		return "", err
	}

	version, isLGTA := strings.CutPrefix(strings.TrimSpace(out), "lgta ")
	if !isLGTA {
		return "", fmt.Errorf("%s does not say which lgta it is", path)
	}

	return version, nil
}

// output runs an lgta, for at most the limit, and returns what it prints.
func output(ctx context.Context, limit time.Duration, path string, args ...string) (string, error) {
	ctx, cancel := withLimit(ctx, limit)
	defer cancel()

	var stdout, stderr bytes.Buffer

	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Stdout, cmd.Stderr = &stdout, &stderr

	err := cmd.Run()
	if message := strings.TrimSpace(stderr.String()); err != nil && message != "" {
		err = errors.New(strings.TrimPrefix(message, "Error: "))
	}

	if err := reason(ctx, err); err != nil {
		return stdout.String(), fmt.Errorf("running %s %s: %w", path, strings.Join(args, " "), err)
	}

	return stdout.String(), nil
}
