package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// BUG (review round 2, mythos2r): a project user's release asks the door whether the firewall
// is right, quietly, and a door that refuses the ask in its own lines (its settings do not
// read, the space unguarded, no key left: exit 2, report.Said) is a debug line and no more
// (warnDoorFirewall's comment, TestDoorFirewallWarnsForTheAdmin's "refused"). Since the debug
// line goes through Logger.SayErr, the door's lines are passed on whatever the verbosity
// (PassOn asks no level): a release with no -v now shows the door's error lines here, where it
// said nothing before, and goes on. SayErr, and Sayf through Words, pass a Said's lines on
// before they know whether their level shows.
//
// Not parallel: it sets PATH, for a sudo that is a door refusing in devopsy's own lines.
func TestDoorFirewallRefusedInTheDoorsLinesIsADebugLine(t *testing.T) {
	bin := t.TempDir()
	lines := "devopsy: error: W0014: the server's settings for project users do not read\ndevopsy: | report W0014 to the server's admin\n"
	write(t, filepath.Join(bin, "sudo"), "#!/bin/sh\nprintf '%s' \""+lines+"\" >&2\nexit 2\n", 0o755)
	t.Setenv("PATH", bin+":"+os.Getenv("PATH"))
	var b strings.Builder
	if goesOn := warnDoorFirewallTo(report.New(&b, false, 0), askDoorFirewall); !goesOn {
		t.Error("the release stops on a door that refused the ask")
	}
	if b.String() != "" {
		t.Errorf("with no -v, a refused ask says:\n%s", b.String())
	}
}
