package update

import (
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"

	"golang.org/x/mod/semver"
)

// The files in a release, besides the programs: the SHA-256 of each file, as sha256sum writes it, and the Ed25519
// signature of that list, 64 bytes that are not encoded.
const (
	sumsFile      = "checksums.txt"
	signatureFile = "checksums.txt.sig"
)

// Release is a release of lgta whose signature is right.
type Release struct {
	Version string // its tag, such as v0.2.0
	program string // the name of the file for this system
	sum     string // of that file, or empty if the release has none
}

// openRelease checks the signature of a release's list of files, and only then reads it.
func openRelease(sums, signature []byte, key ed25519.PublicKey, system string) (*Release, error) {
	if !ed25519.Verify(key, sums, signature) {
		return nil, errors.New("the signature of the newest release is wrong, so it may not come from lgta's " +
			"author; nothing was changed; try again later, and report it if it happens again")
	}

	files := map[string]string{}
	version := ""

	for line := range strings.Lines(string(sums)) {
		sum, name, _ := strings.Cut(strings.TrimSuffix(line, "\n"), "  ")

		// The names of packages differ, and update does not need them.
		tag, isProgram := strings.CutPrefix(name, "lgta_")
		tag, _, _ = strings.Cut(tag, "_")

		if !isProgram || !isRelease(tag) {
			continue
		}

		if version != "" && tag != version {
			return nil, fmt.Errorf(
				"the newest release names two versions, %s and %s; nothing was changed",
				version,
				tag,
			)
		}

		if digest, err := hex.DecodeString(sum); err != nil || len(digest) != sha256.Size {
			return nil, fmt.Errorf("the newest release has no usable checksum for %s; nothing was changed", name)
		}

		version = tag
		files[name] = strings.ToLower(sum)
	}

	if version == "" {
		return nil, errors.New("the newest release names no version; nothing was changed")
	}

	program := "lgta_" + version + "_" + system

	return &Release{Version: version, program: program, sum: files[program]}, nil
}

// isRelease reports whether a version is that of a release, in full. "git describe" gives other builds something that
// counts as a prerelease, such as v0.2.0-3-g1234567, or no version at all.
func isRelease(version string) bool {
	return semver.IsValid(version) && semver.Canonical(version) == version && semver.Prerelease(version) == ""
}
