package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review opus1x, bug: a release that syncs from a sibling (--release-sync --from) drops what
// the child inherits from its parent, as --sync --from did before keptInherited: the holder
// refuses it (TestSyncFromASiblingKeepsWhatTheChildInherits), but the activation of a release
// that syncs never runs that check (SyncOptions.FromOther is set by runSync alone), so the
// sibling's inherit: replaces the child's inherit.env. On a real server the release then fails
// on compose's missing DB_PASSWORD with a hint to set a new one, the report's V1 again.
func TestReviewOpus1xReleaseSyncFromASiblingKeepsWhatTheChildInherits(t *testing.T) {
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
	out, code := s.run(nil, "@qa", "--release-sync", "--from", "@dev", "--yes")
	if !strings.Contains(readString(inherited), "SHARED_KEY='from-prod'") {
		t.Errorf("a release that syncs from a sibling passing on nothing dropped what qa inherits (%d), inherit.env %q:\n%s", code, readString(inherited), out)
	}
}
