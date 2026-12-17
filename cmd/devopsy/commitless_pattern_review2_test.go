package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/gitrepo"
	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/report"
	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// BUG (review round 2): the refusal of a release reading the commit with none names where to
// set DEVOPSY_RELEASE_COMMIT by the environment's name, "<name>'s env, in <file>". An
// environment that matched a pattern (environments: pr-*, released as @pr-12) has no key of
// its name in that file: the key to edit is the pattern, as written, which every other message
// naming a config key gives (missingSteps, Target.EnvOrigin: cmp.Or(t.Pattern, t.Name)).
func TestCommitlessNamesTheEnvironmentsKeyAsWritten(t *testing.T) {
	t.Parallel()
	project := filepath.Join(t.TempDir(), "app")
	write(t, filepath.Join(project, ".devopsy", "compose.yaml"), "services: {}\n", 0o644)
	target := &remote.Target{Name: "pr-12", Pattern: "pr-*", File: filepath.Join(project, ".devopsy", "config.yaml")}
	fixes := report.Remedies(commitless(target, gitrepo.At(project, testfile.GitEnv(os.Environ()))))
	if len(fixes) == 0 {
		t.Fatal("no fix offered")
	}
	if last := fixes[len(fixes)-1]; !strings.Contains(last.Text, "pr-*") {
		t.Errorf("the fix that sets the commit names no key of %s: %q, want its environments: key, pr-*", target.File, last.Text)
	}
}
