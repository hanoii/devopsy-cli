package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review of fix/ux, round 1 (mythos1x). Each test below fails on the branch as reviewed and
// names the bug it proves; the builder moves them into the files of what they cover.

// BUG: the refusal of a --from that drops what the child inherits (keptInherited) is in a
// --sync's holder only: --release-sync --from the same sibling goes through and empties the
// child's shared/inherit.env, the loss the --sync refuses.
func TestReviewReleaseSyncFromASiblingKeepsWhatTheChildInherits(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [SHARED_KEY]}\n  dev: {parent: prod}\n  qa: {parent: prod}\n", 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "SHARED_KEY=from-prod\n", 0o644)
	for _, env := range []string{"@dev", "@qa"} {
		if out, code := s.run(nil, env, "--release"); code != 0 {
			t.Fatalf("%s (%d):\n%s", env, code, out)
		}
	}
	inherited := filepath.Join(s.root, "shop", "qa", "shared", remote.InheritFile)
	if !strings.Contains(readString(inherited), "SHARED_KEY='from-prod'") {
		t.Fatalf("qa inherited nothing: %q", readString(inherited))
	}
	out, code := s.run(nil, "@qa", "--release-sync", "--from", "@dev", "--yes")
	if !strings.Contains(readString(inherited), "SHARED_KEY='from-prod'") {
		t.Errorf("a release that syncs from a sibling passing on nothing (%d) dropped what qa inherits, inherit.env %q:\n%s", code, readString(inherited), out)
	}
}
