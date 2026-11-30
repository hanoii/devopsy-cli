package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review round 3 (mythos3x), a bug: a child whose parent has no server in the project's
// variables syncs by the parent's address, the way its own refusal offers ("sync from an
// address instead: --sync --from @<server>:prod"). fromOther takes every --from for another
// environment once the parent does not resolve, so that sync, the parent's own, is refused
// when the parent's inherit: dropped a key the child inherits, with one fix, to name the key
// in the parent's inherit: again: a key dropped from inherit: stays inherited for good there,
// where a parent that resolves drops it in its next sync.
func TestSyncFromTheParentByAddressDropsAKey(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	// No server in the project's variables: every environment is named by its address.
	write(t, filepath.Join(s.dot, ".env"), "", 0o644)
	config := "project: shop\ndefaults:\n  mode: image\n  release: deploy\nenvironments:\n  prod: {%s}\n  qa: {parent: prod}\n"
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(config, "%s", "inherit: [SHARED_KEY]", 1), 0o644)
	if out, code := s.run(nil, "@devopsy@one:prod", "--release"); code != 0 {
		t.Fatalf("prod (%d):\n%s", code, out)
	}
	write(t, filepath.Join(s.root, "shop", "prod", "shared", ".env"), "SHARED_KEY=from-prod\n", 0o644)
	// The first release, as its refusal without --from offers it.
	out, code := s.run(nil, "@devopsy@one:qa", "--release")
	if code == 0 || !strings.Contains(out, "$ devopsy @devopsy@one:qa --release --from @devopsy@one:prod\n") {
		t.Fatalf("a first release with no parent's server does not offer the parent's address (%d):\n%s", code, out)
	}
	if out, code := s.run(nil, "@devopsy@one:qa", "--release", "--from", "@devopsy@one:prod"); code != 0 {
		t.Fatalf("qa's first release from its parent's address (%d):\n%s", code, out)
	}
	inherited := filepath.Join(s.root, "shop", "qa", "shared", remote.InheritFile)
	if got := readString(inherited); !strings.Contains(got, "SHARED_KEY='from-prod'") {
		t.Fatalf("qa's inherit.env after its first release: %q", got)
	}
	// The parent stops passing the key on, and is released.
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(config, "%s", "", 1), 0o644)
	if out, code := s.run(nil, "@devopsy@one:prod", "--release"); code != 0 {
		t.Fatalf("prod without its inherit: (%d):\n%s", code, out)
	}
	// The parent's sync, by its address: the key goes, as with a parent that resolves.
	out, code = s.run(nil, "@devopsy@one:qa", "--sync", "--from", "@devopsy@one:prod", "--yes")
	if _, err := os.Stat(inherited); code != 0 || strings.Contains(readString(inherited), "SHARED_KEY") {
		t.Errorf("the parent's sync by its address (%d), inherit.env %q (%v):\n%s", code, readString(inherited), err, out)
	}
}

// Review round 3 (mythos3x), the same pattern fixed in one place only: before a release's
// switch, a check that said its own error is followed by the outcome as info (not_live's
// "said"), never a second error. The three scripts that run the same checks before they stop
// anything (startChecks: a sync's holder, a reload, a --no-code restore) still say theirs as
// an error after the check's own: one refusal, two errors, the last one saying no cause.
func TestStartCheckRefusalsSayOneError(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	write(t, filepath.Join(s.dot, "config.yaml"), strings.Replace(readString(filepath.Join(s.dot, "config.yaml")), "  prod: {}\n", "  prod: {inherit: [FAKE_DB_IMAGE]}\n", 1), 0o644)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release"); code != 0 {
		t.Fatalf("dev's release (%d):\n%s", code, out)
	}
	shared := filepath.Join(s.root, "shop", "prod", "shared", ".env")
	write(t, shared, "FAKE_DB_IMAGE=mariadb:12\n", 0o600)
	one := func(what, outcome string, args ...string) {
		t.Helper()
		out, code := s.run(nil, args...)
		if code == 0 || !strings.Contains(out, "db's image is mariadb:12 now") || !strings.Contains(out, outcome) {
			t.Fatalf("%s was not refused by its images' check (%d):\n%s", what, code, out)
		}
		if n := strings.Count(out, "devopsy: error: "); n != 1 {
			t.Errorf("%s refused by a check that said its own error ends on %d errors:\n%s", what, n, out)
		}
	}
	one("a sync", "nothing changed", "@dev", "--sync", "--yes")
	one("a reload", "nothing reloaded", "@prod", "--reload")
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	write(t, shared, "", 0o600)
	one("a --no-code restore", "nothing restored", "@prod", "--snapshots", "restore", m[1], "--no-code", "--with-env", "--yes")
}
