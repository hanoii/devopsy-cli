package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
)

// The util image devopsy's own containers run (remote.UtilImage): checked, built, run.

// ensureUtilImage gets devopsy's util image ready on this host: built
// when missing, which fails what needs it when the build does; rebuilt,
// its base pulled and nothing cached, once older than
// remote.UtilImageMaxAge, so what runs as root on the data gets alpine's
// fixes. A rebuild that fails only warns: the image there still works,
// and a registry out of reach must not stop a sync, an import or
// --destroy; the next use tries again. Two at once on a host are
// harmless: a build tags the image only once complete, and the image a
// rebuild replaced is removed without -f, so one a container still runs
// stays.
func ensureUtilImage(ctx context.Context) error {
	return ensureUtilImageWith(ctx, "docker", os.Environ())
}

// ensureUtilImageWith is ensureUtilImage through the docker given, a build of it under env: the
// door's own, for its grants, which has the server's proxy to give it (networkEnv).
func ensureUtilImageWith(ctx context.Context, docker string, env []string) error {
	return ensureUtilImageSaying(ctx, "building "+remote.UtilImage, docker, env)
}

// ensureUtilImageSaying is ensureUtilImageWith saying building, before a build, as its caller
// words why it needs the image where nothing else said so (the setup's plan).
func ensureUtilImageSaying(ctx context.Context, building, docker string, env []string) error {
	out, err := exec.CommandContext(ctx, docker, "image", "inspect", "-f", "{{.Id}} {{.Created}}", remote.UtilImage).Output()
	if err != nil {
		report.Info(building)
		if err := buildUtilImage(ctx, false, docker, env); err != nil {
			return fmt.Errorf("building %s: %w", remote.UtilImage, err)
		}
		return nil
	}
	id, created, _ := strings.Cut(strings.TrimSpace(string(out)), " ")
	// A date Docker writes otherwise counts as old: a rebuild too many
	// costs a minute, never a stale image.
	if t, err := time.Parse(time.RFC3339Nano, created); err == nil && time.Since(t) < remote.UtilImageMaxAge {
		return nil
	}
	report.Info("updating " + remote.UtilImage + ", built over a week ago")
	if err := buildUtilImage(ctx, true, docker, env); err != nil {
		if ctx.Err() != nil {
			return interrupted(ctx, err)
		}
		report.Warn("updating "+remote.UtilImage+" failed: going on with the one there", report.Default().Words(err))
		return nil
	}
	now, err := exec.CommandContext(ctx, docker, "image", "inspect", "-f", "{{.Id}}", remote.UtilImage).Output()
	if now := strings.TrimSpace(string(now)); err == nil && id != "" && now != "" && now != id {
		// Untagged now; a container still running it keeps it.
		_ = exec.CommandContext(ctx, docker, "image", "rm", id).Run()
	}
	return nil
}

// buildUtilImage builds remote.UtilImage from its Dockerfile, refresh as
// remote.BuildUtilImageArgs says. The Dockerfile goes in from a file,
// never a pipe: a docker that exits before reading it (its daemon down)
// would raise SIGPIPE, which interruptible takes for the operator's
// interrupt, cancelling the whole command.
func buildUtilImage(ctx context.Context, refresh bool, docker string, env []string) error {
	f, err := os.CreateTemp("", "devopsy-util-*.Dockerfile")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	defer f.Close()
	if _, err := f.WriteString(strings.Join(remote.UtilDockerfile, "\n") + "\n"); err != nil {
		return err
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return err
	}
	cmd := exec.CommandContext(ctx, docker, remote.BuildUtilImageArgs(refresh)...)
	cmd.Stdin = f
	ran := dockerSaying(cmd, docker, env)
	cmd.Stdout = io.Discard // the image's id
	return ran(cmd.Run())
}

// runUtilImage is the hidden remote.UtilImageFlag: ensureUtilImage, for
// a script about to use the image.
func runUtilImage() int {
	if err := ensureUtilImage(context.Background()); err != nil {
		return failErr(err)
	}
	return 0
}
