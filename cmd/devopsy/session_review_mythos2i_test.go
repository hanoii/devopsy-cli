package main

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Gap (review round 2, mythos2i): a gated session's script waits for a lock, says it holds it
// (remote.LockedMarker) and reads the operator's answer through --stdin-guard, whose bound
// counts in beats only when the session carries the heartbeat's line (remote.HeartbeatLine).
// Each caller writes that line itself, and four of the seven never do: --vars set and unset,
// --releases remove, --destroy and --snapshots import keep the guard's fixed two minutes
// whatever DEVOPSY_INTERNAL_HEARTBEAT_EVERY says, where the upload, an import and the write
// of what a child inherits follow it. At the real beat the bound is the same two minutes with
// the line or without (24 beats of 5 s), so no server behaves otherwise: what differs is a test
// that cuts one of the four while it waits, which waits two minutes. One place for the line,
// where the gate is made (remote.SSHStreams with WithGate), covers all seven.
func TestGatedSessionsCarryTheHeartbeatLine(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	s.releaseProd(nil)
	s.releaseProd(nil)
	ids, err := os.ReadDir(filepath.Join(s.root, "shop", "prod", "releases"))
	if err != nil || len(ids) < 2 {
		t.Fatalf("prod's releases: %v, %v", ids, err)
	}
	names := []string{}
	for _, e := range ids {
		names = append(names, e.Name())
	}
	sort.Strings(names)
	tmp := filepath.Dir(s.root)
	gated := 0
	for _, c := range []struct {
		what  string
		env   []string
		stdin []byte
		args  []string
	}{
		{"a release's upload", nil, nil, []string{"@prod", "--release"}},
		{"the write of what a child inherits", nil, nil, []string{"@dev", "--release"}},
		{"--import", nil, tarOf(t, map[string]string{"storage/file.txt": "imported\n"}), []string{"@prod", "--import", "app", "--yes"}},
		{"--vars set", []string{"SITE_NAME=shop"}, nil, []string{"@prod", "--vars", "set", "SITE_NAME"}},
		{"--vars unset", nil, nil, []string{"@prod", "--vars", "unset", "SITE_NAME"}},
		{"--releases remove", nil, nil, []string{"@prod", "--releases", "remove", names[0], "--yes"}},
		{"--snapshots import", nil, []byte("not a tar"), []string{"@prod", "--snapshots", "import"}},
		{"--destroy", nil, nil, []string{"@prod", "--destroy", "--yes"}},
	} {
		scripts := filepath.Join(tmp, "scripts."+strings.ReplaceAll(strings.Trim(c.what, "-"), " ", "-"))
		_, errs, _ := s.runIO(append([]string{"FAKE_SSH_SCRIPTS=" + scripts}, c.env...), c.stdin, c.args...)
		found := false
		for _, sc := range sessionScripts(t, scripts) {
			// The script prints the marker itself: a gated session's.
			if !strings.Contains(sc, `"`+remote.LockedMarker+`" >&2`) {
				continue
			}
			found = true
			gated++
			if !strings.Contains(sc, "export "+remote.HeartbeatEnv+"=") {
				t.Errorf("%s: its gated session carries no heartbeat line, so its guard keeps two minutes whatever the beat", c.what)
			}
		}
		if !found {
			t.Errorf("%s opened no gated session:\n%s", c.what, errs)
		}
	}
	if gated < 8 {
		t.Errorf("%d gated sessions seen, want one a command at least", gated)
	}
}
