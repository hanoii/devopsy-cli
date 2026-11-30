package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 2 (mythos2x): a sync from a sibling still drops what the child inherits when
// the sibling's inherit: names the key and the sibling sets no value for it (a sibling
// released with --release-no-sync, or inherit: under defaults:, which every environment
// then names). The check compares names alone, so the sync goes on, the child's inherit.env
// is replaced without the key, and the loss is an info line after the fact: what the refusal
// is for (a value only the parent's sync brings back) happens all the same.
func TestReviewSyncFromASiblingNamingAnUnsetKeyKeepsIt(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\n  inherit: [SHARED_KEY]\nenvironments:\n  prod: {}\n  dev: {parent: prod}\n  qa: {parent: prod}\n", 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "SHARED_KEY=from-prod\n", 0o644)
	// dev never synced: it names the key (defaults:) and has no value to pass on.
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("dev (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@qa", "--release"); code != 0 {
		t.Fatalf("qa (%d):\n%s", code, out)
	}
	inherited := filepath.Join(s.root, "shop", "qa", "shared", remote.InheritFile)
	if !strings.Contains(readString(inherited), "SHARED_KEY='from-prod'") {
		t.Fatalf("qa did not inherit as set up: %q", readString(inherited))
	}
	out, code := s.run(nil, "@qa", "--sync", "--from", "@dev", "--yes")
	if !strings.Contains(readString(inherited), "SHARED_KEY='from-prod'") {
		t.Errorf("a sync from a sibling that names the key and sets none dropped what qa inherits (%d), inherit.env %q:\n%s", code, readString(inherited), out)
	}
}
