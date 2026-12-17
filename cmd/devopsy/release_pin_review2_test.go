package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/testfile"
)

// BUG (review round 2): the warnings that name the release's DEVOPSY_RELEASE_COMMIT shorten
// it with gitrepo.Short, a commit's 10 characters, whatever it is; a pin is any value the env
// sets (a version, an image tag), and cut it names a value the release never gives: here
// "release-20" for "release-2026-12-17". Both the image-mode warning of uncommitted changes and
// the moved commit's detail (movedDetail) do it.
func TestReleaseWarningsNameThePinWhole(t *testing.T) {
	t.Parallel()
	const pin = "release-2026-12-17"
	t.Run("uncommitted changes", func(t *testing.T) {
		t.Parallel()
		s := gitSetup(t, "image", "noop", ":", ", env: {DEVOPSY_RELEASE_COMMIT: "+pin+"}")
		write(t, filepath.Join(s.project, "index.php"), "<?php\n", 0o644)
		out, code := s.run(nil, "@prod", "--release")
		if code != 0 || !strings.Contains(out, "(DEVOPSY_RELEASE_COMMIT="+pin+")\n") {
			t.Errorf("(%d), the pin %s not named whole:\n%s", code, pin, out)
		}
	})
	t.Run("a step that commits", func(t *testing.T) {
		t.Parallel()
		s := gitSetup(t, "image", "bump", "echo bump >>bump.txt && git add -A && git commit -qm bump", ", env: {DEVOPSY_RELEASE_COMMIT: "+pin+"}")
		out, code := s.run(testfile.GitIdentity, "@prod", "--release")
		if code != 0 || !strings.Contains(out, "DEVOPSY_RELEASE_COMMIT="+pin+"\n") {
			t.Errorf("(%d), the pin %s not named whole:\n%s", code, pin, out)
		}
	})
}
