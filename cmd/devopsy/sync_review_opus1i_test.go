package main

import (
	"path/filepath"
	"testing"
)

// Review opus1i, round 1 of fix/inherit-names: a release's takes come from the checkout's
// config.yaml and its config.local.yaml (remote.Inherits loads both), but the release carries
// config.yaml alone (excluded), and its loader decides by that: a config.local.yaml naming
// fewer keys in the parent's inherit: leaves a key the release takes out of its first
// inherit.env, said as one the release does not take.
func TestReviewOpus1iReleaseTakesWhatItCarries(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [KEY, EXTRA]}\n  dev: {parent: prod}\n", 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "KEY=k\nEXTRA=x\n", 0o600)
	write(t, filepath.Join(s.dot, "config.local.yaml"), "environments:\n  prod: {inherit: [KEY]}\n", 0o644)
	out, code := s.run(nil, "@dev", "--release")
	if code != 0 {
		t.Fatalf("dev's first release (%d):\n%s", code, out)
	}
	if got := readString(filepath.Join(s.root, "shop", "dev", "shared", "inherit.env")); got != "KEY='k'\nEXTRA='x'\n" {
		t.Errorf("dev's first release, whose config.yaml takes KEY and EXTRA: %q\n%s", got, out)
	}
}
