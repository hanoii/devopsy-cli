package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// BUG (review 7): readPieces folds two refusals into one switch, so while sshd refuses its
// config (a file of the admin's) and sshd's check of devopsy's drop-in cannot run (its mount
// namespace refused, a directory where the drop-in goes), only the check's refusal is kept: it
// stops the pieces alone, and every other step goes, the setup making the project users'
// directory and hiding /proc over a config sshd refuses, which add then refuses all the same.
// A config sshd refuses stops every step unless sshd takes it with devopsy's drop-in, which a
// check that did not run never said.
func TestReview7SetupChangesNothingWhileSSHDRefusesAndItsCheckCannotRun(t *testing.T) {
	t.Parallel()
	for name, cannot := range map[string]func(s *syncSetup, host string){
		"a directory where the drop-in goes": func(_ *syncSetup, host string) {
			if err := os.MkdirAll(filepath.Join(host, remote.DoorSSHDropIn), 0o755); err != nil {
				t.Fatal(err)
			}
		},
		"its mount namespace refused": func(s *syncSetup, _ string) {
			replaceFake(t, filepath.Join(filepath.Dir(s.root), "bin", "unshare"), "#!/bin/sh\necho 'unshare: unshare failed: Operation not permitted' >&2\nexit 1\n")
		},
	} {
		s, host, space := doorSetupServer(t)
		cannot(s, host)
		write(t, filepath.Join(host, "usr", "sbin", "sshd"), "#!/bin/sh\necho \"/etc/ssh/sshd_config.d/zz.conf: line 1: Bad configuration option: Bogus\" >&2\nexit 255\n", 0o755)
		f := doorFactsOf(t, s, space)
		// The control: sshd's refusal read, the check unable to run, the pieces refused.
		if f.SSHDRefuses == "" || f.DropInTakes || f.Goes(setup.StepPieces) {
			t.Fatalf("%s: the control, the facts (refuses %q, takes %v, pieces go %v): %+v", name, f.SSHDRefuses, f.DropInTakes, f.Goes(setup.StepPieces), f.Refusals)
		}
		if f.Goes(setup.StepSpace) || f.Goes(setup.StepProcesses) {
			t.Errorf("%s: the facts let steps go over a config sshd refuses (space %v, processes %v): %+v", name, f.Goes(setup.StepSpace), f.Goes(setup.StepProcesses), f.Refusals)
		}
		out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
		if fileExists(space) || strings.Contains(out, "hid each user's processes from the others") {
			t.Errorf("%s: the setup changed the server over a config sshd refuses (%d):\n%s", name, code, out)
		}
	}
}
