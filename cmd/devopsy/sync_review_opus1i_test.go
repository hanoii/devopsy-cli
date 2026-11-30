package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// Review opus1i, round 1 of fix/inherit-names: when the child's server cannot say what its
// current release takes (its devopsy --release-inherit takes fails), InheritWriteScript goes
// on with no keys, since the pipe into tr hides the failure from set -e: the child's
// inherit.env is emptied (a sync's pending file moves over it on go), the command exits 0, and
// it says the release does not take what it does. ParentCheckScript's read of the parent's
// keys (inheritKeys) runs the same call unpiped and stops.
func TestReviewOpus1iInheritTakesFailureKeepsInheritEnv(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {inherit: [KEY]}\n  dev: {parent: prod}\n", 0o644)
	s.releaseProd(nil)
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "KEY=k\n", 0o600)
	inherited := filepath.Join(s.root, "shop", "dev", "shared", "inherit.env")
	if out, code := s.run(nil, "@dev", "--release"); code != 0 || readString(inherited) != "KEY='k'\n" {
		t.Fatalf("dev's first release (%d): %q\n%s", code, readString(inherited), out)
	}
	// The server's devopsy fails that one call (cut off, out of memory, a config it refuses).
	replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "devopsy"), "#!/bin/sh\nif [ \"${1:-}\" = --release-inherit ] && [ \"${2:-}\" = takes ]; then echo 'devopsy: error: cut off' >&2; exit 1; fi\nexec '"+binary+"' \"$@\"\n")
	for _, args := range [][]string{{"--inherit"}, {"--sync", "--yes"}} {
		write(t, inherited, "KEY='k'\n", 0o600)
		out, code := s.run(nil, append([]string{"@dev"}, args...)...)
		if code == 0 || readString(inherited) != "KEY='k'\n" {
			t.Errorf("%s when the child's server cannot read what its release takes (%d): inherit.env %q\n%s", strings.Join(args, " "), code, readString(inherited), out)
		}
	}
}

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
