package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/report"
)

// Review opus2r, bug: 175b6d7 made the debug line of a door that refused the firewall question
// a SayErr at DebugLevel, and SayErr passes a Said's lines on (PassOn) whatever its level shows:
// the door's refusal, which askDoorFirewall's quiet ask keeps as a Said, now prints its
// "devopsy: error: ..." lines at every verbosity, though the release goes on and the doc says
// such a refusal says nothing but a debug line (before, l.Debug of its text, hidden below -v).
func TestDoorFirewallRefusalSaidStaysDebug(t *testing.T) {
	t.Parallel()
	said := &report.Said{Lines: "devopsy: error: W0014: the server's settings for project users do not read\ndevopsy: | report W0014 to the server's admin", Err: errors.New("exit status 2")}
	var b strings.Builder
	goesOn := warnDoorFirewallTo(report.New(&b, false, 0), func() (string, error) { return "", said })
	if !goesOn || b.String() != "" {
		t.Errorf("a refusal below -v (goes on %v):\n%s", goesOn, b.String())
	}
}
