package main

import (
	"path/filepath"
	"strings"
	"testing"
)

// Review round 1 (mythos1r), bug: an error is said whole by wrapping the caller's words
// around it with %w (b6d007d: report.Fail(fmt.Errorf("could not read the labels of %s: %w",
// ...)), failErr(fmt.Errorf("%w: nothing imported", err)), about 160 sites), and for an error
// that carries lines devopsy said already (report.Said: a door's refusal, or here the parent's
// own devopsy failing in its release, images' composeFailed) Logger.SayErr passes those lines
// on and returns: the caller's words, which name what failed or what it left ("nothing
// imported", "stay down"), are said no more. Before, err.Error() folded them into one line
// with the lines said. A sync whose parent's labels cannot be read for a reason of devopsy's
// own no longer says so.
func TestReviewMythos1rWrappedSaidKeepsTheCallersWords(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	if out, code := s.run(nil, "@dev", "--release-no-sync"); code != 0 {
		t.Fatalf("release (%d):\n%s", code, out)
	}
	s.logs()
	// The parent's env capability fails: devopsy's own error, in its own lines.
	write(t, filepath.Join(s.root, "shop", "prod", "current", ".devopsy", "capabilities", "env", "compute"), "#!/bin/sh\necho 'no vault' >&2\nexit 1\n", 0o755)
	out, code := s.run(nil, "@dev", "--sync", "--yes")
	if code == 0 || !strings.Contains(out, "no vault") {
		t.Fatalf("the sync was not refused for its parent's capability (%d):\n%s", code, out)
	}
	if !strings.Contains(out, "could not read the labels of") {
		t.Errorf("the refusal says devopsy's lines and no more what failed for them (%d):\n%s", code, out)
	}
}
