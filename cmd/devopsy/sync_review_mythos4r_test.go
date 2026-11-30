package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Review mythos4r, bug: syncRsync ends its daemon's start on "err != nil || id == """ and
// wraps err with %w since c237fd6 (it was %v): a docker run -d that exits 0 and prints no id
// leaves err nil, and the push says "starting the rsync daemon: %!w(<nil>)", Go's own
// formatting error (main said "<nil>" there, no reason either). The same shape as --inherit's
// failed emptying (66efa4a), whose fix said no other %w takes an error that may be nil.
func TestReviewMythos4rSyncDaemonWithNoIDSaysNoVerbError(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	shared, err := syncBinOnce()
	if err != nil {
		t.Fatal(err)
	}
	// The setup's docker, but for the daemon's start, which goes through and names no container.
	s.fake("docker", "#!/bin/sh\ncase \"$1 $2 $3\" in \"run --rm -d\") echo \"$*\" >> \"$DOCKER_LOG\"; exit 0 ;; esac\nexec "+remote.Quote(filepath.Join(shared, "docker"))+" \"$@\"\n")
	out, code := s.run([]string{"DEVOPSY_SERVER_PROD=devopsy@one"}, "@devopsy@two:dev", "--release")
	if code == 0 || !strings.Contains(out, "starting the rsync daemon") {
		t.Fatalf("the sync did not fail at its daemon's start, where this test means it (%d):\n%s", code, out)
	}
	if strings.Contains(out, "%!") || strings.Contains(out, "<nil>") {
		t.Errorf("the failure says a nil error as its reason:\n%s", out)
	}
}
