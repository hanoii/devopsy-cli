package main

import (
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// BUG (review round 1, Mythos): --project-users setup reads the door's pieces as root
// (readPieces, doorPiecesStale with build) through a Docker it refuses as not this host's
// (another host's by DOCKER_HOST, a rootless one), in its facts and in each read of its apply:
// the read is no hostRun.Here and is made whatever hostRefusals said, so the util image is
// built there and a root container chrooted into that other machine's root compares its files
// and runs its sshd -T. --server-setup's facts read nothing through such a Docker
// (TestServerSetupReadsNoChainsThroughARefusedDocker, rootReadOther's dockerHere before its
// build).
func TestProjectUsersSetupReadsNoPiecesThroughARefusedDocker(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	write(t, filepath.Join(host, "docker-info.json"), `{"Name":"elsewhere","LoggingDriver":"json-file","LiveRestoreEnabled":false,"DockerRootDir":"/var/lib/docker","SecurityOptions":["name=seccomp"]}`, 0o644)
	for _, step := range []string{"facts", "apply"} {
		s.logs()
		out, _ := s.run(nil, remote.ProjectUsersFlag, "setup", step, space)
		if !strings.Contains(out, "not this host's docker.service") {
			t.Fatalf("%s: no refusal:\n%s", step, out)
		}
		// The run's first line alone: the rest is its script.
		if docker, _ := s.logs(); strings.Contains(docker, "chroot /host") {
			run := docker[strings.LastIndex(docker[:strings.Index(docker, "chroot /host")], "\n")+1:]
			t.Errorf("%s: a root run through a Docker refused as not this host's:\n%s", step, run[:strings.Index(run+"\n", "\n")])
		}
	}
}

// BUG (review round 1, Mythos): on a server with no systemd, nothing of devopsy's writes the
// door's pieces any more. add wrote them before, and still loads the firewall there with no
// systemd (FirewallInstall's loader run directly); now only --project-users setup writes them,
// and it refuses every step for systemd (hostRefusals, as Docker's refusal), the pieces' too,
// though no piece needs systemd and their run already says what to do where no service runs
// sshd. So on a server set up by hand, as the project-users topic's steps 4 to 6 say, add
// refuses for the pieces with the setup as its fix, and the setup refuses for systemd: no way
// in. The end-to-end door servers are such servers, and get their pieces from the script run
// by hand (doorPieces in e2e/door_test.go), which no admin can do.
func TestProjectUsersSetupPutsThePiecesWithoutSystemd(t *testing.T) {
	t.Parallel()
	s, host, space := doorSetupServer(t)
	me, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	// Set up by hand: the space on a mount with nosuid and nodev, named in the config, and
	// /proc hidden for a group the deploy user is in.
	if err := os.Mkdir(space, 0o755); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(host, "etc", "group"), "proc-seers:x:990:"+me.Username+"\n", 0o644)
	write(t, filepath.Join(host, procMounts), "proc /proc proc rw,nosuid,nodev,noexec,relatime,gid=990,hidepid=invisible 0 0\n"+space+" "+space+" ext4 rw,nosuid,nodev,relatime 0 0\n", 0o644)
	setupConfig(t, s, "door:\n  space: "+space+"\n")
	if err := os.RemoveAll(filepath.Join(host, "run", "systemd")); err != nil {
		t.Fatal(err)
	}
	out, _ := s.run(nil, "@devopsy@one:", "--project-users", "setup", "--yes")
	// The control: the space and /proc read as set, and systemd as missing.
	if !strings.Contains(out, "is on a mount with nosuid and nodev") || !strings.Contains(out, "set up outside devopsy and left as it is") || !strings.Contains(out, "systemd is not this host's init") {
		t.Fatalf("a server set up by hand, with no systemd:\n%s", out)
	}
	var missing []string
	for _, p := range []string{remote.DoorSudoers, remote.DoorKeysCommand, remote.DoorSSHDropIn} {
		if !fileExists(filepath.Join(host, p)) {
			missing = append(missing, p)
		}
	}
	if len(missing) > 0 {
		t.Errorf("on a server with no systemd, where only the setup writes them, no %s:\n%s", strings.Join(missing, ", "), out)
	}
}
