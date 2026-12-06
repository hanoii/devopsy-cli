package main

import (
	"slices"
	"testing"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// Each root run on a host gets what it declares and nothing more: --project-users add's host
// step writes the host's files with no network, the setup's pieces run in the host's pids with
// SYS_PTRACE and no AppArmor profile (sshd's /proc entry under the setup's own hiding), the firewall's read and load have the host's
// network, processes, cgroups, NET_ADMIN and SYS_PTRACE, its read only a read-only root, the
// setup's root run the host's network, NET_ADMIN and pids, and the activity log's run no
// network and LINUX_IMMUTABLE alone; none pulls its image, and each reads its token on its
// stdin first (remote.ProofRead), never in docker's arguments or environment.
func TestHostRunArgs(t *testing.T) {
	t.Parallel()
	script := remote.DoorHostScript("deploy")
	for _, c := range []struct {
		name string
		run  hostRun
		want []string
	}{
		{"add", addUserRun("deploy", "devopsy-shop", "/srv/shop", "/srv", "50001"),
			[]string{"run", "--rm", "--network", "none", "-i", "-v", "/:/host", "--pull", "never", remote.UtilImage,
				"chroot", "/host", "/bin/sh", "-c", remote.ProofRead() + script, "sh", "devopsy-shop", "/srv/shop", "/srv", "50001"}},
		{"add in the home, its user there", addUserRun("deploy", "devopsy-shop", "", "", ""),
			[]string{"run", "--rm", "--network", "none", "-i", "-v", "/:/host", "--pull", "never", remote.UtilImage,
				"chroot", "/host", "/bin/sh", "-c", remote.ProofRead() + script, "sh", "devopsy-shop", "", "", ""}},
		{"the door's pieces", doorPiecesRun("deploy", "/opt/bin/devopsy", ""),
			[]string{"run", "--rm", "--network", "none", "-i", "--pid", "host", "--cap-add", "SYS_PTRACE", "--security-opt", "apparmor=unconfined", "-v", "/:/host", "--pull", "never", remote.UtilImage,
				"chroot", "/host", "/bin/sh", "-c", remote.ProofRead() + remote.DoorPiecesScript("deploy", "/opt/bin/devopsy"), "sh", ""}},
		{"the drop-in's try", doorDropInTryRun("deploy", ""),
			[]string{"run", "--rm", "--network", "none", "-i", "-v", "/:/host", "--pull", "never", remote.UtilImage,
				"chroot", "/host", "/bin/sh", "-c", remote.ProofRead() + remote.DoorDropInTryScript("deploy"), "sh", ""}},
		{"firewall read", firewallRun("read it", false),
			[]string{"run", "--rm", "--network", "host", "-i", "--pid", "host", "--cgroupns", "host", "--cap-add", "NET_ADMIN", "--cap-add", "SYS_PTRACE", "--security-opt", "apparmor=unconfined", "-v", "/:/host:ro", "--pull", "never", remote.UtilImage,
				"chroot", "/host", "/bin/sh", "-c", remote.ProofRead() + "read it"}},
		// The chains' read every check makes, the door's for a project user too: devopsy's
		// script, nothing of a caller's.
		{"firewall chains", firewallReadRun("/usr/bin/docker", remote.FirewallChainsRead),
			[]string{"run", "--rm", "--network", "host", "-i", "--pid", "host", "--cgroupns", "host", "--cap-add", "NET_ADMIN", "--cap-add", "SYS_PTRACE", "--security-opt", "apparmor=unconfined", "-v", "/:/host:ro", "--pull", "never", remote.UtilImage,
				"chroot", "/host", "/bin/sh", "-c", remote.ProofRead() + remote.FirewallChainsRead}},
		{"firewall load", firewallRun("load it", true),
			[]string{"run", "--rm", "--network", "host", "-i", "--pid", "host", "--cgroupns", "host", "--cap-add", "NET_ADMIN", "--cap-add", "SYS_PTRACE", "--security-opt", "apparmor=unconfined", "-v", "/:/host", "--pull", "never", remote.UtilImage,
				"chroot", "/host", "/bin/sh", "-c", remote.ProofRead() + "load it"}},
		// The setup's root run: the host's network and NET_ADMIN for sysctl, its pids for
		// systemctl, which refuses a peer it cannot see.
		{"setup", setupRun("", "1000:1000"),
			[]string{"run", "--rm", "--network", "host", "-i", "--pid", "host", "--cap-add", "NET_ADMIN", "-v", "/:/host", "--pull", "never", remote.UtilImage,
				"chroot", "/host", "/bin/sh", "-c", remote.ProofRead() + remote.SetupRootScript, "sh", "", "1000:1000"}},
		// The activity log's: its flag's capability, and nothing else.
		{"activity log", activityRun("", "1000:1000"),
			[]string{"run", "--rm", "--network", "none", "-i", "--cap-add", "LINUX_IMMUTABLE", "-v", "/:/host", "--pull", "never", remote.UtilImage,
				"chroot", "/host", "/bin/sh", "-c", remote.ProofRead() + remote.ActivityRootScript, "sh", "", "1000:1000"}},
		// --project-users setup's: its pids for systemctl, through which every mount goes, no
		// network and no capability added.
		{"project users' setup", doorSetupRun("", "1000:1000"),
			[]string{"run", "--rm", "--network", "none", "-i", "--pid", "host", "-v", "/:/host", "--pull", "never", remote.UtilImage,
				"chroot", "/host", "/bin/sh", "-c", remote.ProofRead() + remote.ProjectUsersSetupScript, "sh", "", "1000:1000"}},
	} {
		if got := c.run.dockerArgs(); !slices.Equal(got, c.want) {
			t.Errorf("%s:\n%q\nwant\n%q", c.name, got, c.want)
		}
	}
}
