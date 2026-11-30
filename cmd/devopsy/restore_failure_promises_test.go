package main

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// What a restore's failure after its mark promises holds at the steps that
// only just said it (moving --with-env's files, reading the landing's
// settings): its way out names the environment's real address, never a
// placeholder, and nothing starts the services it says stay down.
func TestRestoreFailureKeepsItsPromises(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	out, code := s.run(nil, "@prod", "--snapshot")
	m := snapshotID.FindStringSubmatch(out)
	if code != 0 || m == nil {
		t.Fatalf("take (%d):\n%s", code, out)
	}
	restoring := filepath.Join(s.root, "shop", "prod", "shared", ".env.restoring")
	if err := os.MkdirAll(restoring, 0o755); err != nil {
		t.Fatal(err)
	}
	wayOut := regexp.MustCompile(`\$ devopsy @prod --snapshots restore ` + m[1] + `\n`)
	started := regexp.MustCompile(`(?m) (start|up)( |$)`)
	// outcome: whether the operator can read the mark after it (not with the server's
	// settings broken).
	said := func(what string, outcome bool, env []string, args ...string) {
		t.Helper()
		s.logs()
		out, code := s.run(env, append([]string{"@prod", "--snapshots", "restore", m[1], "--yes"}, args...)...)
		docker, _ := s.logs()
		if code == 0 || !wayOut.MatchString(out) {
			t.Errorf("%s (%d): no way out with the real address:\n%s", what, code, out)
		}
		// One error, the server's, its ways out said once: the operator's outcome is for
		// when the server's lines did not reach (below).
		errs := regexp.MustCompile(`(?m)^devopsy: error: .*$`).FindAllString(out, -1)
		if outcome && (len(errs) != 1 || strings.Contains(out, "is marked until a restore completes") || len(wayOut.FindAllString(out, -1)) != 1) {
			t.Errorf("%s: not one error, its way out once:\n%s", what, out)
		}
		if started.MatchString(docker) {
			t.Errorf("%s: the services said to stay down were started:\n%s", what, docker)
		}
	}
	said("the --with-env copy", true, nil, "--with-env")
	if err := os.Remove(restoring); err != nil {
		t.Fatal(err)
	}
	said("the landing's settings", false, []string{"FAKE_EXTRACT_BREAK=" + filepath.Join(filepath.Dir(s.root), "home", "config.yaml")})
	home := filepath.Join(filepath.Dir(s.root), "home", "config.yaml")
	write(t, home, "releases:\n  root: "+s.root+"\n", 0o644)
	said("the owners", true, []string{"FAKE_APP_OWNER=10001:10001", "FAIL_OWNERS=3"})

	// The server's lines past the point of no return lost (a disk filled midway takes them:
	// here a tail that relays nothing): the operator says the outcome from the mark, the one
	// error, and where the ways out are.
	bin := filepath.Join(t.TempDir(), "bin")
	write(t, filepath.Join(bin, "tail"), "#!/bin/sh\nexit 0\n", 0o755)
	out, code = s.run([]string{"FAKE_APP_OWNER=10001:10001", "FAIL_OWNERS=3", "PATH=" + bin + ":" + filepath.Join(filepath.Dir(s.root), "bin") + ":/usr/bin:/bin"}, "@prod", "--snapshots", "restore", m[1], "--yes")
	errs := regexp.MustCompile(`(?m)^devopsy: error: .*$`).FindAllString(out, -1)
	if code == 0 || len(errs) != 1 || errs[0] != "devopsy: error: the restore of snapshot "+m[1]+" did not complete: what it stopped stays down, and @prod is marked until a restore completes" || !strings.HasSuffix(out, "$ devopsy @prod --status\n") {
		t.Errorf("the server's lines lost (%d), not ending on the restore's outcome:\n%s", code, out)
	}
}
