package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// The door's pieces' read and run see the sshd that listens on a host that hides processes and
// runs Docker under AppArmor, every one of them: the setup's facts, its pieces' run, its check
// after it and --server-info's read. The fake docker shows a root run /proc as such a host
// does, measured on Ubuntu 24.04 (kernel 6.8) and 26.04 (kernel 7.0), Docker 29.10, with /proc
// mounted hidepid=invisible,gid=<a group's>: sshd's entry is hidden from a root with Docker's
// default capabilities, still hidden with SYS_PTRACE alone (the docker-default profile refuses
// the ptrace read of a peer outside it: apparmor="DENIED" operation="ptrace"
// requested_mask="read" peer="unconfined"), hidden outside the profile with no SYS_PTRACE, and
// there only with both. The test of the hiding itself passes with SYS_PTRACE alone, and
// nothing else holds the read to the profile: a read or a run that loses either takes sshd
// for gone, reloads nothing and says nothing, on the hosts devopsy-server sets up.
func TestProjectUsersSetupSeesSSHDUnderAppArmorOnAHostHidingProcesses(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	bin := filepath.Join(filepath.Dir(s.root), "bin")
	old := listeningSSHD(t, host, bin)
	write(t, filepath.Join(bin, "docker-real"), readString(filepath.Join(bin, "docker")), 0o755)
	replaceFake(t, filepath.Join(bin, "docker"), `#!/bin/sh
h=$`+remote.HostRootEnv+`
case " $* " in
  *" chroot /host "*)
    sees=1
    if grep -q '^proc /proc .*gid=.*hidepid=invisible' "$h/proc/mounts" 2>/dev/null; then
      case " $* " in *" --cap-add SYS_PTRACE "*) ;; *) sees= ;; esac
      case " $* " in *" --security-opt apparmor=unconfined "*) ;; *) sees= ;; esac
    fi
    if [ -n "$sees" ]; then mkdir -p "$h/proc/4242"; else rm -rf "$h/proc/4242"; fi ;;
esac
exec "$(dirname "$0")/docker-real" "$@"
`)
	const reloaded = "devopsy: reloaded sshd (ssh.service), which now reads " + remote.DoorSSHDropIn + "\n"
	// A first setup hides /proc, then writes the drop-in: its run sees sshd and reloads it.
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code != 0 || !strings.Contains(out, "devopsy: hid each user's processes from the others") || !strings.Contains(out, reloaded) || sshdReloads(host) != 1 {
		t.Fatalf("a first setup on a host under AppArmor (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
	// An sshd behind its drop-in, /proc hidden: --server-info's read sees it, and so do the
	// setup's facts and its run.
	old()
	if info, _ := s.run(nil, "@devopsy@one:", "--server-info"); !strings.Contains(info, "sshd has not read the door's drop-in since it last changed") {
		t.Errorf("--server-info with sshd behind its drop-in on a host hiding processes under AppArmor:\n%s", info)
	}
	out, code = s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	if code != 0 || !strings.Contains(out, "sshd has not read "+remote.DoorSSHDropIn+" since it changed: devopsy reloads it\n") || !strings.Contains(out, reloaded) || sshdReloads(host) != 2 {
		t.Errorf("a setup with sshd behind its drop-in on a host hiding processes under AppArmor (%d, %d reloads):\n%s", code, sshdReloads(host), out)
	}
}

// BUG (review round 3, Mythos): the setup reads, before it asks or changes anything, that sshd
// refuses its config (DoorFacts.SSHDRefuses), and refuses the door's pieces for it only while
// devopsy's drop-in is in place (readPieces, dropInChanges). A drop-in to write is left to the
// run's own sshd -t, for a drop-in edited into a line sshd refuses, which devopsy's text
// replaces. A drop-in that is missing is counted with those, and no missing file is what sshd
// refuses: on a first setup of a server whose sshd already refuses another file, the setup
// shows the refusal as a line of its plan ("devopsy reloads it only once it takes its whole
// config"), then makes the space, hides /proc, restarts polkit, makes the groups and writes
// the sudo rules, the keys command and the links, and only then writes the drop-in, has sshd
// refuse its config as it did before, removes the drop-in and fails. The check it failed on
// was read before the first change, and every run until the admin fixes that file ends the
// same way. With the drop-in in place the same server is refused with nothing changed.
func TestProjectUsersSetupRefusesAFirstSetupWhoseSSHDRefusesItsConfig(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	// sshd refuses its config for a file of the admin's, before devopsy wrote anything there.
	write(t, filepath.Join(host, "usr", "sbin", "sshd"), `#!/bin/sh
echo "/etc/ssh/sshd_config.d/zz-bogus.conf: line 1: Bad configuration option: Bogus" >&2
exit 255
`, 0o755)
	out, code := s.run(nil, "@devopsy@one:", "--project-users", "setup", space, "--yes")
	if code == 0 || !strings.Contains(out, remote.SSHDRefusesMsg("")) {
		t.Fatalf("a first setup on a server whose sshd refuses its config (%d):\n%s", code, out)
	}
	var made []string
	for what, path := range map[string]string{
		"the project users' directory": space,
		"the sudo rules":               filepath.Join(host, remote.DoorSudoers),
		"the door's docker":            filepath.Join(host, remote.DoorDockerLink),
	} {
		if _, err := os.Lstat(path); err == nil {
			made = append(made, what)
		}
	}
	if strings.Contains(out, "hid each user's processes from the others") {
		made = append(made, "/proc hidden")
	}
	if len(made) > 0 {
		slices.Sort(made)
		t.Errorf("a first setup that sshd's config stops changed the server before it failed (%s):\n%s", strings.Join(made, ", "), out)
	}
}
