package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Bug (review round 2 of fix/prune-proof): a release taking a release snapshot makes its
// snapshot log before its fetch (releaseSnapshotSetup), but its server log only at the fetch's
// end, past the release snapshot's stopped pass. With the server log impossible to make (here a
// directory in its place, put there by a prepare step; a disk the fetch filled, on a server) it
// pulls its images, stops the services with data, writes the snapshot's tars with them down,
// and only then fails in step log, not_live's hook starting them again: a stop and a release
// snapshot for a release that could not go live. Before this branch the server log was made
// where the snapshot log now is, so the same release failed before its fetch, nothing stopped,
// as a --no-code restore taking its release snapshot does again since the first review. A
// full restore taking its release snapshot runs the same script. Both logs are made before
// anything stops: it belongs with TestUnmadeLogFailsBeforeAnythingStops' release.
func TestReleaseWithASnapshotFailsBeforeStoppingWithoutItsServerLog(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	s.envConfig("prod", "{releases: {keep: 3}, snapshots: {release: true}, release: {prepare: [nolog], run: deploy}}")
	// The prepare step does nothing in the first release, which takes no release snapshot, and
	// puts a directory in the server log's place in the second.
	nolog := filepath.Join(s.dot, "commands", "nolog")
	write(t, nolog, "#!/bin/sh\n## Description: takes the server log's place\n", 0o755)
	s.releaseProd(nil)
	cur := s.current("prod")
	write(t, nolog, "#!/bin/sh\n## Description: takes the server log's place\nmkdir \"$DEVOPSY_PROJECT_DIR/../../"+remote.ServerLogFile+"\"\n", 0o755)
	s.logs()
	out, code := s.run(nil, "@prod", "--release")
	// A release snapshot's detached tar, where one started, ends before the setup is swept.
	s.waitReleaseTars()
	docker, _ := s.logs()
	end := syncEnd(activityLines(t, host), activity.KindRelease, "shop/prod")
	if code != 1 || strings.Count(out, "devopsy: error: ") != 1 || s.current("prod") != cur || end == nil || end.Result != activity.ResultFailed || end.Step != "log" {
		t.Fatalf("a release without its server log (%d), current %s (was %s), ended %+v:\n%s\n%s", code, s.current("prod"), cur, end, out, docker)
	}
	if strings.Contains(docker, " stop ") || strings.Contains(out, "stopping ") {
		t.Errorf("a release taking a release snapshot, its server log impossible to make, stopped its services before it failed:\n%s", out)
	}
}
