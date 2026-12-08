package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Bug (review 1): a destroy that fails before its gate, Docker not answering at its image lock,
// took nothing down and says so ("stays as it was"), but its end is worded as one past its
// gate: "the destroy failed (exit 1): what it took down may be gone, and --destroy again removes
// the rest". destroyWords words every failed end as past the gate, and before the gate act_ph is
// empty, so the end has no step to tell them apart.
func TestReviewDestroyFailedBeforeItsGateChangedNothing(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	// Docker not answering an exclusive image lock's check, everything else as the shared fake.
	s.fake("docker", "#!/bin/sh\n[ \"$*\" != version ] || exit 1\nexec "+remote.Quote(filepath.Join(shared, "docker"))+" \"$@\"\n")
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@prod", "--destroy", "--yes")
	if code == 0 || !fileExists(filepath.Join(s.root, "shop", "prod", "current")) {
		t.Fatalf("a destroy with Docker not answering (%d) went through:\n%s", code, out)
	}
	e := syncEnd(activityLines(t, host)[before:], activity.KindDestroy, "shop/prod")
	if e == nil {
		t.Fatalf("no destroy end:\n%s", out)
	}
	if !strings.Contains(e.Msg, "nothing changed") && !strings.Contains(e.Msg, "before anything changed") {
		t.Errorf("a destroy that changed nothing (its environment whole, %q said) ends %s %q", "stays as it was", e.Result, e.Msg)
	}
}
