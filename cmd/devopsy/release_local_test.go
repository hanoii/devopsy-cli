package main

import (
	"path/filepath"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/cli"
)

// --release-steps with a phase it does not know is a usage error (cli.UsageCode) before
// anything is read, as a usage error is wherever it is made: a project with no release around
// it exits 2 all the same.
//
// Bug: runReleaseSteps reads the release's config (remote.ReleaseEnvironment) before it looks
// at the phase, so outside a release, or with a config that does not read, the phase's usage
// error is the config's failure, exit 1.
func TestReleaseStepsUnknownPhaseIsUsageBeforeTheConfig(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	write(t, filepath.Join(dir, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	if out, code := runDevopsy(t, dir, nil, "--release-steps", "rollback", "x"); code != cli.UsageCode {
		t.Errorf("--release-steps rollback x outside a release: exit %d, want %d\n%s", code, cli.UsageCode, out)
	}
}
