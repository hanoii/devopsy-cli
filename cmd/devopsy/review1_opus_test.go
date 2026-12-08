package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/cli"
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

// A destroy whose gate's go never comes (its session's input gone once it holds its locks) ends
// cancelled by its own script, nothing changed, its record gone with its directory: the gate's
// own end, which TestActivityOfADestroyCancelledAtItsGate never reaches (its script dies with its
// session there, and its check of the words, "nothing changed", is not what a cancelled end says).
func TestReviewDestroyCancelledByItsGate(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.releaseProd(nil)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	// The destroy's session gets no input: its gate reads an end, never the go.
	s.fake("fakessh", "#!/bin/sh\ncase \"$*\" in *"+cli.DestroyDataFlag+"*) exec "+remote.Quote(filepath.Join(shared, "fakessh"))+" \"$@\" </dev/null ;; esac\nexec "+remote.Quote(filepath.Join(shared, "fakessh"))+" \"$@\"\n")
	before := len(activityLines(t, host))
	out, code := s.run(nil, "@prod", "--destroy", "--yes")
	if code == 0 || !fileExists(filepath.Join(s.root, "shop", "prod", "current")) {
		t.Fatalf("a destroy whose gate saw no go (%d) went through:\n%s", code, out)
	}
	e := syncEnd(activityLines(t, host)[before:], activity.KindDestroy, "shop/prod")
	if e == nil || e.Result != activity.ResultCancelled || !strings.Contains(e.Msg, "before anything changed") {
		t.Errorf("a destroy cancelled at its gate ends %+v:\n%s", e, out)
	}
	if dir := destroysOf(s, "prod"); fileExists(dir) {
		t.Errorf("its records' directory %s stayed", dir)
	}
}
