package main

import (
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/cli"
)

// Review round 4 (opus4), failing: a bare name that reads as a server where an environment is
// needed says both readings only when the project's reading fails as NoEnvironmentError. A
// server named with its user (deploy@vm1, the usual DEVOPSY_SERVER form) or in capitals fails
// the address's grammar first (remote.AddressError), so it says "not an address" or "names are
// lowercase", then offers it as a server in its fix: the message denies what the fix says.
func TestReviewOpus4BareServerWithUserSaysBothReadings(t *testing.T) {
	t.Parallel()
	s := newSyncSetup(t)
	for _, addr := range []string{"@deploy@vm1", "@VM1"} {
		out, code := s.run(nil, addr, "--releases")
		name := strings.TrimPrefix(addr, "@")
		want := "devopsy: error: " + name + " is no environment or alias of this project; as a server, --releases needs an environment\n"
		if code != cli.UsageCode || !strings.HasPrefix(out, want) {
			t.Errorf("%s --releases (%d), want it to start %q:\n%s", addr, code, want, out)
		}
	}
}

// Review round 4 (opus4), failing: outside a project a bare name not an alias exits 1 (no
// alias), yet its fix offers it as a server with an environment, a command that fails there
// the same way: outside a project no address but an alias names an environment.
func TestReviewOpus4OutsideProjectOffersNoServerFix(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	out, code := runDevopsy(t, dir, nil, "@prd", "--releases")
	if code != 1 || !strings.Contains(out, "no alias") {
		t.Fatalf("@prd --releases outside a project (%d):\n%s", code, out)
	}
	if strings.Contains(out, "$ devopsy @prd:<environment> --releases") {
		after, code := runDevopsy(t, dir, nil, "@prd:prod", "--releases")
		t.Errorf("outside a project the fix offers @prd:<environment>, which fails there too (%d):\n%s\nthe fix followed:\n%s", code, out, after)
	}
}
