package main

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// BUG (review 5): while sshd refuses its config and devopsy's drop-in is not in place (a first
// setup, or one edited), the facts no longer refuse every step (setup.RefusalSSHD), leaving the
// decision to the apply's try of the drop-in; but where the pieces are refused for something
// else (a real docker where the door's goes, root or the deploy user in the project users'
// group), the apply cannot try, and stops every step with nothing changed, while the facts, the
// plan shown and the question asked, said the space, /proc and the config go. The decision
// lives in the apply alone, so what the operator confirms is not what runs; before the try, a
// missing drop-in read as RefusalSSHD in the facts, and the two agreed.
func TestProjectUsersSetupAppliesWhatItsFactsSayGoesWhileSSHDRefuses(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	// A real docker where the door's goes: the pieces refused, the other steps going, as
	// TestProjectUsersSetupRefusesARealDocker has them.
	write(t, filepath.Join(host, remote.DoorDockerLink), "#!/bin/sh\n", 0o755)
	// sshd refusing a file of the admin's, devopsy's drop-in not there yet.
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), "#!/bin/sh\necho \"/etc/ssh/sshd_config.d/zz.conf: line 1: Bad configuration option: Bogus\" >&2\nexit 255\n", 0o755)
	f := doorFactsOf(t, s, space)
	// The control: sshd's refusal read, the pieces refused, the drop-in not in place.
	if f.SSHDRefuses == "" || f.Goes(setup.StepPieces) || !dropInChanges(f) {
		t.Fatalf("the control, the facts (refuses %q, pieces go %v, drop-in changes %v): %+v", f.SSHDRefuses, f.Goes(setup.StepPieces), dropInChanges(f), f.Refusals)
	}
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if made := fileExists(space); made != f.Goes(setup.StepSpace) {
		t.Errorf("the facts say the project users' directory goes: %v; the apply made it: %v (%d):\n%s", f.Goes(setup.StepSpace), made, code, out)
	}
	if hid := strings.Contains(out, "hid each user's processes from the others"); hid != f.Goes(setup.StepProcesses) {
		t.Errorf("the facts say process hiding goes: %v; the apply hid them: %v (%d):\n%s", f.Goes(setup.StepProcesses), hid, code, out)
	}
}
