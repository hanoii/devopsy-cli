package cli

import (
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 1 (Opus), bug: internals/activity.md says the session's op is dropped where
// DEVOPSY_INTERNAL_COMMAND_TARGET is set, so an outer command's id never reaches an inner one.
// SessionFrom drops it only in the devopsy that runs the `## Needs:` command, which opens no
// session and writes no line; Build unsets the command's address for the command but hands it
// DEVOPSY_INTERNAL_OP, _BY and _RUN as they were, so the devopsy the command calls (the inner
// one) reads the outer op back through SessionFrom.
func TestReviewOpusNeedsCommandGetsNoOuterOp(t *testing.T) {
	t.Parallel()
	root := project(t, "shop", map[string]string{
		"compose.yaml":   minimalCompose,
		"commands/push*": "#!/bin/sh\n## Run: local\n## Needs: target\n",
	})
	environ := []string{commandTargetInternal + "=vm1:prod", remote.OpEnv + "=1764597611.3fa2c1", remote.ByEnv + "=ci@runner"}
	plan, err := build(root, []string{"push"}, environ)
	if err != nil {
		t.Fatal(err)
	}
	inner := func(k string) string { v, _ := envValue(t, plan.Env, k); return v }
	if s := remote.SessionFrom(inner); s.Op != "" || s.By != "" {
		t.Errorf("the command's own devopsy reads the outer op %q (by %q)", s.Op, s.By)
	}
}
