package main

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
	"github.com/hanoii/devopsy-cli/internal/setup"
)

// piecesReadRun is the docker call of the door's pieces' read (remote.DoorPiecesRead) in a
// fake docker's log, its first line alone, the rest being its script: "" when the log has none.
func piecesReadRun(docker string) string {
	// The read's own words, which the pieces' run (remote.DoorPiecesScript) does not hold.
	i := strings.Index(docker, "echo "+remote.DoorSSHDNone+"\n")
	if i < 0 {
		return ""
	}
	j := strings.LastIndex(docker[:i], " chroot /host ")
	if j < 0 {
		return ""
	}
	return docker[strings.LastIndex(docker[:j], "\n")+1 : j]
}

// BUG (review 7): sshd refusing its config goes unsaid, and the setup is applied in part, where
// the check of devopsy's drop-in cannot run (no mount namespace allowed, a directory where the
// drop-in goes). readPieces' switch takes the check that could not run before the config sshd
// refuses, so only the pieces are refused: the project users' directory is made, /proc hidden
// and the config appended on a server whose sshd refuses its config, which add refuses, the
// state the facts refuse every step for with the same sshd wherever the check ran (the
// control). Nothing sshd said reaches the operator.
//
// A config sshd refuses, with nothing saying it takes it with devopsy's drop-in, stops every
// step in the facts, said with what sshd said, whatever else refuses the pieces.
func TestProjectUsersSetupStopsEveryStepWhileSSHDRefusesAndItsCheckCannotRun(t *testing.T) {
	t.Parallel()
	const refusing = "#!/bin/sh\necho \"/etc/ssh/sshd_config.d/zz.conf: line 1: Bad configuration option: Bogus\" >&2\nexit 255\n"
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), refusing, 0o755)
	// The control: the check runs, sshd refuses its config with devopsy's drop-in too, and no
	// step goes.
	if f := doorFactsOf(t, s, space); f.SSHDRefuses == "" || !f.NoneGoes() {
		t.Fatalf("the control, sshd refusing its config where the check runs (refuses %q): %+v", f.SSHDRefuses, f.Refusals)
	}
	// The same server, where the root run may make no mount namespace.
	replaceFake(t, filepath.Join(bin, "unshare"), "#!/bin/sh\necho 'unshare: unshare failed: Operation not permitted' >&2\nexit 1\n")
	f := doorFactsOf(t, s, space)
	// The control: sshd's refusal read, the check not made, said.
	if f.SSHDRefuses == "" || !slices.ContainsFunc(f.Refusals, func(r setup.Refusal) bool { return strings.HasPrefix(r.Message, remote.DropInUncheckedMsg("")) }) {
		t.Fatalf("the control, sshd refusing its config where the check cannot run (refuses %q): %+v", f.SSHDRefuses, f.Refusals)
	}
	if !f.NoneGoes() {
		t.Errorf("sshd refuses its config, its check of devopsy's drop-in could not run, and the facts let steps go: %+v", f.Refusals)
	}
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if !strings.Contains(out, remote.SSHDRefusesMsg("")) {
		t.Errorf("sshd refuses its config, and the setup says nothing of it (%d):\n%s", code, out)
	}
	if fileExists(space) || strings.Contains(out, "hid each user's processes from the others") {
		t.Errorf("the setup changed the server though sshd refuses its config (%d):\n%s", code, out)
	}
}

// BUG (review 7): --server-info's read of the door's pieces holds SYS_ADMIN and has sshd check
// devopsy's drop-in in a mount namespace (a tmpfs, a copy of /etc/ssh with its host keys, two
// mounts, sshd -t), on every run while the drop-in differs, for a verdict it never reads: it
// says the pieces differ and drops what the check said (doorFacts). --project-users add's read
// is the same call (doorPiecesStale), refuses for the pieces that differ and drops the verdict
// too; a unit test's server has no mount for add to get that far. Only the setup's facts and
// its pieces' run use the check. A root run gets what it needs and nothing more (hostRun), and
// with SYS_ADMIN the read's read-only root is the run's own to remount.
//
// Only the setup's read holds SYS_ADMIN and runs the check; --server-info reads the pieces
// without either.
func TestServerInfoReadsThePiecesWithNoCheckOfTheDropIn(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	if out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes"); code != 0 {
		t.Fatalf("the setup (%d):\n%s", code, out)
	}
	// The drop-in edited by hand: its text differs, which the setup's read has sshd check.
	drop := filepath.Join(host, remote.DoorSSHDropIn)
	write(t, drop, readString(drop)+"# edited\n", 0o644)
	// Each mount namespace made is counted on the host.
	unshared := filepath.Join(host, "unshared")
	replaceFake(t, filepath.Join(bin, "unshare"), "#!/bin/sh\necho unshare >>"+remote.Quote(unshared)+"\n"+strings.TrimPrefix(readString(filepath.Join(bin, "unshare")), "#!/bin/sh\n"))
	// The control: the setup's facts read the pieces with SYS_ADMIN, and the check runs.
	s.logs()
	f := doorFactsOf(t, s)
	docker, _ := s.logs()
	if run := piecesReadRun(docker); !f.DropInTakes || !strings.Contains(run, " --cap-add SYS_ADMIN ") || readString(unshared) == "" {
		t.Fatalf("the control, the setup's facts over an edited drop-in (takes %v, namespaces made %q):\n%s", f.DropInTakes, readString(unshared), run)
	}
	replaceFake(t, unshared, "")
	out, code := s.run(nil, "@devopsy@one:", "--server-info")
	docker, _ = s.logs()
	run := piecesReadRun(docker)
	// The control: the pieces read as root, and said to differ.
	if run == "" || !strings.Contains(out, "the door's pieces on the host differ from this devopsy's") {
		t.Fatalf("the control, the pieces read and said to differ (%d):\n%s\n%s", code, out, run)
	}
	if strings.Contains(run, " --cap-add SYS_ADMIN ") {
		t.Errorf("--server-info's read of the door's pieces holds SYS_ADMIN, for a check whose verdict it drops:\n%s", run)
	}
	if readString(unshared) != "" {
		t.Errorf("--server-info's read of the door's pieces made a mount namespace and had sshd check devopsy's drop-in, for a verdict it drops:\n%s", out)
	}
}
