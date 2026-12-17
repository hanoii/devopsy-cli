package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Bug (review round 1): releaseCommit takes only a non-empty value in the target's env for a
// pin, so an env setting DEVOPSY_RELEASE_COMMIT empty gives the local steps and the refusal the
// record's commit, and targetEnv writes that commit; but targetEnv then writes every env key,
// the empty one too, after it, so devopsy-target.env sets the variable twice and the server's
// reading (the last line) has no commit: the compose files' fallback, the same every release.
func TestReleaseEmptyCommitInEnvIsNoPin(t *testing.T) {
	t.Parallel()
	s := gitSetup(t, "image", "noop", ":", ", env: {DEVOPSY_RELEASE_COMMIT: ''}")
	if out, code := s.run(nil, "@prod", "--release"); code != 0 {
		t.Fatalf("the release (%d):\n%s", code, out)
	}
	_, rel := s.releaseRecord()
	env := readString(filepath.Join(rel, remote.TargetEnvFile))
	var last string
	for _, l := range strings.Split(env, "\n") {
		if v, ok := strings.CutPrefix(l, remote.TargetCommitLine+"="); ok {
			last = v
		}
	}
	if strings.Trim(last, `'"`) != head(t, s.project) {
		t.Errorf("the server's DEVOPSY_RELEASE_COMMIT is %q, want %s:\n%s", last, head(t, s.project), env)
	}
}
