package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/activity"
	"github.com/hanoii/devopsy-cli/internal/remote"
)

// A server log that cannot be made (here a directory in its place) fails a full restore and a
// rollback as it fails a release (TestUnmadeLogFailsBeforeAnythingStops), each by its own way
// out: one error, current as it was, nothing stopped, its activity ended failed in step log.
//   - a full restore taking a release snapshot: its release is new, and both its logs are made
//     before its stopped pass, its locks held from its pick;
//   - a full restore taking none: at its fetch's end, before its data step stops anything;
//   - a rollback: at its fetch's end, the log its target's own.
func TestUnmadeLogFailsARestoreAndARollback(t *testing.T) {
	t.Parallel()
	s, host := activitySetup(t)
	// The prepare step puts a directory in the server log's place once told: a restore's release
	// is made from its snapshot's code, which holds the step, and runs its rollback steps.
	told := filepath.Join(s.root, "shop", "prod", "nolog")
	write(t, filepath.Join(s.dot, "commands", "nolog"), "#!/bin/sh\n## Description: takes the server log's place once told\n[ ! -e \"$DEVOPSY_PROJECT_DIR/../../../../nolog\" ] || mkdir \"$DEVOPSY_PROJECT_DIR/../../"+remote.ServerLogFile+"\"\n", 0o755)
	snapshots := "snapshots: {release: true}, "
	prod := "{releases: {keep: 5}, " + snapshots + "release: {prepare: [nolog], run: deploy}, rollback: {prepare: [nolog], run: deploy}}"
	s.envConfig("prod", prod)
	s.releaseProd(nil)
	first := s.current("prod")
	taken, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(taken)
	if code != 0 || m == nil {
		t.Fatalf("the take (%d):\n%s", code, taken)
	}
	s.releaseProd(nil)
	s.waitReleaseTars()
	cur := s.current("prod")
	if cur == first {
		t.Fatalf("no second release: current is still %s", cur)
	}
	fails := func(what, kind string, args ...string) {
		t.Helper()
		s.logs()
		out, code := s.run(nil, append([]string{"@prod"}, args...)...)
		// A release snapshot's detached tar, where one started, ends before the setup is swept.
		s.waitReleaseTars()
		docker, _ := s.logs()
		stopped := strings.TrimSpace(readString(s.log + ".stopped.shop-prod"))
		end := syncEnd(activityLines(t, host), kind, "shop/prod")
		if code != 1 || strings.Count(out, "devopsy: error: ") != 1 || s.current("prod") != cur || strings.Contains(docker, " stop ") || strings.Contains(out, "stopping ") || stopped != "" || end == nil || end.Result != activity.ResultFailed || end.Step != "log" {
			t.Errorf("%s without its server log (%d), current %s (was %s), %q stopped, ended %+v:\n%s\n%s", what, code, s.current("prod"), cur, stopped, end, out, docker)
		}
	}
	write(t, told, "", 0o644)
	restore := []string{"--snapshots", "restore", m[1], "--yes"}
	fails("a full restore taking a release snapshot", activity.KindRestore, restore...)
	conf := filepath.Join(s.dot, "config.yaml")
	write(t, conf, strings.Replace(readString(conf), snapshots, "", 1), 0o644)
	fails("a full restore taking no release snapshot", activity.KindRestore, restore...)
	if err := os.Remove(told); err != nil {
		t.Fatal(err)
	}
	// The rollback's target went live with a server log of its own: a directory takes its place.
	log := filepath.Join(s.root, "shop", "prod", first, remote.ServerLogFile)
	if err := os.RemoveAll(log); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(log, 0o755); err != nil {
		t.Fatal(err)
	}
	fails("a rollback", activity.KindRollback, "--rollback", "--yes")
}
