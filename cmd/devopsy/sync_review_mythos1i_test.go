package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// BUG (review mythos1i, round 1): a key the child's release takes and the parent's release
// does not pass on is named (sayTaken, docs/syncs.md's Inherited variables) only when the
// parent passes on at least one other key. A parent whose release passes on nothing makes
// inheritVars return before it learns what the child takes, so the child's inherit.env is
// emptied and no line names the keys its release takes: the one case where every key it
// takes is dropped is the one case nothing is said about them.
func TestSyncNamesWhatTheChildTakesFromAParentPassingNothing(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	config := filepath.Join(s.dot, "config.yaml")
	named := "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [KEY]}\n  dev: {parent: prod}\n"
	// prod is released passing nothing on; dev's release then takes KEY from it.
	write(t, config, strings.Replace(named, "{inherit: [KEY]}", "{}", 1), 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "KEY=k\n", 0o600)
	write(t, config, named, 0o644)
	for _, args := range [][]string{{"--release"}, {"--sync", "--yes"}, {"--inherit"}} {
		out, code := s.run(nil, append([]string{"@dev"}, args...)...)
		if code != 0 {
			t.Fatalf("%s (%d):\n%s", strings.Join(args, " "), code, out)
		}
		if !strings.Contains(out, "does not pass them on: KEY") {
			t.Errorf("%s names no key dev's release takes and prod's does not pass on:\n%s", strings.Join(args, " "), out)
		}
	}
}
