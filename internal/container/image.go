package container

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Ch00k/lgta/internal/filelock"
)

const (
	repository = "lgta"
	// labelKey marks everything that lgta creates in Docker.
	labelKey   = "lgta"
	imageLabel = labelKey + "=image"
	taskLabel  = labelKey + "=task"
	markKey    = labelKey + ".mark"

	// staleAfter is the age at which a container that was never started is left over. Normally it starts at once.
	staleAfter = 10 * time.Minute
)

//go:embed Dockerfile
var dockerfile []byte

// imageTag names the image after its content.
func imageTag() string {
	sum := sha256.Sum256(dockerfile)
	return repository + ":" + hex.EncodeToString(sum[:])[:16]
}

// Prepare checks that Docker works, builds the image if it is missing, which takes minutes, and removes containers that
// a crash left behind. Run also builds a missing image, but within the time limit of its task.
func (r *Runner) Prepare(ctx context.Context) error {
	if _, err := r.prepare(ctx); err != nil {
		return err
	}

	r.removeStale(ctx)

	return nil
}

// removeStale removes containers that were created and never started, because lgta was killed in between. They hold
// a credential, and unlike a started one they do not end by themselves.
func (r *Runner) removeStale(ctx context.Context) {
	output, err := docker(ctx, nil, "ps", "--all", "--no-trunc", "--filter", "label="+taskLabel,
		"--filter", "status=created", "--format", "{{.Names}} {{.CreatedAt}}")
	if err != nil {
		r.Report("Could not look for containers that were left behind: %v", err)
		return
	}

	for line := range strings.Lines(output) {
		name, createdAt, _ := strings.Cut(strings.TrimSpace(line), " ")

		// The time ends in the zone's name, which repeats the offset and cannot always be parsed.
		withoutZone := createdAt[:max(strings.LastIndex(createdAt, " "), 0)]

		created, err := time.Parse("2006-01-02 15:04:05 -0700", withoutZone)
		if err != nil {
			r.Report("Could not tell how old the container %s is: %v", name, err)
			continue
		}

		if time.Since(created) > staleAfter {
			r.remove(ctx, name)
		}
	}
}

func (r *Runner) prepare(ctx context.Context) (userMode, error) {
	mode, err := checkDocker(ctx)
	if err != nil {
		return 0, err
	}

	return mode, r.ensureImage(ctx)
}

// Check finds out whether tasks can run in Docker, and whether the image for them is already built.
func Check(ctx context.Context) (hasImageBuilt bool, err error) {
	mode, err := checkDocker(ctx)
	if err != nil {
		return false, err
	}

	// The directories of a review are private, so the container has to have the same user.
	if problem := otherUser(mode, containerUser(mode, os.Getuid(), os.Getgid())); problem != "" {
		return false, errors.New("the containers cannot read the files of a review, because " + problem)
	}

	return hasImage(ctx)
}

func (r *Runner) ensureImage(ctx context.Context) error {
	if found, err := hasImage(ctx); found || err != nil {
		return err
	}

	unlock, err := r.lock(ctx)
	if err != nil {
		return err
	}
	defer unlock()

	// Another process may have built it in the meantime.
	if found, err := hasImage(ctx); found || err != nil {
		return err
	}

	if err := r.build(ctx); err != nil {
		return err
	}

	r.removeOldImages(ctx)

	return nil
}

func hasImage(ctx context.Context) (bool, error) {
	_, err := docker(ctx, nil, "image", "inspect", "--format", "{{.Id}}", imageTag())
	if errors.As(err, new(*commandError)) {
		return false, nil
	}

	return err == nil, err
}

func (r *Runner) build(ctx context.Context) error {
	r.Report("Building the image for the agents, which takes a few minutes.")

	// It has hundreds of lines, which matter only when the build fails.
	var output tailWriter

	cmd := exec.CommandContext(ctx, "docker", "build", "--tag", imageTag(), "--label", imageLabel, "-")
	cmd.Stdin = bytes.NewReader(dockerfile)
	cmd.Stdout = &output
	cmd.Stderr = &output
	cmd.WaitDelay = closeDelay

	err := cmd.Run()

	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case err != nil:
		r.Report("%s", strings.TrimSpace(output.String()))

		return fmt.Errorf("building the container image failed (%w); the output above says why. "+
			"It needs access to Docker Hub, deb.debian.org, downloads.claude.ai and registry.npmjs.org, and about 2 GB of disk space", err)
	}

	return nil
}

// removeOldImages removes the images of other versions of lgta. One that a container still uses stays until the
// next build.
func (r *Runner) removeOldImages(ctx context.Context) {
	output, err := docker(ctx, nil, "image", "ls",
		"--filter", "label="+imageLabel, "--format", "{{.Repository}}:{{.Tag}}")
	if err != nil {
		r.Report("Could not look for old images: %v", err)
		return
	}

	for _, tag := range strings.Fields(output) {
		if !strings.HasPrefix(tag, repository+":") || tag == imageTag() {
			continue
		}

		if _, err := docker(ctx, nil, "image", "rm", tag); err != nil {
			r.Report("Could not remove the old image %s: %v", tag, err)
		}
	}
}

// lock waits until no other process builds the image.
func (r *Runner) lock(ctx context.Context) (unlock func(), err error) {
	if err := os.MkdirAll(r.cacheDir, 0o700); err != nil {
		return nil, fmt.Errorf("creating the cache directory: %w", err)
	}

	return filelock.Lock(ctx, filepath.Join(r.cacheDir, "image.lock"), func() {
		r.Report("Waiting for another review to finish building the container image.")
	})
}
