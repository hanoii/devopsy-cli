package main

import (
	"cmp"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"

	"github.com/hanoii/devopsy-cli/internal/remote"
)

// hostRun is one run of a script as root on the host, chrooted into it (/host) through the
// util image: every step devopsy takes as root on a host is one, declaring what of the host it
// needs, and gets nothing more. remote.EndUserArgs, which runs devopsy itself rather than a
// script in the host's root, is not one.
type hostRun struct {
	// Write binds the host's root writable, else read-only.
	Write bool
	// Network is the host's network, else none.
	Network bool
	// PID and Cgroup are the host's pid and cgroup namespaces: Docker's daemon and its cgroup
	// as the host names them.
	PID, Cgroup bool
	// NetAdmin adds CAP_NET_ADMIN, for iptables.
	NetAdmin bool
	// Ptrace adds CAP_SYS_PTRACE, which a host hiding other users' processes (/proc's hidepid)
	// asks of a root without every capability of the process it looks at.
	Ptrace bool
	// Immutable adds CAP_LINUX_IMMUTABLE, for the activity log's append-only flag alone.
	Immutable bool
	// Unconfined runs without Docker's AppArmor profile, which a host whose dbus-daemon applies
	// AppArmor's rules refuses the system bus: the reboot's call to logind alone.
	Unconfined bool
	// Script runs as /bin/sh -c, its arguments after "sh" as $0.
	Script string
	Args   []string
	// Stderr is where the run's stderr goes, devopsy's own when nil.
	Stderr io.Writer
	// Docker is the docker client run, "docker" when empty: the door names the real one.
	Docker string
	// Here: run only through a Docker that is this host's (dockerHere), asked once the image
	// is there (runIfReady): a release's and the door's read, which the setup's refusals do
	// not guard.
	Here bool
}

// dockerArgs is docker's command line for r.
func (r hostRun) dockerArgs() []string {
	a := []string{"run", "--rm", "--network", "none"}
	if r.Network {
		a[3] = "host"
	}
	if r.PID {
		a = append(a, "--pid", "host")
	}
	if r.Cgroup {
		a = append(a, "--cgroupns", "host")
	}
	if r.NetAdmin {
		a = append(a, "--cap-add", "NET_ADMIN")
	}
	if r.Ptrace {
		a = append(a, "--cap-add", "SYS_PTRACE")
	}
	if r.Immutable {
		a = append(a, "--cap-add", "LINUX_IMMUTABLE")
	}
	if r.Unconfined {
		a = append(a, "--security-opt", "apparmor=unconfined")
	}
	bind := "/:/host:ro"
	if r.Write {
		bind = "/:/host"
	}
	// Never pulled: the util image is the deploy user's build, readied before a run
	// (ensureUtilImage, an apply's alone), and one gone by now would be the daemon's to pull
	// by its name from whatever answers it.
	a = append(a, "-v", bind, "--pull", "never", remote.UtilImage, "chroot", "/host", "/bin/sh", "-c", r.Script)
	if len(r.Args) > 0 {
		a = append(append(a, "sh"), r.Args...)
	}
	return a
}

// run readies the util image, then runs r, its stdout into stdout and its stderr devopsy's:
// an error readying the image comes as it is, and a failed run as failed words it.
func (r hostRun) run(stdout io.Writer, failed func(error) error) error {
	if err := ensureUtilImageWith(context.Background(), cmp.Or(r.Docker, "docker")); err != nil {
		return err
	}
	return r.runReady(context.Background(), stdout, failed)
}

// errNoUtilImage is runIfReady's when the util image is not there, errNotThisHost when the
// Docker is not this host's (Here).
var (
	errNoUtilImage = errors.New(remote.UtilImage + " is not here")
	errNotThisHost = errors.New("the Docker devopsy reaches is not this host's")
)

// runIfReady runs r only when the util image is there already, never building it, ended with
// ctx: for what must cost a command little (a release's read).
func (r hostRun) runIfReady(ctx context.Context, stdout io.Writer, failed func(error) error) error {
	if exec.CommandContext(ctx, cmp.Or(r.Docker, "docker"), "image", "inspect", "-f", "{{.Id}}", remote.UtilImage).Run() != nil {
		return errNoUtilImage
	}
	if r.Here && !dockerHere(dockerInfoWith(ctx, cmp.Or(r.Docker, "docker"))) {
		return errNotThisHost
	}
	return r.runReady(ctx, stdout, failed)
}

// runReady runs r, the util image there.
func (r hostRun) runReady(ctx context.Context, stdout io.Writer, failed func(error) error) error {
	c := exec.CommandContext(ctx, cmp.Or(r.Docker, "docker"), r.dockerArgs()...)
	c.Stdout, c.Stderr = stdout, cmp.Or[io.Writer](r.Stderr, os.Stderr)
	if err := c.Run(); err != nil {
		return failed(err)
	}
	return nil
}

// firewallRun runs script as root on the host with its network, its processes and its
// cgroups (writing the host's files when write): the project users' firewall finds Docker's
// daemon and names its cgroup as the host has them, dockerd's process seen where a host
// hides other users' (Ptrace).
func firewallRun(script string, write bool) hostRun {
	return hostRun{Write: write, Network: true, PID: true, Cgroup: true, NetAdmin: true, Ptrace: true, Script: script}
}

// addUserRun is --project-users add's host step (remote.DoorHostScript), with no network: id
// is what a user made there takes (takeProjectID), "" when it is there.
func addUserRun(deploy, devopsy, who, tree, root, id string) hostRun {
	return hostRun{Write: true, Script: remote.DoorHostScript(deploy, devopsy), Args: []string{who, tree, root, id}}
}

// doorSetupRun is --project-users setup's root run (remote.ProjectUsersSetupScript), with no
// network and no added capability, in the host's pid namespace for systemctl: systemd refuses
// a peer it cannot see, and every mount goes through it.
func doorSetupRun(args ...string) hostRun {
	return hostRun{Write: true, PID: true, Script: remote.ProjectUsersSetupScript, Args: args}
}
